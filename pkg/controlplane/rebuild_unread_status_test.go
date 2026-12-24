package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/testowner"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Control restarts while one worker misses the rebuild's status request and
// two others hang, one of them with a call. The first worker sends heartbeats
// all the time. The call must move to it soon enough when it is healthy, also
// when the old control was moving that call, and never when it is stopping.
func TestTakeoverToAWorkerThatMissedTheRebuildStatus(t *testing.T) {
	for name, test := range map[string]struct{ stopping, moving bool }{"healthy": {}, "healthy, interrupted move": {moving: true}, "stopping": {stopping: true}} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			store := sessionstore.NewMemory()
			released := make(chan struct{})
			hang := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				select {
				case <-released:
				case <-r.Context().Done():
				}
			})
			gone, lost := fixtureServer("gone", hang), fixtureServer("lost", hang)
			defer gone.Close()
			defer lost.Close()
			defer close(released)

			target := &takeoverWorker{fakeWorker: &fakeWorker{name: "target", store: store, addr: netip.MustParseAddrPort("127.0.0.1:23541"), running: map[string]bool{}}}
			var reads, resumes atomic.Int32
			server := fixtureServer("target", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/status":
					if reads.Add(1) == 1 {
						<-r.Context().Done() // the rebuild's 250 ms end
						return
					}
					privateapi.Write(w, mediaworker.WorkerStatus{Address: target.addr, Instance: target.OwnerID().Instance, InventoryKnown: true, Draining: test.stopping})
				case "/resume":
					resumes.Add(1)
					var req mediaworker.ResumeRequest
					if json.NewDecoder(r.Body).Decode(&req) != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					id, err := target.ResumeSession(req.State, mediaworker.ResumeOptions{Lease: req.Lease, SequenceMargin: req.SequenceMargin, SRTCPIndexMargin: req.SRTCPIndexMargin})
					if err != nil {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					privateapi.Write(w, mediaworker.ResumeReply{ID: id})
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()

			lease, err := store.Claim(ctx, "call", testowner.ID("lost"), time.Minute)
			require.NoError(t, err)
			require.NoError(t, store.PutState(ctx, lease, takeoverSnapshot(t, "call", 0)))
			p := New(&fakeRelay{}, store)
			p.ConfigureWorkerRegistration(fixtureCredential, false)
			require.NoError(t, p.EnableRestart())
			p.SetRelayReady(true)
			fixed := []FixedWorker{
				{Name: "gone", URL: gone.URL, Address: netip.MustParseAddrPort("127.0.0.1:23542"), Instance: testowner.ID("gone").Instance},
				{Name: "lost", URL: lost.URL, Address: netip.MustParseAddrPort("127.0.0.1:23543"), Instance: testowner.ID("lost").Instance},
				{Name: "target", URL: server.URL, Address: target.addr, Instance: target.OwnerID().Instance},
			}
			before, err := store.ClaimControl(ctx, "predecessor", ControlLeaseTTL)
			require.NoError(t, err)
			p.restart.guard.Store(&controlGuard{lease: before, deadline: time.Now().Add(ControlLeaseTTL)})
			for _, worker := range fixed {
				require.NoError(t, p.controlRecord(ctx, "worker:"+worker.Name, worker))
			}
			if test.moving {
				require.NoError(t, p.restart.store.PutControlIntent(ctx, sessionstore.ControlIntent{ID: "call", Token: "interrupted", Kind: "move", Started: time.Now(), Lease: lease}))
			}
			require.NoError(t, store.ReleaseControl(ctx, before))
			p.restart.guard.Store(nil)

			done, beats := make(chan error, 1), make(chan struct{})
			go func() { done <- p.RunManaged(ctx, fixed) }()
			go func() {
				defer close(beats)
				for restartWait(ctx, 100*time.Millisecond) {
					_, _ = p.remoteHeartbeat(ctx, "target", HeartbeatRequest{Address: target.addr, Instance: target.OwnerID().Instance})
				}
			}()
			defer func() {
				cancel()
				<-beats
				require.NoError(t, <-done)
			}()
			require.Eventually(t, p.mutationReady, 3*time.Second, 5*time.Millisecond)
			ready := time.Now()
			if test.stopping {
				require.Never(t, func() bool {
					w, err := p.pick(ctx, "target", netip.AddrPort{})
					if err == nil {
						p.unreserve(w)
					}
					return err == nil || resumes.Load() != 0
				}, 2500*time.Millisecond, 5*time.Millisecond, "a stopping worker got a call")
				return
			}
			require.Eventually(t, func() bool {
				w, err := p.pick(ctx, "target", netip.AddrPort{})
				if err == nil {
					p.unreserve(w)
				}
				return err == nil
			}, 3*time.Second, 5*time.Millisecond)
			t.Logf("out of placement for %v after control was ready", time.Since(ready).Round(time.Millisecond))
			require.Eventually(t, func() bool { return target.runs("call") }, 3*time.Second, 5*time.Millisecond)
			p.mu.Lock()
			defer p.mu.Unlock()
			require.Zero(t, p.lostCount)
		})
	}
}
