package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/relaytrace"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

var ErrRelayRolledBack = errors.New("controlplane: relay_change_rolled_back")

// relayRollbackRecoveryWindow leaves episode time for another eligible relay after rollback.
const relayRollbackRecoveryWindow = 4 * time.Second

// relayPlannedFailure identifies an attempt whose pending assignment was
// accepted. Other operations can advance a generation without this attempt
// starting, so a generation comparison cannot establish that it ran.
type relayPlannedFailure struct{ error }

func (e *relayPlannedFailure) Unwrap() error { return e.error }

// relayCleanupFailure identifies old-relay cleanup that failed after the move
// itself confirmed. A failed move or rollback never gets this classification.
type relayCleanupFailure struct{ error }

func (e *relayCleanupFailure) Unwrap() error { return e.error }

type relayPairAck struct {
	epoch    uint64
	instance string
}

type RelayBinding struct {
	joinedEpoch    uint64
	admissionError string
	Slot           mediaworker.RelaySlot
	epoch          uint64
	instance       string
	pending        bool
	cutoff         uint64
	cutoffDone     bool
	pairs          map[*registration]relayPairAck
	syncMu         *sync.Mutex
	Relay          Relay
	draining       bool
	drainActive    bool
	drainEpoch     uint64
	lost           bool
	lostAt         time.Time
	unreported     bool            // the loss is decided, but not yet in the metric and report
	lossUnaffected map[string]bool // guarded by Plane.mu
}
type relayChangeWorker interface {
	ConfigureRelays(context.Context, mediaworker.RelaySetRequest) error
	CreateSessionAtRelay(context.Context, string, string) (string, string, sessionstore.Lease, error)
	AbortRelayRestart(context.Context, string, uint64) error
	RestartSession(context.Context, string, mediaworker.RestartRequest) (string, error)
}

// RelayEvent is one event-stream message (ADR 0016 section 5): relay-change
// carries generation, deadline, required_mids and confirmation; ended carries
// reason and, for relay_change_failed, the evidence detail.
type RelayEvent struct {
	Generation   uint64    `json:"generation,omitempty"`
	Deadline     time.Time `json:"deadline,omitzero"`
	RequiredMIDs []string  `json:"required_mids,omitempty"`
	Confirmation string    `json:"confirmation,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	Detail       string    `json:"detail,omitempty"`
	Slot         string    `json:"slot,omitempty"`
	MissingMIDs  []string  `json:"missing_mids,omitempty"`
}

// ConfigureRelaySet is a bootstrap operation. Existing one-relay construction
// and placement remain unchanged. An explicitly configured set of one slot
// accepts the confirmation contracts and supports same-slot recovery (ADR 0016
// sections 5 and 10); changing to another address needs a second slot.
func (p *Plane) ConfigureRelaySet(ctx context.Context, bindings []RelayBinding) error {
	p.relayPlacement.Lock()
	defer p.relayPlacement.Unlock()
	if _, ok := p.store.(sessionstore.RelayAssignments); !ok || len(bindings) < 1 {
		return mediaworker.ErrRelayUnsupported
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.calls) != 0 {
		return ErrMoveInProgress
	}
	next := make(map[string]RelayBinding, len(bindings))
	for _, b := range bindings {
		if b.Relay == nil || b.Slot.ID == "" || next[b.Slot.ID].Relay != nil {
			return mediaworker.ErrRelayUnsupported
		}
		b.pending, b.pairs, b.syncMu = true, map[*registration]relayPairAck{}, &sync.Mutex{}
		next[b.Slot.ID] = b
	}
	p.relaySet = next
	for _, worker := range p.workers {
		worker.observation.relayRegistered()
	}
	for id := range next {
		p.relayMetrics.exposeSlot(id)
	}
	return nil
}

// Enrollment precedes publication of a worker. Relay acknowledgements follow
// independently for each pair in the existing registration loops.
func (p *Plane) configureWorkerRelays(ctx context.Context, worker Worker) error {
	p.mu.Lock()
	enabled := len(p.relaySet) > 0
	req := mediaworker.RelaySetRequest{Epochs: map[string]uint64{}, Cutoffs: p.relayCutoffsLocked()}
	for id, b := range p.relaySet {
		if !b.lost && b.epoch > b.cutoff && b.Slot.Leg.IsValid() {
			req.Slots = append(req.Slots, b.Slot)
			req.Epochs[id] = b.epoch
		}
	}
	p.mu.Unlock()
	if !enabled {
		return nil
	}
	w, ok := worker.(relayChangeWorker)
	if !ok {
		return mediaworker.ErrRelayUnsupported
	}
	return w.ConfigureRelays(ctx, req)
}

func (p *Plane) ChangeRelay(ctx context.Context, id, target string) (changeErr error) {
	if err := p.requireMutationReady(); err != nil {
		return err
	}
	if err := p.requireOrdinaryRelay(ctx, id); err != nil {
		return err
	}
	c, err := p.lookup(id)
	if err != nil {
		return err
	}
	defer func() {
		if changeErr == nil {
			c.stateMu.Lock()
			c.relayNotMovableSlot, c.relayNotMovableReason = "", ""
			c.stateMu.Unlock()
		}
	}()
	// Request cancellation starts recovery; takeover cancellation stops it.
	// Publish the detached recovery cancellation with ownership of the call.
	recoveryBase, cancel := context.WithCancel(context.WithoutCancel(ctx))
	ctx, cancelRequest := context.WithCancel(ctx)
	stop := context.AfterFunc(recoveryBase, cancelRequest)
	defer func() { stop(); cancelRequest() }()
	if err = c.lockOperatorCancel(ctx, false, cancel); err != nil {
		cancel()
		return err
	}
	defer func() {
		c.stateMu.Lock()
		c.relayEvent = nil
		c.stateMu.Unlock()
		c.controlMu.Lock()
		c.relayCancel = nil
		c.mu.Unlock()
		c.controlMu.Unlock()
		cancel()
	}()
	if p.recovery.pendingHandoff(c.id) {
		return ErrMoveInProgress
	}
	mode, err := p.relayMode(ctx, c)
	if err != nil {
		return err
	}
	capable := mode == sessionstore.RelayConfirmDelivery || mode == sessionstore.RelayConfirmDecode
	p.mu.Lock()
	b, known := p.relaySet[target]
	pair := p.callRelayPairLocked(c, target)
	p.mu.Unlock()
	if !capable || !known || b.draining || b.lost || b.pending || !pair {
		return mediaworker.ErrRelayUnsupported
	}
	a := p.store.(sessionstore.RelayAssignments)
	lease, from, err := a.RelayOwner(ctx, id)
	if err != nil {
		return err
	}
	if from.Pending != "" {
		// A previous ambiguous abort may now be acknowledged. Never clear a path
		// that the worker has already switched; its commit must settle first.
		from, err = p.abortRelayPending(ctx, lease, from)
		if err != nil {
			return err
		}
	}
	if from.Slot == b.Slot.ID {
		return sessionstore.ErrRelayConflict
	}
	if confirmations, ok := p.store.(sessionstore.RelayConfirmations); ok {
		// An open recovery episode owns the call's relay outcome.
		if _, rec, e := confirmations.RelayConfirmation(ctx, id); e != nil {
			return e
		} else if rec.Episode.Open() {
			return ErrMoveInProgress
		}
	}
	pending := from
	pending.Pending = target
	if err = p.setRelay(ctx, lease, from, pending); err != nil {
		return errors.Join(err, p.cleanupRelayPending(ctx, lease, pending))
	}
	defer func() {
		if changeErr != nil {
			changeErr = &relayPlannedFailure{changeErr}
		}
	}()
	planned := relayAttemptOptions{kind: "planned", from: from.Slot, outer: time.Now().Add(relayPlannedLimit), tried: []string{target}}
	if turnSpike {
		p.planTurnTrial(&planned, mode)
	}
	firstOuter := planned.outer // never extended by a fresh rollback window
	err = p.waitRelayChange(ctx, c, pending, relayPlannedLimit, planned)
	if turnSpike {
		planned.turnTrialAttempt = turnTrialAttempt{}
	}
	cleanup := from.Slot
	if err != nil {
		if recoveryBase.Err() != nil {
			return errors.Join(err, p.cleanupRelayPending(ctx, lease, pending))
		}
		recovery, cancel := context.WithTimeout(recoveryBase, sessionstore.StoreOutageBudget(0)+relayRecoveryLimit)
		defer cancel()
		var current sessionstore.RelayAssignment
		switched := true // the call left its original working path
		switch {
		case errors.Is(err, ErrMoveInProgress), errors.Is(err, errRelayEpisodeEnded):
			// An episode owns the outcome: never abort or roll back under it.
			return err
		case errors.Is(err, ErrConfirmationUnsupported):
			// Never complete on commit alone: the call stays on its slot and
			// is reported as not movable.
			_, abortErr := p.abortRelayPending(recovery, lease, pending)
			return errors.Join(err, abortErr)
		case errors.Is(err, errRelayUnconfirmed):
			current = sessionstore.RelayAssignment{Slot: target, Generation: pending.Generation + 1}
		default:
			rolled, abortErr := p.abortRelayPending(recovery, lease, pending)
			if errors.Is(abortErr, mediaworker.ErrRelaySwitched) {
				// A switched worker retries its fenced commit. Never send it back.
				// The call left its path: arm the episode first, so settlement
				// can never push its end past the first planned deadline + 15 s.
				e, armErr := p.relayRecoveryEpisodeFor(recovery, c, firstOuter, &pending)
				if armErr != nil {
					return errors.Join(err, armErr)
				}
				deadline := firstOuter.Add(relayRecoveryLimit)
				if e != nil {
					deadline = e.deadline
				}
				if err = p.waitRelayChange(recovery, c, pending, min(sessionstore.StoreOutageBudget(0), time.Until(deadline)), planned); err == nil {
					relayWatchEvent(c, "settlement-confirmed")
					if e != nil {
						if err = p.completeRelayEpisode(recovery, c, e); err != nil {
							return err // the episode ended at its deadline
						}
					}
					ctx = recovery
					break
				}
				if !errors.Is(err, errRelayUnconfirmed) {
					return err
				}
				current = sessionstore.RelayAssignment{Slot: target, Generation: pending.Generation + 1}
			} else if abortErr != nil {
				return errors.Join(err, abortErr, p.cleanupRelayPending(ctx, lease, pending))
			} else {
				// The attempted generation is consumed before any switch. A
				// caller that dropped its old pair gets one restart on the old
				// slot in a fresh planned window (ADR 0016 section 7).
				current, switched = rolled, false
				planned = relayAttemptOptions{kind: "planned", from: from.Slot, outer: time.Now().Add(relayPlannedLimit), tried: []string{target}}
			}
		}
		if current.Slot != "" {
			// Roll back with a higher generation on the still-live old slot,
			// confirmed under the same mode (ADR 0016 section 7).
			if e := p.rollbackRelay(recovery, c, lease, current, from.Slot, planned, firstOuter, switched); e != nil {
				return errors.Join(err, e)
			}
			cleanup = target
			ctx = recovery
			err = errors.Join(ErrRelayRolledBack, err)
			p.relayMetrics.event(target, relayRolledBack)
		}
	}
	p.mu.Lock()
	old := p.relaySet[cleanup].Relay
	p.mu.Unlock()
	if r, ok := old.(interface {
		ForgetSessionTenure(context.Context, sessionstore.Lease) error
	}); ok {
		cleanupErr := r.ForgetSessionTenure(ctx, lease)
		if err == nil && cleanupErr != nil {
			return &relayCleanupFailure{cleanupErr}
		}
		return errors.Join(err, cleanupErr)
	}
	return err
}

// rollbackRelay makes one higher-generation attempt on the original live
// slot, then hands its tried slots to recovery. switched reports that the
// call left its original working path through an unconfirmed attempt. Only
// when it did not may a rollback that fails before switching simply keep the
// caller's old pair. Otherwise, and when the call is still switched and
// unconfirmed at the planned deadline, it enters a stall episode detected no
// later than the first planned deadline, so the 10 s + 15 s bound holds.
func (p *Plane) rollbackRelay(ctx context.Context, c *call, lease sessionstore.Lease, current sessionstore.RelayAssignment, original string, planned relayAttemptOptions, firstOuter time.Time, switched bool) error {
	var episode *relayEpisode
	tried := slices.Clone(planned.tried)
	// arm fixes the hard end as soon as the call has left its original path:
	// detection is the first planned deadline, so no wait below (settlement,
	// rollback attempts) can move the end past it + 15 s.
	arm := func() error {
		if episode != nil {
			return nil
		}
		e, armErr := p.relayRecoveryEpisode(ctx, c, firstOuter)
		if armErr != nil {
			return armErr
		}
		episode = e
		return nil
	}
	if switched {
		if err := arm(); err != nil {
			return err
		}
		// Reserve time for another relay only when recovery can use one.
		select {
		case <-episode.armed:
		case <-episode.done:
			return errRelayEpisodeClosed
		case <-ctx.Done():
			return ctx.Err()
		}
		bound := episode.deadline
		p.mu.Lock()
		for slot, binding := range p.relaySet {
			if slot != original && !binding.lost && !binding.draining && !binding.pending && p.callRelayPairLocked(c, slot) && !slices.Contains(tried, slot) {
				if attempt := time.Now().Add(relayRollbackRecoveryWindow); attempt.Before(bound) {
					bound = attempt
				}
				break
			}
		}
		p.mu.Unlock()
		proposal := episode.proposal()
		// Rollback remains planned even when the episode owns its bounds.
		planned = relayAttemptOptions{kind: "planned", from: original, outer: bound, detected: proposal.Started, episode: proposal.Token}
	}
	settle := func() time.Duration {
		if episode == nil {
			return sessionstore.StoreOutageBudget(0)
		}
		// Settlement stops at this window; recovery owns any later fenced commit.
		return min(sessionstore.StoreOutageBudget(0), time.Until(planned.outer))
	}
	var episodeErr error
	attemptRollback := func() (bool, error) {
		if !time.Now().Before(planned.outer) {
			return false, nil
		}
		p.mu.Lock()
		lost := p.relaySet[original].lost || !p.callRelayPairLocked(c, original)
		p.mu.Unlock()
		if lost {
			return false, nil
		}
		next := current
		next.Pending = original
		if err := p.setRelay(ctx, lease, current, next); err != nil {
			return false, errors.Join(err, p.cleanupRelayPending(ctx, lease, next))
		}
		tried = append(tried, original)
		planned.tried = tried
		err := p.waitRelayChange(ctx, c, next, time.Until(planned.outer), planned)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, errRelayUnconfirmed) {
			switched = true
			episodeErr = arm()
			return false, nil
		}
		if errors.Is(err, ErrConfirmationUnsupported) {
			return false, errors.Join(err, p.cleanupRelayPending(ctx, lease, next))
		}
		_, abortErr := p.abortRelayPending(ctx, lease, next)
		if errors.Is(abortErr, mediaworker.ErrRelaySwitched) {
			// The worker switched: arm the episode before waiting for its
			// fenced commit, and never wait past the episode deadline.
			switched = true
			if episodeErr = arm(); episodeErr != nil {
				return false, nil
			}
			err = p.waitRelayChange(ctx, c, next, settle(), planned)
			return err == nil, err
		}
		return false, errors.Join(err, abortErr) // the rollback failed before switching
	}
	confirmed, err := attemptRollback()
	if episodeErr != nil {
		return episodeErr
	}
	if confirmed {
		if episode != nil {
			relayWatchEvent(c, "rollback-confirmed")
			if e := p.completeRelayEpisode(ctx, c, episode); e != nil {
				return e // the episode ended at its deadline
			}
		}
		return nil
	}
	if !switched {
		if err == nil {
			err = context.DeadlineExceeded
		}
		return err // the original working path was kept
	}
	detected := time.Now()
	if firstOuter.Before(detected) {
		detected = firstOuter
	}
	if e := p.startRelayRecoveryFrom(ctx, c, false, detected, tried, ""); e != nil {
		return errors.Join(err, e)
	}
	return errors.Join(errRelayUnconfirmed, err)
}

// Cancellation cleanup leaves time for takeover inside its original budget.
// Only an acknowledged abort (or a definite absent/fenced session) permits
// clearing an assignment under the old epoch. Uncertain RPC failures do not.
func (p *Plane) cleanupRelayPending(ctx context.Context, lease sessionstore.Lease, pending sessionstore.RelayAssignment) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), takeoverBudget/3)
	defer cancel()
	_, err := p.abortRelayPending(cleanup, lease, pending)
	return err
}
func (p *Plane) abortRelayPending(ctx context.Context, lease sessionstore.Lease, pending sessionstore.RelayAssignment) (sessionstore.RelayAssignment, error) {
	a := p.store.(sessionstore.RelayAssignments)
	ownerLease, current, err := a.RelayOwner(ctx, lease.SessionID)
	if err != nil {
		return current, err
	}
	if !sameTenure(lease, ownerLease) {
		return current, sessionstore.ErrLeaseLost
	}
	if current != pending {
		if current.Pending == "" && current.Slot == pending.Pending && current.Generation >= pending.Generation+1 {
			return current, mediaworker.ErrRelaySwitched
		}
		if current.Pending == "" {
			return current, nil
		}
		return current, sessionstore.ErrRelayConflict
	}
	p.mu.Lock()
	owner := p.leaseOwnerLocked(lease.Worker)
	p.mu.Unlock()
	if owner == nil {
		return pending, ErrNoTarget
	}
	err = owner.worker.(relayChangeWorker).AbortRelayRestart(ctx, lease.SessionID, pending.Generation+1)
	if err != nil && !errors.Is(err, mediaworker.ErrUnknownSession) && !errors.Is(err, mediaworker.ErrClosed) && !errors.Is(err, sessionstore.ErrLeaseLost) {
		return pending, err
	}
	rolled := sessionstore.RelayAssignment{Slot: pending.Slot, Generation: pending.Generation + 1}
	if e := p.setRelay(ctx, lease, pending, rolled); e != nil {
		return pending, errors.Join(err, e)
	}
	return rolled, err
}

// handoffRelay runs under the call lock. A live source can finish a pending
// switch until it acknowledges abort. After a transfer the old lease can no
// longer commit, so retire any remaining pending generation under the new lease.
func (p *Plane) handoffRelay(ctx context.Context, c *call, lease sessionstore.Lease, sourceFenced bool) (Relay, error) {
	p.mu.Lock()
	if len(p.relaySet) == 0 {
		r := p.relay
		p.mu.Unlock()
		return r, nil
	}
	p.mu.Unlock()
	current, at, err := p.store.(sessionstore.RelayAssignments).RelayOwner(ctx, c.id)
	if err != nil {
		return nil, err
	}
	if !sameTenure(lease, current) {
		return nil, sessionstore.ErrLeaseLost
	}
	if at.Pending != "" {
		if sourceFenced {
			retired := sessionstore.RelayAssignment{Slot: at.Slot, Generation: at.Generation + 1}
			err = p.setRelay(ctx, lease, at, retired)
		} else {
			at, err = p.abortRelayPending(ctx, lease, at)
		}
		if err != nil {
			return nil, err
		}
	}
	c.stateMu.Lock()
	c.relaySlot = at.Slot
	c.stateMu.Unlock()
	return p.configuredRelay(at.Slot)
}

// An unknown slot has no binding and cannot receive handoff commands.
func (p *Plane) configuredRelay(slot string) (Relay, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, ok := p.relaySet[slot]; ok {
		return b.Relay, nil
	}
	return nil, fmt.Errorf("controlplane: unconfigured call relay %q: %w", slot, sessionstore.ErrRelayConflict)
}

func (p *Plane) setRelay(ctx context.Context, lease sessionstore.Lease, from, to sessionstore.RelayAssignment) error {
	a := p.store.(sessionstore.RelayAssignments)
	err := a.CASRelay(ctx, lease, from, to)
	for err != nil {
		current, got, readErr := a.RelayOwner(ctx, lease.SessionID)
		if errors.Is(readErr, sessionstore.ErrNotFound) || errors.Is(readErr, sessionstore.ErrEnded) {
			return sessionstore.ErrLeaseLost
		}
		if readErr == nil {
			if !sameTenure(lease, current) {
				return sessionstore.ErrLeaseLost
			}
			if got == to {
				return nil
			}
			if got != from {
				return err
			}
		}
		if errors.Is(err, sessionstore.ErrLeaseLost) || errors.Is(err, sessionstore.ErrRelayTransition) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
		// A lost reply followed by an unavailable read is still unknown.
		// Only an observation of the original assignment permits a second CAS.
		if readErr == nil {
			err = a.CASRelay(ctx, lease, from, to)
		}
	}
	return nil
}

func (p *Plane) relayHandlers(mux *http.ServeMux) {
	mux.HandleFunc("POST /relays/{id}/drain", func(w http.ResponseWriter, r *http.Request) {
		result, err := p.drainRelay(r.Context(), r.PathValue("id"))
		if err != nil && result.Moves == nil {
			writeError(w, err)
			return
		}
		writeJSON(w, result)
	})
	mux.HandleFunc("POST /calls/{id}/relay", func(w http.ResponseWriter, r *http.Request) {
		if err := p.ChangeRelay(r.Context(), r.PathValue("id"), r.URL.Query().Get("to")); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /calls/{id}/ice-restart", func(w http.ResponseWriter, r *http.Request) {
		c, err := p.lookup(r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		var g uint64
		if r.URL.Query().Get("generation") == "" {
			event, e := p.callerRelayRestart(r.Context(), c)
			if e != nil {
				if errors.Is(e, mediaworker.ErrRelayUnsupported) {
					http.Error(w, "invalid generation", 400)
					return
				}
				writeError(w, e)
				return
			}
			g = event.Generation
		} else {
			g, err = strconv.ParseUint(r.URL.Query().Get("generation"), 10, 64)
		}
		if err != nil {
			http.Error(w, "invalid generation", 400)
			return
		}
		c.stateMu.Lock()
		event := c.relayEvent
		c.stateMu.Unlock()
		if event == nil || event.Generation != g || time.Now().After(event.Deadline) {
			privateapi.Error(w, sessionstore.ErrRelayConflict, RemoteErrors)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			http.Error(w, "invalid offer", 400)
			return
		}
		lease, a, err := p.store.(sessionstore.RelayAssignments).RelayOwner(r.Context(), c.id)
		if err != nil {
			writeError(w, err)
			return
		}
		p.mu.Lock()
		owner := p.leaseOwnerLocked(lease.Worker)
		p.mu.Unlock()
		if owner == nil {
			writeError(w, ErrNoTarget)
			return
		}
		worker, ok := owner.worker.(relayChangeWorker)
		if !ok {
			writeError(w, mediaworker.ErrRelayUnsupported)
			return
		}
		answer, err := worker.RestartSession(r.Context(), c.id, mediaworker.RestartRequest{Offer: string(body), Generation: g, Slot: a.Pending, Required: event.RequiredMIDs})
		if err != nil {
			if errors.Is(err, mediaworker.ErrRestartMismatch) {
				c.stateMu.Lock()
				if c.relayEvent == event { // a late refusal cannot reject a newer generation
					c.relayRejected = true
				}
				c.stateMu.Unlock()
			}
			privateapi.Error(w, err, RemoteErrors)
			return
		}
		writeRestartHeaders(w, *event)
		w.Header().Set("Content-Type", "application/sdp")
		_, _ = io.WriteString(w, answer)
	})
	mux.HandleFunc("POST /calls/{id}/media-progress", p.handleMediaProgress)
	mux.HandleFunc("GET /calls/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if sessionstore.IsCarrierCall(id) && p.restart != nil {
			store, ok := p.store.(sessionstore.CarrierStore)
			if ok {
				rec, _, err := store.Carrier(r.Context(), id)
				if err == nil && rec.End == "" {
					if _, e := p.store.Get(r.Context(), id); errors.Is(e, sessionstore.ErrNotFound) {
						if e = p.reconcileCarrier(r.Context(), id); e != nil {
							writeError(w, e)
							return
						}
						rec, _, err = store.Carrier(r.Context(), id)
					}
				}
				if err != nil && !errors.Is(err, sessionstore.ErrNotFound) {
					writeError(w, err)
					return
				}
				if rec.End != "" {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Cache-Control", "no-store")
					data, _ := json.Marshal(RelayEvent{Reason: rec.End})
					_, _ = fmt.Fprintf(w, "event: ended\ndata: %s\n\n", data)
					return
				}
			}
		}
		c, err := p.lookup(r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		if _, err = p.relayMode(r.Context(), c); err != nil {
			writeError(w, err)
			return
		}
		c.stateMu.Lock()
		if c.eventOpen {
			c.stateMu.Unlock()
			http.Error(w, "event stream unavailable", http.StatusConflict)
			return
		}
		c.eventOpen = true
		wake := make(chan struct{}, 1)
		c.relayWake = wake
		c.stateMu.Unlock()
		defer func() { c.stateMu.Lock(); c.eventOpen = false; c.stateMu.Unlock() }()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		flush := http.NewResponseController(w)
		watch, stop := context.WithCancel(r.Context())
		defer stop()
		gone := make(chan string, 1)
		go p.watchModelGone(watch, c, gone)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		var sent uint64
		first := true
		keepalive := time.Now()
		for {
			c.stateMu.Lock()
			e := c.relayEvent
			c.stateMu.Unlock()
			justSent := e != nil && e.Generation != sent
			if justSent {
				data, _ := json.Marshal(e)
				if _, err = fmt.Fprintf(w, "event: relay-change\ndata: %s\n\n", data); err != nil {
					return
				}
				sent = e.Generation
			}
			p.mu.Lock()
			terminal, tracked := c.terminal, p.trackedLocked(c)
			p.mu.Unlock()
			c.stateMu.Lock()
			endedReason := c.relayEndReason
			c.stateMu.Unlock()
			if c.hungUp.Load() || terminal || endedReason != "" {
				c.stateMu.Lock()
				reason, detail := c.relayEndReason, c.relayEndDetail
				c.stateMu.Unlock()
				if reason == "" {
					reason = "ended"
				}
				ended := RelayEvent{Reason: reason}
				if reason == "relay_change_failed" {
					ended = detail
					ended.Reason, ended.Deadline = reason, time.Time{}
				}
				data, _ := json.Marshal(ended)
				_, _ = fmt.Fprintf(w, "event: ended\ndata: %s\n\n", data)
				_ = flush.Flush()
				return
			}
			if !tracked {
				return // another tenure has the call, which can live: no ended event
			}
			if time.Since(keepalive) >= 5*time.Second || first {
				if _, err = io.WriteString(w, ": keepalive\n\n"); err != nil {
					return
				}
				keepalive = time.Now()
				first = false
			}
			if err = flush.Flush(); err != nil {
				return
			}
			if justSent {
				relaytrace.Emit("event-sent", c.id, nil)
			}
			select {
			case <-r.Context().Done():
				return
			case class := <-gone:
				data, _ := json.Marshal(ModelUnavailableEvent{FailureClass: class})
				if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", mediaworker.ReasonModelUnavailable, data); err != nil {
					return
				}
			case <-tick.C:
			case <-wake:
			}
		}
	})
}

func (w *RemoteWorker) ConfigureRelays(ctx context.Context, req mediaworker.RelaySetRequest) error {
	return privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/relays", req, nil, RemoteErrors)
}
func (w *RemoteWorker) RestartSession(ctx context.Context, id string, req mediaworker.RestartRequest) (string, error) {
	var reply mediaworker.RestartReply
	err := privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/sessions/"+id+"/restart", req, &reply, RemoteErrors)
	return reply.Answer, err
}

func (w *RemoteWorker) AbortRelayRestart(ctx context.Context, id string, generation uint64) error {
	return privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodDelete, "/sessions/"+id+"/restart?generation="+strconv.FormatUint(generation, 10), nil, nil, RemoteErrors)
}

func (w *RemoteWorker) CreateSessionAtRelay(ctx context.Context, offer, slot string) (string, string, sessionstore.Lease, error) {
	var reply mediaworker.CreateReply
	err := privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/sessions", mediaworker.CreateRequest{Offer: offer, RelaySlot: slot, Reservation: sessionstore.CreateReservation(ctx)}, &reply, mediaworker.RemoteErrors)
	return reply.ID, reply.Answer, reply.Lease, err
}

// pickRelay keeps one-slot placement unchanged. Reads happen outside registry
// and packet locks. Known assignments are local placement hints; authorization
// and all relay transitions still use the authoritative store.
func (p *Plane) pickRelay(ctx context.Context, exclude, name string) (string, error) {
	p.mu.Lock()
	if len(p.relaySet) == 0 {
		p.mu.Unlock()
		return "", nil
	}
	var slots []string
	var calls []*call
	for id, b := range p.relaySet {
		if b.draining || b.lost || b.pending || id == exclude {
			continue
		}
		for _, w := range p.workers {
			eligible := w.observation.knowledge().eligible
			if name != "" {
				eligible = w.name == name && w.observation.knowledge().relayEligible
			}
			if eligible && (exclude != "" || p.hostPlacementLocked(w)) && p.relayPairLocked(w, id) {
				slots = append(slots, id)
				break
			}
		}
	}
	for _, c := range p.calls {
		calls = append(calls, c)
	}
	p.mu.Unlock()
	if len(slots) == 0 {
		return "", ErrNoTarget
	}
	sort.Strings(slots)
	loads := map[string]int{}
	for _, c := range calls {
		c.stateMu.Lock()
		slot := c.relaySlot
		c.stateMu.Unlock()
		if slot != "" {
			loads[slot]++
			continue
		}
		_, a, e := p.store.(sessionstore.RelayAssignments).RelayOwner(ctx, c.id)
		if errors.Is(e, sessionstore.ErrNotFound) {
			continue
		}
		if e != nil {
			return "", e
		}
		c.stateMu.Lock()
		c.relaySlot = a.Slot
		c.stateMu.Unlock()
		loads[a.Slot]++
	}
	best := slots[0]
	for _, id := range slots[1:] {
		if loads[id] < loads[best] {
			best = id
		}
	}
	return best, nil
}

// RelayMoveResult reports a call's outcome in one planned relay drain.
// Error names the final failure; To is set only for a confirmed move.
type RelayMoveResult struct {
	ID         string `json:"id"`
	From       string `json:"from"`
	To         string `json:"to,omitempty"`
	NotMovable bool   `json:"not_movable,omitempty"`
	Error      string `json:"error,omitempty"`
}

// RelayDrainResult includes every call selected on the draining slot.
// HTTP returns 200 for these per-call outcomes, including cancellation.
// Request-level failures return the existing error response instead.
type RelayDrainResult struct {
	Moves      []RelayMoveResult `json:"moves"`
	NotMovable int               `json:"not_movable"`
}

// DrainRelay preserves the error-only API for in-process callers. HTTP also
// exposes each call's result, so a partial drain never hides confirmed moves.
func (p *Plane) DrainRelay(ctx context.Context, slot string) error {
	_, err := p.drainRelay(ctx, slot)
	return err
}

// Bound the whole drain, including queued calls and waits for a live target or
// ownership. An earlier caller deadline wins. ChangeRelay retains its detached,
// bounded rollback/recovery when this budget expires; reporting waits for that
// safety work rather than abandoning a call between paths.
const relayDrainLimit = 2 * time.Minute

func (p *Plane) drainRelay(ctx context.Context, slot string) (RelayDrainResult, error) {
	if err := p.requireMutationReady(); err != nil {
		return RelayDrainResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, relayDrainLimit)
	defer cancel()
	p.relayPlacement.Lock()
	p.mu.Lock()
	b, ok := p.relaySet[slot]
	if !ok {
		p.mu.Unlock()
		p.relayPlacement.Unlock()
		return RelayDrainResult{}, fmt.Errorf("controlplane: unknown relay slot %q: %w", slot, sessionstore.ErrNotFound)
	}
	available := false
	for id, other := range p.relaySet {
		if id != slot && !other.draining && !other.lost && !other.pending {
			available = true
			break
		}
	}
	if !available {
		p.mu.Unlock()
		p.relayPlacement.Unlock()
		return RelayDrainResult{}, fmt.Errorf("controlplane: cannot drain relay %q: no other healthy relay: %w", slot, ErrNoTarget)
	}
	b.draining, b.drainActive, b.drainEpoch = true, true, b.epoch
	p.relaySet[slot] = b
	calls := make([]*call, 0, len(p.calls))
	for _, c := range p.calls {
		calls = append(calls, c)
	}
	p.mu.Unlock()
	p.relayPlacement.Unlock()
	defer func() { p.mu.Lock(); b := p.relaySet[slot]; b.drainActive = false; p.relaySet[slot] = b; p.mu.Unlock() }()
	sort.Slice(calls, func(i, j int) bool { return calls[i].id < calls[j].id })
	jobs := make([]*call, 0, len(calls))
	for _, c := range calls {
		_, a, err := p.store.(sessionstore.RelayAssignments).RelayOwner(ctx, c.id)
		if errors.Is(err, sessionstore.ErrNotFound) {
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				return RelayDrainResult{}, err
			}
			// Cancellation can prevent the authoritative read. Retain known calls
			// on this slot in the report, without starting another change.
			c.stateMu.Lock()
			a.Slot = c.relaySlot
			c.stateMu.Unlock()
		}
		if a.Slot == slot {
			jobs = append(jobs, c)
		}
	}
	result := RelayDrainResult{Moves: make([]RelayMoveResult, len(jobs))}
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, c := range jobs {
		c.stateMu.Lock()
		c.relayNotMovableSlot, c.relayNotMovableReason = "", ""
		c.stateMu.Unlock()
		wg.Go(func() {
			result.Moves[i], errs[i] = p.drainRelayCall(ctx, c, slot, sem)
		})
	}
	wg.Wait()
	var joined error
	for i, c := range jobs {
		if err := errs[i]; err != nil {
			joined = errors.Join(joined, err)
			reason := strings.Join(strings.Fields(err.Error()), " ")
			result.Moves[i].Error = reason
			if result.Moves[i].NotMovable {
				result.NotMovable++
				c.stateMu.Lock()
				c.relayNotMovableSlot, c.relayNotMovableReason = slot, reason
				c.stateMu.Unlock()
			}
		}
	}
	return result, joined
}

// relayDrainState observes ownership and episode authority before any new
// planned attempt. Success requires durable confirmation and episode settlement,
// even when the worker has already committed an assignment off the draining slot.
func (p *Plane) relayDrainState(ctx context.Context, id string) (sessionstore.RelayAssignment, bool, bool, error) {
	_, a, err := p.store.(sessionstore.RelayAssignments).RelayOwner(ctx, id)
	if err != nil {
		return a, false, false, err
	}
	if store, ok := p.store.(sessionstore.RelayConfirmations); ok {
		current, rec, err := store.RelayConfirmation(ctx, id)
		if err != nil {
			return a, false, false, err
		}
		if rec.Episode != nil && rec.Episode.Outcome == sessionstore.RelayEpisodeEnded {
			return current, false, false, errRelayEpisodeEnded
		}
		confirmed := rec.Attempt != nil && rec.Attempt.Phase == sessionstore.RelayPhaseConfirmed &&
			rec.Switched(current) && rec.Confirmed(current)
		return current, rec.Episode.Open(), confirmed, nil
	}
	return a, false, false, nil
}

func relayDrainEnded(err error) bool {
	return errors.Is(err, ErrUnknownCall) || errors.Is(err, sessionstore.ErrNotFound) ||
		errors.Is(err, mediaworker.ErrUnknownSession) || errors.Is(err, sessionstore.ErrEnded) || errors.Is(err, errRelayEpisodeEnded)
}

func (p *Plane) drainRelayCall(ctx context.Context, c *call, slot string, sem chan struct{}) (res RelayMoveResult, err error) {
	res = RelayMoveResult{ID: c.id, From: slot}
	backoff := [...]time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	failures := 0
	backoffStep := 0
	for {
		if err = ctx.Err(); err != nil {
			return res, err
		}
		// Hold capacity for observation and the planned attempt, never for backoff.
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return res, ctx.Err()
		}
		settled, stepErr := func() (bool, error) {
			defer func() { <-sem }()
			if err := ctx.Err(); err != nil {
				return true, err
			}
			before, open, confirmed, err := p.relayDrainState(ctx, c.id)
			if errors.Is(err, sessionstore.ErrLeaseLost) {
				return false, nil
			}
			if err != nil {
				return true, err
			}
			if open {
				return false, nil
			}
			if before.Slot != slot {
				if confirmed {
					res.To = before.Slot
					return true, nil
				}
				return false, nil
			}
			c.stateMu.Lock()
			addr := c.lease.Worker
			c.stateMu.Unlock()
			p.mu.Lock()
			owner := p.leaseOwnerLocked(addr)
			name := ""
			if owner != nil {
				name = owner.name
			}
			p.mu.Unlock()
			target, err := p.pickRelay(ctx, slot, name)
			if err == nil {
				err = p.ChangeRelay(ctx, c.id, target)
				if err == nil {
					res.To = target
					return true, nil
				}
			}
			if relayDrainEnded(err) {
				return true, err
			}
			readCtx := ctx
			if ctx.Err() != nil {
				// Cleanup can outlast the request after media has confirmed. Keep
				// that outcome, with one bounded read independent of cancellation.
				var cancel context.CancelFunc
				readCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), privateapi.Timeout)
				defer cancel()
			}
			after, open, confirmed, readErr := p.relayDrainState(readCtx, c.id)
			if ctx.Err() != nil && (readErr != nil || open || !confirmed || after.Slot == slot) {
				return true, ctx.Err()
			}
			if errors.Is(readErr, sessionstore.ErrLeaseLost) {
				return false, nil
			}
			if readErr != nil {
				return true, readErr
			}
			if open {
				return false, nil
			}
			if after.Slot != slot {
				if confirmed {
					res.To = after.Slot
					var cleanup *relayCleanupFailure
					if errors.As(err, &cleanup) {
						return true, err
					}
					return true, nil // recovery supersedes a failed pick or planned attempt
				}
				return false, nil
			}
			// An unconfirmed attempt still owned by recovery does not count.
			// A confirmed rollback settled it on this slot, so that planned
			// failure must consume the allowance even with unconfirmed evidence.
			// Busy/conflicting operations did not run a planned attempt.
			if errors.Is(err, errRelayUnconfirmed) && !errors.Is(err, ErrRelayRolledBack) ||
				errors.Is(err, ErrMoveInProgress) || errors.Is(err, sessionstore.ErrRelayConflict) ||
				errors.Is(err, ErrNoTarget) || errors.Is(err, sessionstore.ErrLeaseLost) {
				return false, nil
			}
			unsupported := errors.Is(err, ErrConfirmationUnsupported)
			if errors.Is(err, mediaworker.ErrRelayUnsupported) {
				mode, modeErr := p.relayMode(ctx, c)
				if modeErr != nil {
					return true, modeErr
				}
				unsupported = unsupported || mode == sessionstore.RelayConfirmNone
				if !unsupported && (mode == sessionstore.RelayConfirmDelivery || mode == sessionstore.RelayConfirmDecode) {
					return false, nil // the selected target became unavailable
				}
			}
			if unsupported {
				res.NotMovable = true
				return true, err
			}
			// Only this call's acknowledged planned attempt counts. A write
			// refused before it starts stays an error, even if another
			// operation consumed a generation in the meantime.
			var failed *relayPlannedFailure
			if !errors.As(err, &failed) {
				return true, err
			}
			failures++
			if failures >= len(backoff) {
				res.NotMovable = true
				return true, err
			}
			return false, nil
		}()
		if settled {
			return res, stepErr
		}
		// Observations advance the delay without consuming planned failures.
		// Once the schedule is exhausted, keep waiting at its final delay.
		timer := time.NewTimer(backoff[backoffStep])
		select {
		case <-ctx.Done():
			timer.Stop()
			return res, ctx.Err()
		case <-timer.C:
			backoffStep = min(backoffStep+1, len(backoff)-1)
		}
	}
}
