package controlplane_test

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/internal/workerprobe"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// cutRedis forwards one control's store connections. While it is cut, dials are
// refused, so a write definitely did not run and the store retries it.
type cutRedis struct {
	upstream, addr string
	mu             sync.Mutex
	listener       net.Listener
	conns          map[net.Conn]bool
}

func newCutRedis(t *testing.T, upstream string) *cutRedis {
	t.Helper()
	p := &cutRedis{upstream: upstream, addr: "127.0.0.1:0", conns: map[net.Conn]bool{}}
	require.NoError(t, p.restore())
	t.Cleanup(p.cut)
	return p
}

func (p *cutRedis) restore() error {
	listener, err := net.Listen("tcp", p.addr)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.listener, p.addr = listener, listener.Addr().String()
	p.mu.Unlock()
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", p.upstream)
			if err != nil {
				_ = client.Close()
				continue
			}
			p.mu.Lock()
			if p.listener != listener {
				_, _ = client.Close(), server.Close()
			}
			p.conns[client], p.conns[server] = true, true
			p.mu.Unlock()
			for _, pair := range [][2]net.Conn{{client, server}, {server, client}} {
				go func() {
					_, _ = io.Copy(pair[0], pair[1])
					_, _ = pair[0].Close(), pair[1].Close()
				}()
			}
		}
	}()
	return nil
}

func (p *cutRedis) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listener != nil {
		_ = p.listener.Close()
	}
	p.listener = nil
	for conn := range p.conns {
		_ = conn.Close()
	}
	clear(p.conns)
}

// lateReleaseStore cuts the store as control starts its first release.
type lateReleaseStore struct {
	*sessionstore.Redis
	proxy    *cutRedis
	once     sync.Once
	started  chan struct{}
	finished chan error
}

func (s *lateReleaseStore) Release(ctx context.Context, lease sessionstore.Lease) error {
	first := false
	s.once.Do(func() { first = true })
	if !first {
		return s.Redis.Release(ctx, lease)
	}
	s.proxy.cut()
	// Empty the driver's pool: a refused dial proves no old connection is left.
	for {
		_, err := s.Get(context.WithoutCancel(ctx), lease.SessionID)
		var dial *net.OpError
		if errors.As(err, &dial) && dial.Op == "dial" {
			break
		}
	}
	close(s.started)
	err := s.Redis.Release(ctx, lease)
	s.finished <- err
	return err
}

// movedHeartbeats is a worker that lost its path to the first control and then
// reports to the second one.
type movedHeartbeats struct {
	target atomic.Pointer[controlplane.Plane]
}

func (h *movedHeartbeats) Heartbeat(addr netip.AddrPort) error {
	if p := h.target.Load(); p != nil {
		return p.Heartbeat(addr)
	}
	return errors.New("heartbeat partition")
}

// Issue #825: the first control cannot hear a worker, finds no target and
// starts to release the call. Its store path fails and its lease ends. The
// second control decides about the call: it keeps a call that the worker still
// runs, and releases one whose worker is gone. The first control's retry must
// not end the call that the second one kept.
//
// This test can miss an unbounded release: if the second control needs longer
// than the store's own 2 s retry limit to start, that release has already given
// up. TestDeferredLossReleaseWaitsForControlLease asserts the deadline itself.
func TestSuccessorDecidesUnfinishedRelease(t *testing.T) {
	t.Run("worker runs the call", func(t *testing.T) { testUnfinishedRelease(t, true) })
	t.Run("worker is gone", func(t *testing.T) { testUnfinishedRelease(t, false) })
}

func testUnfinishedRelease(t *testing.T, workerRuns bool) {
	t.Cleanup(workerprobe.Enable())
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	proxy := newCutRedis(t, addr)
	cfg := storage.RedisConfig{Addr: addr, Prefix: "late-release:" + rand.Text() + ":"}
	store, err := sessionstore.NewRedis(t.Context(), cfg, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	cfg.Addr = proxy.addr
	behindProxy, err := sessionstore.NewRedis(t.Context(), cfg, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { _ = behindProxy.Close() })
	late := &lateReleaseStore{Redis: behindProxy, proxy: proxy, started: make(chan struct{}), finished: make(chan error, 1)}

	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	relayHTTP := httptest.NewServer(r.PrivateHandler())
	t.Cleanup(relayHTTP.Close)
	credential := workerauth.New()
	w, err := mediaworker.New(mediaworker.Config{Name: "0", Relay: &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	private := httptest.NewServer(credential.StatusHandler("0", w.PrivateHandler()))
	t.Cleanup(private.Close)
	manage := func(store sessionstore.Store) (*controlplane.Plane, func()) {
		remote := &controlplane.RemoteRelay{URL: relayHTTP.URL}
		p := controlplane.New(remote, store)
		p.ConfigureWorkerRegistration(credential, false)
		p.BeginBootstrap([]string{"0"})
		require.NoError(t, p.EnableRestart())
		run, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.RunManaged(run, []controlplane.FixedWorker{{Name: "0", URL: private.URL}}) }()
		stopped := sync.OnceFunc(func() { stop(); <-done })
		t.Cleanup(stopped)
		registry := controlplane.RelayWorkerRegistry{}
		require.Eventually(t, func() bool {
			return registry.Sync(run, p, remote) == nil && registry.Registered() == 1 && p.RebuildStatus().Phase == "ready"
		}, 5*time.Second, 5*time.Millisecond)
		return p, stopped
	}
	first, _ := manage(late)
	heartbeats := &movedHeartbeats{}
	heartbeats.target.Store(first)
	w.StartHeartbeats(heartbeats)
	srv := httptest.NewServer(first.Handler())
	t.Cleanup(srv.Close)
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: srv.URL + "/calls", RelayAddr: r.PublicAddr()}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{})
	require.NoError(t, err)
	media, stopMedia := context.WithCancel(ctx)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(media, 20*time.Second) }()
	defer func() { stopMedia(); <-sent }()
	audioAfter := func(at time.Time) bool {
		report := call.RelaySnapshot()
		track := report.Track("audio")
		return track != nil && report.StartedAt.Add(track.LastArrival).After(at)
	}
	require.Eventually(t, func() bool { return audioAfter(time.Time{}) }, 3*time.Second, 5*time.Millisecond)
	tenure, err := store.Get(ctx, call.SessionID())
	require.NoError(t, err)

	heartbeats.target.Store(nil)
	select {
	case <-late.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first control did not start its release")
	}
	if !workerRuns {
		require.NoError(t, workerprobe.Kill(w.LocalAddr()))
		private.Close()
	}
	second, stopSecond := manage(store)
	if !workerRuns {
		require.Eventually(t, func() bool {
			_, err := store.Get(ctx, tenure.SessionID)
			return errors.Is(err, sessionstore.ErrEnded)
		}, 5*time.Second, 5*time.Millisecond, "the second control must release the call")
		return
	}
	heartbeats.target.Store(second)
	intents, err := store.ControlIntents(ctx)
	require.NoError(t, err)
	require.Empty(t, intents, "the second control must have decided about the call")

	require.NoError(t, proxy.restore())
	restored := time.Now()
	require.Error(t, <-late.finished, "no release may start after the control lease ended")
	current, err := store.Get(ctx, tenure.SessionID)
	require.NoError(t, err, "the late release ended a call that the second control kept")
	require.Equal(t, tenure.Epoch, current.Epoch)
	require.Eventually(t, func() bool { return audioAfter(restored.Add(500 * time.Millisecond)) }, 3*time.Second, 5*time.Millisecond, "the caller must still hear the call")

	// Issue #835: the second control stops, and the first one gets the lease
	// back. The worker reports to it again. What the first control decided
	// under its earlier lease must not end the call.
	stopSecond()
	heartbeats.target.Store(first)
	require.Eventually(t, func() bool { return first.RebuildStatus().Phase == "ready" }, 5*time.Second, 5*time.Millisecond)
	regained := time.Now()
	require.Eventually(t, func() bool { return audioAfter(regained.Add(time.Second)) }, 3*time.Second, 5*time.Millisecond, "the caller must still hear the call after the lease returned")
	current, err = store.Get(ctx, tenure.SessionID)
	require.NoError(t, err)
	require.Equal(t, tenure.Epoch, current.Epoch)
	status, err := first.Status(ctx)
	require.NoError(t, err)
	require.Len(t, status.Calls, 1)
	require.Zero(t, status.LostCount)
}
