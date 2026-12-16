package sessionstore

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/processidentity"

	"github.com/stretchr/testify/require"
)

func relayProcess(owner string) RelayProcess {
	return RelayProcess{Owner: owner, PID: 42, Start: "kernel-start", Host: "test-host", Namespace: "test-namespace", Executable: "test-executable"}
}

func TestExpiredUnknownRelayClaimAtomicBoundaries(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		old, candidate := relayProcess("unknown"), relayProcess("candidate")
		old.Host = processidentity.UnknownHost
		l, err := s.ClaimRelay(ctx, "unknown", old, time.Second)
		require.NoError(t, err)
		l, err = s.ActivateRelay(ctx, l)
		require.NoError(t, err)
		_, err = s.ClaimExpiredUnknownRelay(ctx, l, candidate, time.Second)
		require.ErrorIs(t, err, ErrLeaseHeld, "unknown-host restart cannot bypass expiry")
		_, err = s.RenewRelay(ctx, l, time.Millisecond)
		require.NoError(t, err)
		time.Sleep(3 * time.Millisecond)
		l, err = s.GetRelay(ctx, l.Key)
		require.NoError(t, err)
		require.True(t, l.Expired)
		_, err = s.ClaimRelay(ctx, l.Key, candidate, time.Second)
		require.ErrorIs(t, err, processidentity.ErrForeignScope)
		_, err = s.ClaimDeadRelay(ctx, l, candidate, time.Second)
		require.ErrorIs(t, err, processidentity.ErrForeignScope)
		for _, field := range []string{"holder", "forwarder", "previous", "epoch"} {
			changed := l
			switch field {
			case "holder":
				changed.Holder.Start += "changed"
			case "forwarder":
				changed.Forwarder.Start += "changed"
			case "previous":
				changed.PreviousHolder = old
			case "epoch":
				changed.Epoch++
			}
			_, err = s.ClaimExpiredUnknownRelay(ctx, changed, candidate, time.Second)
			require.ErrorIs(t, err, ErrLeaseLost, field)
		}
		// The store clock must reject a stale expired read after renewal.
		_, err = s.RenewRelay(ctx, l, time.Second)
		require.NoError(t, err)
		_, err = s.ClaimExpiredUnknownRelay(ctx, l, candidate, time.Second)
		require.ErrorIs(t, err, ErrLeaseHeld)
		_, err = s.RenewRelay(ctx, l, time.Millisecond)
		require.NoError(t, err)
		time.Sleep(3 * time.Millisecond)
		next, err := s.ClaimExpiredUnknownRelay(ctx, l, candidate, time.Second)
		require.NoError(t, err)
		require.Equal(t, l.Epoch+1, next.Epoch)
		require.Equal(t, candidate, next.Holder)
		require.Equal(t, old, next.Forwarder)
		settled, err := s.ClaimExpiredUnknownRelay(ctx, next, candidate, time.Second)
		require.NoError(t, err)
		require.Equal(t, next.Epoch, settled.Epoch)
		_, err = s.ClaimExpiredUnknownRelay(ctx, next, relayProcess("other"), time.Second)
		require.ErrorIs(t, err, ErrLeaseHeld, "a different replacement must still wait for expiry")
		next, err = s.ActivateRelay(ctx, next)
		require.NoError(t, err)
		_, err = s.RenewRelay(ctx, next, time.Millisecond)
		require.NoError(t, err)
		time.Sleep(3 * time.Millisecond)
		_, err = s.ClaimExpiredUnknownRelay(ctx, next, relayProcess("other"), time.Second)
		require.ErrorIs(t, err, processidentity.ErrForeignScope, "known-host records cannot use this exception")
	})
}

func TestUnknownRestartDoesNotAllowForeignForwarder(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		foreign := relayProcess("foreign-forwarder")
		foreign.Host = "another-host"
		l, err := s.ClaimRelay(ctx, "unknown", foreign, time.Second)
		require.NoError(t, err)
		l, err = s.ActivateRelay(ctx, l)
		require.NoError(t, err)
		unknown := relayProcess("unknown")
		unknown.Host = processidentity.UnknownHost
		l, err = s.TransferRelay(ctx, l, unknown, time.Millisecond)
		require.NoError(t, err)
		time.Sleep(3 * time.Millisecond)
		_, err = s.ClaimExpiredUnknownRelay(ctx, l, relayProcess("candidate"), time.Second)
		require.ErrorIs(t, err, processidentity.ErrForeignScope)
		current, err := s.GetRelay(ctx, l.Key)
		require.NoError(t, err)
		require.Equal(t, l.Holder, current.Holder)
		require.Equal(t, l.Epoch, current.Epoch)
	})
}

func TestUnknownEvidenceSurvivesInterruptedKnownClaim(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		for _, forwarder := range []bool{false, true} {
			t.Run(fmt.Sprintf("forwarder=%t", forwarder), func(t *testing.T) {
				s := newStore(t).(RelayLeases)
				ctx := context.Background()
				unknown := relayProcess("A")
				unknown.Host = processidentity.UnknownHost
				l, err := s.ClaimRelay(ctx, "trap", unknown, time.Second)
				require.NoError(t, err)
				if forwarder {
					l, err = s.ActivateRelay(ctx, l)
					require.NoError(t, err)
				}
				_, err = s.RenewRelay(ctx, l, time.Millisecond)
				require.NoError(t, err)
				time.Sleep(3 * time.Millisecond)
				pending, err := s.ClaimExpiredUnknownRelay(ctx, l, relayProcess("K"), time.Second)
				require.NoError(t, err)
				require.Equal(t, unknown, pending.PreviousHolder)
				_, err = s.ClaimExpiredUnknownRelay(ctx, pending, relayProcess("replacement"), time.Second)
				require.ErrorIs(t, err, ErrLeaseHeld)
				_, err = s.RenewRelay(ctx, pending, time.Millisecond)
				require.NoError(t, err)
				time.Sleep(3 * time.Millisecond)
				for _, field := range []string{"host", "namespace"} {
					foreign := relayProcess("foreign")
					if field == "host" {
						foreign.Host = "foreign"
					} else {
						foreign.Namespace = "foreign"
					}
					_, err = s.ClaimExpiredUnknownRelay(ctx, pending, foreign, time.Second)
					require.ErrorIs(t, err, processidentity.ErrForeignScope)
				}
				next, err := s.ClaimExpiredUnknownRelay(ctx, pending, relayProcess("replacement"), time.Second)
				require.NoError(t, err)
				require.Equal(t, pending.Epoch+1, next.Epoch)
				require.Equal(t, pending.Holder, next.PreviousHolder)
				require.Equal(t, pending.Forwarder, next.Forwarder)
			})
		}
	})
}

func TestRelayClaimRejectsForeignScopeAtomically(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		for _, field := range []string{"host", "namespace", "forwarder"} {
			t.Run(field, func(t *testing.T) {
				old := relayProcess("old")
				if field == "namespace" {
					old.Namespace = "foreign-namespace"
				} else {
					old.Host = "foreign-host"
				}
				l, err := s.ClaimRelay(ctx, field, old, time.Second)
				require.NoError(t, err)
				if field == "forwarder" {
					l, err = s.ActivateRelay(ctx, l)
					require.NoError(t, err)
					l, err = s.TransferRelay(ctx, l, relayProcess("pending"), time.Millisecond)
					require.NoError(t, err)
				} else {
					l, err = s.RenewRelay(ctx, l, time.Millisecond)
					require.NoError(t, err)
				}
				time.Sleep(3 * time.Millisecond)
				_, err = s.ClaimRelay(ctx, field, relayProcess("candidate"), time.Second)
				require.ErrorIs(t, err, processidentity.ErrForeignScope, "ordinary claim must check the record inside its transaction")
				_, err = s.ClaimDeadRelay(ctx, l, relayProcess("candidate"), time.Second)
				require.ErrorIs(t, err, processidentity.ErrForeignScope)
				current, err := s.GetRelay(ctx, field)
				require.NoError(t, err)
				require.Equal(t, l.Epoch, current.Epoch)
				require.Equal(t, l.Holder, current.Holder)
			})
		}
	})
}
func TestRelayClaimSameMachinePreviousBootDifferentNamespace(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		old, candidate := relayProcess("old"), relayProcess("candidate")
		old.Start = "12345678-1234-1234-1234-123456789abc:42"
		candidate.Start = "87654321-1234-1234-1234-123456789abc:42"
		candidate.Namespace = "new-boot-namespace"
		l, err := s.ClaimRelay(context.Background(), "one", old, time.Second)
		require.NoError(t, err)
		futureBoot := candidate.Start
		candidate.Start = strings.ToUpper(old.Start)
		_, err = s.ClaimDeadRelay(context.Background(), l, candidate, time.Second)
		require.ErrorIs(t, err, processidentity.ErrForeignScope, "case alone does not prove a different boot")
		candidate.Start = futureBoot
		next, err := s.ClaimDeadRelay(context.Background(), l, candidate, time.Second)
		require.NoError(t, err)
		require.Greater(t, next.Epoch, l.Epoch)
	})
}
func TestRelayLeaseLifecycle(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		ttl := 50 * time.Millisecond
		a, err := s.ClaimRelay(ctx, "public", relayProcess("a"), ttl)
		require.NoError(t, err)
		same, err := s.ClaimRelay(ctx, "public", a.Holder, ttl)
		require.NoError(t, err)
		require.Equal(t, a.Epoch, same.Epoch)
		_, err = s.ClaimRelay(ctx, "public", relayProcess("b"), ttl)
		require.ErrorIs(t, err, ErrLeaseHeld)
		a, err = s.ActivateRelay(ctx, a)
		require.NoError(t, err)
		require.Equal(t, a.Holder, a.Forwarder)
		time.Sleep(ttl + 10*time.Millisecond)
		// Expiry does not erase the process identity or by itself stop forwarding.
		expired, err := s.GetRelay(ctx, "public")
		require.NoError(t, err)
		require.Equal(t, a.Forwarder, expired.Forwarder)
		a, err = s.RenewRelay(ctx, a, ttl)
		require.NoError(t, err)
		time.Sleep(ttl + 10*time.Millisecond)
		b, err := s.ClaimRelay(ctx, "public", relayProcess("b"), ttl)
		require.NoError(t, err)
		require.Greater(t, b.Epoch, a.Epoch)
		require.Equal(t, a.Holder, b.PreviousHolder)
		require.Equal(t, a.Holder, b.Forwarder)
		_, err = s.RenewRelay(ctx, a, ttl)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = s.ActivateRelay(ctx, a)
		require.ErrorIs(t, err, ErrLeaseLost)
		// A claimant crashes before fencing: a later claimant must still fence A.
		time.Sleep(ttl + 10*time.Millisecond)
		c, err := s.ClaimRelay(ctx, "public", relayProcess("c"), ttl)
		require.NoError(t, err)
		require.Equal(t, a.Holder, c.Forwarder)
		require.Equal(t, b.Holder, c.PreviousHolder)
		c, err = s.ActivateRelay(ctx, c)
		require.NoError(t, err)
		require.Equal(t, c.Holder, c.Forwarder)
		require.Empty(t, c.PreviousHolder.Owner)
		d, err := s.TransferRelay(ctx, c, relayProcess("d"), time.Second)
		require.NoError(t, err)
		require.Greater(t, d.Epoch, c.Epoch)
		require.Equal(t, c.Holder, d.Forwarder)
		_, err = s.TransferRelay(ctx, c, relayProcess("e"), ttl)
		require.ErrorIs(t, err, ErrLeaseLost)
	})
}
func TestRelayLeaseConcurrentClaims(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		var winners atomic.Int64
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				p := relayProcess(string(rune('a' + i)))
				_, err := s.ClaimRelay(context.Background(), "one", p, time.Second)
				if err == nil {
					winners.Add(1)
				} else {
					require.ErrorIs(t, err, ErrLeaseHeld)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, winners.Load())
	})
}
func TestRelayLeaseExpiredActivationAndTransfer(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		a, err := s.ClaimRelay(ctx, "one", relayProcess("a"), 10*time.Millisecond)
		require.NoError(t, err)
		time.Sleep(20 * time.Millisecond)
		_, err = s.ActivateRelay(ctx, a)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = s.TransferRelay(ctx, a, relayProcess("b"), time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = s.GetRelay(ctx, "missing")
		require.ErrorIs(t, err, ErrNotFound)
	})
}

// A claimant whose claim reply was lost settles it after expiry: the store
// reports the unchanged tenure as expired, and only renewal makes it usable.
func TestRelaySettledExpiredClaimReportsExpiryAndRenews(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		a, err := s.ClaimRelay(ctx, "one", relayProcess("a"), 10*time.Millisecond)
		require.NoError(t, err)
		time.Sleep(20 * time.Millisecond)
		settled, err := s.ClaimRelay(ctx, "one", a.Holder, 10*time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, a.Epoch, settled.Epoch)
		require.True(t, settled.Expired)
		_, err = s.ActivateRelay(ctx, settled)
		require.ErrorIs(t, err, ErrLeaseLost)
		renewed, err := s.RenewRelay(ctx, settled, time.Second)
		require.NoError(t, err)
		require.False(t, renewed.Expired)
		_, err = s.ActivateRelay(ctx, renewed)
		require.NoError(t, err)
	})
}

func TestRelayRenewRecreatesMissingLease(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		store := newStore(t)
		s := store.(RelayLeases)
		ctx := context.Background()
		a, err := s.ClaimRelay(ctx, "public", relayProcess("a"), time.Second)
		require.NoError(t, err)
		a, err = s.ActivateRelay(ctx, a)
		require.NoError(t, err)
		switch s := store.(type) {
		case *Memory:
			s.mu.Lock()
			delete(s.relayLeases, a.Key)
			s.mu.Unlock()
		case *Redis:
			keys, err := s.client.Keys(ctx, s.prefix+"relay:*").Result()
			require.NoError(t, err)
			require.Len(t, keys, 1)
			require.NoError(t, s.client.Del(ctx, keys[0]).Err())
		}
		restored, err := s.RenewRelay(ctx, a, time.Second)
		require.NoError(t, err, "store loss without a successor must not self-fence")
		require.Equal(t, a.Holder, restored.Holder)
		require.Equal(t, a.Holder, restored.Forwarder)
		require.GreaterOrEqual(t, restored.Epoch, a.Epoch)
		_, err = s.ClaimRelay(ctx, a.Key, relayProcess("b"), time.Second)
		require.ErrorIs(t, err, ErrLeaseHeld)
	})
}
func TestRelayLeaseAllowsPIDOne(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		p := relayProcess("container")
		p.PID = 1
		_, err := s.ClaimRelay(context.Background(), "container", p, time.Second)
		require.NoError(t, err)
	})
}

func TestRelayReleaseRetainsEpochAndRejectsStaleRelease(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		a, err := s.ClaimRelay(ctx, "one", relayProcess("a"), time.Second)
		require.NoError(t, err)
		_, err = s.ActivateRelay(ctx, a)
		require.NoError(t, err)
		require.NoError(t, s.ReleaseRelay(ctx, a))
		released, err := s.GetRelay(ctx, a.Key)
		require.NoError(t, err)
		require.True(t, released.Expired)
		require.Empty(t, released.Holder.Owner)
		require.Empty(t, released.Forwarder.Owner)
		require.Equal(t, a.Epoch, released.Epoch)
		b, err := s.ClaimRelay(ctx, a.Key, relayProcess("b"), time.Second)
		require.NoError(t, err)
		require.Greater(t, b.Epoch, a.Epoch)
		require.Empty(t, b.PreviousHolder.Owner)
		require.ErrorIs(t, s.ReleaseRelay(ctx, a), ErrLeaseLost)
		current, err := s.GetRelay(ctx, a.Key)
		require.NoError(t, err)
		require.Equal(t, b.Holder, current.Holder)
	})
}

func TestRelayRenewRepairsOlderEpochButRejectsNewerEpoch(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		store := newStore(t)
		s := store.(RelayLeases)
		ctx := context.Background()
		previous, err := s.ClaimRelay(ctx, "one", relayProcess("previous"), time.Second)
		require.NoError(t, err)
		a, err := s.TransferRelay(ctx, previous, relayProcess("a"), time.Second)
		require.NoError(t, err)
		_, err = s.ActivateRelay(ctx, a)
		require.NoError(t, err)
		setEpoch := func(epoch uint64) {
			switch store := store.(type) {
			case *Memory:
				store.mu.Lock()
				l := store.relayLeases[a.Key]
				l.Epoch = epoch
				store.relayLeases[a.Key] = l
				store.mu.Unlock()
			case *Redis:
				keys, err := store.client.Keys(ctx, store.prefix+"relay:*").Result()
				require.NoError(t, err)
				require.Len(t, keys, 1)
				require.NoError(t, store.client.HSet(ctx, keys[0], "epoch", epoch).Err())
			}
		}
		setEpoch(a.Epoch - 1)
		renewed, err := s.RenewRelay(ctx, a, time.Second)
		require.NoError(t, err)
		require.Equal(t, a.Epoch, renewed.Epoch)
		setEpoch(a.Epoch + 1)
		_, err = s.RenewRelay(ctx, a, time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
	})
}

func TestClaimDeadRelayCASAndRenewal(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		for _, order := range []string{"renew-first", "claim-first", "concurrent"} {
			t.Run(order, func(t *testing.T) {
				a, err := s.ClaimRelay(ctx, order, relayProcess("a"), time.Second)
				require.NoError(t, err)
				a, err = s.ActivateRelay(ctx, a)
				require.NoError(t, err)
				var b RelayLease
				var claimErr, renewErr error
				renew := func() { _, renewErr = s.RenewRelay(ctx, a, time.Second) }
				claim := func() { b, claimErr = s.ClaimDeadRelay(ctx, a, relayProcess("b"), time.Second) }
				switch order {
				case "renew-first":
					renew()
					claim()
					require.NoError(t, renewErr)
				case "claim-first":
					claim()
					renew()
					require.ErrorIs(t, renewErr, ErrLeaseLost)
				case "concurrent":
					var wg sync.WaitGroup
					wg.Go(renew)
					wg.Go(claim)
					wg.Wait()
					if renewErr != nil {
						require.ErrorIs(t, renewErr, ErrLeaseLost)
					}
				}
				require.NoError(t, claimErr)
				require.Greater(t, b.Epoch, a.Epoch)
				require.Equal(t, a.Holder, b.PreviousHolder)
				require.Equal(t, a.Forwarder, b.Forwarder)
				_, err = s.RenewRelay(ctx, a, time.Second)
				require.ErrorIs(t, err, ErrLeaseLost)
				_, err = s.ClaimDeadRelay(ctx, a, relayProcess("c"), time.Second)
				require.ErrorIs(t, err, ErrLeaseLost)
				current, err := s.GetRelay(ctx, order)
				require.NoError(t, err)
				require.Equal(t, b.Holder, current.Holder)
			})
		}
	})
}
func TestClaimDeadRelayRejectsChangedIdentityEvidence(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t).(RelayLeases)
		ctx := context.Background()
		a, err := s.ClaimRelay(ctx, "one", relayProcess("a"), time.Second)
		require.NoError(t, err)
		// An activation can change forwarding evidence without changing the epoch.
		before := a
		a, err = s.ActivateRelay(ctx, a)
		require.NoError(t, err)
		_, err = s.ClaimDeadRelay(ctx, before, relayProcess("b"), time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
		for _, field := range []string{"holder", "epoch", "forwarder", "previous"} {
			wrong := a
			switch field {
			case "holder":
				wrong.Holder = relayProcess("changed")
			case "epoch":
				wrong.Epoch++
			case "forwarder":
				wrong.Forwarder = relayProcess("changed")
			case "previous":
				wrong.PreviousHolder = relayProcess("changed")
			}
			_, err = s.ClaimDeadRelay(ctx, wrong, relayProcess("b"), time.Second)
			require.ErrorIs(t, err, ErrLeaseLost, field)
		}
	})
}
