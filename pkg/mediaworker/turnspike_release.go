//go:build turnspike

package mediaworker

import (
	"context"
	"net/netip"
	"time"

	"github.com/relaishq/relais/internal/iceufrag"
	"github.com/relaishq/relais/pkg/sessionstore"
)

type SpikeCarrierID struct {
	Call, Instance, Allocation string
	Worker                     netip.AddrPort
	OwnerEpoch, SlotEpoch      uint64
	Slot                       RelaySlot
}

func (c *d1Carrier) releasedLeg(leg netip.AddrPort) bool { return c.leg == leg && c.released.Load() }
func (w *Worker) SpikeCarrierID(id string) (SpikeCarrierID, error) {
	s := w.session(id)
	if s == nil {
		return SpikeCarrierID{}, ErrUnknownSession
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := w.cfg.carrier.(*d1Carrier)
	w.mu.Lock()
	defer w.mu.Unlock()
	for name, slot := range w.relaySlots {
		if slot.Leg == c.leg {
			return SpikeCarrierID{id, w.instance, c.allocation, s.lease.Worker, s.lease.Epoch, w.relayEpochs[name], slot}, nil
		}
	}
	return SpikeCarrierID{}, ErrRelayUnsupported
}

// The store proves both MIDs and the switch. The session lock rejects a
// higher local generation even if the store read raced with worker progress.
func (w *Worker) SpikeReleaseCarrier(ctx context.Context, key SpikeCarrierID, generation uint64, closeBridge func() error) error {
	own, e := w.SpikeCarrierID(key.Call)
	if e != nil || own != key {
		return sessionstore.ErrLeaseLost
	}
	owners := w.cfg.Relay.Owners.(sessionstore.RelayConfirmations)
	lease, assignment, e := owners.RelayOwner(ctx, key.Call)
	if e != nil {
		return e
	}
	if lease.Worker != key.Worker || lease.Epoch != key.OwnerEpoch {
		return sessionstore.ErrLeaseLost
	}
	at, rec, e := owners.RelayConfirmation(ctx, key.Call)
	if e != nil {
		return e
	}
	if at != assignment || rec.Attempt == nil || rec.Attempt.Generation != generation || rec.Attempt.Phase != sessionstore.RelayPhaseConfirmed || at.Generation != generation || at.Pending != "" || at.Slot == key.Slot.ID || rec.Mode != sessionstore.RelayConfirmDecode || !rec.Confirmed(at) {
		return sessionstore.ErrRelayConflict
	}
	s := w.session(key.Call)
	if s == nil {
		return ErrUnknownSession
	}
	s.mu.Lock()
	_, g, _ := iceufrag.Parse(s.state.ICE.LocalUfrag)
	if s.fenced.Load() || s.pendingRestart != nil || s.currentLeg() == key.Slot.Leg || g != generation || time.Now().Before(s.previousUntil) {
		s.mu.Unlock()
		return sessionstore.ErrRelayConflict
	}
	w.cfg.carrier.(*d1Carrier).released.Store(true)
	if s.revokedRelayLegs == nil {
		s.revokedRelayLegs = map[netip.AddrPort]bool{}
	}
	s.revokedRelayLegs[key.Slot.Leg] = true
	s.mu.Unlock()
	return closeBridge() // idempotent bridge close; joins the packet readers
}
