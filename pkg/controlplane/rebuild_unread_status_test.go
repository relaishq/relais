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
// all the time, so the call must move to it soon enough, also when the old
// control was moving that call, unless its status says that it is stopping. New
// calls wait for that status.
func TestTakeoverToAWorkerThatMissedTheRebuildStatus(t *testing.T) {
	for name, test := range map[string]struct{ stopping, silent, moving bool }{
		"healthy": {}, "healthy, interrupted move": {moving: true},
		"never answers": {silent: true}, "never answers, interrupted move": {silent: true, moving: true},
		"stopping": {stopping: true},
	} {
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
			var reads atomic.Int32
			server := fixtureServer("target", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/status":
					if reads.Add(1) == 1 || test.silent {
						select {
						case <-released:
						case <-r.Context().Done(): // the rebuild's 250 ms end
						}
						return
					}
					privateapi.Write(w, mediaworker.WorkerStatus{Address: target.addr, Instance: target.OwnerID().Instance, InventoryKnown: true, Draining: test.stopping})
				case "/resume":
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
				for restartWait(ctx, 5*time.Millisecond) {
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
			if !test.stopping {
				require.Eventually(t, func() bool { return target.runs("call") }, 3*time.Second, 5*time.Millisecond)
				t.Logf("the call ran again %v after control was ready", time.Since(ready).Round(time.Millisecond))
				p.mu.Lock()
				lostCount := p.lostCount
				p.mu.Unlock()
				require.Zero(t, lostCount)
			}
			if test.stopping || test.silent {
				require.Never(t, func() bool {
					w, err := p.pick(ctx, "target", netip.AddrPort{})
					if err == nil {
						p.unreserve(w)
					}
					return err == nil
				}, 1500*time.Millisecond, 5*time.Millisecond, "a worker that may be stopping got a new call")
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
		})
	}
}

// A recovery takes a worker with an unread status only when no other is left,
// whatever their loads and names are.
func TestRecoveryPrefersAWorkerWhoseStatusIsKnown(t *testing.T) {
	for _, unread := range []string{"a", "b"} {
		t.Run(unread, func(t *testing.T) {
			known := map[string]string{"a": "b", "b": "a"}[unread]
			p := New(&fakeRelay{}, sessionstore.NewMemory())
			addrs := map[string]netip.AddrPort{"a": netip.MustParseAddrPort("127.0.0.1:23551"), "b": netip.MustParseAddrPort("127.0.0.1:23552")}
			for name, addr := range addrs {
				require.NoError(t, p.Register(name, addr, &fakeWorker{name: name, addr: addr, running: map[string]bool{}}))
			}
			p.mu.Lock()
			p.workers[unread].observation.awaitStatus()
			p.workers[known].rollbackSlots = 3
			p.mu.Unlock()
			only := map[netip.AddrPort]bool{addrs[known]: true}
			_, err := p.pickCapacity(t.Context(), "", only, true, "")
			require.ErrorIs(t, err, ErrNoTarget, "it has not sent a heartbeat")
			p.mu.Lock()
			p.workers[unread].observation.heartbeatObserved = true
			p.mu.Unlock()
			w, err := p.pickCapacity(t.Context(), "", nil, true, "")
			require.NoError(t, err)
			require.Equal(t, known, w.name)
			w, err = p.pickCapacity(t.Context(), "", only, true, "")
			require.NoError(t, err)
			require.Equal(t, unread, w.name)
			_, err = p.pickCapacity(t.Context(), "", only, false, "")
			require.ErrorIs(t, err, ErrNoTarget, "new calls and planned moves wait for its status")
		})
	}
}
