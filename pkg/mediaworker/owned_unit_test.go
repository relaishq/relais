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
	u.observeStoreClock(store)
	u.storeClockAt = time.Now().Add(-5 * time.Second)
	now, ok := u.storeNow()
	require.True(t, ok)
	require.GreaterOrEqual(t, now.Sub(store), 5*time.Second, "store time advances by local elapsed time")
	require.Less(t, now.Sub(store), time.Minute)
}
