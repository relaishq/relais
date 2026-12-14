package controlplane_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Exercise the controller seam with the Pion caller. This fixture supplies
// trusted signaling; the public frontend and runtime launcher are separate.
func TestReservedCreateReturnsDecryptedAudio(t *testing.T) {
	store := sessionstore.NewMemory()
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	const name = "0"
	w, err := mediaworker.New(mediaworker.Config{Name: name, Relay: &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	relayHTTP := httptest.NewServer(r.PrivateHandler())
	t.Cleanup(relayHTTP.Close)
	remoteRelay := &controlplane.RemoteRelay{URL: relayHTTP.URL}
	credential := workerauth.New()
	private := httptest.NewServer(credential.StatusHandler(name, w.PrivateHandler()))
	t.Cleanup(private.Close)
	p := controlplane.New(remoteRelay, store)
	p.ConfigureWorkerRegistration(credential, false)
	p.BeginBootstrap([]string{name})
	require.NoError(t, p.EnableRestart())
	w.StartHeartbeats(p)
	run, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.RunManaged(run, []controlplane.FixedWorker{{Name: name, URL: private.URL}}) }()
	t.Cleanup(func() { stop(); <-done })
	registry := controlplane.RelayWorkerRegistry{}
	require.Eventually(t, func() bool {
		return registry.Sync(run, p, remoteRelay) == nil && registry.Registered() == 1 && p.RebuildStatus().Phase == "ready"
	}, 5*time.Second, 20*time.Millisecond)
	mux := http.NewServeMux()
	mux.Handle("/", p.Handler())
	mux.HandleFunc("POST /calls", func(rw http.ResponseWriter, r *http.Request) {
		offer, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		key := mediaworker.NewCreateKey()
		in := controlplane.CreateInput{Caller: "caller", Offer: string(offer), Worker: r.URL.Query().Get("worker")}
		res, err := store.ReserveWake(r.Context(), in.WakeRequest(key), 10*time.Second)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusServiceUnavailable)
			return
		}
		in.Wake = &res
		reply, err := p.CreateWithKey(r.Context(), key, in)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusServiceUnavailable)
			return
		}
		rw.Header().Set("Content-Type", "application/sdp")
		rw.Header().Set("Location", "/calls/"+reply.ID)
		rw.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(rw, reply.Answer)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: srv.URL + "/calls", RelayAddr: r.PublicAddr()}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{})
	require.NoError(t, err)
	require.NoError(t, call.SendMedia(ctx, 300*time.Millisecond))
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.Len(t, report.Tracks, 1)
	require.Equal(t, "audio", report.Tracks[0].Kind)
	require.Positive(t, report.Tracks[0].Packets)
	require.Zero(t, report.Tracks[0].UnmatchedPayloads)
	require.Zero(t, report.DecryptionFailures.Total())
}
