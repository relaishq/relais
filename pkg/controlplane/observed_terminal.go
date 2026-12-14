package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// A terminal marker may report a transfer that control never observed. Keep
// both tenures in one receipt so restart can finish both routes.
type observedCleanup struct {
	Lease    sessionstore.Lease  `json:"lease"`
	Previous *sessionstore.Lease `json:"previous,omitempty"`
	Frames   bool                `json:"frames"`
	Slots    []string            `json:"slots"` // the empty slot names the single relay
}

const observedCleanupPrefix = "cleanup:observed:"

func (d observedCleanup) key() string {
	return observedCleanupPrefix + strconv.FormatUint(d.Lease.Epoch, 10) + ":" + d.Lease.SessionID
}

// The private TURN allocation has no deployment relay route. Keep an empty
// slot list for carrier-only cleanup so the receipt can still retire frames.
func (d *observedCleanup) omitCarrierRoute() {
	d.Slots = slices.DeleteFunc(d.Slots, func(slot string) bool { return slot == "turn:"+d.Lease.SessionID })
}

func (d *observedCleanup) persist(ctx context.Context, journal sessionstore.CleanupJournal, authority sessionstore.ControlLease) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return journal.PutCleanupRecord(sessionstore.WithRetiredMembership(ctx, d.Lease, d.Previous), authority, d.key(), data)
}

// Embedded deployments can keep their existing managed restart adapter. Only
// publish a debt that the configured store, relays and cache can settle.
func (p *Plane) canJournalObservedCleanupLocked() bool {
	if p.restart == nil || p.restart.cleanupJournal == nil {
		return false
	}
	if _, ok := p.config.FrameCache.(framecache.ConditionalDeleteStore); p.config.FrameCache != nil && !ok {
		return false
	}
	if len(p.relaySet) == 0 {
		_, ok := p.relay.(TenureCleanupRelay)
		return ok
	}
	for _, binding := range p.relaySet {
		if _, ok := binding.Relay.(TenureCleanupRelay); !ok {
			return false
		}
	}
	return true
}

// Capture the possible relay targets at the terminal observation. Keep those
// exact targets even if the configuration changes before restart.
func (p *Plane) observedCleanupLocked(lease sessionstore.Lease) *observedCleanup {
	d := &observedCleanup{Lease: lease, Frames: p.config.FrameCache != nil}
	for slot := range p.relaySet {
		d.Slots = append(d.Slots, slot)
	}
	if len(d.Slots) == 0 {
		d.Slots = []string{""}
	}
	slices.Sort(d.Slots)
	return d
}

func (p *Plane) persistObservedCleanup(ctx context.Context, c *call) error {
	d := c.observedCleanup
	authority, err := p.controlLease()
	if err != nil {
		return err
	}
	// The committed slot narrows the work. An expired or unavailable terminal
	// receipt leaves all configured targets covered by the exact tenure check.
	if d.Previous == nil && len(d.Slots) > 0 && d.Slots[0] != "" {
		slot, err := p.store.(sessionstore.RelayAssignments).TerminalRelaySlot(ctx, d.Lease)
		if err == nil {
			if store, ok := p.store.(sessionstore.CarrierStore); ok && sessionstore.IsCarrierCall(d.Lease.SessionID) {
				// A pending deployment relay may already have a flow. If a
				// rollback retired that attempt, keep the original target list.
				rec, at, readErr := store.Carrier(ctx, d.Lease.SessionID)
				originalRouteKnown := at.Slot != rec.Slot || at.Pending != "" || at.Generation == 0
				if readErr == nil && rec.Owner == d.Lease.Worker && rec.Epoch == d.Lease.Epoch && originalRouteKnown {
					d.Slots = []string{slot}
					if at.Pending != "" && at.Pending != slot {
						d.Slots = append(d.Slots, at.Pending)
					}
				}
			} else {
				d.Slots = []string{slot}
			}
			d.omitCarrierRoute()
		}
	}
	return p.writeObservedCleanup(ctx, c, authority)
}

func (p *Plane) writeObservedCleanup(ctx context.Context, c *call, authority sessionstore.ControlLease) error {
	err := c.observedCleanup.persist(ctx, p.restart.cleanupJournal, authority)
	if errors.Is(err, sessionstore.ErrControlLimit) {
		tracked, readErr := p.hasMember(ctx, c.observedCleanup.Lease)
		if readErr != nil {
			return readErr
		}
		if !tracked && c.observedCleanup.Previous != nil {
			tracked, readErr = p.hasMember(ctx, *c.observedCleanup.Previous)
			if readErr != nil {
				return readErr
			}
		}
		if tracked {
			return err
		} // keep the source row until durable handoff succeeds
		c.cleanupWithoutJournal = true
		p.restartOutcome("observed-cleanup", c.observedCleanup.key(), "non_journaled", "journal_limit")
	} else if err != nil {
		return err
	}
	c.cleanupJournalPending = false
	return nil
}

func (p *Plane) reportCleanupFailure(c *call, err error) {
	msg := fmt.Sprintf("%s: %v", c.observedCleanup.key(), err)
	p.mu.Lock()
	c.cleanupError = msg
	p.mu.Unlock()
	p.restartLog("observed-cleanup", "terminal cleanup pending: %s", msg)
}

func (p *Plane) restoreObservedCleanups(records map[string]json.RawMessage) error {
	if len(records) > sessionstore.MaxCleanupRecords {
		return sessionstore.ErrControlLimit
	}
	p.mu.Lock()
	for key, c := range p.restart.cleanups {
		if _, exists := records[key]; c.cleanupRestored && !exists {
			delete(p.restart.cleanups, key)
		}
	}
	p.mu.Unlock()
	for key, data := range records {
		var d observedCleanup
		if err := json.Unmarshal(data, &d); err != nil {
			return err
		}
		if d.Previous != nil && (d.Previous.SessionID != d.Lease.SessionID || !d.Previous.Worker.IsValid() || d.Previous.Epoch == 0 || d.Previous.Epoch >= d.Lease.Epoch) {
			return fmt.Errorf("controlplane: invalid previous tenure in cleanup record %q", key)
		}
		if key != d.key() || d.Lease.Epoch == 0 || d.Lease.SessionID == "" || !d.Lease.Worker.IsValid() || d.Slots == nil {
			return fmt.Errorf("controlplane: invalid observed cleanup record %q", key)
		}
		d.omitCarrierRoute() // includes debts persisted before carrier slots were omitted
		p.mu.Lock()
		if p.restart.cleanups[key] == nil {
			p.restart.cleanups[key] = &call{id: d.Lease.SessionID, lossLease: d.Lease, terminal: true, cleanupPending: true, cleanupRestored: true, observedCleanup: &d}
		}
		p.mu.Unlock()
	}
	return nil
}

func (p *Plane) finishObservedCleanup(ctx context.Context, c *call) error {
	authority, err := p.controlLease()
	if err != nil {
		return err
	}
	d := c.observedCleanup
	if c.cleanupJournalPending {
		if err := p.writeObservedCleanup(ctx, c, authority); err != nil {
			return err
		}
	}
	if err := p.store.Release(ctx, d.Lease); err != nil {
		return err
	}
	for _, slot := range d.Slots {
		p.mu.Lock()
		r := p.relay
		p.mu.Unlock()
		if slot != "" {
			r, err = p.configuredRelay(slot)
			if err != nil {
				return err
			}
		}
		cleaner, ok := r.(TenureCleanupRelay)
		if !ok {
			return fmt.Errorf("controlplane: relay %q lacks tenure cleanup", slot)
		}
		if d.Previous != nil {
			if err := cleaner.ForgetSessionTenure(ctx, *d.Previous); err != nil {
				return err
			}
		}
		if err := cleaner.ForgetSessionTenure(ctx, d.Lease); err != nil {
			return err
		}
	}
	if d.Frames {
		if err := p.deleteRetiredFrames(ctx, d.Lease); err != nil {
			return err
		}
	}
	if !c.cleanupWithoutJournal {
		if err := p.restart.cleanupJournal.PutCleanupRecord(ctx, authority, d.key(), nil); err != nil {
			return err
		}
	}
	p.mu.Lock()
	if p.restart.cleanups[d.key()] == c {
		delete(p.restart.cleanups, d.key())
	}
	// A takeover can lose a reclaimed incarnation while this older cleanup
	// still occupies the call. Leave its intent and retry reachable.
	c.cleanupPending = c.lossLease.Epoch > d.Lease.Epoch
	if p.calls[c.id] == c && !c.cleanupPending {
		c.stateMu.Lock()
		reclaimed := c.lease.Epoch > d.Lease.Epoch
		c.stateMu.Unlock()
		if !reclaimed || c.forgottenDuringCleanup {
			delete(p.calls, c.id)
		}
	}
	c.observedCleanup = nil
	c.cleanupWithoutJournal = false
	c.cleanupError = ""
	c.cleanupAfter = time.Time{}
	c.cleanupDelay = 0
	p.mu.Unlock()
	return nil
}

func (p *Plane) deleteRetiredFrames(ctx context.Context, retired sessionstore.Lease) error {
	conditional, ok := p.config.FrameCache.(framecache.ConditionalDeleteStore)
	if !ok {
		return errors.New("controlplane: terminal cleanup requires conditional frame deletion")
	}
	return conditional.DeleteSessionIf(ctx, retired.SessionID, func() (bool, error) {
		current, err := p.store.Get(ctx, retired.SessionID)
		if errors.Is(err, sessionstore.ErrEnded) {
			return sameTenure(current, retired), nil
		}
		if errors.Is(err, sessionstore.ErrNotFound) {
			return true, nil
		}
		return false, err
	})
}
