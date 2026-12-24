package controlplane

import (
	"context"
	"errors"
	"slices"

	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Persist the handoff before forgetting either the call or its operation
// intent. Route and frame effects run independently, including after restart.
func (p *Plane) retireMember(ctx context.Context, retired sessionstore.Lease, previous *sessionstore.Lease) error {
	if p.restart == nil || p.restart.cleanupJournal == nil {
		return ErrNotReady
	}
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	p.mu.Lock()
	d := p.membershipCleanupLocked(retired)
	p.mu.Unlock()
	d.Previous = previous
	if err := d.persist(ctx, p.restart.cleanupJournal, guard); err != nil {
		return err
	}
	p.mu.Lock()
	if p.restart.cleanups[d.key()] == nil {
		p.restart.cleanups[d.key()] = &call{id: retired.SessionID, terminal: true, cleanupPending: true, observedCleanup: d, lossLease: retired}
	}
	p.mu.Unlock()
	return nil
}

// retireForgotten retires the membership of an ended call that control already
// forgot. The ownership loop does the handoff, and repeats one that fails.
func (p *Plane) retireForgotten(ended sessionstore.Lease) {
	if p.restart == nil || p.restart.cleanupJournal == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.membershipCleanupLocked(ended)
	if p.restart.cleanups[d.key()] == nil {
		p.restart.cleanups[d.key()] = &call{id: ended.SessionID, terminal: true, cleanupPending: true, cleanupJournalPending: true, observedCleanup: d, lossLease: ended}
	}
}

func (p *Plane) membershipCleanupLocked(retired sessionstore.Lease) *observedCleanup {
	d := &observedCleanup{Lease: retired, Slots: []string{}}
	_, d.Frames = p.config.FrameCache.(framecache.ConditionalDeleteStore)
	if len(p.relaySet) == 0 {
		if _, ok := p.relay.(TenureCleanupRelay); ok {
			d.Slots = append(d.Slots, "")
		}
	} else {
		for slot, binding := range p.relaySet {
			if _, ok := binding.Relay.(TenureCleanupRelay); ok {
				d.Slots = append(d.Slots, slot)
			}
		}
		slices.Sort(d.Slots)
	}
	return d
}

var errUnmatchedLiveMember = errors.New("controlplane: live member has no matching ownership evidence")

func (p *Plane) reconcileLiveTenures(ctx context.Context, guard sessionstore.ControlLease) error {
	journal, ok := p.store.(sessionstore.MembershipJournal)
	if !ok {
		return nil
	}
	members, err := journal.LiveTenures(ctx, guard)
	if err != nil {
		return err
	}
	unmatched := 0
	for _, member := range members {
		if err := p.reconcileMember(ctx, guard, journal, member); errors.Is(err, errUnmatchedLiveMember) {
			unmatched++
			p.restartLog("unmatched-live", "unmatched live member session=%s worker=%s epoch=%d", member.SessionID, member.Worker, member.Epoch)
		} else if err != nil {
			return err
		}
	}
	p.restart.mu.Lock()
	p.restart.status.UnmatchedLiveMembers = unmatched
	p.restart.mu.Unlock()
	return nil
}

func (p *Plane) reconcileMember(ctx context.Context, guard sessionstore.ControlLease, journal sessionstore.MembershipJournal, member sessionstore.Lease) error {
	current, err := p.store.Get(ctx, member.SessionID)
	if errors.Is(err, sessionstore.ErrNotFound) {
		if sessionstore.IsCarrierCall(member.SessionID) {
			if e := p.reconcileCarrier(ctx, member.SessionID); e != nil && !errors.Is(e, sessionstore.ErrNotFound) {
				return e
			}
		}
		return p.retireMember(ctx, member, nil)
	}
	if err != nil {
		return err
	}
	if sameTenure(current, member) {
		p.adoptCreatedCall(current, "")
		return nil
	}
	// A distinct live field cannot be the result of moving this row: the
	// deployment replacement consumes its source in the same script.
	known, err := journal.HasLiveTenure(ctx, guard, current)
	if err != nil {
		return err
	}
	if known {
		return p.retireMember(ctx, member, nil)
	}
	// A new claim has its own create key. Transfer clears that key. Match the
	// index evidence against the primary read before classifying an epoch.
	claims, err := p.store.ListByWorker(ctx, current.Worker)
	if err != nil {
		return err
	}
	for _, claim := range claims {
		if claim.SessionID == member.SessionID && sameTenure(claim, current) {
			if claim.CreateReservation != "" {
				return p.retireMember(ctx, member, nil)
			}
			// Only an observed transfer candidate proves continuity. Rebuild
			// settles those before reconciling leftover membership.
			return errUnmatchedLiveMember
		}
	}
	return errUnmatchedLiveMember
}

// Transfer has already committed in the session slot. Its candidate remains
// recoverable if the deployment write fails or its reply is lost.
func (p *Plane) publishTransferred(ctx context.Context, from, to sessionstore.Lease) error {
	journal, ok := p.store.(sessionstore.MembershipJournal)
	if p.restart == nil || !ok || sameTenure(from, to) {
		return nil
	}
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	return journal.ReplaceLiveTenure(ctx, guard, from, to)
}

func (p *Plane) hasMember(ctx context.Context, tenure sessionstore.Lease) (bool, error) {
	journal, ok := p.store.(sessionstore.MembershipJournal)
	if p.restart == nil || p.restart.cleanupJournal == nil || !ok || tenure.Epoch == 0 {
		return false, nil
	}
	guard, err := p.controlLease()
	if err != nil {
		return false, err
	}
	return journal.HasLiveTenure(ctx, guard, tenure)
}

// The intent's original lease and any later transfer source were observed
// committed. A candidate alone cannot prove admission at its proposed epoch.
func committedIntentSource(intent sessionstore.ControlIntent) sessionstore.Lease {
	if intent.TransferSource != nil && intent.TransferSource.Epoch > intent.Lease.Epoch {
		return *intent.TransferSource
	}
	return intent.Lease
}

// A recovered intent can name the last candidate as well as its source.
func (p *Plane) retireIntentMembers(ctx context.Context, intent sessionstore.ControlIntent) (bool, error) {
	source := committedIntentSource(intent)
	current := source
	var previous *sessionstore.Lease
	if intent.Candidate != nil && intent.Candidate.Epoch > current.Epoch {
		previous = &source
		current = *intent.Candidate
	}
	tracked, err := p.hasMember(ctx, current)
	if err == nil && !tracked && previous != nil {
		tracked, err = p.hasMember(ctx, *previous)
	}
	if err != nil {
		return false, err
	}
	if !tracked {
		// A crash can leave the session intent after the handoff committed.
		// Its blocked relay now belongs to the restored cleanup job.
		p.mu.Lock()
		defer p.mu.Unlock()
		job := p.restart.cleanups[(observedCleanup{Lease: current}).key()]
		return job != nil && job.observedCleanup != nil && sameTenure(job.observedCleanup.Lease, current), nil
	}
	return true, p.retireMember(ctx, current, previous)
}

// releaseLost ends the tenure of a call that control declared lost. A successor
// can confirm that the worker still runs that same tenure, so nothing is sent
// after the acknowledged control lease ends. The loss stays deferred: a renewed
// tenure retries it, and a successor makes its own decision.
func (p *Plane) releaseLost(ctx context.Context, lost sessionstore.Lease) error {
	if p.restart == nil {
		return p.store.Release(ctx, lost)
	}
	guard := p.restart.guard.Load()
	if guard == nil {
		return ErrNotReady
	}
	ctx, cancel := context.WithDeadline(ctx, guard.deadline)
	defer cancel()
	return p.store.Release(ctx, lost)
}

// Release is fenced in the session slot. If control stops before the next
// write, the live field still identifies exactly which cleanup to publish.
// Only acknowledge the terminal decision after the deployment handoff.
func (p *Plane) commitTerminalLoss(ctx context.Context, c *call, lost, routed sessionstore.Lease) (bool, error) {
	if lost.Epoch == 0 {
		return false, nil
	}
	if c.committedLossEpoch == lost.Epoch {
		return true, nil
	}
	if !c.retiringMembership {
		member, err := p.hasMember(ctx, lost)
		if err == nil && !member && routed.Epoch != 0 && routed.Epoch < lost.Epoch {
			member, err = p.hasMember(ctx, routed)
		}
		if err != nil || !member {
			return false, err
		}
		c.retiringMembership = true
	}
	if err := p.releaseLost(ctx, lost); err != nil {
		return true, err
	}
	var previous *sessionstore.Lease
	if routed.Epoch != 0 && routed.Epoch < lost.Epoch {
		previous = &routed
	}
	if err := p.retireMember(ctx, lost, previous); err != nil {
		return true, err
	}
	c.committedLossEpoch = lost.Epoch
	c.retiringMembership = false
	return true, nil
}
