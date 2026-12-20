package mediaworker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOwnedUnitStoreNowExtrapolatesElapsedTime(t *testing.T) {
	var u ownedUnit
	_, ok := u.storeNow()
	require.False(t, ok, "a unit that never observed the store clock has no store time")

	store := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	u.observeStoreClock(store, time.Now())
	u.storeClockAt = time.Now().Add(-5 * time.Second)
	now, ok := u.storeNow()
	require.True(t, ok)
	require.GreaterOrEqual(t, now.Sub(store), 5*time.Second, "store time advances by local elapsed time")
	require.Less(t, now.Sub(store), time.Minute)
}

// A store-clock reply that took 1.5 s: the store read its clock somewhere
// in those 1.5 s. storeNow counts from the reply, a lower bound on the
// store's time; storeLatest counts from the request, an upper bound.
func TestOwnedUnitStoreLatestCountsTheReplyDelay(t *testing.T) {
	var u ownedUnit
	_, ok := u.storeLatest()
	require.False(t, ok)
	store := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	sent := time.Now().Add(-1500 * time.Millisecond)
	u.observeStoreClock(store, sent)
	low, _ := u.storeNow()
	before := time.Since(sent)
	high, ok := u.storeLatest()
	require.True(t, ok)
	require.InDelta(t, float64(1500*time.Millisecond), float64(high.Sub(low)), float64(100*time.Millisecond))
	// The store's reading may be truncated to its millisecond: the bound
	// adds that too.
	require.GreaterOrEqual(t, high.Sub(store), before+storeClockResolution)
}
