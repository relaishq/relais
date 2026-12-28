package controlplane

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
)

// workerObservation owns the knowledge attached to one registration. All
// operations run under the plane's registry lock; none performs network or
// store work. Only detect establishes death, and only heartbeat completes rejoin.
// Replacement constructs fresh knowledge instead of reusing a death cycle.
type workerObservation struct {
	rejoinedIdle        *workerRejoin // awaiting durable clearance of its own idle record after enrollment
	idle                *mediaworker.IdleWorkerRecord
	linkDown            bool
	linkSeen            bool
	linkReconnects      uint64
	linkDownSince       time.Time
	linkDownTotal       time.Duration
	relayPending        bool
	livenessUnknown     bool
	statusUnread        bool // rebuild could not ask whether it is stopping
	draining            bool
	stopping            string // process that set draining for its own shutdown
	lastHeartbeat       time.Time
	deathHeartbeat      time.Time
	deathDetected       time.Time
	deathToken          string
	deathTransferIssued bool
	deathPreserved      bool
	deathReturned       bool
	deathCycle          uint64
	dead                bool
	recovering          bool
	recovered           bool
	rejoinReady         bool
	rejoinToken         string
	acceptedToken       string
	heartbeatObserved   bool
}

type workerPoolClass uint8

const (
	workerPoolPending workerPoolClass = iota
	workerPoolUnreachable
	workerPoolDraining
	workerPoolReady
)

type workerCreateDisposition uint8

const (
	workerCreateObserve workerCreateDisposition = iota
	workerCreateWait
	workerCreateRecover
)

// workerKnowledge is a copy, including the existing public status diagnostics.
// Consumers use decisions instead of rebuilding predicates from diagnostics.
type workerKnowledge struct {
	resumeRetry       bool
	eligible          bool
	recoveryTarget    bool // also a live worker whose status is still unread
	poolClass         workerPoolClass
	relayEligible     bool
	relayRequired     bool
	replacementReady  bool
	retryPlanned      bool
	createDisposition workerCreateDisposition
	dead              bool
	draining          bool
	livenessUnknown   bool
	recovering        bool
	lastHeartbeat     time.Time
}

type workerHeartbeat struct {
	remote  bool
	restart bool
	token   string
}

type workerDetection struct {
	recover  bool
	newDeath bool
}

func newWorkerObservation(now time.Time, relayPending bool) workerObservation {
	return workerObservation{lastHeartbeat: now, relayPending: relayPending}
}

// observeStatus distinguishes initial restoration from the later rebuild merge.
// Its result requests the load-version increment of an initial failure, and of
// the first answer after one when a heartbeat had already come.
func (o *workerObservation) observeStatus(status mediaworker.WorkerStatus, failed, initial bool) bool {
	if initial {
		if failed {
			o.livenessUnknown = !o.heartbeatObserved
			return true
		}
		o.draining = false
	}
	if !failed {
		if status.Draining {
			o.markStopping(status.Instance)
		}
		if o.statusUnread {
			o.statusUnread, o.livenessUnknown = false, !o.heartbeatObserved
			return o.heartbeatObserved
		}
	}
	return false
}

// awaitStatus keeps liveness unknown until the worker's status has been read.
// A heartbeat does not say that its process is stopping.
func (o *workerObservation) awaitStatus() { o.livenessUnknown, o.statusUnread = true, true }

// heartbeat preserves the two existing rejoin protocols. The bool requests the
// existing load-version increment when unknown liveness becomes known. A zero
// time samples the live clock at the original heartbeat-recording step; explicit
// times let callers describe an observation sequence without a clock adapter.
func (o *workerObservation) heartbeat(input workerHeartbeat, now time.Time) (HeartbeatReply, bool, error) {
	// Liveness during recovery is evidence only, never a rejoin ACK. Preserve
	// the original gap separately for deadlines, checkpoint reserves and events.
	if o.recovering || o.dead && !o.recovered {
		if input.remote && input.token != "" && input.token != o.deathToken {
			return HeartbeatReply{}, false, errors.New("controlplane: stale rejoin token")
		}
		o.recordHeartbeat(now)
		o.deathReturned = true
		return HeartbeatReply{}, false, errors.New("controlplane: worker takeover in progress")
	}
	if input.remote {
		if input.restart && !o.dead && !o.heartbeatObserved {
			o.acceptedToken = input.token
			o.heartbeatObserved = true
		}
		if o.dead {
			if o.rejoinToken == "" {
				var token [16]byte
				if _, err := rand.Read(token[:]); err != nil {
					return HeartbeatReply{}, false, err
				}
				o.rejoinToken = hex.EncodeToString(token[:])
			}
			if input.token != o.rejoinToken {
				return HeartbeatReply{Token: o.rejoinToken}, false, nil
			}
			o.dead = false
			o.acceptedToken = o.rejoinToken
			o.rejoinToken = ""
		} else if input.token != "" && input.token != o.acceptedToken {
			return HeartbeatReply{}, false, errors.New("controlplane: stale rejoin token")
		}
		changed := false
		if o.livenessUnknown && !o.statusUnread {
			o.livenessUnknown = false
			changed = true
		}
		o.recordHeartbeat(now)
		return HeartbeatReply{}, changed, nil
	}
	if o.dead && !o.rejoinReady {
		o.rejoinReady = true
		return HeartbeatReply{}, false, mediaworker.ErrRejoinRequired
	}
	o.dead = false
	changed := false
	if o.livenessUnknown {
		o.livenessUnknown = false
		changed = true
	}
	o.recordHeartbeat(now)
	return HeartbeatReply{}, changed, nil
}

func (o *workerObservation) recordHeartbeat(now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	o.lastHeartbeat = now
}

// recoveryHeartbeat never lets returning liveness shorten the original outage.
func (o *workerObservation) recoveryHeartbeat() time.Time {
	if o.dead && !o.deathHeartbeat.IsZero() {
		return o.deathHeartbeat
	}
	return o.lastHeartbeat
}

func (o *workerObservation) detect(now time.Time, deadAfter time.Duration) workerDetection {
	if o.recovering || o.idle != nil && o.idle.Confirmed {
		return workerDetection{}
	}
	if (!o.dead && now.Sub(o.lastHeartbeat) >= deadAfter) || (o.dead && !o.recovered) {
		newDeath := !o.dead
		if !o.dead {
			o.deathHeartbeat, o.deathToken = o.lastHeartbeat, o.acceptedToken
			o.deathDetected = now
			o.deathCycle++
			o.deathTransferIssued, o.deathPreserved, o.deathReturned = false, false, false
			o.rejoinToken, o.acceptedToken = "", ""
		}
		o.dead, o.recovering, o.recovered, o.rejoinReady = true, true, false, false
		return workerDetection{recover: true, newDeath: newDeath}
	}
	return workerDetection{}
}

func (o *workerObservation) recoveryFinished(settled bool) {
	o.recovered = settled
	o.recovering = false
}

func (o *workerObservation) markDraining() { o.draining = true }

// markStopping is the mark of a worker process that is shutting down.
func (o *workerObservation) markStopping(instance string) { o.stopping, o.draining = instance, true }

// relayRegistered returns whether the old relay-pending branch changed state.
func (o *workerObservation) relayRegistered() bool {
	if o.relayPending {
		o.relayPending = false
		return true
	}
	return false
}

func (o *workerObservation) canReplace(reserved int) bool {
	return o.dead && o.recovered && !o.recovering && reserved == 0
}

func (o *workerObservation) canReplaceInstance(reserved int) bool {
	return o.canReplace(reserved) || o.idle != nil && o.idle.Confirmed && reserved == 0 && !o.recovering
}

// resetDrain follows the caller's durable deletion and identity/lease recheck.
func (o *workerObservation) resetDrain() { o.stopping, o.draining = "", false }

func (o *workerObservation) knowledge() workerKnowledge {
	// Only its own hello can enroll a dial-out worker whose link is down, so
	// rebuild must not wait for that enrollment.
	k := workerKnowledge{
		resumeRetry:      !o.dead && !o.draining,
		eligible:         !o.dead && !o.draining && !o.recovering && !o.relayPending && o.rejoinedIdle == nil && !o.livenessUnknown && !o.linkDown,
		relayEligible:    !o.dead && !o.recovering,
		relayRequired:    !o.dead && o.relayPending && !o.linkDown,
		replacementReady: o.dead && o.recovered && !o.recovering,
		retryPlanned:     !o.recovering && !o.dead,
		dead:             o.dead, draining: o.draining, livenessUnknown: o.livenessUnknown,
		recovering: o.recovering, lastHeartbeat: o.lastHeartbeat,
	}
	// A stopping worker refuses a new call itself. For a call that has already
	// lost its worker, a worker that may be stopping is better than none.
	k.recoveryTarget = k.eligible || o.statusUnread && o.heartbeatObserved && !o.dead && !o.draining && !o.recovering && !o.relayPending && o.rejoinedIdle == nil && !o.linkDown
	if o.dead {
		k.createDisposition = workerCreateRecover
	} else if o.livenessUnknown {
		k.createDisposition = workerCreateWait
	}
	if o.idle != nil {
		k.eligible, k.recoveryTarget, k.relayEligible, k.relayRequired = false, false, false, false
		k.retryPlanned, k.resumeRetry = false, false
		k.poolClass = workerPoolPending
		return k
	}
	switch {
	case o.relayPending || o.rejoinedIdle != nil:
		k.poolClass = workerPoolPending
	case o.dead || o.recovering:
		k.poolClass = workerPoolUnreachable
	case o.livenessUnknown || o.linkDown:
		k.poolClass = workerPoolPending
	case o.draining:
		k.poolClass = workerPoolDraining
	default:
		k.poolClass = workerPoolReady
	}
	return k
}
