package controlplane

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

type carrierWorker interface {
	CommitColdAnswer(context.Context, string) error
	AbortCarrierRestart(context.Context, mediaworker.CarrierCommand) error
	ReleaseCarrier(context.Context, mediaworker.CarrierCommand) (sessionstore.CarrierRecord, error)
}

func (w *RemoteWorker) CommitColdAnswer(ctx context.Context, id string) error {
	return privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/carrier-answer", nil, nil, mediaworker.RemoteErrors)
}
func (w *RemoteWorker) AbortCarrierRestart(ctx context.Context, cmd mediaworker.CarrierCommand) error {
	return privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/sessions/"+url.PathEscape(cmd.Record.CallID)+"/carrier-abort", cmd, nil, mediaworker.RemoteErrors)
}

func (w *RemoteWorker) ReleaseCarrier(ctx context.Context, cmd mediaworker.CarrierCommand) (sessionstore.CarrierRecord, error) {
	var ack sessionstore.CarrierRecord
	err := privateapi.Do(ctx, remoteClient(w.Client), w.URL, http.MethodPost, "/sessions/"+url.PathEscape(cmd.Record.CallID)+"/carrier-release", cmd, &ack, mediaworker.RemoteErrors)
	return ack, err
}

// A final public answer can survive both the control process and the worker.
// Retry the handoff to the original instance while its allocation is live.
func (p *Plane) commitColdAnswer(ctx context.Context, id string) error {
	c, _ := p.lookup(id)
	if c != nil && c.coldAnswerCommitted.Load() {
		return nil
	}
	store := p.store.(sessionstore.CarrierStore)
	rec, _, err := store.Carrier(ctx, id)
	if err != nil {
		return err
	}
	if rec.End != "" || rec.Release == sessionstore.CarrierReleased {
		return nil
	}
	p.mu.Lock()
	w := p.leaseOwnerLocked(rec.Owner)
	p.mu.Unlock()
	if w != nil {
		worker, ok := w.worker.(carrierWorker)
		if !ok {
			return mediaworker.ErrCreatePending
		}
		err = worker.CommitColdAnswer(ctx, id)
		if err == nil {
			if c != nil {
				c.coldAnswerCommitted.Store(true)
			}
			return nil
		}
		if !errors.Is(err, mediaworker.ErrUnknownSession) && !errors.Is(err, sessionstore.ErrNotFound) {
			return err
		}
	}
	if err := p.reconcileCarrier(ctx, id); err != nil {
		return err
	}
	current, _, err := store.Carrier(ctx, id)
	if err != nil {
		return err
	}
	if current.End != "" || current.Release == sessionstore.CarrierReleased {
		return nil
	}
	return mediaworker.ErrCreatePending
}

func (p *Plane) updateCarrier(ctx context.Context, guard sessionstore.ControlLease, at, next sessionstore.RelayAssignment, from, to sessionstore.CarrierRecord) error {
	store := p.store.(sessionstore.CarrierStore)
	err := store.CASCarrier(ctx, guard, at, next, from, to)
	if err == nil {
		return nil
	}
	// Settle a lost write reply against both the record and its assignment.
	stored, a, readErr := store.Carrier(ctx, from.CallID)
	if readErr == nil && stored == to && a == next {
		return nil
	}
	return err
}

func (p *Plane) finishCarrierHangup(ctx context.Context, lease sessionstore.Lease) error {
	store, ok := p.store.(sessionstore.CarrierStore)
	if !ok || !sessionstore.IsCarrierCall(lease.SessionID) || p.restart == nil {
		return nil
	}
	rec, at, err := store.Carrier(ctx, lease.SessionID)
	if errors.Is(err, sessionstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if rec.Owner != lease.Worker || rec.Epoch != lease.Epoch || rec.Release == sessionstore.CarrierReleased {
		return nil
	}
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	return p.finishGoneCarrier(ctx, guard, at, rec, "ended")
}

func (p *Plane) finishGoneCarrier(ctx context.Context, guard sessionstore.ControlLease, at sessionstore.RelayAssignment, rec sessionstore.CarrierRecord, reason string) error {
	next := rec
	next.Release = sessionstore.CarrierReleased
	next.Generation = at.Generation
	if at.Pending != "" {
		next.Generation++
	}
	if at.Slot == rec.Slot {
		if reason == sessionstore.ColdPathUnreachable {
			intents, err := p.restart.store.ControlIntents(ctx)
			if err != nil {
				return err
			}
			for _, intent := range intents {
				if intent.ID == rec.CallID && intent.Kind == "end" && intent.Lease.Worker == rec.Owner && intent.Lease.Epoch == rec.Epoch {
					reason = "ended"
					break
				}
			}
		}
		next.End = reason
	}
	return p.updateCarrier(ctx, guard, at, at, rec, next)
}

// Re-read the session receipt and a complete observation from its original
// worker. Connection loss alone cannot authorize a release or terminal end.
func (p *Plane) reconcileCarrier(ctx context.Context, id string) error {
	store, ok := p.store.(sessionstore.CarrierStore)
	if !ok || p.restart == nil {
		return sessionstore.ErrNotFound
	}
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	rec, at, err := store.Carrier(ctx, id)
	if err != nil {
		return err
	}
	lease := sessionstore.Lease{SessionID: id, Worker: rec.Owner, Epoch: rec.Epoch}
	if rec.Release == sessionstore.CarrierReleased {
		if rec.End == sessionstore.CarrierFunctionLimit || rec.End == sessionstore.CarrierRecoveryFailed {
			return p.finishCarrierDeadline(ctx, lease, rec.End)
		}
		if rec.End == sessionstore.ColdPathUnreachable {
			return p.store.Release(ctx, lease)
		}
		if rec.End == "" && at.Pending == rec.Slot {
			// Cutoff won against a staged rollback. Retire the fenced
			// generation before a move or a new ordinary relay change.
			if _, err := p.abortRelayPending(ctx, lease, at); err != nil {
				return err
			}
		}
		return nil
	}
	current, err := p.store.Get(ctx, id)
	if err != nil && !errors.Is(err, sessionstore.ErrNotFound) {
		return err
	}
	if err != nil || !sameTenure(lease, current) {
		return p.finishGoneCarrier(ctx, guard, at, rec, sessionstore.ColdPathUnreachable)
	}
	p.mu.Lock()
	w := p.leaseOwnerLocked(rec.Owner)
	p.mu.Unlock()
	if w == nil {
		return ErrNotReady
	}
	status, err := w.recoveryInventory(ctx)
	if err != nil {
		return err
	}
	if !status.InventoryKnown || status.Truncated || status.Instance != rec.Owner.Instance {
		return ErrNotReady
	}
	var inv *mediaworker.CarrierInventory
	for _, item := range status.Inventory {
		if item.ID == id && item.Owner == rec.Owner && item.Epoch == rec.Epoch {
			inv = item.Carrier
			break
		}
	}
	if inv == nil || inv.CarrierAllocation != rec.CarrierAllocation || inv.Released && rec.Release != sessionstore.CarrierReleasing {
		if err := p.finishGoneCarrier(ctx, guard, at, rec, sessionstore.ColdPathUnreachable); err != nil {
			return err
		}
		if at.Slot == rec.Slot {
			return p.store.Release(ctx, lease)
		}
		return nil
	}
	if inv.AnswerCommitted {
		if c, err := p.lookup(id); err == nil {
			c.coldAnswerCommitted.Store(true)
		}
	}
	worker, ok := w.worker.(carrierWorker)
	if !ok {
		return ErrNotReady
	}
	now, err := p.store.Clock(ctx, id)
	if err != nil {
		return err
	}
	if at.Pending == rec.Slot {
		if now.UnixMilli() >= rec.OuterBy {
			return p.expireCarrierRollback(ctx, guard, at, rec)
		}
		return p.publishCarrierChange(ctx, lease, at, rec)
	}
	if at.Slot == rec.Slot {
		if at.Pending != "" {
			local := rec.AttemptEpoch == guard.Epoch
			if local && now.UnixMilli() < rec.PreSwitchBy {
				return p.publishCarrierChange(ctx, lease, at, rec)
			}
			cmd := mediaworker.CarrierCommand{Guard: guard, Record: rec, OnlyUnchecked: local && now.UnixMilli() < rec.OuterBy}
			err := worker.AbortCarrierRestart(ctx, cmd)
			if errors.Is(err, mediaworker.ErrCarrierChecked) || errors.Is(err, mediaworker.ErrRelaySwitched) {
				// The switch and authenticated-check decision share the packet
				// lock. Re-read the assignment on the next pass.
				return nil
			}
			if err != nil {
				return err
			}
			retired := sessionstore.RelayAssignment{Slot: at.Slot, Generation: at.Generation + 1}
			next := rec
			next.Generation = retired.Generation
			if err = p.updateCarrier(ctx, guard, at, retired, rec, next); err != nil {
				return err
			}
			at, rec = retired, next
		}
		if at.Generation > inv.Generation {
			return p.stageCarrierRollback(ctx, guard, lease, at, rec)
		}
		if inv.WorkerAge >= p.config.CarrierMaxLifetime-carrierFunctionMargin {
			return p.expireCarrier(ctx, guard, at, rec, sessionstore.CarrierFunctionLimit)
		}
		return p.tryCarrierChange(ctx, guard, lease, at, rec, inv, now)
	}
	if at.Pending != "" || inv.Generation != at.Generation {
		return nil
	}
	confirms := p.store.(sessionstore.RelayConfirmations)
	assignment, proof, err := confirms.RelayConfirmation(ctx, id)
	if err != nil {
		return err
	}
	if assignment != at || proof.Mode != sessionstore.RelayConfirmDecode {
		return sessionstore.ErrRelayConflict
	}
	if rec.Release != sessionstore.CarrierReleasing {
		if proof.Switched(at) && proof.Attempt.Phase == sessionstore.RelayPhasePending && !proof.Confirmed(at) {
			return p.observeCarrierCommit(ctx, lease, at, proof)
		}
		ctx = sessionstore.WithCarrierConfirmation(ctx, proof)
		if !proof.Switched(at) || !proof.Confirmed(at) || !sessionstore.Covers(proof.Attempt.Decoded, proof.Attempt.Required) {
			bound := time.Time{}
			if proof.Attempt != nil && proof.Attempt.Generation == at.Generation {
				bound = proof.Attempt.EvidenceBound()
			}
			if rec.OuterBy != 0 && (bound.IsZero() || time.UnixMilli(rec.OuterBy).Before(bound)) {
				bound = time.UnixMilli(rec.OuterBy)
			}
			if bound.IsZero() || now.Before(bound) {
				return nil
			}
			return p.stageCarrierRollback(ctx, guard, lease, at, rec)
		}
		next := rec
		next.Generation = at.Generation
		next.Release = sessionstore.CarrierReleasing
		next.ReleaseAfter = now.Add(p.config.CarrierReleaseGrace).UnixMilli()
		return p.updateCarrier(ctx, guard, at, at, rec, next)
	}
	if rec.Generation != at.Generation || now.UnixMilli() < rec.ReleaseAfter {
		return nil
	}
	ack, err := worker.ReleaseCarrier(ctx, mediaworker.CarrierCommand{Guard: guard, Record: rec})
	if err != nil {
		return err
	}
	if ack != rec {
		return sessionstore.ErrRelayConflict
	}
	next := rec
	next.Release = sessionstore.CarrierReleased
	return p.updateCarrier(ctx, guard, at, at, rec, next)
}

// Persist one rollback window on the retained allocation before publishing it.
func (p *Plane) stageCarrierRollback(ctx context.Context, guard sessionstore.ControlLease, lease sessionstore.Lease, at sessionstore.RelayAssignment, rec sessionstore.CarrierRecord) error {
	pending := at
	pending.Pending = rec.Slot
	next := rec
	next.Generation = at.Generation + 1
	next.Release = sessionstore.CarrierActive
	next.ReleaseAfter = 0
	now, err := p.store.Clock(ctx, lease.SessionID)
	if err != nil {
		return err
	}
	next.AttemptEpoch = guard.Epoch
	next.PreSwitchBy = 0
	start := now
	if rec.OuterBy != 0 && time.UnixMilli(rec.OuterBy).Before(start) {
		start = time.UnixMilli(rec.OuterBy)
	}
	next.OuterBy = start.Add(relayRecoveryLimit).UnixMilli()
	if err = p.updateCarrier(ctx, guard, at, pending, rec, next); err != nil {
		return err
	}
	if now.UnixMilli() >= next.OuterBy {
		return p.expireCarrierRollback(ctx, guard, pending, next)
	}
	return p.publishCarrierChange(ctx, lease, pending, next)
}
func (p *Plane) publishCarrierChange(ctx context.Context, lease sessionstore.Lease, at sessionstore.RelayAssignment, rec sessionstore.CarrierRecord) error {
	deadline, err := p.convertClock(ctx, lease.SessionID, time.UnixMilli(rec.OuterBy), false)
	if err != nil {
		return err
	}
	c := p.adoptCreatedCall(lease, at.Slot)
	attempt, err := p.beginRelayAttempt(ctx, c, lease, at, sessionstore.RelayConfirmDecode, relayAttemptOptions{kind: "planned", from: at.Slot, outer: deadline, storeDeadline: time.UnixMilli(rec.OuterBy)})
	if err != nil {
		return err
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.relayEvent == nil || c.relayEvent.Generation < rec.Generation {
		c.relayEvent = &RelayEvent{Generation: rec.Generation, Slot: at.Pending, Deadline: deadline.UTC(), RequiredMIDs: attempt.Required, Confirmation: sessionstore.RelayConfirmDecode}
		c.relayRejected = false
		select {
		case c.relayWake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (p *Plane) reconcileCarriers(ctx context.Context) {
	p.mu.Lock()
	var ids []string
	for id, c := range p.calls {
		if sessionstore.IsCarrierCall(id) && !c.terminal && !c.carrierReleased.Load() {
			ids = append(ids, id)
		}
	}
	p.mu.Unlock()
	for _, id := range ids {
		if err := p.reconcileCarrier(ctx, id); err != nil {
			if !errors.Is(err, sessionstore.ErrNotFound) {
				p.restartLog("carrier:"+id, "carrier reconciliation pending: %v", err)
			}
			continue
		}
		if err := p.moveReleasedCarrier(ctx, id); err != nil && !errors.Is(err, ErrNoTarget) && !errors.Is(err, sessionstore.ErrNotFound) {
			p.restartLog("carrier:"+id, "carrier move pending: %v", err)
		}
	}
}
