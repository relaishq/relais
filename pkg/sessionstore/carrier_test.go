package sessionstore

import (
	"net/netip"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redistestcluster"
	"github.com/stretchr/testify/require"
)

func TestCarrierClaimAndUpdatesFenceControlAndAllocation(t *testing.T) {
	forStores(t, func(t *testing.T, factory func(*testing.T) Store) {
		s := factory(t)
		cs := s.(CarrierStore)
		controls := s.(ControlStore)
		assigns := s.(RelayConfirmations)
		ctx := t.Context()
		id := "cold{slot}"
		owner := OwnerID{"function", "dial-out:instance"}
		a := CarrierAllocation{Nonce: "allocation", Public: netip.MustParseAddrPort("192.0.2.8:12000"), Private: netip.MustParseAddrPort("127.0.0.1:24000"), SlotEpoch: 1}
		var hook *keyDeclarationHook
		if r, ok := s.(*Redis); ok {
			hook = &keyDeclarationHook{}
			r.client.AddHook(redisFaultHook{hook})
		}
		first, err := controls.ClaimControl(ctx, "first", 30*time.Second)
		require.NoError(t, err)
		require.NoError(t, controls.ReleaseControl(ctx, first))
		guard, err := controls.ClaimControl(ctx, "next", 30*time.Second)
		require.NoError(t, err)
		_, err = cs.ClaimCarrier(ctx, first, id, owner, time.Minute, a)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = s.Get(ctx, id)
		require.ErrorIs(t, err, ErrNotFound)
		_, _, err = cs.Carrier(ctx, id)
		require.ErrorIs(t, err, ErrNotFound)
		l, err := cs.ClaimCarrier(WithCreateReservation(ctx, "key"), guard, id, owner, time.Minute, a)
		require.NoError(t, err)
		at, mode, err := assigns.RelayConfirmation(ctx, id)
		require.NoError(t, err)
		require.Equal(t, RelayConfirmDecode, mode.Mode)
		rec, initial, err := cs.Carrier(ctx, id)
		require.NoError(t, err)
		require.Equal(t, at, initial)
		require.Equal(t, initialCarrier(id, owner, l.Epoch, a), rec)
		require.Equal(t, rec.Slot, at.Slot)
		if r, ok := s.(*Redis); ok {
			keys := r.keys(id)
			redistestcluster.SameSlot(t, keys[0], keys[5])
			require.True(t, r.client.HExists(ctx, keys[5], "carrier").Val())
			hook.mu.Lock()
			calls := append([]declaredScriptCall(nil), hook.calls...)
			hook.mu.Unlock()
			var claims int
			for _, cmd := range calls {
				if cmd.op == "claim" && (cmd.script == sessionLua || cmd.script == sessionScript.Hash()) {
					require.Equal(t, append(r.lifecycleKeys(id), r.controlKey()), cmd.keys)
					claims++
				}
			}
			require.Positive(t, claims, "KEYS[#KEYS] is the control lease and is excluded from component cleanup")
		}
		pending := at
		pending.Pending = "r1"
		attempt := rec
		attempt.Generation = 1
		attempt.PreSwitchBy = 11000
		attempt.OuterBy = 13000
		require.ErrorIs(t, cs.CASCarrier(ctx, first, at, pending, rec, attempt), ErrLeaseLost)
		require.NoError(t, cs.CASCarrier(ctx, guard, at, pending, rec, attempt))
		committed := RelayAssignment{Slot: "r1", Generation: 1}
		require.NoError(t, assigns.CommitRelay(ctx, l, pending, committed))
		release := attempt
		release.Release = CarrierReleasing
		release.ReleaseAfter = 12000
		_, proof, err := assigns.RelayConfirmation(ctx, id)
		require.NoError(t, err)
		invalid := proof
		invalid.Commit.Retired++
		require.ErrorIs(t, cs.CASCarrier(WithCarrierConfirmation(ctx, invalid), guard, committed, committed, attempt, release), ErrRelayConflict)
		require.NoError(t, cs.CASCarrier(WithCarrierConfirmation(ctx, proof), guard, committed, committed, attempt, release))
		_, err = s.Transfer(ctx, l, OwnerID{"other", "instance"}, time.Minute)
		require.ErrorIs(t, err, ErrRelayTransition)
		rollback := committed
		rollback.Pending = rec.Slot
		reused := release
		reused.Release = CarrierActive
		reused.Generation = 2
		reused.ReleaseAfter = 0
		require.NoError(t, cs.CASCarrier(ctx, guard, committed, rollback, release, reused))
		current := RelayAssignment{Slot: rec.Slot, Generation: 2}
		require.NoError(t, assigns.CommitRelay(ctx, l, rollback, current))
		ack := release
		ack.Release = CarrierReleased
		require.ErrorIs(t, cs.CASCarrier(ctx, guard, committed, committed, release, ack), ErrRelayConflict)
		require.NoError(t, s.Release(ctx, l))
		ended := reused
		ended.Release = CarrierReleased
		ended.End = ColdPathUnreachable
		require.ErrorIs(t, cs.CASCarrier(ctx, first, current, current, reused, ended), ErrLeaseLost)
		require.NoError(t, cs.CASCarrier(ctx, guard, current, current, reused, ended))
		got, actual, err := cs.Carrier(ctx, id)
		require.NoError(t, err)
		require.Equal(t, ended, got)
		require.Equal(t, current, actual)
	})
}

func TestRedisClusterRefusesCarrierClaim(t *testing.T) {
	r := &Redis{client: &redis.ClusterClient{}}
	require.False(t, r.SupportsCarriers())
	_, err := r.ClaimCarrier(t.Context(), ControlLease{}, "call", OwnerID{}, time.Minute, CarrierAllocation{})
	require.ErrorIs(t, err, ErrCarrierUnsupported)
	require.ErrorContains(t, err, "Redis Cluster is unsupported")
}
