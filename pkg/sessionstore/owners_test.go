package sessionstore

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fixtureOwner(name string) OwnerID { return OwnerID{Name: name, Instance: "test-instance"} }

func TestStoreLeases(t *testing.T) {
	forStores(t, func(t *testing.T, factory func(*testing.T) Store) {
		ctx := context.Background()
		a := fixtureOwner("w4001")
		b := fixtureOwner("w4002")
		m := factory(t)
		_, err := m.Get(ctx, "s")
		require.ErrorIs(t, err, ErrNotFound)
		first, err := m.Claim(WithCreateReservation(ctx, "placement"), "s", a, time.Second)
		require.NoError(t, err)
		_, err = m.Claim(ctx, "s", b, time.Second)
		require.ErrorIs(t, err, ErrLeaseHeld)
		renewed, err := m.Renew(ctx, first, 2*time.Second)
		require.NoError(t, err)
		require.Equal(t, first.Epoch, renewed.Epoch)
		require.True(t, renewed.ExpiresAt.After(first.ExpiresAt))
		leases, err := m.ListByWorker(ctx, a)
		require.NoError(t, err)
		require.Len(t, leases, 1)
		require.Equal(t, "placement", leases[0].CreateReservation)
		second, err := m.Transfer(ctx, first, b, time.Second)
		require.NoError(t, err)
		require.Greater(t, second.Epoch, first.Epoch)
		_, err = m.Renew(ctx, first, time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = m.Transfer(ctx, first, b, time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
		require.NoError(t, m.Release(ctx, first))
		current, err := m.Get(ctx, "s")
		require.NoError(t, err)
		require.Equal(t, second, current)
		owner, err := m.Owner(ctx, "s")
		require.NoError(t, err)
		require.Equal(t, b, owner)
		leases, err = m.ListByWorker(ctx, b)
		require.NoError(t, err)
		require.Equal(t, []Lease{second}, leases)
		require.Empty(t, leases[0].CreateReservation, "the reservation belongs to the original tenure")
		leases, err = m.ListByWorker(ctx, a)
		require.NoError(t, err)
		require.Empty(t, leases)
		third, err := m.Transfer(ctx, second, a, time.Second)
		require.NoError(t, err)
		require.NoError(t, m.Release(ctx, first), "stale lease with same address")
		require.NoError(t, m.Release(ctx, third))
		fourth, err := m.Claim(ctx, "s", a, time.Second)
		require.NoError(t, err)
		require.Greater(t, fourth.Epoch, third.Epoch, "epochs survive release")
		_, err = m.Claim(ctx, "", a, time.Second)
		require.Error(t, err)
		_, err = m.Claim(ctx, "bad", OwnerID{}, time.Second)
		require.Error(t, err)
		_, err = m.Renew(ctx, fourth, 0)
		require.Error(t, err)
	})
}

func TestConcurrentTransfersExactlyOneWins(t *testing.T) {
	forStores(t, func(t *testing.T, factory func(*testing.T) Store) {
		m := factory(t)
		ctx := context.Background()
		a := fixtureOwner("w1")
		b := fixtureOwner("w2")
		lease, err := m.Claim(ctx, "s", a, time.Minute)
		require.NoError(t, err)
		var wg sync.WaitGroup
		results := make(chan error, 20)
		for range 20 {
			wg.Go(func() {
				_, err := m.Transfer(ctx, lease, b, time.Minute)
				results <- err
			})
		}
		wg.Wait()
		close(results)
		wins := 0
		for err := range results {
			if err == nil {
				wins++
			} else {
				require.ErrorIs(t, err, ErrLeaseLost)
			}
		}
		require.Equal(t, 1, wins)
	})
}

func TestExpiredLeaseDoesNotTakeOver(t *testing.T) {
	forStores(t, func(t *testing.T, factory func(*testing.T) Store) {
		ctx := context.Background()
		m := factory(t)
		a := fixtureOwner("w1")
		b := fixtureOwner("w2")
		lease, err := m.Claim(ctx, "s", a, 50*time.Millisecond)
		require.NoError(t, err)
		time.Sleep(80 * time.Millisecond)
		_, err = m.Renew(ctx, lease, time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = m.Transfer(ctx, lease, b, time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = m.Claim(ctx, "s", b, time.Second)
		require.ErrorIs(t, err, ErrLeaseHeld)
		_, err = m.Owner(ctx, "s")
		require.ErrorIs(t, err, ErrNotFound)
	})
}

func TestGlobalEpochAndExpiredLeasePruning(t *testing.T) {
	forStores(t, func(t *testing.T, factory func(*testing.T) Store) {
		m := factory(t)
		ctx := context.Background()
		a := fixtureOwner("w1")
		first, err := m.Claim(ctx, "first", a, 50*time.Millisecond)
		require.NoError(t, err)
		second, err := m.Claim(ctx, "second", a, time.Minute)
		require.NoError(t, err)
		require.Greater(t, second.Epoch, first.Epoch, "one global epoch without session history")
		time.Sleep(80 * time.Millisecond)
		_, err = m.Get(ctx, "first")
		require.ErrorIs(t, err, ErrNotFound)
		if memory, ok := m.(*Memory); ok {
			require.Len(t, memory.leases, 1, "expired record pruned on lookup")
		}
		reclaimed, err := m.Claim(ctx, "first", a, time.Minute)
		require.NoError(t, err)
		require.Greater(t, reclaimed.Epoch, second.Epoch)
		_, err = m.Renew(ctx, first, time.Minute)
		require.ErrorIs(t, err, ErrLeaseLost)
		require.NoError(t, m.Release(ctx, first))
		current, err := m.Get(ctx, "first")
		require.NoError(t, err)
		require.Equal(t, reclaimed, current, "stale release cannot remove reclaimed lease")
		require.NoError(t, m.Release(ctx, reclaimed))
		require.NoError(t, m.Release(ctx, second))
		if memory, ok := m.(*Memory); ok {
			require.Empty(t, memory.leases)
		}
	})
}

func TestListPrunesExpiredLeases(t *testing.T) {
	forStores(t, func(t *testing.T, factory func(*testing.T) Store) {
		m := factory(t)
		ctx := context.Background()
		a := fixtureOwner("w1")
		b := fixtureOwner("w2")
		_, err := m.Claim(ctx, "expired", a, 50*time.Millisecond)
		require.NoError(t, err)
		live, err := m.Claim(ctx, "live", b, time.Minute)
		require.NoError(t, err)
		time.Sleep(80 * time.Millisecond)
		leases, err := m.ListByWorker(ctx, a)
		require.NoError(t, err)
		require.Empty(t, leases)
		if memory, ok := m.(*Memory); ok {
			require.Len(t, memory.leases, 1, "listing lazily removes expired records")
		}
		leases, err = m.ListByWorker(ctx, b)
		require.NoError(t, err)
		require.Equal(t, []Lease{live}, leases)
	})
}

func TestReincarnatedWorkerCannotRenewOrTransferPredecessor(t *testing.T) {
	forStores(t, func(t *testing.T, factory func(*testing.T) Store) {
		store := factory(t)
		old := OwnerID{Name: "worker", Instance: "before"}
		next := OwnerID{Name: "worker", Instance: "after"}
		lease, err := store.Claim(t.Context(), "call", old, time.Minute)
		require.NoError(t, err)
		wrong := lease
		wrong.Worker = next
		_, err = store.Renew(t.Context(), wrong, time.Minute)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = store.Transfer(t.Context(), wrong, old, time.Minute)
		require.ErrorIs(t, err, ErrLeaseLost)
		transferred, err := store.Transfer(t.Context(), lease, next, time.Minute)
		require.NoError(t, err)
		_, err = store.Renew(t.Context(), transferred, time.Minute)
		require.NoError(t, err)
	})
}

func TestRouteAuthorityFollowsControlLease(t *testing.T) {
	forStores(t, func(t *testing.T, factory func(*testing.T) Store) {
		store := factory(t).(interface {
			ControlStore
			CheckRouteAuthority(context.Context, uint64) error
		})
		ctx := t.Context()
		require.NoError(t, store.CheckRouteAuthority(ctx, 0))
		first, err := store.ClaimControl(ctx, "first", time.Second)
		require.NoError(t, err)
		require.NoError(t, store.CheckRouteAuthority(ctx, first.Epoch))
		require.ErrorIs(t, store.CheckRouteAuthority(ctx, 0), ErrLeaseLost)
		require.NoError(t, store.ReleaseControl(ctx, first))
		require.ErrorIs(t, store.CheckRouteAuthority(ctx, first.Epoch), ErrLeaseLost)
		require.ErrorIs(t, store.CheckRouteAuthority(ctx, 0), ErrLeaseLost)
		next, err := store.ClaimControl(ctx, "second", time.Second)
		require.NoError(t, err)
		require.NoError(t, store.CheckRouteAuthority(ctx, next.Epoch))
		require.ErrorIs(t, store.CheckRouteAuthority(ctx, first.Epoch), ErrLeaseLost)
	})
}
