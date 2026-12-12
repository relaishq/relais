package sessionstore

import (
	"context"
	"encoding/json"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A successful keyed reservation remains worker-visible after a lost begin reply.
// A competing begin cannot clear it, even across a control restart.
func TestIdleDuplicateBeginRetainsWorkerReservation(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := t.Context()
		control := store.(ControlStore)
		key := "create:in-flight"
		guard, err := control.ClaimControl(ctx, "first", 20*time.Second)
		require.NoError(t, err)
		reserve := WithMembershipReservation(ctx)
		row := json.RawMessage(`{"worker":"a"}`)
		require.NoError(t, control.PutControlRecord(reserve, guard, key, row))
		require.ErrorIs(t, control.PutControlRecord(reserve, guard, key, row), ErrWakeConflict)
		require.NoError(t, control.ReleaseControl(ctx, guard))
		next, err := control.ClaimControl(ctx, "next", 20*time.Second)
		require.NoError(t, err)
		pending, err := store.(MembershipJournal).HasPendingCreate(ctx, next, key)
		require.NoError(t, err)
		require.True(t, pending)
	})
}

// An admission which completes during the observation window must invalidate
// the old snapshot even when the request and its membership are already gone.
func TestIdleProposalOrdersEveryReservation(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := t.Context()
		control, gate := store.(ControlStore), store.(IdleStore)
		guard, err := control.ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		observe := func() IdleObservation {
			s, err := gate.ObserveIdle(ctx, guard)
			require.NoError(t, err)
			return s
		}
		propose := func(s IdleObservation) bool {
			ok, err := gate.ProposeIdle(ctx, guard, s, s.StoreTime.Add(time.Second))
			require.NoError(t, err)
			return ok
		}
		for _, path := range []string{"wake", "warm", "keyed"} {
			t.Run(path, func(t *testing.T) {
				before := observe()
				require.True(t, propose(before))
				require.True(t, observe().Proposed)
				key := "create:" + path
				row := json.RawMessage(`{"worker":"a"}`)
				var release func() error
				switch path {
				case "wake":
					wakes := store.(WakeStore)
					res, err := wakes.ReserveWake(ctx, WakeRequest{ID: key}, time.Second)
					require.NoError(t, err)
					require.Equal(t, before.Generation, res.Generation)
					pending, err := wakes.PendingWakes(ctx, guard)
					require.NoError(t, err)
					require.Equal(t, []WakeReservation{res}, pending)
					release = func() error { return wakes.SettleWake(ctx, guard, res) }
				case "warm":
					require.NoError(t, store.(WakeCreateStore).BeginWakeCreate(ctx, guard, WakeReservation{RequestID: key}, "digest", row))
					release = func() error { return control.PutControlRecord(ctx, guard, key, nil) }
				case "keyed":
					require.NoError(t, control.PutControlRecord(WithMembershipReservation(ctx), guard, key, row))
					release = func() error { return control.PutControlRecord(ctx, guard, key, nil) }
				}
				active := observe()
				require.True(t, active.Busy)
				require.False(t, active.Proposed)
				require.Greater(t, active.Sequence, before.Sequence)
				require.False(t, propose(active))
				require.NoError(t, release())
				require.False(t, observe().Busy)
				require.False(t, propose(before))
			})
		}
		observed := observe()
		ok, err := gate.ProposeIdle(ctx, guard, observed, observed.StoreTime)
		require.NoError(t, err)
		require.False(t, ok)
		require.NoError(t, control.ReleaseControl(ctx, guard))
		_, err = control.ClaimControl(ctx, "successor", time.Second)
		require.NoError(t, err)
		_, err = gate.ProposeIdle(ctx, guard, observed, observed.StoreTime.Add(time.Second))
		require.ErrorIs(t, err, ErrLeaseLost)
	})
}

func TestIdleReservationAndUsageFacts(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		f := newUsageFixture(t, newStore(t), DefaultUsageWindow)
		ctx := t.Context()
		gate := f.Store.(IdleStore)
		before, err := gate.ObserveIdle(ctx, f.guard)
		require.NoError(t, err)
		proposed, err := gate.ProposeIdle(ctx, f.guard, before, f.guard.ExpiresAt)
		require.NoError(t, err)
		require.True(t, proposed)

		const key = "create:incoming"
		require.NoError(t, f.PutControlRecord(WithMembershipReservation(ctx), f.guard, key, json.RawMessage(`{}`)))
		after, err := gate.ObserveIdle(ctx, f.guard)
		require.NoError(t, err)
		require.False(t, after.Proposed)
		require.Greater(t, after.Sequence, before.Sequence)
		assertUsage(t, f.report(t).Current, 0, 0)

		member := Lease{SessionID: "incoming", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:10001")}
		for range 2 {
			require.NoError(t, f.PutControlRecord(WithMembershipAdmission(ctx, member), f.guard, key, nil))
		}
		assertUsage(t, f.report(t).Current, 1, 1)
		for range 2 {
			f.retire(t, member)
		}
		assertUsage(t, f.report(t).Current, 1, 2)
	})
}

func TestRacingWakeKeepsProposedGenerationRunnable(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := t.Context()
		guard, err := store.(ControlStore).ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		gate, wakes := store.(IdleStore), store.(WakeStore)
		var supervisor interface {
			DesiredGeneration(context.Context) (string, error)
		}
		if r, ok := store.(*Redis); ok {
			supervisor = &RedisWakeIngress{store: r}
		} else {
			supervisor = store.(*Memory)
		}
		// Check the supervisor both with an empty queue under proposal and
		// while an independently accepted first call needs service.
		for i := range 8 {
			s, err := gate.ObserveIdle(ctx, guard)
			require.NoError(t, err)
			if i == 0 {
				ok, err := gate.ProposeIdle(ctx, guard, s, s.StoreTime.Add(time.Second))
				require.NoError(t, err)
				require.True(t, ok)
				generation, err := supervisor.DesiredGeneration(ctx)
				require.NoError(t, err)
				require.Equal(t, s.Generation, generation)
			}
			start := make(chan struct{})
			proposed := make(chan error, 1)
			go func() {
				<-start
				_, err := gate.ProposeIdle(ctx, guard, s, s.StoreTime.Add(time.Second))
				proposed <- err
			}()
			close(start)
			res, err := wakes.ReserveWake(ctx, WakeRequest{ID: "racing"}, 10*time.Second)
			require.NoError(t, err)
			require.NoError(t, <-proposed)
			now, err := gate.ObserveIdle(ctx, guard)
			require.NoError(t, err)
			require.False(t, now.Proposed)
			require.True(t, now.Busy)
			require.Greater(t, now.Sequence, s.Sequence)
			generation, err := supervisor.DesiredGeneration(ctx)
			require.NoError(t, err)
			require.Equal(t, res.Generation, generation)
			require.NoError(t, wakes.SettleWake(ctx, guard, res))
		}
	})
}
