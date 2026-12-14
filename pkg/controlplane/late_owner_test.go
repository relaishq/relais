package controlplane_test

import (
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/nettopology"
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

func TestLateRelayPreservesTranslatedLease(t *testing.T) {
	t.Run("memory", func(t *testing.T) { testTranslatedLease(t, sessionstore.NewMemory()) })
	t.Run("redis", func(t *testing.T) {
		addr := redistestenv.Address(t)
		if addr == "" {
			t.Skip("dedicated Redis required")
		}
		store, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: addr, Prefix: "late-owner:" + rand.Text() + ":"}, make([]byte, 32))
		require.NoError(t, err)
		defer store.Close()
		testTranslatedLease(t, store)
	})
}

func testTranslatedLease(t *testing.T, store sessionstore.Store) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	reserve := func() (*net.UDPConn, netip.AddrPort) {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c, c.LocalAddr().(*net.UDPAddr).AddrPort()
	}
	pubSocket, pub := reserve()
	legSocket, leg := reserve()
	nat, err := nettopology.NewNATMapping(leg)
	require.NoError(t, err)
	defer nat.Close()
	p := controlplane.New(nil, store)
	cred := workerauth.New()
	p.ConfigureWorkerRegistration(cred, false)
	links := p.ConfigureDialOut([]string{"alice"}, nil)
	server := httptest.NewUnstartedServer(links.Handler(p.ProcessHandler()))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	defer links.Close()
	w, err := mediaworker.New(mediaworker.Config{Name: "alice", ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{DialOut: true, Addr: nat.WorkerAddr(), PublicAddr: pub, Owners: store}})
	require.NoError(t, err)
	defer w.Close()
	local := w.LocalAddr()
	d := controlplane.DialOut{Worker: w, Credential: cred, Name: "alice", URL: server.URL, Ready: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() { cancel(); <-done }()
	go w.KeepRelayBinding(ctx)
	select {
	case <-d.Ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Drive cold session creation directly until control's cold placement exists.
	signaling := httptest.NewServer(w.SignalingHandler())
	defer signaling.Close()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: signaling.URL + "/calls", RelayAddr: pub, Status: p.Status}})
	require.NoError(t, err)
	defer h.Close()
	var call *callharness.Call
	dialed := make(chan error, 1)
	go func() { var dialErr error; call, dialErr = h.Dial(ctx, callharness.CallOptions{}); dialed <- dialErr }()
	var original sessionstore.Lease
	require.Eventually(t, func() bool {
		leases, err := store.ListByWorker(ctx, w.OwnerID())
		if err != nil || len(leases) != 1 {
			return false
		}
		original = leases[0]
		return true
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, w.OwnerID(), original.Worker)
	require.NoError(t, pubSocket.Close())
	require.NoError(t, legSocket.Close())
	r, err := relay.New(relay.Config{PublicAddr: pub.String(), WorkerAddr: leg.String(), Owners: store})
	require.NoError(t, err)
	defer r.Close()
	rs := httptest.NewServer(r.PrivateHandler())
	defer rs.Close()
	require.Error(t, r.RegisterOwner(w.OwnerID(), local))
	require.NoError(t, p.RegisterRelayWorkers(ctx, &controlplane.RemoteRelay{URL: rs.URL}))
	require.NotEqual(t, local, nat.ObservedAddr())
	require.Equal(t, nat.ObservedAddr(), w.LocalAddr())
	require.NoError(t, <-dialed)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(ctx, 2*time.Second) }()
	time.Sleep(400 * time.Millisecond)
	drop := time.Now()
	links.Drop("alice")
	require.Eventually(t, func() bool {
		status, err := p.Status(ctx)
		return err == nil && len(status.Workers) == 1 && status.Workers[0].Link.Connected && status.Workers[0].Link.Reconnects > 0
	}, 3*time.Second, 10*time.Millisecond)
	reconnected := time.Now()
	current, err := store.Get(ctx, call.SessionID())
	require.NoError(t, err)
	require.Equal(t, original.Worker, current.Worker)
	require.Equal(t, original.Epoch, current.Epoch)
	require.NoError(t, <-sent)
	require.NoError(t, nat.Rebind(netip.AddrPort{}))
	require.Eventually(t, func() bool {
		status, err := p.Status(ctx)
		return err == nil && len(status.Workers) == 1 && status.Workers[0].Draining
	}, 3*time.Second, 10*time.Millisecond)
	require.NotEqual(t, nat.ObservedAddr(), w.LocalAddr())
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	track := report.Track("audio")
	require.NotNil(t, track)
	require.True(t, report.StartedAt.Add(track.FirstArrival).Before(drop))
	require.True(t, report.StartedAt.Add(track.LastArrival).After(reconnected))
	require.Zero(t, report.DecryptionFailures.Total())
}

func TestStaticWorkerMoveTransfersOwnerIdentity(t *testing.T) {
	store := sessionstore.NewMemory()
	h, err := callharness.Start(callharness.Options{Relay: true, Workers: 2, SessionStore: store})
	require.NoError(t, err)
	defer h.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{Worker: 0})
	require.NoError(t, err)
	before, err := store.Get(ctx, call.SessionID())
	require.NoError(t, err)
	require.Equal(t, "0", before.Worker.Name)
	require.False(t, before.Worker.DialOut())
	require.NoError(t, call.SendMedia(ctx, 200*time.Millisecond))
	require.NoError(t, call.Handover(callharness.HandoverOptions{To: 1}))
	after, err := store.Get(ctx, call.SessionID())
	require.NoError(t, err)
	require.Greater(t, after.Epoch, before.Epoch)
	require.Equal(t, "1", after.Worker.Name)
	require.NotEqual(t, before.Worker.Instance, after.Worker.Instance)
	require.NoError(t, call.SendMedia(ctx, 250*time.Millisecond))
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.Positive(t, report.Moves[0].Tracks[0].PacketsAfter)
}
