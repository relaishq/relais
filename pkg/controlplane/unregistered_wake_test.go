package controlplane

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// unregisteredWakeRow journals a dispatched wake create for a worker that has
// no registration in p, as after a control restart that a function worker
// never relinked to. The key is stamped issued at the given time.
func unregisteredWakeRow(t *testing.T, p *Plane, store sessionstore.Store, issued time.Time) (string, sessionstore.WakeReservation) {
	t.Helper()
	ctx := t.Context()
	key := fmt.Sprintf("create:k1.%x-%s", issued.UnixMilli(), randomToken())
	in := CreateInput{Caller: "caller", Offer: "offer", Worker: "gone"}
	res, err := store.(sessionstore.WakeStore).ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	res.Dispatched = true
	intent := createIntent{Worker: "gone", Instance: "gone-instance", Address: netip.MustParseAddrPort("127.0.0.1:9"), Started: issued, Binding: in.binding(), Retain: true, Wake: &res}
	require.NoError(t, p.putCreateIntent(ctx, p.restart.guard.Load().lease, key, intent))
	return key, res
}

func unregisteredWakeControl(t *testing.T, store sessionstore.Store) *Plane {
	t.Helper()
	p := NewWithConfig(&flakyIdleRelay{}, store, Config{IdleQuietInterval: time.Hour})
	authorizeLongControl(t, p)
	_, err := p.EnableStoreProfile(t.Context())
	require.NoError(t, err)
	p.SetRelayReady(true)
	return p
}

// A woken first call's row for a worker this control has no registration for
// holds a wake slot. Before key expiry plus the worker lease TTL and index
// grace, or while the worker's index holds the key's claim, it stays pending
// and keeps control awake. After that window, with no claim, it settles
// not_admitted, releases the wake slot, and control reaches its idle proof.
func TestUnregisteredWakeCreateSettlesAfterAbsenceWindow(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		wakes := store.(sessionstore.WakeStore)
		gate := store.(sessionstore.IdleStore)
		grace := store.(sessionstore.MembershipJournal).IndexGrace()
		settleable := func(p *Plane) time.Time {
			return time.Now().Add(-mediaworker.CreateRetryWindow - p.ttl - grace - time.Second)
		}
		// pendingAfterReconcile reconciles twice and reports the remaining wake rows.
		pendingAfterReconcile := func(p *Plane) []sessionstore.WakeReservation {
			t.Helper()
			for range 2 {
				require.NoError(t, p.reconcileCreates(ctx))
			}
			pending, err := wakes.PendingWakes(ctx, p.restart.guard.Load().lease)
			require.NoError(t, err)
			return pending
		}
		requireIdleBlocked := func(p *Plane) {
			t.Helper()
			p.mu.Lock()
			require.False(t, p.idleLocalClearLocked(nil))
			p.mu.Unlock()
			var quiet idleWindow
			require.NoError(t, p.checkIdle(ctx, nil, &quiet))
			require.True(t, quiet.start.IsZero(), "pending wake work blocks the quiet interval")
		}
		release := func(p *Plane) {
			t.Helper()
			require.NoError(t, p.ReleaseControl(ctx))
		}

		t.Run("within-window", func(t *testing.T) {
			p := unregisteredWakeControl(t, store)
			defer release(p)
			key, res := unregisteredWakeRow(t, p, store, time.Now())
			require.Equal(t, []sessionstore.WakeReservation{res}, pendingAfterReconcile(p))
			require.Contains(t, p.restart.creates, key)
			requireIdleBlocked(p)
			// Leave no row for the next subtest: settle the young row by hand.
			intent, err := p.loadCreateIntent(ctx, p.restart.guard.Load().lease, key)
			require.NoError(t, err)
			intent.Disposition = createNotAdmitted
			require.NoError(t, p.settleObservedCreate(key, *intent))
			require.NoError(t, p.controlRecord(ctx, key, nil))
		})

		t.Run("claim-in-index", func(t *testing.T) {
			p := unregisteredWakeControl(t, store)
			defer release(p)
			key, res := unregisteredWakeRow(t, p, store, settleable(p))
			owner := sessionstore.OwnerID{Name: "gone", Instance: "gone-instance"}
			claim, err := store.Claim(sessionstore.WithCreateReservation(ctx, key), "unregistered-claim", owner, time.Minute)
			require.NoError(t, err)
			require.Equal(t, []sessionstore.WakeReservation{res}, pendingAfterReconcile(p), "an indexed claim keeps the reservation")
			requireIdleBlocked(p)
			require.NoError(t, store.Release(ctx, claim))
			intent, err := p.loadCreateIntent(ctx, p.restart.guard.Load().lease, key)
			require.NoError(t, err)
			intent.Disposition = createNotAdmitted
			require.NoError(t, p.settleObservedCreate(key, *intent))
			require.NoError(t, p.controlRecord(ctx, key, nil))
		})

		t.Run("after-window", func(t *testing.T) {
			p := unregisteredWakeControl(t, store)
			defer release(p)
			lease := p.restart.guard.Load().lease
			key, _ := unregisteredWakeRow(t, p, store, settleable(p))
			require.Empty(t, pendingAfterReconcile(p), "settlement releases the wake slot")
			require.NotContains(t, p.restart.creates, key)
			records, err := store.(sessionstore.ControlStore).ControlRecords(ctx, lease)
			require.NoError(t, err)
			require.NotContains(t, records, key)
			pending, err := store.(sessionstore.MembershipJournal).HasPendingCreate(ctx, lease, key)
			require.NoError(t, err)
			require.False(t, pending)
			// A late retry of the same key, even once the worker relinks, is refused.
			_, err = p.CreateWithKey(ctx, key, CreateInput{Caller: "caller", Offer: "offer", Worker: "gone"})
			require.ErrorIs(t, err, mediaworker.ErrCreateExpired)

			// Control now reaches the zero-calls proof and requests the commit.
			var quiet idleWindow
			require.NoError(t, p.checkIdle(ctx, nil, &quiet))
			quiet.start = quiet.start.Add(-p.config.IdleQuietInterval)
			require.NoError(t, p.checkIdle(ctx, nil, &quiet))
			obs, err := gate.ObserveIdle(ctx, lease)
			require.NoError(t, err)
			require.True(t, obs.Proposed)
			playRelayStop(t, store, lease, obs, func() { p.relay.(*flakyIdleRelay).down.Store(true) })
			require.NoError(t, p.checkIdle(ctx, nil, &quiet))
			select {
			case <-p.restart.retire:
			default:
				t.Fatal("settled wake create did not let control request the idle commit")
			}
		})
	})
}

// A worker that relinks before the window ends is observed through its
// original receipt: the call it created is adopted, never created again.
func TestUnregisteredWakeWorkerRegistersLate(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	key := mediaworker.NewCreateKey()
	res, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	first := controlForWakeTest(t, store, w)
	_, err = first.CreateWithKey(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	first.BeginShutdown()
	require.NoError(t, store.ReleaseControl(ctx, first.restart.guard.Load().lease))

	// Hide the registration until the worker "relinks". A managed plane
	// registers only observed workers, so this keeps the same registration.
	next := controlForWakeTest(t, store, w)
	lease := next.restart.guard.Load().lease
	next.mu.Lock()
	registration := next.workers["a"]
	delete(next.workers, "a")
	next.mu.Unlock()
	require.NoError(t, next.reconcileCreates(ctx))
	pending, err := store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Len(t, pending, 1, "an unregistered worker supplies no evidence inside the window")

	next.mu.Lock()
	next.workers["a"] = registration
	next.mu.Unlock()
	require.NoError(t, next.reconcileCreates(ctx))
	pending, err = store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, pending)
	records, err := store.ControlRecords(ctx, lease)
	require.NoError(t, err)
	var intent createIntent
	require.NoError(t, json.Unmarshal(records[key], &intent))
	require.Equal(t, "created", intent.Disposition)
	retry, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &retry
	reply, err := next.CreateWithKey(ctx, key, in)
	require.NoError(t, err)
	require.Equal(t, w.reply, reply)
	require.Equal(t, 1, w.calls)
	require.Equal(t, 1, w.SessionCount())
}
