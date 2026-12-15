package sessionstore

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A slot's stop fence clears only under the current control lease and
// generation, after a fresh process replaced every target at its socket.
func TestRelayRetirementClearsAfterRelaunch(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		control, idle, relays := s.(ControlStore), s.(IdleStore), s.(RelayIdleStore)
		fences, rejoin := s.(RelayRetirementStore), s.(RelayRejoin)
		guard, err := control.ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		obs, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err := idle.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
		require.NoError(t, err)
		require.True(t, ok)
		roster := RelayIdleRoster{RelayIdleProposal: RelayIdleProposal{Slot: "slot", Generation: obs.Generation, Sequence: obs.Sequence},
			Members: []string{"standby", "active"}, Forwarder: "active", Epoch: 7}
		require.NoError(t, relays.FreezeRelayIdle(ctx, guard, roster))
		for _, member := range roster.Members {
			r := RelayIdleReceipt{RelayIdleProposal: roster.RelayIdleProposal, Instance: member}
			if member == roster.Forwarder {
				r.Epoch = roster.Epoch
			}
			require.NoError(t, relays.PrepareRelayIdleStop(ctx, guard, r))
			require.NoError(t, s.(RelayIdleMember).RecordRelayIdleReceipt(ctx, r))
		}
		require.ErrorIs(t, rejoin.RecordRelayRejoin(ctx, "slot", obs.Generation, "standby", "fresh-standby"), ErrWakeConflict,
			"a member started under an open proposal cannot attest a relaunch")
		wakes := s.(WakeStore)
		res, err := wakes.ReserveWake(ctx, WakeRequest{ID: "incoming"}, time.Second)
		require.NoError(t, err)
		require.NoError(t, wakes.SettleWake(ctx, guard, res))
		gate, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.False(t, gate.Proposed)

		require.ErrorIs(t, rejoin.RecordRelayRejoin(ctx, "slot", "superseded", "standby", "fresh-standby"), ErrWakeConflict)
		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "slot", gate.Generation, "unrelated", "fresh"), "a non-target leaves no evidence")
		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "slot", gate.Generation, "standby", "fresh-standby"))
		partial := relayRetirement(t, fences, "slot")
		require.Equal(t, map[string]uint64{"standby": 0, "active": 7}, partial.Targets)
		require.Equal(t, map[string]string{"standby": "fresh-standby"}, partial.Rejoined)
		require.False(t, partial.Relaunched())
		require.ErrorIs(t, fences.ClearRelayRetirement(ctx, guard, gate, partial), ErrWakeConflict, "the forwarder has not relaunched")

		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "slot", gate.Generation, "active", "fresh-active"))
		fence := relayRetirement(t, fences, "slot")
		require.True(t, fence.Relaunched())
		stale := guard
		stale.Epoch++
		require.ErrorIs(t, fences.ClearRelayRetirement(ctx, stale, gate, fence), ErrLeaseLost)
		superseded := gate
		superseded.Generation = "superseded"
		require.ErrorIs(t, fences.ClearRelayRetirement(ctx, guard, superseded, fence), ErrWakeConflict, "a stale generation cannot clear the fence")
		proposed := gate
		proposed.Proposed = true
		require.ErrorIs(t, fences.ClearRelayRetirement(ctx, guard, proposed, fence), ErrWakeConflict)
		// A second relaunch of the same socket changes the evidence. A snapshot
		// taken before it cannot clear what control did not check.
		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "slot", gate.Generation, "standby", "third-standby"))
		require.ErrorIs(t, fences.ClearRelayRetirement(ctx, guard, gate, fence), ErrWakeConflict)
		fence = relayRetirement(t, fences, "slot")
		require.Equal(t, map[string]string{"standby": "third-standby", "active": "fresh-active"}, fence.Rejoined)
		fenced, err := s.(RetirementReadiness).DispatchFenced(ctx)
		require.NoError(t, err)
		require.True(t, fenced)

		require.NoError(t, fences.ClearRelayRetirement(ctx, guard, gate, fence))
		fenced, err = s.(RetirementReadiness).DispatchFenced(ctx)
		require.NoError(t, err)
		require.False(t, fenced)
		left, err := fences.RelayRetirements(ctx)
		require.NoError(t, err)
		require.Empty(t, left)
		// The reply and its readback can both be lost. The retry confirms absence.
		require.NoError(t, fences.ClearRelayRetirement(ctx, guard, gate, fence))
		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "slot", gate.Generation, "standby", "late"), "late evidence for a cleared slot is a no-op")
		left, err = fences.RelayRetirements(ctx)
		require.NoError(t, err)
		require.Empty(t, left)
		ok, err = idle.ProposeIdle(ctx, guard, gate, guard.ExpiresAt)
		require.NoError(t, err)
		require.True(t, ok, "the cleared deployment can propose idle again")
	})
}

func relayRetirement(t *testing.T, s RelayRetirementStore, slot string) RelayRetirement {
	t.Helper()
	all, err := s.RelayRetirements(t.Context())
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, slot, all[0].Slot)
	return all[0]
}

// After a clear, the next quiet period can propose again and freeze a roster of
// the fresh instances. The previous proposal's rows do not block it.
func TestRelayFreezeAfterClear(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		control, idle, relays := s.(ControlStore), s.(IdleStore), s.(RelayIdleStore)
		fences, rejoin := s.(RelayRetirementStore), s.(RelayRejoin)
		guard, err := control.ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		propose := func() IdleObservation {
			obs, err := idle.ObserveIdle(ctx, guard)
			require.NoError(t, err)
			ok, err := idle.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
			require.NoError(t, err)
			require.True(t, ok)
			return obs
		}
		obs := propose()
		roster := RelayIdleRoster{RelayIdleProposal: RelayIdleProposal{Slot: "slot", Generation: obs.Generation, Sequence: obs.Sequence},
			Members: []string{"active"}, Forwarder: "active", Epoch: 7}
		require.NoError(t, relays.FreezeRelayIdle(ctx, guard, roster))
		require.NoError(t, relays.PrepareRelayIdleStop(ctx, guard, RelayIdleReceipt{RelayIdleProposal: roster.RelayIdleProposal, Instance: "active", Epoch: 7}))
		wakes := s.(WakeStore)
		res, err := wakes.ReserveWake(ctx, WakeRequest{ID: "incoming"}, time.Second)
		require.NoError(t, err)
		require.NoError(t, wakes.SettleWake(ctx, guard, res))
		gate, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "slot", gate.Generation, "active", "fresh"))
		require.NoError(t, fences.ClearRelayRetirement(ctx, guard, gate, relayRetirement(t, fences, "slot")))

		obs = propose()
		next := RelayIdleRoster{RelayIdleProposal: RelayIdleProposal{Slot: "slot", Generation: obs.Generation, Sequence: obs.Sequence},
			Members: []string{"fresh"}, Forwarder: "fresh", Epoch: 9}
		stale := RelayIdleReceipt{RelayIdleProposal: next.RelayIdleProposal, Instance: "active", Epoch: 7}
		require.ErrorIs(t, relays.PrepareRelayIdleStop(ctx, guard, stale), ErrWakeConflict, "the previous roster is not frozen under this proposal")
		require.NoError(t, relays.FreezeRelayIdle(ctx, guard, next))
		require.NoError(t, relays.PrepareRelayIdleStop(ctx, guard, RelayIdleReceipt{RelayIdleProposal: next.RelayIdleProposal, Instance: "fresh", Epoch: 9}))
	})
}
