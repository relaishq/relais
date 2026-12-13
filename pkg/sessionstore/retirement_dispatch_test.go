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
				_, _, err = s.(PublicCreateStore).CreateRecord(ctx, guard, req.ID, binding)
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
