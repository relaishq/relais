package controlplane

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// While the allocation is held, only the carrier reconciler may stage or
// retire a generation. An ordinary operator or loss episode cannot abort it.
func (p *Plane) requireOrdinaryRelay(ctx context.Context, id string) error {
	if !sessionstore.IsCarrierCall(id) {
		return nil
	}
	store, ok := p.store.(sessionstore.CarrierStore)
	if !ok {
		return nil
	}
	rec, _, err := store.Carrier(ctx, id)
	if errors.Is(err, sessionstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if rec.End != "" {
		return sessionstore.ErrEnded
	}
	if rec.Release != sessionstore.CarrierReleased {
		return ErrMoveInProgress
	}
	return nil
}

// The carrier and the R1 pair belong to the same worker tenure. Staging both
// clocks with the assignment lets a successor settle an interrupted attempt.
func (p *Plane) tryCarrierChange(ctx context.Context, guard sessionstore.ControlLease, lease sessionstore.Lease, at sessionstore.RelayAssignment, rec sessionstore.CarrierRecord, inv *mediaworker.CarrierInventory, now time.Time) error {
	if !p.mutationReady() {
		return nil
	}
	if at.Generation != 0 {
		a, proof, err := p.store.(sessionstore.RelayConfirmations).RelayConfirmation(ctx, lease.SessionID)
		if err != nil {
			return err
		}
		if a != at {
			return sessionstore.ErrRelayConflict
		}
		if !proof.Switched(at) || !proof.Confirmed(at) || !sessionstore.Covers(proof.Attempt.Decoded, proof.Attempt.Required) {
			if now.UnixMilli() >= rec.OuterBy {
				return p.expireCarrierRollback(ctx, guard, at, rec)
			}
			if proof.Switched(at) && proof.Attempt.Phase == sessionstore.RelayPhasePending {
				return p.observeCarrierCommit(ctx, lease, at, proof)
			}
			return nil
		}
		ctx = sessionstore.WithCarrierConfirmation(ctx, proof)
		// Each failed R1 attempt consumes two generations, including its
		// confirmed rollback. Start the delay after observing full A.
		c := p.adoptCreatedCall(lease, at.Slot)
		c.stateMu.Lock()
		if c.carrierRetryGeneration != at.Generation {
			c.carrierRetryGeneration = at.Generation
			c.carrierRetryAfter = now.Add(time.Second << min((at.Generation-1)/2, 5))
		}
		wait := now.Before(c.carrierRetryAfter)
		c.stateMu.Unlock()
		if wait {
			return nil
		}
	}
	if !inv.AnswerCommitted || !inv.Nominated {
		return nil
	}
	p.mu.Lock()
	owner := p.leaseOwnerLocked(rec.Owner)
	var target string
	for id, b := range p.relaySet {
		if !b.draining && p.relayPairLocked(owner, id) {
			target = id
			break
		}
	}
	p.mu.Unlock()
	if target == "" {
		return nil
	}
	// The carrier create passed the retirement markers because it uses no
	// stopped participant. The store adds no marker while this call is live.
	if stop, err := p.relayRetirement(ctx, target); err != nil || stop != nil {
		return err
	}
	pending := at
	pending.Pending = target
	next := rec
	next.Generation = at.Generation + 1
	next.AttemptEpoch = guard.Epoch
	next.PreSwitchBy = now.Add(p.config.CarrierPreSwitch).UnixMilli()
	next.OuterBy = now.Add(p.config.CarrierOuter).UnixMilli()
	if err := p.updateCarrier(ctx, guard, at, pending, rec, next); err != nil {
		return err
	}
	return p.publishCarrierChange(ctx, lease, pending, next)
}

func (p *Plane) observeCarrierCommit(ctx context.Context, lease sessionstore.Lease, at sessionstore.RelayAssignment, proof sessionstore.RelayConfirmation) error {
	c := p.adoptCreatedCall(lease, at.Slot)
	_, err := p.confirmStep(ctx, c, at, proof, sessionstore.RelayConfirmDecode, relayAttemptOptions{}, false, &relayDeliveryPoller{lease: lease})
	return err
}

// The episode decision competes atomically with the last MID's A. A
// successor can also see a staged rollback for which no event was published.
func (p *Plane) expireCarrierRollback(ctx context.Context, guard sessionstore.ControlLease, at sessionstore.RelayAssignment, rec sessionstore.CarrierRecord) error {
	store := p.store.(sessionstore.RelayConfirmations)
	a, proof, err := store.RelayConfirmation(ctx, rec.CallID)
	if err != nil {
		return err
	}
	if a != at {
		return sessionstore.ErrRelayConflict
	}
	if ep := proof.Episode; ep != nil && proof.Attempt != nil && proof.Attempt.Generation == rec.Generation && proof.Attempt.Episode == ep.Token && ep.Token != "" {
		c := p.adoptCreatedCall(sessionstore.Lease{SessionID: rec.CallID, Worker: rec.Owner, Epoch: rec.Epoch}, at.Slot)
		switch p.endRelayEpisode(ctx, c, ep.Token, sessionstore.CarrierRecoveryFailed, true) {
		case relayCompleted:
			return nil
		case relayEnded:
			a, proof, err = store.RelayConfirmation(ctx, rec.CallID)
			if err != nil {
				return err
			}
			if a != at || proof.Episode == nil || proof.Episode.Token != ep.Token || proof.Episode.Outcome != sessionstore.RelayEpisodeEnded {
				return sessionstore.ErrRelayConflict
			}
		default:
			return ErrNotReady
		}
	}
	return p.expireCarrier(sessionstore.WithCarrierConfirmation(ctx, proof), guard, at, rec, sessionstore.CarrierRecoveryFailed)
}

func (p *Plane) expireCarrier(ctx context.Context, guard sessionstore.ControlLease, at sessionstore.RelayAssignment, rec sessionstore.CarrierRecord, reason string) error {
	next := rec
	next.End, next.Release = reason, sessionstore.CarrierReleased
	if err := p.updateCarrier(ctx, guard, at, at, rec, next); err != nil {
		return err
	}
	return p.finishCarrierDeadline(ctx, sessionstore.Lease{SessionID: rec.CallID, Worker: rec.Owner, Epoch: rec.Epoch}, reason)
}

func (p *Plane) finishCarrierDeadline(ctx context.Context, lease sessionstore.Lease, reason string) error {
	if c, _ := p.lookup(lease.SessionID); c != nil {
		c.stateMu.Lock()
		c.relayEvent = nil
		c.stateMu.Unlock()
		p.publishRelayEnd(c, reason)
	}
	current, err := p.store.Get(ctx, lease.SessionID)
	if errors.Is(err, sessionstore.ErrEnded) || errors.Is(err, sessionstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !sameTenure(current, lease) {
		return sessionstore.ErrLeaseLost
	}
	p.mu.Lock()
	w := p.leaseOwnerLocked(lease.Worker)
	p.mu.Unlock()
	var closeErr error
	if w != nil {
		closeErr = w.worker.EndSession(lease.SessionID)
		if errors.Is(closeErr, mediaworker.ErrUnknownSession) {
			closeErr = nil
		}
	}
	// A lost command reply must not leave the worker able to renew a
	// terminal tenure. Release is fenced to the owner above.
	return errors.Join(closeErr, p.store.Release(ctx, lease))
}

// Only the periodic driver moves the released call. Reconciliation also runs
// inside end and recovery paths that already own the call lock.
func (p *Plane) moveReleasedCarrier(ctx context.Context, id string) (err error) {
	c, err := p.lookup(id)
	if err != nil {
		return err
	}
	if !c.mu.TryLock() {
		return nil
	}
	defer c.mu.Unlock()
	if time.Now().Before(c.carrierMoveAfter) {
		return nil
	}
	store := p.store.(sessionstore.CarrierStore)
	rec, at, err := store.Carrier(ctx, id)
	if err != nil || rec.End != "" || rec.Release != sessionstore.CarrierReleased {
		return err
	}
	// Limit relay holds and all subsequent store/worker I/O on failed moves.
	defer func() {
		if err != nil {
			c.carrierMoveDelay = min(max(time.Second, 2*c.carrierMoveDelay), 8*time.Second)
			c.carrierMoveAfter = time.Now().Add(c.carrierMoveDelay)
		}
	}()
	lease, err := p.store.Get(ctx, id)
	if err != nil {
		return err
	}
	// The rollback of a refused move gives the call back at a higher epoch.
	if lease.Worker != rec.Owner {
		c.carrierRefusedBy = nil
		c.carrierReleased.Store(true)
		return nil
	}
	if !p.mutationReady() {
		return ErrNotReady
	}
	if at.Pending != "" {
		return nil
	}
	c.stateMu.Lock()
	c.relaySlot = at.Slot
	c.relayEvent = nil
	c.stateMu.Unlock()
	otherAgent, refusedBy := false, c.carrierRefusedBy
	takes := func(w *registration) bool {
		if p.carrierWorkerName(w.name) || w.ownerIDLocked() == rec.Owner || slices.Contains(refusedBy, w.ownerIDLocked()) || !p.relayPairLocked(w, at.Slot) {
			return false
		}
		source := p.leaseOwnerLocked(rec.Owner)
		if source == nil || source.agent == w.agent {
			return source != nil
		}
		otherAgent = true
		return false
	}
	target, err := p.pickCapacityMatching(ctx, "", nil, false, id, takes)
	for len(refusedBy) > 0 && (errors.Is(err, ErrNoTarget) || errors.Is(err, ErrAtCapacity)) {
		// No other host can take the call now, so a new round starts. The latest
		// refuser stays the last resort.
		refusedBy = refusedBy[max(1, len(refusedBy)-1):]
		target, err = p.pickCapacityMatching(ctx, "", nil, false, id, takes)
	}
	if errors.Is(err, ErrNoTarget) && otherAgent {
		return errors.New("controlplane: no media host runs the agent of the call")
	}
	if err != nil {
		return err
	}
	defer p.unreserve(target)
	c.carrierRefusedBy = refusedBy
	_, err = p.recovery.moveLocked(ctx, c, lease, target)
	if err == nil {
		c.carrierRefusedBy = nil
		c.carrierReleased.Store(true)
	}
	return err
}
