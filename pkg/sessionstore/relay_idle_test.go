package sessionstore

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelayIdleReceiptRequiresExactMemberAndProposal(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		guard, err := s.(ControlStore).ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		gate := s.(IdleStore)
		obs, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err := gate.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		p := RelayIdleProposal{Slot: "one", Generation: obs.Generation, Sequence: obs.Sequence}
		roster := RelayIdleRoster{RelayIdleProposal: p, Members: []string{"a", "b", "c"}, Forwarder: "a", Epoch: math.MaxUint64}
		a := RelayIdleReceipt{RelayIdleProposal: p, Instance: "a", Epoch: roster.Epoch}
		b := RelayIdleReceipt{RelayIdleProposal: p, Instance: "b"}
		c := b
		c.Instance = "c"
		coordinator := s.(RelayIdleStore)
		member := s.(RelayIdleMember)
		require.ErrorIs(t, member.RecordRelayIdleReceipt(ctx, b), ErrWakeConflict)
		stale := guard
		stale.Epoch++
		require.ErrorIs(t, coordinator.FreezeRelayIdle(ctx, stale, roster), ErrLeaseLost)
		require.NoError(t, coordinator.FreezeRelayIdle(ctx, guard, roster))
		changed := roster
		changed.Forwarder = "b"
		require.ErrorIs(t, coordinator.FreezeRelayIdle(ctx, guard, changed), ErrWakeConflict)
		changed = roster
		changed.Epoch--
		require.ErrorIs(t, coordinator.FreezeRelayIdle(ctx, guard, changed), ErrWakeConflict)
		shrunk := roster
		shrunk.Members = []string{"a", "b"}
		require.ErrorIs(t, coordinator.FreezeRelayIdle(ctx, guard, shrunk), ErrWakeConflict)
		roster.Members = []string{"c", "b", "a"}
		require.NoError(t, coordinator.FreezeRelayIdle(ctx, guard, roster))
		for _, change := range []func(*RelayIdleReceipt){
			func(r *RelayIdleReceipt) { r.Instance = "b" },
			func(r *RelayIdleReceipt) { r.Instance = "outside"; r.Epoch = 0 },
			func(r *RelayIdleReceipt) { r.Generation += "x" },
			func(r *RelayIdleReceipt) { r.Sequence++ },
			func(r *RelayIdleReceipt) { r.Epoch-- },
			func(r *RelayIdleReceipt) { r.Epoch = 0 },
			func(r *RelayIdleReceipt) { r.Slot = "other" },
		} {
			bad := a
			change(&bad)
			require.ErrorIs(t, member.CheckRelayIdleMember(ctx, bad), ErrWakeConflict)
			require.ErrorIs(t, member.RecordRelayIdleReceipt(ctx, bad), ErrWakeConflict)
		}
		for _, r := range []RelayIdleReceipt{b, b, a} {
			require.NoError(t, member.CheckRelayIdleMember(ctx, r))
			require.NoError(t, member.RecordRelayIdleReceipt(ctx, r))
		}
		require.ErrorIs(t, coordinator.CompleteRelayIdle(ctx, guard, roster), ErrWakeConflict)
		require.ErrorIs(t, coordinator.CompleteRelayIdle(ctx, guard, shrunk), ErrWakeConflict)
		require.NoError(t, member.RecordRelayIdleReceipt(ctx, c))
		require.ErrorIs(t, coordinator.CompleteRelayIdle(ctx, stale, roster), ErrLeaseLost)
		requireRelayReleaseMarker(t, s, p.Slot, false)
		require.NoError(t, coordinator.CompleteRelayIdle(ctx, guard, roster))
		require.NoError(t, coordinator.CompleteRelayIdle(ctx, guard, roster))
		requireRelayReleaseMarker(t, s, p.Slot, true)
		require.NoError(t, gate.WithdrawIdle(ctx, guard, obs))
		require.ErrorIs(t, member.RecordRelayIdleReceipt(ctx, b), ErrWakeConflict)
		require.ErrorIs(t, coordinator.CompleteRelayIdle(ctx, guard, roster), ErrWakeConflict)
		next, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err = gate.ProposeIdle(ctx, guard, next, next.StoreTime.Add(time.Second))
		require.NoError(t, err)
		require.False(t, ok, "a new proposal would overwrite the interrupted stop")
		roster.Sequence = next.Sequence
		require.ErrorIs(t, coordinator.FreezeRelayIdle(ctx, guard, roster), ErrWakeConflict)
		require.ErrorIs(t, coordinator.CompleteRelayIdle(ctx, guard, roster), ErrWakeConflict)
		require.ErrorIs(t, member.RecordRelayIdleReceipt(ctx, b), ErrWakeConflict)
	})
}

func TestRelayIdleRequiresProposalExactRosterAndCurrentControl(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		control, idle := s.(ControlStore), s.(IdleStore)
		coordinator, relay := s.(RelayIdleStore), s.(RelayIdleMember)
		guard, err := control.ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		obs, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.False(t, obs.Proposed)
		p := RelayIdleProposal{Slot: "one", Generation: obs.Generation, Sequence: obs.Sequence}
		roster := RelayIdleRoster{RelayIdleProposal: p, Forwarder: "a", Epoch: 7, Members: []string{"a"}}
		receipt := RelayIdleReceipt{RelayIdleProposal: p, Instance: "a", Epoch: 7}

		t.Run("observed only", func(t *testing.T) {
			assert.ErrorIs(t, coordinator.FreezeRelayIdle(ctx, guard, roster), ErrWakeConflict)
			assert.ErrorIs(t, relay.RecordRelayIdleReceipt(ctx, receipt), ErrWakeConflict)
		})
		ok, err := idle.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, coordinator.FreezeRelayIdle(ctx, guard, roster))
		require.NoError(t, relay.RecordRelayIdleReceipt(ctx, receipt))
		require.NoError(t, coordinator.CheckRelayIdleReceipts(ctx, guard, roster))

		t.Run("changed epoch after all receipts", func(t *testing.T) {
			changed := roster
			changed.Epoch++
			assert.ErrorIs(t, coordinator.CheckRelayIdleReceipts(ctx, guard, changed), ErrWakeConflict)
			assert.ErrorIs(t, coordinator.CompleteRelayIdle(ctx, guard, changed), ErrWakeConflict)
			requireRelayReleaseMarker(t, s, p.Slot, false)
		})
		t.Run("previous control tenure", func(t *testing.T) {
			require.NoError(t, control.ReleaseControl(ctx, guard))
			next, err := control.ClaimControl(ctx, guard.Holder, 30*time.Second)
			require.NoError(t, err)
			require.Greater(t, next.Epoch, guard.Epoch)
			require.ErrorIs(t, coordinator.CheckRelayIdleReceipts(ctx, guard, roster), ErrLeaseLost)
			require.NoError(t, coordinator.CheckRelayIdleReceipts(ctx, next, roster))
		})
	})
}

// Read the persisted bit independently of the coordinator operation.
func requireRelayReleaseMarker(t *testing.T, s Store, slot string, want bool) {
	t.Helper()
	switch store := s.(type) {
	case *Memory:
		store.mu.Lock()
		defer store.mu.Unlock()
		require.Equal(t, want, store.idleRelays[slot].released)
	case *Redis:
		raw, err := store.client.HGet(t.Context(), store.controlKey()+":idle-relays", "state:"+slot).Bytes()
		require.NoError(t, err)
		var state struct{ Released *bool }
		require.NoError(t, json.Unmarshal(raw, &state))
		require.NotNil(t, state.Released)
		require.Equal(t, want, *state.Released)
	default:
		t.Fatalf("missing release marker assertion for %T", s)
	}
}

func TestRelayIdleRosterBoundsAndConcurrentReceipts(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		guard, err := s.(ControlStore).ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		idle := s.(IdleStore)
		obs, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err := idle.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		store := s.(RelayIdleStore)
		roster := RelayIdleRoster{RelayIdleProposal: RelayIdleProposal{Slot: "0", Generation: obs.Generation, Sequence: obs.Sequence}, Forwarder: "0", Epoch: 7}
		for i := range maxIdleRelayMembers {
			roster.Members = append(roster.Members, strconv.Itoa(i))
		}
		invalid := roster
		invalid.Members = append([]string{"extra"}, roster.Members...)
		require.ErrorIs(t, store.FreezeRelayIdle(ctx, guard, invalid), ErrWakeConflict)
		invalid.Members = []string{"0", "0"}
		require.ErrorIs(t, store.FreezeRelayIdle(ctx, guard, invalid), ErrWakeConflict)
		invalid.Members = []string{"0", strings.Repeat("x", maxControlKeyBytes+1)}
		require.ErrorIs(t, store.FreezeRelayIdle(ctx, guard, invalid), ErrWakeConflict)
		require.NoError(t, store.FreezeRelayIdle(ctx, guard, roster))
		results := make(chan error, len(roster.Members))
		for _, id := range roster.Members {
			go func() {
				receipt := RelayIdleReceipt{RelayIdleProposal: roster.RelayIdleProposal, Instance: id}
				if id == roster.Forwarder {
					receipt.Epoch = roster.Epoch
				}
				results <- s.(RelayIdleMember).RecordRelayIdleReceipt(ctx, receipt)
			}()
		}
		for range roster.Members {
			require.NoError(t, <-results)
		}
		require.NoError(t, store.CheckRelayIdleReceipts(ctx, guard, roster))
		roster.Members = []string{roster.Forwarder}
		for i := 1; i < maxIdleRelaySlots; i++ {
			roster.Slot = strconv.Itoa(i)
			require.NoError(t, store.FreezeRelayIdle(ctx, guard, roster))
		}
		roster.Slot = "extra"
		require.ErrorIs(t, store.FreezeRelayIdle(ctx, guard, roster), ErrControlLimit)
		require.NoError(t, idle.WithdrawIdle(ctx, guard, obs))
		next, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err = idle.ProposeIdle(ctx, guard, next, next.StoreTime.Add(time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		roster.Sequence = next.Sequence
		require.NoError(t, store.FreezeRelayIdle(ctx, guard, roster))
	})
}
