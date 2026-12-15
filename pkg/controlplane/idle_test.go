package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// A control restart has no authority to release an undispatched ingress request.
func TestIdleRebuildPreservesPendingWake(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		wakes := store.(sessionstore.WakeStore)
		reservation, err := wakes.ReserveWake(ctx, sessionstore.WakeRequest{ID: "incoming"}, 10*time.Second)
		require.NoError(t, err)
		for range 2 {
			p := New(&terminalTenureRelay{fakeRelay: &fakeRelay{}}, store)
			authorizeLongControl(t, p)
			_, err := p.EnableStoreProfile(ctx)
			require.NoError(t, err)
			p.SetRelayReady(true)
			require.NoError(t, p.rebuild(ctx, nil))
			pending, err := wakes.PendingWakes(ctx, p.restart.guard.Load().lease)
			require.NoError(t, err)
			require.Equal(t, []sessionstore.WakeReservation{reservation}, pending)
			require.NoError(t, p.ReleaseControl(ctx))
		}
	})
}

type idleTestRelay struct {
	terminalTenureRelay
	stats relay.Stats
}

func (r *idleTestRelay) Status(context.Context) (relay.RelayStatus, error) {
	return relay.RelayStatus{Instance: "relay", Stats: r.stats}, nil
}

type idleReadFailure struct{ sessionstore.ControlStore }

func (s idleReadFailure) ControlIntents(context.Context) ([]sessionstore.ControlIntent, error) {
	return nil, sessionstore.ErrTransient
}

func TestIdleRequiresCompleteQuietInventory(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		addr := netip.MustParseAddrPort("127.0.0.1:24572")
		status := mediaworker.WorkerStatus{Instance: "worker", Address: addr, InventoryKnown: true, StoreProfile: true}
		var reply atomic.Value
		reply.Store(status)
		var unreachable atomic.Bool
		srv := fixtureServer("w", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if unreachable.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			privateapi.Write(w, reply.Load().(mediaworker.WorkerStatus))
		}))
		t.Cleanup(srv.Close)
		fixed := []FixedWorker{{Name: "w", URL: srv.URL}}
		r := &idleTestRelay{}
		p := NewWithConfig(r, store, Config{IdleQuietInterval: time.Hour})
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		p.SetRelayReady(true)
		require.NoError(t, p.rebuild(ctx, fixed))
		guard := p.restart.guard.Load()
		gate := store.(sessionstore.IdleStore)
		state := func() sessionstore.IdleObservation {
			obs, err := gate.ObserveIdle(ctx, guard.lease)
			require.NoError(t, err)
			return obs
		}
		// Advance the local observation window explicitly, independent of how
		// quickly the CI machine delivers any one status response.
		var quiet idleWindow
		require.NoError(t, p.checkIdle(ctx, fixed, &quiet))
		require.False(t, state().Proposed)
		require.False(t, quiet.start.IsZero())
		require.NoError(t, p.checkIdle(ctx, fixed, &quiet))
		require.False(t, state().Proposed)
		due := func() idleWindow {
			return idleWindow{start: time.Now().Add(-2 * time.Hour), sequence: state().Sequence, version: p.loadVersion}
		}
		blocked := func() {
			q := due()
			require.NoError(t, p.checkIdle(ctx, fixed, &q))
			require.False(t, state().Proposed)
			require.True(t, q.start.IsZero())
		}
		for _, bad := range []mediaworker.WorkerStatus{
			{StoreProfile: true, Instance: "worker", Address: addr},
			{StoreProfile: true, Instance: "worker", Address: addr, InventoryKnown: true, Truncated: true},
			{StoreProfile: true, Instance: "different", Address: addr, InventoryKnown: true},
			{StoreProfile: true, Instance: "worker", Address: addr, InventoryKnown: true, Inventory: []mediaworker.InstalledSession{{ID: "installed"}}},
		} {
			reply.Store(bad)
			blocked()
		}
		reply.Store(status)
		unreachable.Store(true)
		q := due()
		require.Error(t, p.checkIdle(ctx, fixed, &q))
		require.False(t, state().Proposed)
		unreachable.Store(false)
		p.workers["w"].reserved++
		blocked()
		p.workers["w"].reserved--
		r.stats.Holds = 1
		blocked()
		r.stats.Holds = 0
		claim, err := store.Claim(ctx, "owned", sessionstore.OwnerID{Name: "w", Instance: "worker"}, time.Minute)
		require.NoError(t, err)
		blocked()
		require.NoError(t, store.Release(ctx, claim))
		claim, err = store.Claim(ctx, "routed", testowner.ID("worker-24573"), time.Minute)
		require.NoError(t, err)
		now := time.Now()
		route := sessionstore.Route{SessionID: claim.SessionID, Generation: claim.Epoch, Caller: addr, ConfirmedAt: now, LastAuthenticated: now, ExpiresAt: now.Add(time.Minute)}
		require.NoError(t, store.(sessionstore.Routes).PutRoute(ctx, route, false))
		blocked()
		require.NoError(t, store.Release(ctx, claim))
		control := p.restart.store
		intent := sessionstore.ControlIntent{ID: "moving", Token: "token", Kind: "move", Lease: claim, Candidate: &claim}
		require.NoError(t, control.PutControlIntent(ctx, intent))
		blocked()
		require.NoError(t, control.DeleteControlIntent(ctx, intent.ID, intent.Token))
		require.NoError(t, p.restart.cleanupJournal.PutCleanupRecord(ctx, guard.lease, "cleanup:observed:2:ended", json.RawMessage(`{}`)))
		blocked()
		require.NoError(t, p.restart.cleanupJournal.PutCleanupRecord(ctx, guard.lease, "cleanup:observed:2:ended", nil))
		p.restart.store = idleReadFailure{control}
		q = due()
		require.ErrorIs(t, p.checkIdle(ctx, fixed, &q), sessionstore.ErrTransient)
		require.False(t, state().Proposed)
		p.restart.store = control
		expired := *guard
		expired.deadline = time.Now().Add(-time.Second)
		p.restart.guard.Store(&expired)
		q = due()
		require.ErrorIs(t, p.checkIdle(ctx, fixed, &q), ErrNotReady)
		require.False(t, state().Proposed)
		p.restart.guard.Store(guard)
		p.workers["w"].observation.markDraining() // A completed drain has no incoming assignment.
		q = due()
		require.NoError(t, p.checkIdle(ctx, fixed, &q))
		require.True(t, state().Proposed)
		r.stats.PendingFlows = 1
		require.NoError(t, p.checkIdle(ctx, fixed, &q))
		require.False(t, state().Proposed)
	})
}

func TestIdleProposalSurvivesControllerCrash(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		gate := store.(sessionstore.IdleStore)
		start := func() (*Plane, func()) {
			p := NewWithConfig(&idleTestRelay{}, store, Config{IdleQuietInterval: 20 * time.Millisecond})
			p.SetRelayReady(true)
			require.NoError(t, p.EnableRestart())
			_, err := p.EnableStoreProfile(ctx)
			require.NoError(t, err)
			run, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- p.RunManaged(run, nil) }()
			stop := sync.OnceFunc(func() { cancel(); require.NoError(t, <-done) })
			t.Cleanup(stop)
			require.Eventually(t, p.mutationReady, 10*time.Second, 10*time.Millisecond)
			return p, stop
		}
		first, crash := start()
		observe := func(p *Plane) sessionstore.IdleObservation {
			s, err := gate.ObserveIdle(ctx, p.restart.guard.Load().lease)
			require.NoError(t, err)
			return s
		}
		require.Eventually(t, func() bool { return observe(first).Proposed }, 10*time.Second, 10*time.Millisecond)
		proposal := observe(first)
		crash() // Leave the lease in the store. Its successor must wait for expiry.
		next, crashAgain := start()
		retained := observe(next)
		require.True(t, retained.Proposed)
		require.Equal(t, proposal.Sequence, retained.Sequence)
		require.Equal(t, proposal.Generation, retained.Generation)
		crashAgain()
		wakes := store.(sessionstore.WakeStore)
		res, err := wakes.ReserveWake(ctx, sessionstore.WakeRequest{ID: "newer"}, 10*time.Second)
		require.NoError(t, err)
		last, _ := start()
		active := observe(last)
		require.False(t, active.Proposed)
		require.True(t, active.Busy)
		require.Equal(t, res.Generation, active.Generation)
		require.Greater(t, active.Sequence, proposal.Sequence)
		pending, err := wakes.PendingWakes(ctx, last.restart.guard.Load().lease)
		require.NoError(t, err)
		require.Equal(t, []sessionstore.WakeReservation{res}, pending)
	})
}

func TestIdleRequiresCurrentRelayForwarder(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		leases := store.(sessionstore.RelayLeases)
		holder := sessionstore.RelayProcess{Owner: "relay", PID: 1, Start: "test", Host: "test", Namespace: "test", Executable: "test"}
		lease, err := leases.ClaimRelay(ctx, "slot", holder, time.Minute)
		require.NoError(t, err)
		r := &admissionRelay{lease: lease}
		r.online.Store(true)
		binding := RelayBinding{Slot: mediaworker.RelaySlot{ID: "slot"}, Relay: r, instance: holder.Owner, epoch: lease.Epoch}
		p := New(r, store)
		authorizeLongControl(t, p)
		clear := func() bool {
			ok, err := p.idleInventoriesClear(ctx, p.restart.guard.Load().lease, nil, []RelayBinding{binding})
			require.NoError(t, err)
			return ok
		}
		require.False(t, clear())
		lease, err = leases.ActivateRelay(ctx, lease)
		require.NoError(t, err)
		require.True(t, clear())
		require.NoError(t, leases.ReleaseRelay(ctx, lease))
		require.False(t, clear())
	})
}

func TestIdleJournalRecordKinds(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		p := NewWithConfig(&idleTestRelay{}, store, Config{IdleQuietInterval: time.Hour})
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		p.SetRelayReady(true)
		guard := p.restart.guard.Load().lease
		for key, value := range map[string]any{"drain:w": true, "relay-cutoff:r": 1, "relay-joined:r": 2} {
			require.NoError(t, p.putControlRecord(ctx, guard, key, value))
		}

		var quiet idleWindow
		require.NoError(t, p.checkIdle(ctx, nil, &quiet))
		quiet.start = quiet.start.Add(-p.config.IdleQuietInterval)
		require.NoError(t, p.checkIdle(ctx, nil, &quiet))
		gate := store.(sessionstore.IdleStore)
		obs, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.True(t, obs.Proposed, "known metadata permits a proposal")

		t.Run("unknown-work", func(t *testing.T) {
			require.NoError(t, p.putControlRecord(ctx, guard, "future:job", true))
			require.NoError(t, p.checkIdle(ctx, nil, &quiet))
			active, err := gate.ObserveIdle(ctx, guard)
			require.NoError(t, err)
			require.False(t, active.Proposed, "unknown work withdraws an outstanding proposal")
			require.Equal(t, obs.Generation, active.Generation)
			require.NoError(t, p.checkIdle(ctx, nil, &quiet))
			require.True(t, quiet.start.IsZero(), "unknown work blocks a new quiet interval")
		})
	})
}

func TestRunManagedValidatesIdleInterval(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interval  time.Duration
		wantError string
	}{
		{"disabled", 0, ""},
		{"positive-without-profile", time.Minute, "EnableStoreProfile"},
		{"negative-without-profile", -time.Second, "nonnegative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewWithConfig(&idleTestRelay{}, sessionstore.NewMemory(), Config{IdleQuietInterval: tc.interval})
			require.NoError(t, p.EnableRestart())
			// Startup validation precedes lease acquisition and the managed loop.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			err := p.RunManaged(ctx, nil)
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}

func TestIdleWaitsForDynamicWorkerToLeave(t *testing.T) {
	p := New(&idleTestRelay{}, sessionstore.NewMemory())
	p.SetRelayReady(true)
	p.ConfigureWorkerRegistration(fixtureCredential, true)
	authorizeLongControl(t, p)
	w := &registration{name: "ephemeral"}
	p.workers[w.name] = w
	require.False(t, p.idleLocalClearLocked(nil), "a dynamic name has no fixed relaunch configuration")
	p.fixedWorkers = map[string]bool{w.name: true}
	require.True(t, p.idleLocalClearLocked(nil), "fixed registrations can share a pool with dynamic registration enabled")
}
