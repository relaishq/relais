package controlplane_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// switchedHeartbeats sends a worker's heartbeats to the present control, or
// nowhere while the worker is cut off.
type switchedHeartbeats struct {
	control atomic.Pointer[controlplane.Plane]
}

func (h *switchedHeartbeats) Heartbeat(addr netip.AddrPort) error {
	if p := h.control.Load(); p != nil {
		return p.Heartbeat(addr)
	}
	return errors.New("control is not reachable")
}

// heldStore never answers a worker's renewals and snapshots at the held epoch,
// so that the worker cannot learn that this lease is lost.
type heldStore struct {
	*sessionstore.Memory
	epoch atomic.Uint64
	reads atomic.Bool // also never answer a lease read
}

func (s *heldStore) Get(ctx context.Context, id string) (sessionstore.Lease, error) {
	if s.reads.Load() {
		<-ctx.Done()
		return sessionstore.Lease{}, &sessionstore.TransientError{Op: "held", Err: ctx.Err()}
	}
	return s.Memory.Get(ctx, id)
}

func (s *heldStore) hold(ctx context.Context, lease sessionstore.Lease) error {
	if lease.Epoch != s.epoch.Load() {
		return nil
	}
	<-ctx.Done()
	return &sessionstore.TransientError{Op: "held", Err: ctx.Err()}
}

func (s *heldStore) Renew(ctx context.Context, lease sessionstore.Lease, ttl time.Duration) (sessionstore.Lease, error) {
	if err := s.hold(ctx, lease); err != nil {
		return sessionstore.Lease{}, err
	}
	return s.Memory.Renew(ctx, lease, ttl)
}

func (s *heldStore) PutState(ctx context.Context, lease sessionstore.Lease, state []byte) error {
	if err := s.hold(ctx, lease); err != nil {
		return err
	}
	return s.Memory.PutState(ctx, lease, state)
}

// Issue #840: a control that restarts does not know which workers were cut off
// before. A worker that kept running keeps its present calls. One whose call
// moved away meanwhile must be able to take that call back, although it still
// runs the old session. If it cannot drop that session in time, control must get
// a definite refusal and roll back to the exact export.
func TestControlRestartWithRunningSessions(t *testing.T) {
	t.Run("healthy worker", func(t *testing.T) { testControlRestart(t, false, false) })
	t.Run("call moved away and back", func(t *testing.T) { testControlRestart(t, true, false) })
	t.Run("old session cannot drop in time", func(t *testing.T) { testControlRestart(t, true, true) })
}

func testControlRestart(t *testing.T, cutOff, slowDrop bool) {
	store := sessionstore.NewMemory()
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	relayHTTP := httptest.NewServer(r.PrivateHandler())
	t.Cleanup(relayHTTP.Close)
	credential := workerauth.New()

	held := &heldStore{Memory: store}
	var unreachable atomic.Bool
	workers := map[string]*mediaworker.Worker{}
	heartbeats := map[string]*switchedHeartbeats{}
	var fixed []controlplane.FixedWorker
	for name, owners := range map[string]sessionstore.Store{"a": held, "b": store} {
		w, err := mediaworker.New(mediaworker.Config{Name: name, Relay: &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: owners}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		private := credential.StatusHandler(name, w.PrivateHandler())
		server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			if name == "a" && unreachable.Load() {
				panic(http.ErrAbortHandler)
			}
			private.ServeHTTP(rw, req)
		}))
		t.Cleanup(server.Close)
		workers[name], heartbeats[name] = w, &switchedHeartbeats{}
		w.StartHeartbeats(heartbeats[name])
		fixed = append(fixed, controlplane.FixedWorker{Name: name, URL: server.URL})
	}
	manage := func(config controlplane.Config) (*controlplane.Plane, func()) {
		remote := &controlplane.RemoteRelay{URL: relayHTTP.URL}
		p := controlplane.NewWithConfig(remote, store, config)
		p.ConfigureWorkerRegistration(credential, false)
		p.BeginBootstrap([]string{"a", "b"})
		require.NoError(t, p.EnableRestart())
		run, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.RunManaged(run, fixed) }()
		stop := sync.OnceFunc(func() { cancel(); <-done })
		t.Cleanup(stop)
		for _, h := range heartbeats {
			h.control.Store(p)
		}
		registry := controlplane.RelayWorkerRegistry{}
		require.Eventually(t, func() bool {
			return registry.Sync(run, p, remote) == nil && registry.Registered() == 2 && p.RebuildStatus().Phase == "ready"
		}, 10*time.Second, 5*time.Millisecond)
		return p, stop
	}
	first, stopFirst := manage(controlplane.Config{})
	signaling := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && req.URL.Path == "/calls" {
			req.URL.RawQuery = "worker=a"
		}
		first.Handler().ServeHTTP(rw, req)
	}))
	t.Cleanup(signaling.Close)
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: signaling.URL + "/calls", RelayAddr: r.PublicAddr()}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{})
	require.NoError(t, err)
	media, stopMedia := context.WithCancel(ctx)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(media, 35*time.Second) }()
	defer func() { stopMedia(); <-sent }()
	requireAudio := func(message string) {
		t.Helper()
		// Audio of the moment before the check can still be on its way.
		from := time.Now().Add(300 * time.Millisecond)
		require.Eventually(t, func() bool {
			report := call.RelaySnapshot()
			track := report.Track("audio")
			return track != nil && report.StartedAt.Add(track.LastArrival).After(from)
		}, 5*time.Second, 5*time.Millisecond, message)
	}
	requireAudio("the call must start")
	lease, err := store.Get(ctx, call.SessionID())
	require.NoError(t, err)
	require.Equal(t, "a", lease.Worker.Name)

	if cutOff {
		held.epoch.Store(lease.Epoch)
		unreachable.Store(true)
		heartbeats["a"].control.Store(nil)
		require.Eventually(t, func() bool {
			current, err := store.Get(ctx, call.SessionID())
			return err == nil && current.Worker.Name == "b"
		}, 5*time.Second, 5*time.Millisecond, "control must move the call to b")
		requireAudio("b must serve the call")
		unreachable.Store(false)
	}
	stopFirst()
	// Death detection is not part of this test: a slow host must not make the
	// restarted control ask a worker to drop its sessions.
	second, _ := manage(controlplane.Config{DeadAfter: time.Minute})
	require.Equal(t, 1, workers["a"].SessionCount(), "a must still run its session")
	if !cutOff {
		requireAudio("the call must survive the control restart")
		current, err := store.Get(ctx, call.SessionID())
		require.NoError(t, err)
		require.Equal(t, lease.Worker, current.Worker)
		require.Equal(t, lease.Epoch, current.Epoch)
		require.Equal(t, 1, workers["a"].SessionCount())
		return
	}
	metric := func(h http.Handler, name string) string {
		reply := httptest.NewRecorder()
		h.ServeHTTP(reply, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		for line := range strings.Lines(reply.Body.String()) {
			if value, ok := strings.CutPrefix(line, name+" "); ok {
				return strings.TrimSpace(value)
			}
		}
		t.Fatalf("no metric %s", name)
		return ""
	}
	if slowDrop {
		held.reads.Store(true)
		result, err := second.Move(ctx, call.SessionID(), "a")
		require.ErrorContains(t, err, "session already runs on this worker")
		require.NotErrorIs(t, err, privateapi.ErrUncertain)
		require.True(t, result.Result.RolledBack)
		require.Equal(t, "0", metric(second.ProcessHandler(), "relais_control_uncertain_move_resumes_total"))
		// b took the call over once, with a crash margin. Its rollback is exact.
		require.Equal(t, "1", metric(workers["b"].PrivateHandler(), "relais_worker_takeovers_resumed_total"))
		require.Equal(t, "1", metric(workers["b"].PrivateHandler(), "relais_worker_handovers_resumed_total"))
		requireAudio("b must continue the call")
		current, err := store.Get(ctx, call.SessionID())
		require.NoError(t, err)
		require.Equal(t, "b", current.Worker.Name)
		return
	}
	_, err = second.Move(ctx, call.SessionID(), "a")
	require.NoError(t, err)
	requireAudio("a must serve the call again")
	current, err := store.Get(ctx, call.SessionID())
	require.NoError(t, err)
	require.Equal(t, lease.Worker, current.Worker)
	require.Equal(t, 1, workers["a"].SessionCount())
	require.Zero(t, workers["b"].SessionCount())
}
