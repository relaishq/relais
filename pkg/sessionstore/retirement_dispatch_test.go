package sessionstore

import (
	"encoding/hex"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Exercise the same journal operations used just before the worker command.
// The forwarder's join is durable, but the relay lease has not been released.
func TestRetirementFenceCoversEveryCreatePath(t *testing.T) {
	for _, path := range []string{"warm-public", "keyed", "cold"} {
		t.Run(path, func(t *testing.T) {
			forComponentStores(t, func(t *testing.T, s Store) {
				ctx := t.Context()
				control, idle := s.(ControlStore), s.(IdleStore)
				guard, err := control.ClaimControl(ctx, "control", 30*time.Second)
				require.NoError(t, err)
				obs, err := idle.ObserveIdle(ctx, guard)
				require.NoError(t, err)
				ok, err := idle.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
				require.NoError(t, err)
				require.True(t, ok)
				obs, err = idle.ObserveIdle(ctx, guard)
				require.NoError(t, err)
				record := json.RawMessage(`{"target":{"instance":"worker-1"},"confirmed":true}`)
				require.NoError(t, s.(WorkerIdleStore).SwapWorkerIdle(ctx, guard, obs, "worker", nil, record))
				roster := RelayIdleRoster{
					RelayIdleProposal: RelayIdleProposal{Slot: "one", Generation: obs.Generation, Sequence: obs.Sequence},
					Members:           []string{"standby", "active"}, Forwarder: "active", Epoch: 7,
				}
				coordinator := s.(RelayIdleStore)
				require.NoError(t, coordinator.FreezeRelayIdle(ctx, guard, roster))
				for _, member := range roster.Members {
					r := RelayIdleReceipt{RelayIdleProposal: roster.RelayIdleProposal, Instance: member}
					if member == roster.Forwarder {
						r.Epoch = roster.Epoch
					}
					require.NoError(t, coordinator.PrepareRelayIdleStop(ctx, guard, r))
					require.NoError(t, s.(RelayIdleMember).RecordRelayIdleReceipt(ctx, r))
				}
				require.NoError(t, coordinator.CheckRelayIdleReceipts(ctx, guard, roster))
				requireRelayReleaseMarker(t, s, roster.Slot, false)
				req := WakeRequest{ID: "create:incoming"}
				res := WakeReservation{RequestID: req.ID}
				wakes := s.(WakeCreateStore)
				row := json.RawMessage(`{"worker":"worker"}`)
				if path == "cold" {
					res, err = wakes.ReserveWake(ctx, req, 10*time.Second)
					require.NoError(t, err)
					require.Equal(t, obs.Generation, res.Generation)
				}
				binding := hex.EncodeToString(req.Digest[:])
				_, _, err = s.(PublicCreateStore).CreateRecord(ctx, guard, req.ID, binding, false)
				require.ErrorIs(t, err, ErrDispatchFenced)
				if path == "keyed" {
					err = control.PutControlRecord(WithMembershipReservation(ctx), guard, req.ID, row)
				} else {
					err = wakes.BeginWakeCreate(ctx, guard, res, binding, row)
				}
				require.ErrorIs(t, err, ErrDispatchFenced)
				queue := s.(PublicCreateStore).QueueRetirementWake
				staleGuard := guard
				staleGuard.Epoch++
				require.ErrorIs(t, queue(ctx, staleGuard, req, res, time.Second), ErrLeaseLost)
				wrong := res
				wrong.Generation = obs.Generation
				wrong.Attempt = "stale-attempt"
				require.ErrorIs(t, queue(ctx, guard, req, wrong, time.Second), ErrWakeExpired)
				require.NoError(t, queue(ctx, guard, req, res, 10*time.Second))
				rows, err := wakes.PendingWakes(ctx, guard)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				if path == "cold" {
					require.Equal(t, res, rows[0])
				}
				res = rows[0]
				_, err = wakes.MarkWakeDispatched(ctx, guard, res)
				require.ErrorIs(t, err, ErrDispatchFenced)
				pending, err := s.(MembershipJournal).HasPendingCreate(ctx, guard, req.ID)
				require.NoError(t, err)
				require.False(t, pending)
				current, err := idle.ObserveIdle(ctx, guard)
				require.NoError(t, err)
				require.Equal(t, obs.Generation, current.Generation)
				require.False(t, current.Proposed)
				require.ErrorIs(t, coordinator.CompleteRelayIdle(ctx, guard, roster), ErrWakeConflict)
			})
		})
	}
}

func TestRetirementRetainsOnlyAddressedRelayStops(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		control, idle, relays := s.(ControlStore), s.(IdleStore), s.(RelayIdleStore)
		guard, err := control.ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		obs, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err := idle.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
		require.NoError(t, err)
		require.True(t, ok)
		roster := RelayIdleRoster{RelayIdleProposal: RelayIdleProposal{Slot: "slot", Generation: obs.Generation, Sequence: obs.Sequence},
			Members: []string{"forwarder", "observer", "other"}, Forwarder: "forwarder", Epoch: 7}
		require.NoError(t, relays.FreezeRelayIdle(ctx, guard, roster))
		stop := RelayIdleReceipt{RelayIdleProposal: roster.RelayIdleProposal, Instance: "observer"}
		stale := guard
		stale.Epoch++
		require.ErrorIs(t, relays.PrepareRelayIdleStop(ctx, stale, stop), ErrLeaseLost)
		wrong := stop
		wrong.Instance = "forwarder"
		require.ErrorIs(t, relays.PrepareRelayIdleStop(ctx, guard, wrong), ErrWakeConflict)
		for range 2 {
			require.NoError(t, relays.PrepareRelayIdleStop(ctx, guard, stop))
		}
		// The write reached the store. Neither a local reply nor a joined
		// receipt ever arrived. Release the caller and turn control over.
		wakes := s.(WakeStore)
		res, err := wakes.ReserveWake(ctx, WakeRequest{ID: "incoming"}, time.Second)
		require.NoError(t, err)
		require.NoError(t, wakes.SettleWake(ctx, guard, res))
		require.NoError(t, control.ReleaseControl(ctx, guard))
		next, err := control.ClaimControl(ctx, "successor", 30*time.Second)
		require.NoError(t, err)
		current, err := idle.ObserveIdle(ctx, next)
		require.NoError(t, err)
		require.False(t, current.Busy)
		ok, err = idle.ProposeIdle(ctx, next, current, next.ExpiresAt)
		require.NoError(t, err)
		require.False(t, ok)
		switch store := s.(type) {
		case *Memory:
			require.Equal(t, map[RelayIdleReceipt]bool{stop: true}, store.retiringRelays)
			require.Empty(t, store.idleRelays[roster.Slot].joined)
		case *Redis:
			fields, err := store.client.HGetAll(ctx, store.retirementKey()).Result()
			require.NoError(t, err)
			require.Len(t, fields, 1)
			require.JSONEq(t, `{"observer":"0"}`, fields["relay:"+roster.Slot])
			header, err := store.client.HMGet(ctx, store.controlKey()+":idle-relays", "generation", "sequence").Result()
			require.NoError(t, err)
			require.Equal(t, []any{obs.Generation, strconv.FormatUint(obs.Sequence, 10)}, header)
		}
	})
}

// The stopped worker and relay keep their markers after a withdrawal and after
// the commit. A cold carrier uses neither, so only its create passes them.
func TestCarrierCreatePassesRetirement(t *testing.T) {
	const carrierRow, ordinaryRow = `{"carrier":true,"worker":"fn"}`, `{"worker":"w"}`
	req := WakeRequest{ID: "create:cold"}
	binding := hex.EncodeToString(req.Digest[:])
	reserve := func(t *testing.T, s Store) WakeReservation {
		t.Helper()
		res, err := s.(WakeStore).ReserveWake(t.Context(), req, 10*time.Second)
		require.NoError(t, err)
		return res
	}
	t.Run("create first", func(t *testing.T) {
		forComponentStores(t, func(t *testing.T, s Store) {
			ctx := t.Context()
			f := newIdleCommitFixture(t, s)
			creates, gate := s.(PublicCreateStore), s.(IdleStore)
			res := reserve(t, s)
			require.Equal(t, f.obs.Generation, res.Generation)
			require.False(t, f.try(t), "the reservation withdraws the proposal")
			row, wake, err := creates.CreateRecord(ctx, f.guard, req.ID, binding, true)
			require.NoError(t, err)
			require.Empty(t, row)
			require.Equal(t, &res, wake)
			require.NoError(t, creates.BeginWakeCreate(ctx, f.guard, res, binding, json.RawMessage(carrierRow)))
			require.False(t, f.try(t))
			obs, err := gate.ObserveIdle(ctx, f.guard)
			require.NoError(t, err)
			require.True(t, obs.Busy)
			require.False(t, obs.Proposed)
			// The markers of the withdrawn stop still refuse the next proposal.
			require.NoError(t, creates.FinishWakeCreate(ctx, f.guard, res, json.RawMessage(carrierRow)))
			obs, err = gate.ObserveIdle(ctx, f.guard)
			require.NoError(t, err)
			require.False(t, obs.Busy)
			ok, err := gate.ProposeIdle(ctx, f.guard, obs, f.guard.ExpiresAt)
			require.NoError(t, err)
			require.False(t, ok)
		})
	})
	t.Run("commit first", func(t *testing.T) {
		forComponentStores(t, func(t *testing.T, s Store) {
			ctx := t.Context()
			stale, err := s.(WakeStore).ReserveWake(ctx, req, time.Millisecond)
			require.NoError(t, err)
			time.Sleep(10 * time.Millisecond)
			f := newIdleCommitFixture(t, s)
			require.Equal(t, f.obs.Generation, stale.Generation)
			creates := s.(PublicCreateStore)
			begin := func(guard ControlLease, res WakeReservation) error {
				return creates.BeginWakeCreate(ctx, guard, res, binding, json.RawMessage(carrierRow))
			}
			_, _, err = creates.CreateRecord(ctx, f.guard, req.ID, binding, true)
			require.ErrorIs(t, err, ErrDispatchFenced, "an expired reservation is no cold admission")
			require.ErrorIs(t, begin(f.guard, stale), ErrWakeExpired)
			require.True(t, f.try(t), "a refused create leaves the proposal open")
			require.ErrorIs(t, begin(f.guard, stale), ErrLeaseLost)
			next, err := s.(ControlStore).ClaimControl(ctx, "next", 5*time.Second)
			require.NoError(t, err)
			require.ErrorIs(t, begin(next, stale), ErrWakeExpired)
			res := reserve(t, s)
			require.NotEqual(t, stale.Generation, res.Generation)
			require.ErrorIs(t, begin(next, stale), ErrWakeExpired, "the retired generation cannot use the new reservation")
			require.NoError(t, begin(next, res))
		})
	})
	t.Run("ordinary", func(t *testing.T) {
		forComponentStores(t, func(t *testing.T, s Store) {
			ctx := t.Context()
			f := newIdleCommitFixture(t, s)
			creates := s.(PublicCreateStore)
			_, _, err := creates.CreateRecord(ctx, f.guard, req.ID, binding, true)
			require.ErrorIs(t, err, ErrDispatchFenced, "a warm create has no cold reservation")
			err = creates.BeginWakeCreate(ctx, f.guard, WakeReservation{RequestID: req.ID}, binding, json.RawMessage(carrierRow))
			require.ErrorIs(t, err, ErrDispatchFenced)
			res := reserve(t, s)
			_, _, err = creates.CreateRecord(ctx, f.guard, req.ID, binding, false)
			require.ErrorIs(t, err, ErrDispatchFenced)
			for _, row := range []string{ordinaryRow, `{"carrier":true,"worker":"w"}`} {
				require.ErrorIs(t, creates.BeginWakeCreate(ctx, f.guard, res, binding, json.RawMessage(row)), ErrDispatchFenced, row)
			}
			pending, err := s.(MembershipJournal).HasPendingCreate(ctx, f.guard, req.ID)
			require.NoError(t, err)
			require.False(t, pending)
		})
	})
}
