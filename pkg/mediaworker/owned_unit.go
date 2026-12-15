package mediaworker

import (
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// ownedUnit is the part of a session that one ownership lease covers
// (ADR 0020 §2): a call is a unit with one member transport, and a room
// will be a unit with several. It holds the lease, the store-clock
// observation and the checkpoint module. The session's mu guards the lease
// and store clock; the checkpoint documents its own locks per field.
type ownedUnit struct {
	lease        sessionstore.Lease // never part of the media snapshot
	storeClock   time.Time          // last successful store-clock observation
	storeClockAt time.Time          // local time of that observation
	checkpoint   sessionCheckpoint  // the unit's one fenced checkpoint transaction
}

// observeStoreClock records a successful store-clock reading.
func (u *ownedUnit) observeStoreClock(at time.Time) {
	u.storeClock, u.storeClockAt = at, time.Now()
}

// storeNow extrapolates the last store-clock observation with local elapsed
// time. ok is false when the unit has never observed the store clock.
func (u *ownedUnit) storeNow() (now time.Time, ok bool) {
	if u.storeClockAt.IsZero() {
		return time.Time{}, false
	}
	return u.storeClock.Add(time.Since(u.storeClockAt)), true
}
