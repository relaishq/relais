package controlplane_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// Restart workers through the same command and heartbeat transports as the
// binaries. Keep control and relay running: final deployment stop is separate.
func TestIdleWorkerFreshCallPools(t *testing.T) {
	for _, mode := range []string{"inbound", "dial-out", "mixed"} {
		t.Run(mode+"/memory", func(t *testing.T) { testIdleWorkerFreshCall(t, mode, sessionstore.NewMemory()) })
		t.Run(mode+"/redis", func(t *testing.T) {
			addr := redistestenv.Address(t)
			if addr == "" {
				if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
					t.Fatal("dedicated Redis required")
				}
				t.Skip("dedicated Redis not configured")
			}
			store, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: addr, Prefix: "idle-media:" + rand.Text() + ":"}, make([]byte, 32))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			testIdleWorkerFreshCall(t, mode, store)
		})
	}
}

func testIdleWorkerFreshCall(t *testing.T, mode string, store sessionstore.Store) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	relayHandler := r.PrivateHandler()
	var loseRevoke atomic.Bool
	loseRevoke.Store(mode == "mixed")
	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodDelete && req.URL.Path == "/workers" && loseRevoke.Swap(false) {
			// Leave the first removal unanswered. Control already has the
			// receipt and must retry before heartbeat expiry changes the cycle.
			select {
			case <-req.Context().Done():
			case <-ctx.Done():
			}
			return
		}
		relayHandler.ServeHTTP(w, req)
	}))
	t.Cleanup(relayServer.Close)
	rr := &controlplane.RemoteRelay{URL: relayServer.URL}
	quiet := 150 * time.Millisecond
	if mode == "inbound" {
		// The quiesced worker exits before the next idle scan can recover a lost receipt.
		quiet = 3 * time.Second
	}
	p := controlplane.NewWithConfig(rr, store, controlplane.Config{IdleQuietInterval: quiet, WorkerCallCap: 1})
	cred := workerauth.New()
	p.ConfigureWorkerRegistration(cred, false)
	// Only the selected original worker has a controlled command transport.
	fault := newIdlePoolFault(ctx)
	if mode == "inbound" {
		fault.lostReceipt = make(chan []byte, 1)
	}
	defer fault.unblock()
	var metricsURL string
	var fixed []controlplane.FixedWorker
	var inbound atomic.Pointer[mediaworker.Worker]
	var names []string
	var keepalives []chan struct{}
	if mode != "dial-out" {
		srv := httptest.NewServer(cred.StatusHandler("in", http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			w := inbound.Load()
			if w == nil {
				http.Error(rw, "offline", http.StatusServiceUnavailable)
				return
			}
			handler := w.PrivateHandler()
			if mode == "inbound" {
				handler = fault.wrap(handler)
			}
			handler.ServeHTTP(rw, req)
		})))
		t.Cleanup(srv.Close)
		metricsURL = srv.URL + "/metrics"
		names = append(names, "in")
		fixed = append(fixed, controlplane.FixedWorker{Name: "in", URL: srv.URL})
	}
	var links *controlplane.WorkerLinks
	handler := p.ProcessHandler()
	if mode != "inbound" {
		names = append(names, "out")
		fixed = append(fixed, controlplane.FixedWorker{Name: "out", URL: "dial-out"})
		links = p.ConfigureDialOut([]string{"out"}, rr)
		handler = links.Handler(handler)
	}
	control := httptest.NewUnstartedServer(handler)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	control.Config.Protocols = protocols
	control.Start()
	if links != nil {
		metricsURL = control.URL + "/private/workers/out/metrics"
	}
	t.Cleanup(control.Close)
	if links != nil {
		t.Cleanup(links.Close)
	}
	p.BeginBootstrap(names)
	require.NoError(t, p.EnableRestart())
	_, err = p.EnableStoreProfile(ctx)
	require.NoError(t, err)
	launch := func(name string) *mediaworker.Worker {
		w, err := mediaworker.New(mediaworker.Config{Name: name, StoreProfile: true, Relay: &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: store, DialOut: name == "out"}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		if name == "in" {
			inbound.Store(w)
			w.StartHeartbeats(&controlplane.RemoteHeartbeats{URL: control.URL, Name: name, Credential: cred, Instance: w.StatusSnapshot().Instance, ObserveCycle: w.ObserveControlCycle})
		} else {
			d := &controlplane.DialOut{Credential: cred, URL: control.URL, Name: name, Worker: w, Handler: fault.wrap(w.PrivateHandler())}
			done := make(chan error, 1)
			go func() { done <- d.Run(ctx) }()
			stopped := make(chan struct{})
			keepalives = append(keepalives, stopped)
			go func() { defer close(stopped); w.KeepRelayBinding(ctx) }()
			t.Cleanup(func() { stop(); require.NoError(t, <-done) })
		}
		return w
	}
	var old []*mediaworker.Worker
	for _, name := range names {
		old = append(old, launch(name))
	}
	done := make(chan error, 1)
	go func() { done <- p.RunManaged(ctx, fixed) }()
	t.Cleanup(func() { stop(); require.NoError(t, <-done) })
	registry := controlplane.RelayWorkerRegistry{}
	waitReady := func() {
		require.Eventually(t, func() bool {
			return registry.Sync(ctx, p, rr) == nil && p.SamplePool(ctx) == nil && p.PoolSnapshot().Ready == len(names)
		}, 10*time.Second, 20*time.Millisecond)
	}
	waitReady()
	require.Equal(t, len(names), r.Stats().Workers)
	wakes := store.(sessionstore.WakeStore)
	var canceled mediaworker.IdleWorkerTarget
	var racingWake sessionstore.WakeReservation
	if mode == "dial-out" {
		// Admission beats the first stop before the original process quiesces.
		// Its independent heartbeat must force a new hello on that same process.
		first := fault.pending(t, store)
		canceled = first.cmd.Target
		racingWake, err = wakes.ReserveWake(ctx, sessionstore.WakeRequest{ID: "beat-stop"}, 10*time.Second)
		require.NoError(t, err)
		first.forward <- true
		waitReady()
	}

	// Dispatch a real command on the original worker and hold its response
	// inside the private handler until the final stop has reached the worker.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL, nil)
	require.NoError(t, err)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-fault.writing:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not enter the delayed metrics command")
	}
	if mode == "dial-out" {
		require.NoError(t, store.(interface {
			AbandonWake(context.Context, sessionstore.WakeReservation) error
		}).AbandonWake(ctx, racingWake))
	}
	attempt := fault.pending(t, store)
	if mode == "dial-out" {
		require.Equal(t, canceled.Instance, attempt.cmd.Target.Instance)
		require.Greater(t, attempt.cmd.Target.LinkSequence, canceled.LinkSequence, "the same process must wake through a fresh authenticated hello")
	}
	if links != nil {
		// The exact fence is durable, but the worker has not received the stop.
		// Only the reconnected peer can deliver the next attempt.
		links.Drop("out")
		attempt.forward <- false
		retry := fault.pending(t, store)
		require.Equal(t, attempt.cmd.Target, retry.cmd.Target)
		attempt = retry
	}
	fault.passThrough.Store(true)
	attempt.forward <- true
	select {
	case <-attempt.done:
		t.Fatal("retirement returned before the delayed command settled")
	case <-time.After(25 * time.Millisecond):
	}
	fault.unblock()
	for _, w := range old {
		select {
		case <-w.IdleExit():
		case <-time.After(10 * time.Second):
			t.Fatalf("retirement did not complete: %+v", p.PoolSnapshot())
		}
	}
	if mode == "inbound" {
		select {
		case raw := <-fault.lostReceipt:
			var lost mediaworker.IdleWorkerTarget
			require.NoError(t, json.Unmarshal(raw, &lost))
			require.Equal(t, attempt.cmd.Target, lost)
		default:
			t.Fatal("worker did not produce the first receipt")
		}
	}
	rows, err := store.(sessionstore.ControlStore).ControlRecords(ctx, attempt.cmd.Authority)
	require.NoError(t, err)
	for i, name := range names {
		var record mediaworker.IdleWorkerRecord
		require.NoError(t, json.Unmarshal(rows["idle-worker:"+name], &record))
		require.True(t, record.Confirmed, "worker exit alone cannot confirm retirement")
		require.Equal(t, old[i].StatusSnapshot().Instance, record.Target.Instance)
		if name == attempt.cmd.Target.Name {
			require.Equal(t, attempt.cmd.Target, record.Target)
		}
	}
	for _, stopped := range keepalives {
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("retired worker still running relay-leg keepalives")
		}
	}
	if links != nil {
		require.Eventually(t, func() bool {
			state, err := p.Status(ctx)
			if err != nil {
				return false
			}
			for _, w := range state.Workers {
				if w.Name == "out" {
					return w.Link != nil && !w.Link.Connected && !w.Dead
				}
			}
			return false
		}, 3*time.Second, 10*time.Millisecond)
	}
	require.Zero(t, r.Stats().Workers, "the relay still has a retired worker leg")
	inbound.Store(nil)
	require.NoError(t, p.SamplePool(ctx))
	require.Zero(t, p.PoolSnapshot().Ready)
	_, err = store.(sessionstore.WakeStore).ReserveWake(ctx, sessionstore.WakeRequest{ID: "incoming"}, 10*time.Second)
	require.NoError(t, err)
	for _, name := range names {
		launch(name)
	}
	waitReady()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: control.URL + "/calls", RelayAddr: r.PublicAddr()}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	requireFacts := func(want int) {
		t.Helper()
		usage, err := store.(sessionstore.UsageJournal).UsagePeak(ctx, true)
		require.NoError(t, err)
		require.EqualValues(t, want, usage.Current.Watermark)
	}
	requireFacts(0)
	for i, name := range names {
		call, err := h.Dial(ctx, callharness.CallOptions{ExternalWorker: name})
		require.NoError(t, err)
		requireFacts(2*i + 1)
		require.NoError(t, call.SendMedia(ctx, 300*time.Millisecond))
		report, err := call.Hangup(ctx)
		require.NoError(t, err)
		require.Len(t, report.Tracks, 1)
		require.Positive(t, report.Tracks[0].Packets)
		require.Zero(t, report.Tracks[0].UnmatchedPayloads)
		require.Zero(t, report.DecryptionFailures.Total())
		requireFacts(2*i + 2)
	}
}

// The transport barrier is outside the real retirement handler. The metrics
// write barrier is inside the real command handler, while its read lock is held.
type idlePoolFault struct {
	ctx              context.Context
	stops            chan idlePoolAttempt
	lostReceipt      chan []byte
	writing, release chan struct{}
	once             sync.Once
	unblock          func()
	passThrough      atomic.Bool
}

type idlePoolAttempt struct {
	cmd     mediaworker.IdleWorkerCommand
	forward chan bool
	done    chan struct{}
}

func newIdlePoolFault(ctx context.Context) *idlePoolFault {
	f := &idlePoolFault{ctx: ctx, stops: make(chan idlePoolAttempt), writing: make(chan struct{}), release: make(chan struct{})}
	f.unblock = sync.OnceFunc(func() { close(f.release) })
	return f
}

type delayedMetricsWriter struct {
	http.ResponseWriter
	f *idlePoolFault
}

func (w delayedMetricsWriter) Write(b []byte) (int, error) {
	w.f.once.Do(func() { close(w.f.writing) })
	<-w.f.release
	return w.ResponseWriter.Write(b)
}

func (f *idlePoolFault) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			w = delayedMetricsWriter{w, f}
		}
		if r.URL.Path == "/idle-retirement" && !f.passThrough.Load() {
			body, err := io.ReadAll(r.Body)
			a := idlePoolAttempt{forward: make(chan bool, 1), done: make(chan struct{})}
			if err != nil || json.Unmarshal(body, &a.cmd) != nil {
				http.Error(w, "invalid retirement", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			defer close(a.done)
			select {
			case f.stops <- a:
			case <-f.ctx.Done():
				return
			case <-r.Context().Done():
				return
			}
			select {
			case ok := <-a.forward:
				if !ok {
					http.Error(w, "lost command link", http.StatusServiceUnavailable)
					return
				}
			case <-f.ctx.Done():
				return
			case <-r.Context().Done():
				return
			}
			if f.lostReceipt != nil {
				// Execute the real stop, then lose its successful reply until the
				// control request times out. The retry must recover the cached receipt.
				first := httptest.NewRecorder()
				next.ServeHTTP(first, r)
				f.lostReceipt <- first.Body.Bytes()
				select {
				case <-r.Context().Done():
				case <-f.ctx.Done():
				}
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (f *idlePoolFault) pending(t *testing.T, store sessionstore.Store) idlePoolAttempt {
	t.Helper()
	select {
	case a := <-f.stops:
		rows, err := store.(sessionstore.ControlStore).ControlRecords(f.ctx, a.cmd.Authority)
		require.NoError(t, err)
		var record mediaworker.IdleWorkerRecord
		require.NoError(t, json.Unmarshal(rows["idle-worker:"+a.cmd.Target.Name], &record))
		require.Equal(t, mediaworker.IdleWorkerRecord{Target: a.cmd.Target}, record, "link fault requires the exact pending fence")
		return a
	case <-time.After(15 * time.Second):
		t.Fatal("control did not deliver the fenced retirement")
		return idlePoolAttempt{}
	}
}
