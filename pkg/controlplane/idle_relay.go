package controlplane

import (
	"context"
	"errors"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// finishRelayWake consumes a slot's durable stop fence after every stopped
// member relaunched at its runtime socket and this relay serves the slot as a
// fresh forwarder. Enrollment of this relay's workers precedes the call. A lost
// clear reply is retried on the next sync and then finds the fence absent.
func (p *Plane) finishRelayWake(ctx context.Context, instance string, epoch uint64) error {
	if p.config.IdleQuietInterval == 0 && !p.inheritedIdle.Load() || instance == "" {
		return nil
	}
	fences, ok := p.store.(sessionstore.RelayRetirementStore)
	leases, hasLeases := p.store.(sessionstore.RelayLeases)
	if !ok || !hasLeases {
		return nil
	}
	all, err := fences.RelayRetirements(ctx)
	if err != nil {
		return err
	}
	var pending []sessionstore.RelayRetirement
	for _, fence := range all {
		if fence.Relaunched() {
			pending = append(pending, fence)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	// Evidence exists only after withdrawal, and a fence refuses a new proposal.
	gate, err := p.store.(sessionstore.IdleStore).ObserveIdle(ctx, guard)
	if err != nil {
		return err
	}
	var failures error
	for _, fence := range pending {
		l, err := leases.GetRelay(ctx, fence.Slot)
		if err != nil {
			if !errors.Is(err, sessionstore.ErrNotFound) {
				failures = errors.Join(failures, err)
			}
			continue
		}
		if l.Expired || l.Holder != l.Forwarder || l.Forwarder.Owner != instance || l.Epoch != epoch || !relayedPast(fence, l) {
			continue
		}
		failures = errors.Join(failures, fences.ClearRelayRetirement(ctx, guard, gate, fence))
	}
	return failures
}

// relayRetirement returns the idle stop that still names this slot, or nil. A
// relay that was told to stop exits even after a call withdrew the stop.
func (p *Plane) relayRetirement(ctx context.Context, slot string) (*sessionstore.RelayRetirement, error) {
	fences, ok := p.store.(sessionstore.RelayRetirementStore)
	if !ok || p.config.IdleQuietInterval == 0 && !p.inheritedIdle.Load() {
		return nil, nil
	}
	all, err := fences.RelayRetirements(ctx)
	for _, f := range all {
		if f.Slot == slot {
			return &f, err
		}
	}
	return nil, err
}

// The slot must have moved past every stopped forwarder's tenure.
func relayedPast(fence sessionstore.RelayRetirement, l sessionstore.RelayLease) bool {
	for _, epoch := range fence.Targets {
		if epoch >= l.Epoch {
			return false
		}
	}
	return true
}
