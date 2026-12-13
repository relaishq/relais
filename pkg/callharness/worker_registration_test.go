package callharness

import (
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Both registration paths use real workers and the same unchanged control
// configuration. Worker 1 announces a fresh name on a different UDP socket.
func TestAuthenticatedWorkerJoinsAndTakesCall(t *testing.T) {
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	credential, err := workerauth.Load()
	require.NoError(t, err)
	store := sessionstore.NewMemory()
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	defer r.Close()
	rs := httptest.NewServer(r.PrivateHandler())
	defer rs.Close()
	remote := &controlplane.RemoteRelay{URL: rs.URL}
	p := controlplane.New(remote, store)
	p.BeginBootstrap(nil)
	p.ConfigureWorkerRegistration(credential, true)
	links := p.ConfigureDialOut(nil, remote)
	server := httptest.NewUnstartedServer(links.Handler(p.ProcessHandler()))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	defer server.Close()
	defer links.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	initial, err := mediaworker.New(mediaworker.Config{Name: "0", Relay: &mediaworker.RelayConfig{Owners: store, Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), DialOut: true}})
	require.NoError(t, err)
	defer initial.Close()
	linkCtx, endLink := context.WithCancel(ctx)
	d := &controlplane.DialOut{Credential: credential, URL: server.URL, Name: "0", Worker: initial, Ready: make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Run(linkCtx) }()
	defer func() { endLink(); <-done }()
	select {
	case <-d.Ready:
	case <-ctx.Done():
		t.Fatal("first worker did not register")
	}
	replacement, err := mediaworker.New(mediaworker.Config{Name: "1", Relay: &mediaworker.RelayConfig{Owners: store, Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr()}})
	require.NoError(t, err)
	defer replacement.Close()
	require.NotEqual(t, initial.LocalAddr(), replacement.LocalAddr())
	ws := httptest.NewServer(credential.StatusHandler("1", replacement.PrivateHandler()))
	defer ws.Close()
	hb := &controlplane.RemoteHeartbeats{Credential: credential, URL: server.URL, Name: "1", Instance: replacement.StatusSnapshot().Instance, HTTPPort: ws.Listener.Addr().(*net.TCPAddr).AddrPort().Port()}
	require.NoError(t, hb.Heartbeat(replacement.LocalAddr()))
	replacement.StartHeartbeats(hb)
	var registry controlplane.RelayWorkerRegistry
	require.NoError(t, registry.Sync(ctx, p, remote))
	h, err := Start(Options{External: &ExternalTopology{SignalingURL: server.URL + "/calls", RelayAddr: r.PublicAddr()}})
	require.NoError(t, err)
	defer h.Close()
	call, err := h.Dial(ctx, CallOptions{Worker: 1})
	require.NoError(t, err)
	lease, err := store.Get(ctx, call.SessionID())
	require.NoError(t, err)
	require.Equal(t, replacement.OwnerID(), lease.Worker)
	require.NoError(t, call.SendMedia(ctx, 400*time.Millisecond))
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, report.Tracks)
	for _, track := range report.Tracks {
		require.Positive(t, track.Packets)
	}
}
