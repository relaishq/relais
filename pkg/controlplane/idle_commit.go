package controlplane

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// ErrIdleCommitted ends RunManaged after this control committed idle, or when
// a restarted control finds that a commit retired the desired generation.
// The process exits cleanly. The next reservation starts a new generation.
var ErrIdleCommitted = sessionstore.ErrIdleCommitted

// idleRelayView is the relay stop evidence for the open proposal. A relay in
// a frozen slot is stopping or stopped, so its failed status read is expected.
type idleRelayView struct {
	// forwarders remembers the instance each relay last reported serving.
	forwarders map[Relay]string
	// frozen holds relays in a frozen slot of the open proposal; released
	// marks the subset whose slot released its exact tenure.
	frozen, released map[Relay]bool
}

// idleRetirement asks RunManaged to attempt the commit for this proposal.
type idleRetirement struct {
	obs        sessionstore.IdleObservation
	forwarders []string
}

func (p *Plane) idleClockMargin() time.Duration {
	if p.config.IdleClockMargin != 0 {
		return p.config.IdleClockMargin
	}
	return DefaultIdleClockMargin
}

// refreshIdleRelays maps each configured relay to its frozen slot of the open
// proposal: by slot ID when named, otherwise by the forwarder control saw.
func (p *Plane) refreshIdleRelays(ctx context.Context, obs sessionstore.IdleObservation, relays []RelayBinding) error {
	var state sessionstore.RelayIdleState
	if commits, ok := p.store.(sessionstore.IdleCommitStore); ok && obs.Proposed {
		var err error
		if state, err = commits.RelayIdleState(ctx); err != nil {
			return err
		}
	}
	current := state.Generation == obs.Generation && state.Sequence == obs.Sequence
	p.mu.Lock()
	defer p.mu.Unlock()
	view := &p.idleRelays
	view.frozen, view.released = nil, nil
	if !obs.Proposed || !current {
		return nil
	}
	for _, b := range relays {
		slot, ok := state.Slots[b.Slot.ID]
		if b.Slot.ID == "" {
			ok = false
			for _, s := range state.Slots {
				if id := view.forwarders[b.Relay]; id != "" && s.Forwarder() == id {
					slot, ok = s, true
				}
			}
		}
		if !ok {
			continue
		}
		if view.frozen == nil {
			view.frozen, view.released = map[Relay]bool{}, map[Relay]bool{}
		}
		if view.forwarders == nil {
			view.forwarders = map[Relay]string{}
		}
		view.frozen[b.Relay] = true
		if slot.Released {
			view.released[b.Relay] = true
			view.forwarders[b.Relay] = slot.Forwarder()
		}
	}
	return nil
}

func (p *Plane) rememberIdleForwarder(r Relay, instance string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.idleRelays.forwarders == nil {
		p.idleRelays.forwarders = map[Relay]string{}
	}
	p.idleRelays.forwarders[r] = instance
}

// idleCommitReady reports the forwarders to bind into the commit once every
// worker confirmed its stop and every relay slot released its tenure.
func (p *Plane) idleCommitReadyLocked(relays []RelayBinding) ([]string, bool) {
	for _, w := range p.workers {
		if w.observation.idle == nil || !w.observation.idle.Confirmed {
			return nil, false
		}
	}
	var forwarders []string
	for _, b := range relays {
		id := p.idleRelays.forwarders[b.Relay]
		if !p.idleRelays.released[b.Relay] || id == "" {
			return nil, false
		}
		forwarders = append(forwarders, id)
	}
	slices.Sort(forwarders)
	return slices.Compact(forwarders), len(forwarders) != 0
}

var errIdleMargin = errors.New("controlplane: clock margin leaves no idle commit authority")

// retireIdle refuses mutations, joins managed work and renews under the
// retirement lease before the one conditional commit. A decline returns
// control to ordinary operation; the next idle check retries.
func (p *Plane) retireIdle(ctx context.Context, r idleRetirement, stopWork func()) (bool, error) {
	p.restart.retiring.Store(true)
	p.restart.ready.Store(false)
	p.rebuildPhase("retiring", nil)
	stopWork()
	committed, err := p.commitIdle(ctx, r)
	if committed {
		p.restart.guard.Store(nil)
		p.rebuildPhase("idle", nil)
		return true, nil
	}
	p.restart.retiring.Store(false)
	p.clampRetirementAuthority()
	return false, err
}

// A delayed one-second renewal can execute after a retirement renewal and
// shorten the store lease, but never below the retirement renewal's start
// plus ControlLeaseTTL. Only store-checked operations run under the longer
// local deadline; outside retirement control trusts the shorter one.
func (p *Plane) authorityTTL(requested time.Duration) time.Duration {
	if p.restart.retiring.Load() {
		return requested
	}
	return min(requested, ControlLeaseTTL)
}

func (p *Plane) clampRetirementAuthority() {
	for {
		g := p.restart.guard.Load()
		if g == nil || g.ttl <= ControlLeaseTTL {
			return
		}
		clamped := *g
		clamped.deadline, clamped.ttl = g.deadline.Add(ControlLeaseTTL-g.ttl), ControlLeaseTTL
		if p.restart.guard.CompareAndSwap(g, &clamped) {
			return
		}
	}
}

// commitIdle waits for one renewal acknowledged under the retirement lease.
// A lost reply is settled by rereading the primary, never by assumption.
func (p *Plane) commitIdle(ctx context.Context, r idleRetirement) (bool, error) {
	commits, ok := p.store.(sessionstore.IdleCommitStore)
	if !ok {
		return false, errors.New("controlplane: store cannot commit idle")
	}
	wait, cancel := context.WithTimeout(ctx, 2*controlRenewInterval+controlRequestTimeout)
	defer cancel()
	var guard *controlGuard
	for guard == nil {
		if g := p.restart.guard.Load(); g != nil && g.ttl == RetirementLeaseTTL && g.lease.Epoch == r.obs.Proposer && time.Now().Before(g.deadline) {
			guard = g
		} else if !restartWait(wait, 10*time.Millisecond) {
			return false, errors.New("controlplane: no renewal under the retirement lease")
		}
	}
	fresh, err := p.store.(sessionstore.IdleStore).ObserveIdle(ctx, guard.lease)
	received := time.Now()
	if err != nil {
		return false, err
	}
	if !fresh.Proposed || fresh.Busy || fresh.Generation != r.obs.Generation || fresh.Sequence != r.obs.Sequence || fresh.Proposer != guard.lease.Epoch {
		return false, nil
	}
	// The same tenure may have renewed since the observation was requested.
	if current := p.restart.guard.Load(); current != nil && current.lease == guard.lease {
		guard = current
	}
	margin := p.idleClockMargin()
	remaining := guard.deadline.Sub(received)
	if remaining <= margin {
		return false, errIdleMargin
	}
	commit := sessionstore.IdleCommit{Generation: fresh.Generation, Sequence: fresh.Sequence, Cutoff: fresh.StoreTime.Add(remaining - margin), Forwarders: r.forwarders}
	committed, err := commits.CommitIdle(ctx, guard.lease, commit)
	if err == nil {
		return committed, nil
	}
	// Only a commit replaces or removes the desired generation.
	settled, readErr := commits.IdleCommitted(ctx, fresh.Generation)
	if readErr != nil {
		return false, errors.Join(err, readErr)
	}
	return settled, err
}
