package sessionstore

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"time"
)

// CarrierAllocation describes one live allocation. The nonce survives ICE
// rollback and distinguishes two allocations even when TURN reuses an address.
type CarrierAllocation struct {
	Nonce     string         `json:"nonce"`
	Public    netip.AddrPort `json:"public"`
	Private   netip.AddrPort `json:"private"`
	SlotEpoch uint64         `json:"slot_epoch"`
}

const (
	CarrierActive         = "active"
	CarrierReleasing      = "releasing"
	CarrierReleased       = "released"
	CarrierFunctionLimit  = "cold_carrier_function_limit"
	CarrierRecoveryFailed = "relay_change_failed"
	ColdPathUnreachable   = "cold_path_unreachable"
)

// CarrierRecord is retained with the session's terminal receipt. All deadline
// fields are Unix milliseconds on the session store clock. Attempt deadlines
// are unset until an R1 change is published.
type CarrierRecord struct {
	CarrierAllocation
	CallID       string  `json:"call_id"`
	Owner        OwnerID `json:"owner"`
	Epoch        uint64  `json:"epoch"`
	Slot         string  `json:"slot"`
	Generation   uint64  `json:"generation"`
	AttemptEpoch uint64  `json:"attempt_control_epoch,omitempty"`
	PreSwitchBy  int64   `json:"pre_switch_by,omitempty"`
	OuterBy      int64   `json:"outer_by,omitempty"`
	Release      string  `json:"release"`
	ReleaseAfter int64   `json:"release_after,omitempty"`
	End          string  `json:"end,omitempty"`
}

// A carrier call uses a longer ufrag than ordinary, 16-character IDs. The
// prefix is a lookup hint only; every decision uses the fenced store record.
func IsCarrierCall(id string) bool { return len(id) == 20 && strings.HasPrefix(id, "turn") }

type carrierConfirmationKey struct{}

// WithCarrierConfirmation requires the saved per-MID evidence to still match
// when committing the release intent or deciding to roll back.
func WithCarrierConfirmation(ctx context.Context, proof RelayConfirmation) context.Context {
	return context.WithValue(ctx, carrierConfirmationKey{}, proof)
}

// CarrierStore binds the private allocation to the session lease. Staging an
// R1 change records its control epoch and store-clock deadlines. An identical
// CAS checks the live tenure and the worker command without changing the record.
type CarrierStore interface {
	SupportsCarriers() bool
	ClaimCarrier(context.Context, ControlLease, string, OwnerID, time.Duration, CarrierAllocation) (Lease, error)
	Carrier(context.Context, string) (CarrierRecord, RelayAssignment, error)
	CASCarrier(context.Context, ControlLease, RelayAssignment, RelayAssignment, CarrierRecord, CarrierRecord) error
}

var ErrCarrierUnsupported = errors.New("sessionstore: TURN carrier requires atomic session and control fencing; Redis Cluster is unsupported")

func initialCarrier(id string, owner OwnerID, epoch uint64, alloc CarrierAllocation) CarrierRecord {
	return CarrierRecord{CarrierAllocation: alloc, CallID: id, Owner: owner, Epoch: epoch, Slot: "turn:" + id, Release: CarrierActive}
}

func (a CarrierAllocation) valid() bool {
	return a.Nonce != "" && len(a.Nonce) <= 128 && a.SlotEpoch != 0 && a.Public.IsValid() && a.Public.Port() != 0 && a.Private.IsValid() && a.Private.Port() != 0
}

func (*Memory) SupportsCarriers() bool { return true }

func (m *Memory) ClaimCarrier(ctx context.Context, guard ControlLease, id string, owner OwnerID, ttl time.Duration, a CarrierAllocation) (Lease, error) {
	if !valid(id, owner, ttl) || !a.valid() {
		return Lease{}, ErrRelayTransition
	}
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holdsControl(guard) {
		return Lease{}, ErrLeaseLost
	}
	if _, ok := m.leases[id]; ok {
		return Lease{}, ErrLeaseHeld
	}
	l := m.claimLocked(ctx, id, owner, ttl)
	rec := initialCarrier(id, owner, l.Epoch, a)
	if m.carriers == nil {
		m.carriers = make(map[string]CarrierRecord)
	}
	if m.relayAssignments == nil {
		m.relayAssignments = make(map[string]RelayAssignment)
	}
	if m.relayConfirmations == nil {
		m.relayConfirmations = make(map[string][3]string)
	}
	m.carriers[id] = rec
	m.relayAssignments[id] = RelayAssignment{Slot: rec.Slot}
	m.relayConfirmations[id] = [3]string{RelayConfirmDecode}
	return l, nil
}

func (m *Memory) Carrier(ctx context.Context, id string) (CarrierRecord, RelayAssignment, error) {
	if err := ctx.Err(); err != nil {
		return CarrierRecord{}, RelayAssignment{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.carriers[id]
	at := m.relayAssignments[id]
	expires := m.leases[id].ExpiresAt.Add(EndedRetention)
	if e, ok := m.ended[id]; ok {
		expires = e.ExpiresAt
		at = e.assignment
	}
	if !ok || !time.Now().Before(expires) {
		return CarrierRecord{}, RelayAssignment{}, ErrNotFound
	}
	return r, at, nil
}

func validCarrierUpdate(at, next RelayAssignment, from, to CarrierRecord) bool {
	if at != next && (next.Slot != at.Slot || !validRelayTransition(at, next) || to.Release != CarrierActive) {
		return false
	}
	gen := next.Generation
	if next.Pending != "" {
		gen++
	}
	if from.CallID != to.CallID || from.Owner != to.Owner || from.Epoch != to.Epoch || from.CarrierAllocation != to.CarrierAllocation || from.Slot != to.Slot || from.End != "" || from.Release == CarrierReleased || to.Generation != gen || to.Generation < from.Generation {
		return false
	}
	if to.End != "" {
		if to.End == CarrierRecoveryFailed {
			return to.Release == CarrierReleased && (at.Pending == from.Slot || at.Slot == from.Slot && at.Generation > 0)
		}
		return (to.End == CarrierFunctionLimit || to.End == ColdPathUnreachable || to.End == "ended") && at.Slot == from.Slot && to.Release == CarrierReleased
	}
	switch to.Release {
	case CarrierActive:
		return from.Release == CarrierActive || (at.Slot == from.Slot || next.Pending == from.Slot) && to.Generation > from.Generation
	case CarrierReleasing:
		return (from.Release == CarrierActive || from == to) && at.Pending == "" && at.Slot != from.Slot && to.ReleaseAfter > 0
	case CarrierReleased:
		// A confirmed missing allocation on R1 can also retire while a rollback is pending.
		return at.Slot != from.Slot
	}
	return false
}

func (m *Memory) CASCarrier(ctx context.Context, guard ControlLease, at, next RelayAssignment, from, to CarrierRecord) error {
	if !validCarrierUpdate(at, next, from, to) {
		return ErrRelayTransition
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holdsControl(guard) {
		return ErrLeaseLost
	}
	if proof, ok := ctx.Value(carrierConfirmationKey{}).(RelayConfirmation); ok {
		mode, state, episode, err := encodeRelayConfirmation(proof)
		if err != nil {
			return err
		}
		if m.relayConfirmations[from.CallID] != [3]string{mode, state, episode} || !sameCommit(m.relayCommits[from.CallID], proof.Commit) {
			return ErrRelayConflict
		}
	}
	if m.carriers[from.CallID] != from {
		return ErrRelayConflict
	}
	l := m.leases[from.CallID]
	if l.Epoch == 0 || !time.Now().Before(l.ExpiresAt) {
		if l.Epoch != 0 {
			m.retireLease(l, false)
		}
		e := m.ended[from.CallID]
		if to.Release != CarrierReleased || e.Worker != from.Owner || e.Epoch != from.Epoch || !time.Now().Before(e.ExpiresAt) || at != e.assignment {
			return ErrLeaseLost
		}
	} else if l.Worker != from.Owner || l.Epoch != from.Epoch || m.relayAssignments[from.CallID] != at {
		return ErrRelayConflict
	}
	if at == next && from == to {
		return nil
	}
	if at != next {
		m.relayAssignments[from.CallID] = next
		if at.Pending != "" {
			if m.relayCommits == nil {
				m.relayCommits = make(map[string]RelayCommit)
			}
			c := m.relayCommits[from.CallID]
			c.Retired = next.Generation
			m.relayCommits[from.CallID] = c
		}
	}
	m.carriers[from.CallID] = to
	return nil
}
