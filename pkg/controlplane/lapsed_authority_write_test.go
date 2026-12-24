package controlplane

import (
	"bufio"
	"context"
	"crypto/rand"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/internal/rediswiretest"
	"github.com/relaishq/relais/internal/testowner"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// RefusingRedis forwards commands to Redis. After it forwards the reply to an
// armed command it refuses connections until Restore, like a primary that
// stopped. The next command then fails its dial, so it definitely did not run.
type RefusingRedis struct {
	upstream string
	Addr     string
	Refused  chan struct{} // closed when the refusals start

	mu       sync.Mutex
	listener net.Listener
	conns    map[net.Conn]bool
	refuse   func([]string) bool
	delay    time.Duration // before each reply
}

func NewRefusingRedis(t *testing.T, upstream string) *RefusingRedis {
	t.Helper()
	p := &RefusingRedis{upstream: upstream, Addr: "127.0.0.1:0", conns: map[net.Conn]bool{}, Refused: make(chan struct{})}
	p.Restore(t)
	t.Cleanup(p.stop)
	return p
}

func (p *RefusingRedis) Restore(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp", p.Addr)
	require.NoError(t, err)
	p.mu.Lock()
	p.listener, p.Addr = listener, listener.Addr().String()
	p.mu.Unlock()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns[conn] = true
			p.mu.Unlock()
			go p.serve(conn)
		}
	}()
}

func (p *RefusingRedis) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.listener.Close()
	for conn := range p.conns {
		_ = conn.Close()
	}
	clear(p.conns)
}

// RefuseTransferTo arms the proxy for a transfer to owner. The transfer adds
// the call to the owner's index, then sends its own script.
func (p *RefusingRedis) RefuseTransferTo(owner sessionstore.OwnerID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refuse = func(args []string) bool {
		return slices.ContainsFunc(args, func(arg string) bool { return strings.HasSuffix(arg, "owner:"+owner.String()) }) &&
			slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, `{"ID":`) })
	}
}

func (p *RefusingRedis) serve(client net.Conn) {
	defer client.Close()
	server, err := net.Dial("tcp", p.upstream)
	if err != nil {
		return
	}
	defer server.Close()
	requests, replies := bufio.NewReader(client), bufio.NewReader(server)
	for {
		raw, err := rediswiretest.Read(requests)
		if err != nil {
			return
		}
		args, err := rediswiretest.Command(raw)
		if err != nil {
			return
		}
		if _, err = server.Write(raw); err != nil {
			return
		}
		reply, err := rediswiretest.Read(replies)
		if err != nil {
			return
		}
		p.mu.Lock()
		delay := p.delay
		last := p.refuse != nil && p.refuse(args) && !strings.HasPrefix(string(reply), "-NOSCRIPT")
		if last {
			p.refuse = nil
			delete(p.conns, client)
		}
		p.mu.Unlock()
		time.Sleep(delay)
		if last {
			p.stop()
			// An unread byte makes the driver drop this connection instead of
			// pooling it, so the next command must dial.
			_, _ = client.Write(append(reply, '+'))
			close(p.Refused)
			return
		}
		if _, err = client.Write(reply); err != nil {
			return
		}
	}
}

// lapseFixture gives control a store behind the proxy and renews its lease.
// The workers use the store directly.
func lapseFixture(t *testing.T) (p *Plane, proxy *RefusingRedis, direct *sessionstore.Redis, source sessionstore.Lease, target sessionstore.OwnerID) {
	t.Helper()
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	ctx := t.Context()
	proxy = NewRefusingRedis(t, addr)
	cfg := storage.RedisConfig{Addr: addr, Prefix: "lapsed-write:" + rand.Text() + ":"}
	direct, err := sessionstore.NewRedis(ctx, cfg, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, direct.Close()) })
	cfg.Addr = proxy.Addr
	store, err := sessionstore.NewRedis(ctx, cfg, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	p, a, b, _ := setup(t)
	p.store, a.store, b.store = store, direct, direct
	require.NoError(t, p.EnableRestart())
	renew, stop := context.WithCancel(ctx)
	renewed := make(chan struct{})
	go func() { defer close(renewed); p.maintainControl(renew, make(chan error, 1)) }()
	t.Cleanup(func() { stop(); <-renewed })
	require.Eventually(t, p.controlAuthority, 3*time.Second, time.Millisecond)
	source, err = direct.Claim(ctx, "call", a.OwnerID(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, p.beginIntent(ctx, p.rebuildCall(source), "move", source))
	return p, proxy, direct, source, b.OwnerID()
}

// Issue #825: the transfer's own script waits for a connection. Control's
// renewals fail too, its lease ends and a successor claims control. When the
// store answers again, the old control must not commit its transfer.
func TestTransferStopsWhenControlLeaseEnds(t *testing.T) {
	p, proxy, direct, source, target := lapseFixture(t)
	ctx := t.Context()
	proxy.RefuseTransferTo(target)
	done := make(chan error, 1)
	go func() {
		_, err := p.recovery.transfer(ctx, source, target)
		done <- err
	}()
	select {
	case <-proxy.Refused:
	case <-time.After(3 * time.Second):
		t.Fatal("transfer did not reach its script")
	}
	require.Eventually(t, func() bool {
		_, err := direct.ClaimControl(ctx, "successor", 10*time.Second)
		return err == nil
	}, 2*ControlLeaseTTL, time.Millisecond, "the old control lease must end")
	proxy.Restore(t)
	err := <-done
	require.ErrorIs(t, err, sessionstore.ErrTransient)
	require.NotErrorIs(t, err, ErrNotReady, "an unsettled transfer is not a refusal")
	current, err := direct.Get(ctx, source.SessionID)
	require.NoError(t, err)
	require.True(t, sameTenure(source, current), "the transfer committed under the successor's control lease")
}

// A store that answers late but still acknowledges renewals must not lose the
// transfer, although its commands outlast the lease that was checked at the
// start.
func TestSlowTransferOutlastsCheckedControlLease(t *testing.T) {
	p, proxy, _, source, target := lapseFixture(t)
	proxy.mu.Lock()
	proxy.delay = 300 * time.Millisecond
	proxy.mu.Unlock()
	// A late reply leaves at most 700 ms of the lease; the transfer's fourth
	// command starts after 900 ms.
	require.Eventually(t, func() bool {
		return time.Until(p.restart.guard.Load().deadline) <= ControlLeaseTTL-proxy.delay
	}, 2*time.Second, time.Millisecond)
	checked := p.restart.guard.Load().deadline
	lease, err := p.recovery.transfer(t.Context(), source, target)
	require.NoError(t, err)
	require.Equal(t, target, lease.Worker)
	require.True(t, time.Now().After(checked), "the transfer must outlast the checked lease")
}

// A primary that refuses connections for less than the lease costs a transfer
// its dial retries, not its commit.
func TestTransferReconnectsWithinControlLease(t *testing.T) {
	p, proxy, _, source, target := lapseFixture(t)
	proxy.RefuseTransferTo(target)
	done := make(chan error, 1)
	go func() {
		_, err := p.recovery.transfer(t.Context(), source, target)
		done <- err
	}()
	select {
	case <-proxy.Refused:
	case <-time.After(3 * time.Second):
		t.Fatal("transfer did not reach its script")
	}
	time.Sleep(250 * time.Millisecond)
	proxy.Restore(t)
	require.NoError(t, <-done)
}

// heldWrites holds each session-slot write of control until its context ends
// or the test releases it.
type heldWrites struct {
	*sessionstore.Memory
	held    chan struct{}
	release chan struct{}
}

func (s *heldWrites) hold(ctx context.Context) error {
	s.held <- struct{}{}
	select {
	case <-ctx.Done():
		return &sessionstore.TransientError{Op: "held", Err: ctx.Err()}
	case <-s.release:
		return nil
	}
}
func (s *heldWrites) PutControlIntent(ctx context.Context, intent sessionstore.ControlIntent) error {
	if err := s.hold(ctx); err != nil {
		return err
	}
	return s.Memory.PutControlIntent(ctx, intent)
}
func (s *heldWrites) DeleteControlIntent(ctx context.Context, id, token string) error {
	if err := s.hold(ctx); err != nil {
		return err
	}
	return s.Memory.DeleteControlIntent(ctx, id, token)
}
func (s *heldWrites) Transfer(ctx context.Context, from sessionstore.Lease, to sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	if err := s.hold(ctx); err != nil {
		return sessionstore.Lease{}, err
	}
	return s.Memory.Transfer(ctx, from, to, ttl)
}
func (s *heldWrites) CASRelay(ctx context.Context, lease sessionstore.Lease, from, to sessionstore.RelayAssignment) error {
	if err := s.hold(ctx); err != nil {
		return err
	}
	return s.Memory.CASRelay(ctx, lease, from, to)
}

func TestSessionWritesFollowControlLease(t *testing.T) {
	intentOf := func(lease sessionstore.Lease, token string) sessionstore.ControlIntent {
		return sessionstore.ControlIntent{ID: lease.SessionID, Token: token, Kind: "move", Started: time.Now(), Lease: lease}
	}
	// Each run reports whether its write committed.
	for name, run := range map[string]func(context.Context, *Plane, *call, sessionstore.Lease) bool{
		"begin intent": func(ctx context.Context, p *Plane, c *call, lease sessionstore.Lease) bool {
			return p.beginIntent(ctx, c, "move", lease) == nil
		},
		"change intent": func(ctx context.Context, p *Plane, c *call, lease sessionstore.Lease) bool {
			intent := intentOf(lease, "token")
			c.intent = &intent
			return p.beginIntent(ctx, c, "end", lease) == nil
		},
		"finish intent": func(_ context.Context, p *Plane, c *call, lease sessionstore.Lease) bool {
			intent := intentOf(lease, "token")
			c.intent = &intent
			p.finishIntent(c)
			return c.intent == nil
		},
		"transfer": func(ctx context.Context, p *Plane, c *call, lease sessionstore.Lease) bool {
			intent := intentOf(lease, "token")
			c.intent = &intent
			if p.store.(*heldWrites).Memory.PutControlIntent(ctx, intent) != nil {
				return false
			}
			_, _ = p.recovery.transfer(ctx, lease, testowner.ID("b"))
			current, err := p.store.Get(ctx, lease.SessionID)
			return err == nil && current.Worker == testowner.ID("b")
		},
		"relay assignment": func(ctx context.Context, p *Plane, _ *call, lease sessionstore.Lease) bool {
			return p.setRelay(ctx, lease, sessionstore.RelayAssignment{}, sessionstore.RelayAssignment{Slot: "r1"}) == nil
		},
	} {
		for _, authority := range []string{"ends", "renewed", "another tenure", "absent"} {
			t.Run(name+"/"+authority, func(t *testing.T) {
				p, _, _, _ := setup(t)
				store := &heldWrites{Memory: p.store.(*sessionstore.Memory), held: make(chan struct{}, 1), release: make(chan struct{})}
				p.store = store
				require.NoError(t, p.EnableRestart())
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				lease, err := store.Claim(ctx, "call", testowner.ID("a"), time.Minute)
				require.NoError(t, err)
				c := p.rebuildCall(lease)
				guard := controlGuard{lease: sessionstore.ControlLease{Holder: "control", Epoch: 1}, deadline: time.Now().Add(100 * time.Millisecond)}
				if authority != "absent" {
					p.restart.guard.Store(&guard)
				}
				done := make(chan bool, 1)
				go func() { done <- run(ctx, p, c, lease) }()
				if authority != "absent" {
					select {
					case <-store.held:
					case <-time.After(3 * time.Second):
						t.Fatal("the write did not start")
					}
				}
				switch authority {
				case "renewed", "another tenure":
					time.Sleep(time.Until(guard.deadline) / 2)
					next := guard
					next.deadline = time.Now().Add(time.Minute)
					if authority == "another tenure" {
						next.lease.Epoch++
					}
					p.restart.guard.Store(&next)
				}
				if authority != "renewed" {
					select {
					case committed := <-done:
						require.False(t, committed)
					case <-store.held:
						// The relay change loop asks again, under the new tenure.
						require.Equal(t, "another tenure", authority, "a new attempt needs a live lease")
						close(store.release)
						<-done
					case <-time.After(700 * time.Millisecond): // below finishIntent's own limit
						t.Fatal("the write outlived the control lease")
					}
					return
				}
				select {
				case <-done:
					t.Fatal("a renewed lease must not end the write")
				case <-time.After(time.Until(guard.deadline) + 100*time.Millisecond):
				}
				close(store.release)
				require.True(t, <-done)
			})
		}
	}
}
