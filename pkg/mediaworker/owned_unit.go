package mediaworker

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// ownedUnit is the part of a session that one ownership lease covers
// (ADR 0020 §2): a call is a unit with one member transport, and a room
// will be a unit with several. It holds the lease, the store-clock
// observation, the checkpoint module, the agent host, the agent's saved
// state and the move reservation. The session's mu guards the lease, store
// clock and agent state; moveMu guards the move reservation; the checkpoint
// and the agent host document their own locks per field.
type ownedUnit struct {
	lease        sessionstore.Lease // never part of the media snapshot
	storeClock   time.Time          // last successful store-clock observation
	storeClockAt time.Time          // local time of that observation
	checkpoint   sessionCheckpoint  // the unit's one fenced checkpoint transaction
	agent        *agentHost         // nil until initAgent
	// agentState is the agent's saved state and progress. The snapshot still
	// encodes it as sessionState.Agent, in the same place; see
	// session.snapshotState and session.adoptSnapshotState.
	agentState agentState

	// Move reservation and export scratch: move data the agent has admitted
	// and the scratch one export holds for it. moveMu guards moveReserved,
	// exportScratch and moveClosed; see session.reserveMoveBytes.
	moveMu           sync.Mutex
	moveReserved     int64
	moveRequestBytes atomic.Int64 // stored under moveMu; request bytes already included twice in moveReserved
	exportScratch    *moveScratch
	moveClosed       bool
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
