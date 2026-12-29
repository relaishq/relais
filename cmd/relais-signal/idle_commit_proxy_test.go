package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/rediswiretest"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/stretchr/testify/require"
)

// commitHook places a test action at the first idle commit control sends, or
// at the first command that match selects.
// before runs while the command waits at the proxy; false drops the command
// and cuts the connection, so the script never runs. reply runs with the
// script's reply; false loses it and cuts the connection.
type commitHook struct {
	match  func(args []string) bool
	before func(args []string) bool
	reply  func(reply []byte) bool
	// held gets the command once the proxy holds it and everything after it,
	// retries included, until release. With applied, the command has run and
	// the proxy holds its reply instead.
	held    chan<- []string
	applied bool
	// unknown fails every later reread of the desired generation, so the
	// commit's outcome stays unknown to control.
	unknown bool
}

// commitProxy forwards one process's Redis connections. It intercepts only the
// first command its hook matches, by default the wake-script call whose
// operation is commit_idle. Every other command and reply passes through in order.
type commitProxy struct {
	listener net.Listener
	target   string
	hook     commitHook
	armed    atomic.Bool
	// failRereads answers control's reread of the desired generation with an
	// error, so a lost commit reply stays unknown while Redis is reachable.
	failRereads atomic.Bool
	// held, while open, keeps every command in the proxy unanswered, as a
	// blocked store would. Closing it delivers them in order.
	heldMu sync.Mutex
	held   chan struct{}
	// seen, when set, gets every accepted connection and forwarded command.
	seen  func(what string)
	mu    sync.Mutex
	conns []net.Conn
	wg    sync.WaitGroup
}

func (p *commitProxy) hold() {
	p.heldMu.Lock()
	defer p.heldMu.Unlock()
	p.held = make(chan struct{})
}

func (p *commitProxy) release(t *testing.T) {
	t.Helper()
	p.heldMu.Lock()
	defer p.heldMu.Unlock()
	require.NotNil(t, p.held, "release without hold")
	close(p.held)
	p.held = nil
}

func (p *commitProxy) wait() {
	p.heldMu.Lock()
	held := p.held
	p.heldMu.Unlock()
	if held != nil {
		<-held
	}
}

func newCommitProxy(t *testing.T, target string, hook commitHook) *commitProxy {
	t.Helper()
	return newObservedProxy(t, target, hook, nil)
}

func newObservedProxy(t *testing.T, target string, hook commitHook, seen func(what string)) *commitProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	if hook.match == nil {
		hook.match = func(args []string) bool { return slices.Contains(args, "commit_idle") }
	}
	p := &commitProxy{listener: listener, target: target, hook: hook, seen: seen}
	p.armed.Store(true)
	p.wg.Go(func() {
		for {
			in, err := listener.Accept()
			if err != nil {
				return
			}
			if p.seen != nil {
				p.seen("connect")
			}
			p.wg.Go(func() { p.serve(in) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		p.heldMu.Lock()
		if p.held != nil {
			close(p.held)
			p.held = nil
		}
		p.heldMu.Unlock()
		p.wg.Wait()
	})
	return p
}

func (p *commitProxy) Addr() string { return p.listener.Addr().String() }

func (p *commitProxy) serve(in net.Conn) {
	defer func() { _ = in.Close() }()
	out, err := net.DialTimeout("tcp", p.target, time.Second)
	if err != nil {
		return
	}
	defer func() { _ = out.Close() }()
	p.mu.Lock()
	p.conns = append(p.conns, in, out)
	p.mu.Unlock()
	// One reply filter per forwarded command, in command order. A nil
	// result loses the reply and cuts the connection.
	filters := make(chan func([]byte) []byte, 256)
	p.wg.Go(func() {
		defer func() { _ = in.Close() }()
		replies := bufio.NewReader(out)
		for {
			reply, err := rediswiretest.Read(replies)
			if err != nil {
				return
			}
			if filter := <-filters; filter != nil {
				if reply = filter(reply); reply == nil {
					_ = out.Close()
					return
				}
			}
			if _, err := in.Write(reply); err != nil {
				return
			}
		}
	})
	commands := bufio.NewReader(in)
	for {
		raw, err := rediswiretest.Read(commands)
		if err != nil {
			return
		}
		var filter func([]byte) []byte
		args, err := rediswiretest.Command(raw)
		if p.seen != nil {
			p.seen(strings.Join(args, " "))
		}
		switch {
		case err != nil:
		case p.hook.match(args) && p.armed.CompareAndSwap(true, false):
			if p.hook.before != nil && !p.hook.before(args) {
				return
			}
			if p.hook.held != nil && !p.hook.applied {
				p.hold()
				p.hook.held <- args
			}
			if p.hook.applied {
				filter = func(r []byte) []byte {
					p.hold()
					p.hook.held <- args
					p.wait()
					return r
				}
			}
			if reply := p.hook.reply; reply != nil {
				filter = func(r []byte) []byte {
					if p.hook.unknown {
						p.failRereads.Store(true)
					}
					if !reply(r) {
						return nil
					}
					return r
				}
			}
		case p.failRereads.Load() && len(args) == 3 && strings.EqualFold(args[0], "hmget") && strings.HasSuffix(args[1], ":wake") && args[2] == "generation":
			filter = func([]byte) []byte { return []byte("-ERR injected reread failure\r\n") }
		}
		filters <- filter
		p.wait()
		if _, err := out.Write(raw); err != nil {
			return
		}
	}
}

// commitArgs returns the generation and sequence the commit compares, and
// its primary-clock cutoff in Unix milliseconds.
func commitArgs(args []string) (generation, sequence, cutoff string) {
	i := slices.Index(args, "commit_idle")
	if i < 0 || i+6 >= len(args) {
		return "", "", ""
	}
	return args[i+4], args[i+5], args[i+6]
}

// commitApplied reports whether a commit_idle reply committed the stop.
func commitApplied(reply []byte) bool {
	return bytes.Equal(reply, []byte("*2\r\n$2\r\nok\r\n$1\r\n1\r\n"))
}

// lateStop delivers a stop command for a retired member to the runtime socket
// that its successor now owns, skipping the caller-side identity check.
func lateStop(t *testing.T, socket string, cmd relayruntime.Stop) relayruntime.Receipt {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	dec := json.NewDecoder(conn)
	var id relayruntime.Identity
	require.NoError(t, dec.Decode(&id))
	require.NotEqual(t, cmd.Identity, id, "a successor owns the socket")
	require.NoError(t, json.NewEncoder(conn).Encode(cmd))
	var receipt relayruntime.Receipt
	require.NoError(t, dec.Decode(&receipt))
	return receipt
}

// coldRefusal is a public create's non-201 reply.
type coldRefusal struct {
	status   int
	code, id string
	at       time.Time
}

// coldRefusals records the last refused public create.
type coldRefusals struct {
	mu      sync.Mutex
	refusal coldRefusal
}

func (c *coldRefusals) observe(base http.RoundTripper) http.RoundTripper {
	return signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if err != nil || r.Method != "POST" || r.URL.Path != "/calls" || resp.StatusCode == http.StatusCreated {
			return resp, err
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var failure privateapi.Failure
		_ = json.Unmarshal(body, &failure)
		c.mu.Lock()
		c.refusal = coldRefusal{status: resp.StatusCode, code: failure.Code, id: resp.Header.Get(requestIDHeader), at: time.Now()}
		c.mu.Unlock()
		return resp, nil
	})
}

func (c *coldRefusals) last() coldRefusal {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refusal
}

// retryPending retries a create that ended in the retryable pending reply,
// as the reply instructs: the identical message with the same request ID,
// until the request's context ends. An old generation's control can accept a
// connection and exit before serving it; the signal frontend cannot tell
// whether that create was sent, so it answers pending. A non-nil resume
// delays each retry until it is closed, as a caller waits out an outage.
func retryPending(base http.RoundTripper, resume <-chan struct{}) http.RoundTripper {
	return signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		for {
			resp, err := base.RoundTrip(r)
			if err != nil || r.Method != "POST" || r.URL.Path != "/calls" || resp.StatusCode != http.StatusServiceUnavailable {
				return resp, err
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return nil, err
			}
			var failure privateapi.Failure
			key := resp.Header.Get(requestIDHeader)
			if json.Unmarshal(body, &failure) != nil || failure.Code != "pending" || key == "" {
				resp.Body = io.NopCloser(bytes.NewReader(body))
				return resp, nil
			}
			if resume != nil {
				select {
				case <-r.Context().Done():
				case <-resume:
				}
			}
			select {
			case <-r.Context().Done():
				resp.Body = io.NopCloser(bytes.NewReader(body))
				return resp, nil
			case <-time.After(100 * time.Millisecond):
			}
			retry := r.Clone(r.Context())
			if retry.Body, err = r.GetBody(); err != nil {
				return nil, err
			}
			retry.Header.Set(requestIDHeader, key)
			r = retry
		}
	})
}

// requireNoStrandedSession checks the store after every caller hung up. No
// session lease, live or pending membership or unfinished cleanup remains.
// Each of the calls that connected left one create record and one ended
// session, so no call was published twice or without a caller. A request in
// abandoned, whose create died with signal, never published a call.
func requireNoStrandedSession(t *testing.T, ctx context.Context, admin *redis.Client, prefix string, calls int, abandoned ...string) {
	t.Helper()
	control := prefix + "control:{control}"
	count := func(pattern string) int {
		keys, err := admin.Keys(ctx, prefix+pattern).Result()
		require.NoError(t, err)
		return len(keys)
	}
	require.Eventually(t, func() bool {
		return count("lease:*") == 0 && admin.HLen(ctx, control+":live").Val() == 0 && admin.HLen(ctx, control+":cleanups").Val() == 0
	}, 10*time.Second, 20*time.Millisecond, "a session, membership or cleanup outlived every caller")
	ended, err := admin.Keys(ctx, prefix+"ended:*").Result()
	require.NoError(t, err)
	sessions := 0
	for _, key := range ended {
		if admin.HExists(ctx, key, "worker").Val() {
			sessions++
		}
	}
	require.Equal(t, calls, sessions, "ended sessions")
	require.Equal(t, calls, count("epoch:*"), "sessions ever created")
	records, err := admin.HKeys(ctx, control+":creates").Result()
	require.NoError(t, err)
	require.Len(t, records, calls, "create records")
	for _, request := range abandoned {
		require.NotContains(t, records, "record:"+request, "the abandoned create published a call")
		require.Zero(t, admin.Exists(ctx, control+":answer:"+request).Val())
	}
}
