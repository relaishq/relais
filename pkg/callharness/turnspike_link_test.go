//go:build turnspike

package callharness

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Translate only the port on the worker->R1 leg. A single loopback socket
// forwards both directions, so the Observed frame contains the proxy tuple.
func spikeRebound(t *testing.T, r1, worker netip.AddrPort) netip.AddrPort {
	conn := spikeUDP(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b := make([]byte, 2048)
		for {
			n, from, e := conn.ReadFromUDPAddrPort(b)
			if e != nil {
				return
			}
			switch from {
			case worker:
				_, _ = conn.WriteToUDPAddrPort(b[:n], r1)
			case r1:
				_, _ = conn.WriteToUDPAddrPort(b[:n], worker)
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close(); <-done })
	return conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

func TestTURNSpikeRealCommandLink(t *testing.T) {
	for _, mode := range []string{"stock-without-R1", "stable-loopback-owner"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			store := sessionstore.NewMemory()
			f, _, _ := spikeFullWorker(t, store, true)
			w := f.worker
			p := controlplane.New(nil, store)
			cred := workerauth.New()
			p.ConfigureWorkerRegistration(cred, false)
			var bootstrap *controlplane.RemoteRelay
			var expects atomic.Int64
			if mode == "stock-without-R1" {
				absent := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/workers/expect" {
						expects.Add(1)
					}
					http.Error(rw, "R1 absent", 503)
				}))
				t.Cleanup(absent.Close)
				bootstrap = &controlplane.RemoteRelay{URL: absent.URL, Client: absent.Client()}
			}
			links := p.ConfigureDialOut([]string{"0"}, bootstrap)
			linkServer := httptest.NewUnstartedServer(links.Handler(p.ProcessHandler()))
			protocols := new(http.Protocols)
			protocols.SetHTTP1(true)
			protocols.SetUnencryptedHTTP2(true)
			linkServer.Config.Protocols = protocols
			linkServer.Start()
			handler := http.NewServeMux()
			handler.HandleFunc("POST /turnspike-bind", func(rw http.ResponseWriter, r *http.Request) {
				var cmd struct {
					Leg   netip.AddrPort
					Token string
				}
				if e := json.NewDecoder(r.Body).Decode(&cmd); e != nil || !cmd.Leg.Addr().IsLoopback() {
					http.Error(rw, "bad leg", 400)
					return
				}
				bounded, stop := context.WithTimeout(r.Context(), time.Second)
				defer stop()
				a, e := w.SpikeProbeLateLeg(bounded, cmd.Leg, cmd.Token)
				if e != nil {
					http.Error(rw, e.Error(), 503)
					return
				}
				_ = json.NewEncoder(rw).Encode(a)
			})
			handler.Handle("/", f.privateHandler())
			link := &controlplane.DialOut{Credential: cred, URL: linkServer.URL, Name: "0", Worker: w, Ready: make(chan struct{}), Handler: handler}
			done := make(chan struct{})
			go func() { defer close(done); _ = link.Run(ctx) }()
			defer func() { cancel(); links.Close(); <-done; linkServer.Close() }()
			if mode == "stock-without-R1" {
				require.Eventually(t, func() bool { return expects.Load() >= 2 }, 3*time.Second, 10*time.Millisecond)
				select {
				case <-link.Ready:
					t.Fatal("unexpected ready")
				default:
				}
				status, e := p.Status(ctx)
				require.NoError(t, e)
				require.Empty(t, status.Workers)
				require.Zero(t, w.SessionCount())
				t.Logf("real signed HTTP/2 hello: %d failed ExpectWorker requests, 0 registered workers, no ready", expects.Load())
				return
			}
			select {
			case <-link.Ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			host := httptest.NewServer(p.Handler())
			defer host.Close()
			h, e := Start(Options{External: &ExternalTopology{SignalingURL: host.URL + "/calls", RelayAddr: f.public}})
			require.NoError(t, e)
			defer h.Close()
			call, e := h.Dial(ctx, CallOptions{Video: true, RelayChange: true})
			require.NoError(t, e)
			spikePair(t, call, f.public, "relay")
			media, stop := context.WithCancel(ctx)
			sent := make(chan error, 1)
			go func() { sent <- call.SendMedia(media, 12*time.Second) }()
			defer func() { stop(); <-sent }()
			require.Eventually(t, func() bool { r := call.rec.report(); return r.Track("audio") != nil && r.Track("video") != nil }, 2*time.Second, 10*time.Millisecond)
			spikeTrackProgress(t, call)
			lease, e := store.Get(ctx, call.SessionID())
			require.NoError(t, e)
			require.Equal(t, w.LocalAddr(), lease.Worker)
			require.NotEqual(t, f.public, lease.Worker)
			r, e := relay.New(relay.Config{Owners: store, PublicAddr: "127.0.0.1:0", WorkerAddr: "127.0.0.1:0"})
			require.NoError(t, e)
			defer r.Close()
			rAPI := httptest.NewServer(r.PrivateHandler())
			defer rAPI.Close()
			remote := &controlplane.RemoteRelay{URL: rAPI.URL, Client: rAPI.Client()}
			mapped := spikeRebound(t, r.WorkerAddr(), lease.Worker)
			seen, e := links.SpikeEnrollLate(ctx, "0", call.SessionID(), remote, mapped)
			require.ErrorContains(t, e, "differs from leased owner")
			require.Equal(t, mapped, seen)
			require.ErrorContains(t, w.AdoptRelayAddress(seen), "rebind still has sessions")
			spikeTrackProgress(t, call)
			seen, e = links.SpikeEnrollLate(ctx, "0", call.SessionID(), remote, r.WorkerAddr())
			require.NoError(t, e)
			require.Equal(t, lease.Worker, seen)
			// Enrollment alone cannot retrofit the missing cold generation.
			require.ErrorIs(t, p.ConfigureRelaySet(ctx, []controlplane.RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: remote}}), controlplane.ErrMoveInProgress)
			after, e := store.Get(ctx, call.SessionID())
			require.NoError(t, e)
			require.Equal(t, lease.Worker, after.Worker)
			require.Equal(t, lease.Epoch, after.Epoch)
			spikeTrackProgress(t, call)
			require.Equal(t, f.public.String(), call.selectedRemoteAddr())
			t.Logf("TURN=%s stable=%s translated=%s R1 observed=%s lease epoch=%d; TURN call progressed after both probes", f.public, lease.Worker, mapped, seen, after.Epoch)
			stop()
			rep, e := call.Hangup(ctx)
			require.NoError(t, e)
			require.Zero(t, rep.DecryptionFailures.Total())
		})
	}
}
