package controlplane_test

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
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
	relayServer := httptest.NewServer(r.PrivateHandler())
	t.Cleanup(relayServer.Close)
	rr := &controlplane.RemoteRelay{URL: relayServer.URL}
	p := controlplane.NewWithConfig(rr, store, controlplane.Config{IdleQuietInterval: 150 * time.Millisecond, WorkerCallCap: 1})
	cred := workerauth.New()
	p.ConfigureWorkerRegistration(cred, false)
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
			w.PrivateHandler().ServeHTTP(rw, req)
		})))
		t.Cleanup(srv.Close)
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
	t.Cleanup(control.Close)
	if links != nil {
		t.Cleanup(links.Close)
	}
	p.BeginBootstrap(names)
	require.NoError(t, p.EnableRestart())
	_, err = p.EnableStoreProfile(ctx)
	require.NoError(t, err)
	launch := func(name string) *mediaworker.Worker {
		w, err := mediaworker.New(mediaworker.Config{StoreProfile: true, Relay: &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: store, DialOut: name == "out"}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		if name == "in" {
			inbound.Store(w)
			w.StartHeartbeats(&controlplane.RemoteHeartbeats{URL: control.URL, Name: name, Credential: cred, Instance: w.StatusSnapshot().Instance, ObserveCycle: w.ObserveControlCycle})
		} else {
			d := &controlplane.DialOut{Credential: cred, URL: control.URL, Name: name, Worker: w}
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
	if links != nil {
		links.Drop("out")
		waitReady()
	}
	for _, w := range old {
		select {
		case <-w.IdleExit():
		case <-time.After(10 * time.Second):
			t.Fatalf("retirement did not complete: %+v", p.PoolSnapshot())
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
