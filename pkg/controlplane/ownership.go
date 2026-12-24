package controlplane

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// TenureCleanupRelay must compare ownership before clearing a route. Legacy
// relays cannot safely implement missing-ownership cleanup by session ID alone.
type TenureCleanupRelay interface {
	ForgetSessionTenure(context.Context, sessionstore.Lease) error
}

func (c *call) rememberLease(lease sessionstore.Lease) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if lease.Epoch >= c.lease.Epoch {
		c.lease = lease
	}
}

// Run drives this independently of HTTP polling and worker heartbeats. Store
// errors retain the registry; only authoritative ErrNotFound proves a loss.
func (p *Plane) reconcileOwnership(ctx context.Context) {
	p.mu.Lock()
	pending := make(map[string]bool)
	for _, w := range p.workers {
		for _, lease := range p.recovery.workLocked(w, recoveryAll) {
			pending[lease.SessionID] = true
		}
	}
	calls := make([]*call, 0, len(p.calls))
	for id, c := range p.calls {
		if !pending[id] {
			calls = append(calls, c)
		}
	}
	if p.restart != nil {
		for _, c := range p.restart.cleanups {
			calls = append(calls, c)
		}
	}
	p.mu.Unlock()
	for _, c := range calls {
		if ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		pendingCleanup := c.cleanupPending
		p.mu.Unlock()
		if pendingCleanup {
			if c.mu.TryLock() {
				p.cleanupExpired(ctx, c)
				c.mu.Unlock()
			}
			continue
		}
		lease, err := p.store.Get(ctx, c.id)
		if err == nil {
			c.rememberLease(lease)
			continue
		}
		if (!errors.Is(err, sessionstore.ErrNotFound) && !errors.Is(err, sessionstore.ErrEnded)) || !c.mu.TryLock() {
			continue
		}
		p.expiredLocked(ctx, c)
		p.cleanupExpired(ctx, c)
		c.mu.Unlock()
	}
}

// The caller holds c.mu. Re-read under that lock: a stale status read must not
// declare a racing transfer lost. Moves, recovery and End share this lock.
func (p *Plane) expiredLocked(ctx context.Context, c *call) {
	if c.terminal || c.hungUp.Load() || c.observedCleanup != nil {
		return
	}
	c.stateMu.Lock()
	lost := c.lease
	c.stateMu.Unlock()
	lease, err := p.store.Get(ctx, c.id)
	if err == nil {
		c.rememberLease(lease)
		return
	}
	if !errors.Is(err, sessionstore.ErrNotFound) && !errors.Is(err, sessionstore.ErrEnded) {
		return
	}
	if c.deferredLoss != nil || c.pendingRelayLoss != "" {
		// Control's own unanswered release can be what ended this tenure. The
		// loss that waits counts it and finishes the cleanup on its next retry.
		return
	}
	if store, ok := p.store.(sessionstore.CarrierStore); ok && sessionstore.IsCarrierCall(c.id) {
		if err := p.reconcileCarrier(ctx, c.id); err != nil && !errors.Is(err, sessionstore.ErrNotFound) {
			return
		}
		if r, _, e := store.Carrier(ctx, c.id); e == nil && r.End != "" {
			c.stateMu.Lock()
			c.relayEndReason = r.End
			c.stateMu.Unlock()
		}
	}
	member, readErr := p.hasMember(ctx, lost)
	if readErr != nil {
		return
	}
	p.mu.Lock()
	tracked := p.calls[c.id] == c
	tracked = tracked && !p.recovery.pendingLocked(c.id)
	if !tracked {
		p.mu.Unlock()
		return
	}
	ended := errors.Is(err, sessionstore.ErrEnded)
	remembered := lost
	if ended {
		lost = lease
	}
	var debt *observedCleanup
	attached := false
	if c.intent == nil && lost.Epoch != 0 && (member || p.canJournalObservedCleanupLocked()) {
		if member {
			debt = p.membershipCleanupLocked(lost)
		} else {
			debt = p.observedCleanupLocked(lost)
		}
		if remembered.Epoch != 0 && remembered.Epoch < lost.Epoch {
			debt.Previous = &remembered
		}
		// A newer create can already have adopted the ID during the ownership
		// read. Give the old receipt its own job in that case. Otherwise detach
		// the old call before any journal I/O so a new create gets a fresh call.
		c.stateMu.Lock()
		reclaimed := c.lease.Epoch > lost.Epoch
		c.stateMu.Unlock()
		if len(p.restart.cleanups) >= sessionstore.MaxCleanupRecords {
			attached = true
			// Preserve the registry object while the detached retry set is full.
		} else if reclaimed {
			c = &call{id: c.id}
			c.mu.Lock()
			defer c.mu.Unlock()
		} else {
			delete(p.calls, c.id)
		}
		c.observedCleanup, c.cleanupJournalPending = debt, true
		if !attached {
			p.restart.cleanups[debt.key()] = c
		}
	}
	// At saturation the same registry object can already hold a newer live
	// incarnation. The retiring tenure stays on it only until fallback settles.
	c.terminal, c.lossLease, c.cleanupPending = !attached, lost, true
	if ended {
		if !attached {
			c.hungUp.Store(true)
		}
	} else {
		p.recordExpiredLossLocked(c, lost)
	}
	p.mu.Unlock()
	if debt != nil && c.cleanupJournalPending {
		if err := p.persistObservedCleanup(ctx, c); err != nil {
			p.reportCleanupFailure(c, err)
		}
	}
}

func (p *Plane) recordExpiredLossLocked(c *call, lost sessionstore.Lease) {
	from := ""
	if owner := p.leaseOwnerLocked(lost.Worker); owner != nil {
		from = owner.name
	}
	now := time.Now()
	res := MoveResult{Kind: "takeover", ID: c.id, From: from, Start: now, End: now,
		Lost: true, LossCause: "ownership_expired", Error: "controlplane: ownership expired",
		Result: mediaworker.HandoverResult{SessionID: c.id}}
	p.countLossLocked(res.LossCause)
	p.recordTakeover(res)
}

// terminalRelay reads the committed slot retained with the released or expired
// tenure. A successor's assignment cannot authorize cleanup of the old one.
func (p *Plane) terminalRelay(ctx context.Context, lease sessionstore.Lease) (Relay, error) {
	p.mu.Lock()
	if len(p.relaySet) == 0 {
		r := p.relay
		p.mu.Unlock()
		return r, nil
	}
	p.mu.Unlock()
	slot, err := p.store.(sessionstore.RelayAssignments).TerminalRelaySlot(ctx, lease)
	if errors.Is(err, sessionstore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if slot == "turn:"+lease.SessionID {
		return nil, nil
	}
	return p.configuredRelay(slot)
}

// The call lock protects lossLease; registry membership is retained on any
// unknown cleanup result. Retrying never increments terminal counters again.
func (p *Plane) cleanupExpired(ctx context.Context, c *call) {
	p.mu.Lock()
	pending := c.cleanupPending
	if pending && c.observedCleanup == nil {
		for _, entries := range p.recovery.pending {
			if transfer := entries[c.id]; transfer != nil {
				p.recovery.retainCleanupLocked(c, transfer)
			}
		}
	}
	p.mu.Unlock()
	if !pending || time.Now().Before(c.cleanupAfter) {
		return
	}
	// One job per call, with capped backoff even when the store or relay stays down.
	if c.cleanupDelay == 0 {
		c.cleanupDelay = 250 * time.Millisecond
	} else {
		c.cleanupDelay = min(2*c.cleanupDelay, 30*time.Second)
	}
	c.cleanupAfter = time.Now().Add(c.cleanupDelay)
	tenure := p.controlEpoch()
	cleanupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if c.observedCleanup != nil {
		if err := p.finishObservedCleanup(cleanupCtx, c); err != nil {
			p.reportCleanupFailure(c, err)
		}
		return
	}
	lost := c.lossLease
	if c.pendingRelayLoss != "" && !p.endRelayFailure(c, lost, c.pendingRelayLoss) {
		return
	}
	if c.deferredLoss != nil {
		p.recovery.retryLoss(c)
		return
	}
	managed, err := p.commitTerminalLoss(cleanupCtx, c, lost, c.previousLossLease(), tenure)
	if err != nil {
		return
	}
	if managed {
		p.finishLostCall(c)
		return
	}
	if err := p.releaseLost(cleanupCtx, lost, tenure); err != nil {
		return
	}
	r := c.cleanupRelay
	if r == nil {
		var err error
		r, err = p.terminalRelay(cleanupCtx, lost)
		if err != nil {
			return
		}
		c.cleanupRelay = r
	}
	if relay, ok := r.(TenureCleanupRelay); ok {
		for _, token := range append([]sessionstore.Lease{lost}, c.cleanupLeases...) {
			if token.Epoch != 0 {
				if err := relay.ForgetSessionTenure(cleanupCtx, token); err != nil {
					return
				}
			}
		}
	} else if r != nil && c.cleanupLegacy {
		// Legacy local/fake relays have no conditional API. Preserve their existing
		// terminal-loss cleanup only after verifying no successor owns the ID.
		current, err := p.store.Get(cleanupCtx, c.id)
		if err != nil && !errors.Is(err, sessionstore.ErrNotFound) && !errors.Is(err, sessionstore.ErrEnded) {
			return
		}
		if err != nil || sameTenure(current, lost) {
			r.ForgetSession(c.id)
			if c.cleanupPlanned {
				if _, err := r.ReleaseSession(c.id, netip.AddrPort{}); err != nil {
					return
				}
			}
		}
	}
	current, err := p.store.Get(cleanupCtx, c.id)
	if err != nil && !errors.Is(err, sessionstore.ErrNotFound) && !errors.Is(err, sessionstore.ErrEnded) {
		return
	}
	// A new claim after proven absence is not a resume of this lost call.
	if err == nil {
		c.rememberLease(current)
	} else {
		p.deleteFrames(c.id)
	}
	p.finishLostCall(c)
}

func (c *call) previousLossLease() sessionstore.Lease {
	for _, l := range c.cleanupLeases {
		if l.Epoch != 0 && l.Epoch < c.lossLease.Epoch {
			return l
		}
	}
	return sessionstore.Lease{}
}

func (p *Plane) finishLostCall(c *call) {
	p.mu.Lock()
	c.cleanupPending = false
	p.mu.Unlock()
	p.finishIntent(c)
	p.mu.Lock()
	if p.restart != nil && c.intent != nil {
		// Keep the terminal call reachable until its durable intent is cleared.
		// Conditional lease/route cleanup is safe to retry after an unknown reply.
		c.cleanupPending = true
	} else if p.calls[c.id] == c {
		c.stateMu.Lock()
		if c.lease.Epoch > c.lossLease.Epoch {
			c.terminal = false
			c.hungUp.Store(false)
			c.retiringMembership = false
		} else {
			delete(p.calls, c.id)
		}
		c.stateMu.Unlock()
	}
	p.mu.Unlock()
}

func sameTenure(a, b sessionstore.Lease) bool {
	return a.Worker == b.Worker && a.Epoch == b.Epoch
}

func (w *registration) ownerIDLocked() sessionstore.OwnerID {
	return sessionstore.OwnerID{Name: w.name, Instance: w.processInstanceLocked()}
}

func (p *Plane) ownerID(w *registration) sessionstore.OwnerID {
	p.mu.Lock()
	defer p.mu.Unlock()
	return w.ownerIDLocked()
}

func (p *Plane) leaseOwnerLocked(id sessionstore.OwnerID) *registration {
	if w := p.workers[id.Name]; w != nil && w.ownerIDLocked() == id {
		return w
	}
	return nil
}

func (p *Plane) ownerAddress(id sessionstore.OwnerID) (netip.AddrPort, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w := p.leaseOwnerLocked(id); w != nil && w.addr.IsValid() {
		return w.addr, nil
	}
	return netip.AddrPort{}, ErrNoTarget
}

func (i createIntent) ownerID() sessionstore.OwnerID {
	return sessionstore.OwnerID{Name: i.Worker, Instance: i.Instance}
}
