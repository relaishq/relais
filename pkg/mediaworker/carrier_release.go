package mediaworker

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/relaishq/relais/internal/iceufrag"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Reconnect inventory carries allocation identity and local cutoff status.
// A missing or truncated inventory is never proof of release.
type CarrierInventory struct {
	sessionstore.CarrierAllocation
	WorkerAge       time.Duration `json:"worker_age_ns,omitempty"`
	Nominated       bool          `json:"nominated,omitempty"`
	Generation      uint64        `json:"generation"`
	Released        bool          `json:"released,omitempty"`
	AnswerCommitted bool          `json:"answer_committed,omitempty"`
}

func (s *session) carrierInventoryLocked() *CarrierInventory {
	c := s.carrier
	if c == nil || s.unit.carrierGuard.Holder == "" {
		return nil
	}
	_, generation, _ := iceufrag.Parse(s.state.ICE.LocalUfrag)
	nominated := false
	if value, ok := c.generations.Load(s.state.ICE.LocalUfrag); ok {
		nominated = value.(*carrierGeneration).maySend(s.state.ICE.RemoteAddr, time.Now())
	}
	return &CarrierInventory{CarrierAllocation: c.allocation, Generation: generation, WorkerAge: time.Since(s.worker.cfg.FunctionStartedAt), Nominated: nominated, Released: c.released, AnswerCommitted: s.nomination != nil}
}

type CarrierCommand struct {
	OnlyUnchecked bool                       `json:"only_unchecked,omitempty"`
	Guard         sessionstore.ControlLease  `json:"control"`
	Record        sessionstore.CarrierRecord `json:"record"`
}

var ErrCarrierChecked = errors.New("mediaworker: authenticated check received for pending carrier change")

// AbortCarrierRestart serializes the successor's abort with the worker switch.
// The store comparison fences the original owner, allocation and attempt.
func (w *Worker) AbortCarrierRestart(ctx context.Context, cmd CarrierCommand) error {
	rec := cmd.Record
	s := w.session(rec.CallID)
	if s == nil {
		return ErrUnknownSession
	}
	if w.cfg.Relay == nil {
		return ErrRelayUnsupported
	}
	store, ok := w.cfg.Relay.Owners.(sessionstore.CarrierStore)
	if !ok {
		return sessionstore.ErrCarrierUnsupported
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.carrier == nil || s.carrier.allocation != rec.CarrierAllocation || s.unit.lease.Worker != rec.Owner || s.unit.lease.Epoch != rec.Epoch {
		return ErrStaleTenure
	}
	saved, at, err := store.Carrier(ctx, rec.CallID)
	if err != nil {
		return err
	}
	if saved != rec || rec.Release != sessionstore.CarrierActive {
		return ErrStaleTenure
	}
	switched := at.Pending == "" && at.Slot != rec.Slot && at.Generation == rec.Generation
	if !switched && (at.Slot != rec.Slot || at.Pending == "" || at.Pending == at.Slot || rec.Generation != at.Generation+1) {
		return ErrStaleTenure
	}
	if err = store.CASCarrier(ctx, cmd.Guard, at, at, rec, rec); err != nil {
		return err
	}
	if switched {
		return ErrRelaySwitched
	}
	if cmd.OnlyUnchecked {
		if p := s.pendingRestart; p != nil && p.from == at && p.receive.IsValid() {
			return ErrCarrierChecked
		}
	}
	return s.abortRelayRestartLocked(rec.Generation)
}

// ReleaseCarrier requires the durable release intent as well as the local ICE
// generation. Cutoff serializes with final writes; close joins the bridge
// before the worker acknowledges the exact intent, including on a redelivery.
func (w *Worker) ReleaseCarrier(ctx context.Context, cmd CarrierCommand) (sessionstore.CarrierRecord, error) {
	var empty sessionstore.CarrierRecord
	rec := cmd.Record
	s := w.session(rec.CallID)
	if s == nil {
		return empty, ErrUnknownSession
	}
	if w.cfg.Relay == nil || cmd.Guard.Holder == "" || cmd.Guard.Epoch == 0 {
		return empty, ErrStaleTenure
	}
	store, ok := w.cfg.Relay.Owners.(sessionstore.CarrierStore)
	if !ok {
		return empty, sessionstore.ErrCarrierUnsupported
	}
	stored, at, err := store.Carrier(ctx, rec.CallID)
	if err != nil {
		return empty, err
	}
	if at.Pending != "" || at.Generation != rec.Generation || at.Slot == rec.Slot || stored != rec || rec.Release != sessionstore.CarrierReleasing {
		return empty, ErrStaleTenure
	}
	now, err := w.cfg.Relay.Owners.Clock(ctx, rec.CallID)
	if err != nil {
		return empty, err
	}
	if now.UnixMilli() < rec.ReleaseAfter {
		return empty, sessionstore.ErrRelayTooEarly
	}
	s.mu.Lock()
	inv := s.carrierInventoryLocked()
	if inv == nil || s.unit.lease.Worker != rec.Owner || s.unit.lease.Epoch != rec.Epoch || inv.CarrierAllocation != rec.CarrierAllocation || inv.Generation != rec.Generation || s.currentLeg() == s.carrier.leg || s.pendingRestart != nil || s.fenced.Load() {
		s.mu.Unlock()
		return empty, ErrStaleTenure
	}
	// Compare the exact intent, live lease and current control tenure while the
	// local generation cannot switch. An identical store CAS is read-only.
	if err := store.CASCarrier(ctx, cmd.Guard, at, at, rec, rec); err != nil {
		s.mu.Unlock()
		return empty, err
	}
	c := s.carrier
	if s.revokedRelayLegs == nil {
		s.revokedRelayLegs = make(map[netip.AddrPort]bool)
	}
	s.revokedRelayLegs[c.leg] = true
	c.cutoff = true
	s.mu.Unlock()
	if err := c.bridge.close(); err != nil {
		return empty, err
	}
	s.mu.Lock()
	c.released = true
	s.mu.Unlock()
	return rec, nil
}
