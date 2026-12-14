package controlplane

import (
	"context"
	"errors"

	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// An interrupted End authorizes only its recorded source and transfer candidate.
// A worker reply can be lost on either side of Release. Never repeat the RPC.
func (p *Plane) rebuildEnd(ctx context.Context, intent sessionstore.ControlIntent) error {
	p.mu.Lock()
	c := p.calls[intent.ID]
	p.mu.Unlock()
	if c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
	}

	if err := p.coverIntentCreate(ctx, intent); err != nil {
		return err
	}
	if intent.Candidate != nil {
		resolver, ok := p.store.(sessionstore.TransitionResolver)
		if !ok {
			return errors.New("controlplane: transition settlement unavailable")
		}
		if _, _, err := resolver.Settle(ctx, *intent.Candidate); err != nil {
			return err
		}
	}
	matches := func(l sessionstore.Lease) bool {
		return l.SessionID == intent.ID && (sameTenure(l, intent.Lease) || intent.Candidate != nil && sameTenure(l, *intent.Candidate))
	}
	current, err := p.store.Get(ctx, intent.ID)
	if err == nil && matches(current) {
		if err := p.store.Release(ctx, current); err != nil {
			return err
		}
		current, err = p.store.Get(ctx, intent.ID)
		if err == nil && matches(current) {
			return sessionstore.ErrTransient
		}
	}
	if err != nil && !errors.Is(err, sessionstore.ErrNotFound) {
		return err
	}
	hasMarker := errors.Is(err, sessionstore.ErrEnded)
	ended := hasMarker && matches(current)
	live := err == nil
	if live {
		p.rebuildCall(current).rememberLease(current)
	}

	if ended {
		if err := p.finishCarrierHangup(ctx, current); err != nil {
			return err
		}
	}
	if ended && sameTenure(current, intent.Lease) {
		intent.Candidate = nil
	}
	handedOff, err := p.retireIntentMembers(ctx, intent)
	if err != nil {
		return err
	}
	if !handedOff {
		if err := p.forgetEndRoute(ctx, intent.Lease); err != nil {
			return err
		}
		if intent.Candidate != nil && !sameTenure(*intent.Candidate, intent.Lease) {
			if err := p.forgetEndRoute(ctx, *intent.Candidate); err != nil {
				return err
			}
		}
		// Caches without tenure-safe deletion expire the frames by TTL.
		if _, ok := p.config.FrameCache.(framecache.ConditionalDeleteStore); ok && !live && (!hasMarker || ended) {
			retired := intent.Lease
			if ended {
				retired = current
			}
			if err := p.deleteRetiredFrames(ctx, retired); err != nil {
				return err
			}
		}
	}
	if err := p.restart.store.DeleteControlIntent(ctx, intent.ID, intent.Token); err != nil {
		return err
	}
	if c != nil && c.intent != nil && c.intent.Token == intent.Token {
		c.intent = nil
	}
	if ended && c != nil {
		p.mu.Lock()
		c.stateMu.Lock()
		// A late create reply may have adopted this same object during cleanup.
		if matches(c.lease) {
			c.hungUp.Store(true)
			p.forgetLocked(c)
		}
		c.stateMu.Unlock()
		p.mu.Unlock()
	}
	outcome := "ended"
	if live {
		outcome = "live"
	}
	p.restartOutcome(intent.Kind, intent.ID, outcome, "interrupted")
	return nil
}

// Reuse can replace the terminal slot receipt. In that case clean each
// configured relay by old tenure, including the source of a transfer.
func (p *Plane) forgetEndRoute(ctx context.Context, lease sessionstore.Lease) error {
	r, err := p.terminalRelay(ctx, lease)
	if err != nil {
		return err
	}
	if r != nil {
		if cleaner, ok := r.(TenureCleanupRelay); ok {
			return cleaner.ForgetSessionTenure(ctx, lease)
		}
		return nil
	}
	p.mu.Lock()
	var cleaners []TenureCleanupRelay
	for _, binding := range p.relaySet {
		if cleaner, ok := binding.Relay.(TenureCleanupRelay); ok {
			cleaners = append(cleaners, cleaner)
		}
	}
	p.mu.Unlock()
	for _, cleaner := range cleaners {
		if err := cleaner.ForgetSessionTenure(ctx, lease); err != nil {
			return err
		}
	}
	return nil
}
