package sessionstore

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Stop the first controller at each deployment commit boundary. A new term
// reads exactly the preceding committed state and fences every stale writer.
func TestMembershipAcrossControlTermBoundaries(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		steps := []string{"before dispatch reservation", "after reservation", "after promotion", "after transfer", "after retirement"}
		for stop, label := range steps {
			t.Run(label, func(t *testing.T) {
				store := newStore(t)
				journal := store.(CleanupJournal)
				members := store.(MembershipJournal)
				ctx := t.Context()
				guard, err := journal.ClaimControl(ctx, "original", 10*time.Second)
				require.NoError(t, err)
				key := "create:bound"
				one := Lease{SessionID: "id:with:colons", Worker: netip.MustParseAddrPort("127.0.0.1:10001"), Epoch: 1<<54 + 17}
				two := one
				two.Worker = netip.MustParseAddrPort("[::1]:10002")
				two.Epoch++
				body := json.RawMessage(`{"worker":"original"}`)
				target := "cleanup:observed:" + fmt.Sprint(two.Epoch) + ":" + two.SessionID
				if stop >= 1 {
					require.NoError(t, journal.PutControlRecord(WithMembershipReservation(ctx), guard, key, body))
				}
				if stop >= 2 {
					require.NoError(t, journal.PutControlRecord(WithMembershipAdmission(ctx, one), guard, key, nil))
				}
				if stop >= 3 {
					require.NoError(t, members.ReplaceLiveTenure(ctx, guard, one, two))
				}
				if stop >= 4 {
					require.NoError(t, journal.PutCleanupRecord(WithRetiredMembership(ctx, two, nil), guard, target, body))
				}
				require.NoError(t, journal.ReleaseControl(ctx, guard))
				newGuard, err := journal.ClaimControl(ctx, "successor", 10*time.Second)
				require.NoError(t, err)
				require.ErrorIs(t, members.ReplaceLiveTenure(ctx, guard, one, two), ErrLeaseLost)
				require.ErrorIs(t, journal.PutControlRecord(WithMembershipAdmission(ctx, one), guard, key, nil), ErrLeaseLost)
				require.ErrorIs(t, journal.PutCleanupRecord(WithRetiredMembership(ctx, two, nil), guard, target, body), ErrLeaseLost)
				rows, err := journal.ControlRecords(ctx, newGuard)
				require.NoError(t, err)
				require.Equal(t, stop == 1, rows[key] != nil)
				pending, err := members.HasPendingCreate(ctx, newGuard, key)
				require.NoError(t, err)
				require.Equal(t, stop == 1, pending)
				debts, err := journal.CleanupRecords(ctx, newGuard)
				require.NoError(t, err)
				require.Equal(t, stop == 4, debts[target] != nil)
				live, err := members.LiveTenures(ctx, newGuard)
				require.NoError(t, err)
				switch stop {
				case 2:
					require.Equal(t, []Lease{one}, live)
				case 3:
					require.Equal(t, []Lease{two}, live)
				default:
					require.Empty(t, live)
				}
				if stop == 4 {
					require.NoError(t, journal.PutControlRecord(WithMembershipAdmission(ctx, one), newGuard, key, nil))
					require.NoError(t, members.ReplaceLiveTenure(ctx, newGuard, one, two))
					live, err = members.LiveTenures(ctx, newGuard)
					require.NoError(t, err)
					require.Empty(t, live)
				}
			})
		}
	})
}

func TestLiveMembershipLimitRefusesBothDispatchScripts(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		store := newStore(t)
		ctx := t.Context()
		occupied := make(map[string]string, MaxLiveRecords)
		for i := range MaxLiveRecords {
			occupied[fmt.Sprintf("live:%d:active", i+1)] = "127.0.0.1:10001"
		}
		switch s := store.(type) {
		case *Memory:
			s.liveMembers = occupied
		case *Redis:
			require.NoError(t, s.client.HSet(ctx, s.liveKey(), occupied).Err())
		}
		j := store.(CleanupJournal)
		guard, err := j.ClaimControl(ctx, "control", 10*time.Second)
		require.NoError(t, err)
		req := WakeReservation{RequestID: "create:warm"}
		body := json.RawMessage(`{"worker":"a"}`)
		require.ErrorIs(t, j.PutControlRecord(WithMembershipReservation(ctx), guard, "create:oneshot", body), ErrControlLimit)
		require.ErrorIs(t, store.(WakeCreateStore).BeginWakeCreate(ctx, guard, req, "binding", body), ErrControlLimit)
		rows, err := j.ControlRecords(ctx, guard)
		require.NoError(t, err)
		require.Empty(t, rows)
		member := Lease{SessionID: "active", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:10001")}
		require.NoError(t, j.PutCleanupRecord(WithRetiredMembership(ctx, member, nil), guard, "cleanup:observed:1:active", body))
		require.NoError(t, j.PutControlRecord(WithMembershipReservation(ctx), guard, "create:oneshot", body))
		require.NoError(t, j.PutControlRecord(ctx, guard, "create:oneshot", nil))
		live, err := store.(MembershipJournal).LiveTenures(ctx, guard)
		require.NoError(t, err)
		require.Len(t, live, MaxLiveRecords-1)
		require.False(t, slices.Contains(live, member))
	})
}

// Discovery can return healthy calls alongside a corrupt index target.
// Expired-create settlement must never turn that partial read into absence.
func TestCreateRecoveryRequiresCompleteWorkerIndex(t *testing.T) {
	r := testRedis(t, RedisOptions{IndexGrace: 3 * time.Second})
	require.Equal(t, 3*time.Second, r.IndexGrace())
	ctx := t.Context()
	addr := netip.MustParseAddrPort("127.0.0.1:9")
	l, err := r.Claim(WithCreateReservation(ctx, "create:claimed"), "call", addr, time.Minute)
	require.NoError(t, err)
	r.maintenance.Wait()
	require.NoError(t, r.client.Set(ctx, r.keys(l.SessionID)[0], "unreadable", time.Minute).Err())
	leases, err := r.ListByWorker(ctx, addr)
	require.NoError(t, err)
	require.Empty(t, leases)
	_, err = r.CreateRecoveryClaims(ctx, addr)
	require.Error(t, err)
}
