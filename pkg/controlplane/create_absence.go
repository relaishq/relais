package controlplane

import (
	"context"
	"errors"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

var errOriginalReceiptAbsent = errors.New("controlplane: original worker reports expired receipt absent")

const createNotAdmitted = "not_admitted"

type createAbsenceEvidence struct {
	claims           map[string]bool
	unknownReference bool
	err              error
}

// Share ordered primary reads across expired keys for one worker in one pass.
type createAbsenceScan map[sessionstore.OwnerID]createAbsenceEvidence

func (p *Plane) settleUnmatchedCreate(ctx context.Context, key string, intent createIntent, w *registration, expiry time.Time, retired, absent bool, scan createAbsenceScan) error {
	index, ok := p.store.(sessionstore.MembershipJournal)
	if !ok || time.Now().Before(expiry.Add(p.ttl+index.IndexGrace())) {
		return nil
	}
	if w != nil && !retired && !absent {
		// The lookup sent to a restarted process reports pending for its
		// predecessor. Only a complete observation of a different instance counts.
		// A nil w has no registration in this control, so nothing to observe.
		instance := p.createWorkerInstance(w)
		if instance == "" || instance == intent.Instance {
			return nil
		}
		status, err := w.recoveryInventory(ctx)
		if err != nil || !completeRecoveryInventory(status, w) || status.Instance != instance {
			return nil
		}
	}
	evidence, ok := scan[intent.ownerID()]
	if !ok {
		evidence = p.createAbsenceEvidence(ctx, index, intent.ownerID())
		scan[intent.ownerID()] = evidence
	}
	if evidence.err != nil {
		p.restartLog("create-absence", "create absence evidence unavailable worker=%s: %v", intent.Worker, evidence.err)
		return nil
	}
	if evidence.claims[key] || evidence.unknownReference {
		return nil
	}
	intent.Disposition = createNotAdmitted
	if err := p.settleObservedCreate(key, intent); err != nil {
		return err
	}
	if intent.Retain {
		return p.controlRecord(ctx, key, nil)
	}
	return nil
}

func (p *Plane) createAbsenceEvidence(ctx context.Context, index sessionstore.MembershipJournal, worker sessionstore.OwnerID) createAbsenceEvidence {
	claims, err := index.CreateRecoveryClaims(ctx, worker)
	if err != nil {
		return createAbsenceEvidence{err: err}
	}
	// An operation which moves an indexed claim journals its source or
	// candidate first. Read the intents after the index to cover that cut.
	intents, err := p.restart.store.ControlIntents(ctx)
	if err != nil {
		return createAbsenceEvidence{err: err}
	}
	e := createAbsenceEvidence{claims: make(map[string]bool)}
	indexed := make(map[string]sessionstore.Lease, len(claims))
	for _, claim := range claims {
		indexed[claim.SessionID] = claim
		e.claims[claim.CreateReservation] = true
	}
	for _, op := range intents {
		if op.CreateReservation != "" {
			e.claims[op.CreateReservation] = true
			continue
		}
		for _, ref := range []*sessionstore.Lease{&op.Lease, op.TransferSource, op.Candidate} {
			if ref == nil || ref.Worker != worker {
				continue
			}
			reservation := ref.CreateReservation
			if claim, ok := indexed[ref.SessionID]; ok && sameTenure(*ref, claim) {
				// The current primary still identifies this exact tenure.
				reservation = claim.CreateReservation
				e.claims[reservation] = true
				continue
			}
			if reservation != "" {
				e.claims[reservation] = true
				continue
			}
			// An unlabelled historical tenure at this address may still be
			// the missing claim. Wait for its fenced intent to settle.
			e.unknownReference = true
		}
	}
	return e
}
