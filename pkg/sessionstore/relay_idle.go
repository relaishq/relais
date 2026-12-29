package sessionstore

import (
	"context"
	"maps"
	"unicode/utf8"
)

// RelayIdleProposal identifies one slot's preparation under the deployment gate.
type RelayIdleProposal struct {
	Slot, Generation string
	Sequence         uint64
}

type RelayIdleRoster struct {
	RelayIdleProposal
	Members   []string
	Forwarder string
	Epoch     uint64
}

// Epoch zero identifies a joined observer. A forwarder signs its exact nonzero epoch.
type RelayIdleReceipt struct {
	RelayIdleProposal
	Instance string
	Epoch    uint64
}

// RelayIdleStore is the control-fenced half of same-host retirement.
// CompleteRelayIdle requires the runtime to first establish release of the
// matching tenure in the separate relay slot.
type RelayIdleStore interface {
	FreezeRelayIdle(context.Context, ControlLease, RelayIdleRoster) error
	PrepareRelayIdleStop(context.Context, ControlLease, RelayIdleReceipt) error
	CheckRelayIdleReceipts(context.Context, ControlLease, RelayIdleRoster) error
	CompleteRelayIdle(context.Context, ControlLease, RelayIdleRoster) error
}

// RelayIdleMember is the process-local authority used by the runtime socket.
type RelayIdleMember interface {
	CheckRelayIdleMember(context.Context, RelayIdleReceipt) error
	RecordRelayIdleReceipt(context.Context, RelayIdleReceipt) error
	// RelayStopWithdrawn reports whether the instance is a recorded stop target
	// while no proposal is open. It stays true until that process exits: only
	// its successor's evidence clears the record, and the record refuses both
	// dispatch and a new proposal.
	RelayStopWithdrawn(ctx context.Context, slot, instance string) (bool, error)
}

const (
	maxIdleRelayMembers = 64
	maxIdleRelaySlots   = 64
)

func validRelayIdleID(id string) bool {
	return id != "" && len(id) <= maxControlKeyBytes && utf8.ValidString(id)
}

func (p RelayIdleProposal) valid() bool {
	return validRelayIdleID(p.Slot) && validRelayIdleID(p.Generation) && p.Sequence != 0
}

func (r RelayIdleRoster) expected() (map[string]uint64, error) {
	if !r.valid() || r.Epoch == 0 || len(r.Members) == 0 || len(r.Members) > maxIdleRelayMembers {
		return nil, ErrWakeConflict
	}
	expected := make(map[string]uint64, len(r.Members))
	for _, id := range r.Members {
		if _, exists := expected[id]; !validRelayIdleID(id) || exists {
			return nil, ErrWakeConflict
		}
		expected[id] = 0
	}
	if _, ok := expected[r.Forwarder]; !ok {
		return nil, ErrWakeConflict
	}
	expected[r.Forwarder] = r.Epoch
	return expected, nil
}

type relayIdleSlot struct {
	expected map[string]uint64
	joined   map[string]bool
	released bool
}

// Like the Redis hash header, frozen rows belong to one proposal. The first
// freeze under a later proposal replaces them.
func (m *Memory) currentRelayIdle(p RelayIdleProposal) bool {
	return m.idleProposed && m.wakeGeneration == p.Generation && m.idleSequence == p.Sequence &&
		m.idleRelayHeader.Generation == p.Generation && m.idleRelayHeader.Sequence == p.Sequence
}

func (m *Memory) FreezeRelayIdle(ctx context.Context, guard ControlLease, r RelayIdleRoster) error {
	return m.relayIdleRoster(ctx, guard, r, "freeze")
}

func (m *Memory) CheckRelayIdleReceipts(ctx context.Context, guard ControlLease, r RelayIdleRoster) error {
	return m.relayIdleRoster(ctx, guard, r, "joined")
}

func (m *Memory) CompleteRelayIdle(ctx context.Context, guard ControlLease, r RelayIdleRoster) error {
	return m.relayIdleRoster(ctx, guard, r, "complete")
}

func (m *Memory) relayIdleRoster(ctx context.Context, guard ControlLease, r RelayIdleRoster, op string) error {
	expected, err := r.expected()
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.holdsControl(guard) {
		return ErrLeaseLost
	}
	if op == "freeze" && m.idleProposed && m.wakeGeneration == r.Generation && m.idleSequence == r.Sequence &&
		(m.idleRelayHeader.Generation != r.Generation || m.idleRelayHeader.Sequence != r.Sequence) {
		m.idleRelays, m.idleRelayHeader = nil, RelayIdleProposal{Generation: r.Generation, Sequence: r.Sequence}
	}
	if !m.currentRelayIdle(r.RelayIdleProposal) {
		return ErrWakeConflict
	}
	slot := m.idleRelays[r.Slot]
	if slot == nil {
		if op != "freeze" {
			return ErrWakeConflict
		}
		if len(m.idleRelays) >= maxIdleRelaySlots {
			return ErrControlLimit
		}
		if m.idleRelays == nil {
			m.idleRelays = make(map[string]*relayIdleSlot)
		}
		m.idleRelays[r.Slot] = &relayIdleSlot{expected: expected, joined: make(map[string]bool)}
		return nil
	}
	if !maps.Equal(slot.expected, expected) {
		return ErrWakeConflict
	}
	if op != "freeze" {
		if len(slot.joined) != len(expected) {
			return ErrWakeConflict
		}
		if op == "complete" {
			slot.released = true
		}
	}
	return nil
}

// PrepareRelayIdleStop persists the exact destination before the socket write.
func (m *Memory) PrepareRelayIdleStop(ctx context.Context, guard ControlLease, r RelayIdleReceipt) error {
	return m.relayIdleMember(ctx, &guard, r, false)
}

func (m *Memory) CheckRelayIdleMember(ctx context.Context, r RelayIdleReceipt) error {
	return m.relayIdleMember(ctx, nil, r, false)
}

func (m *Memory) RecordRelayIdleReceipt(ctx context.Context, r RelayIdleReceipt) error {
	return m.relayIdleMember(ctx, nil, r, true)
}

func (m *Memory) RelayStopWithdrawn(ctx context.Context, slot, instance string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, target := m.relayTargetsLocked(slot)[instance]
	return target && !m.idleProposed, ctx.Err()
}

func (m *Memory) relayIdleMember(ctx context.Context, guard *ControlLease, r RelayIdleReceipt, record bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if guard != nil && !m.holdsControl(*guard) {
		return ErrLeaseLost
	}
	slot := m.idleRelays[r.Slot]
	if slot == nil || !m.currentRelayIdle(r.RelayIdleProposal) {
		return ErrWakeConflict
	}
	if epoch, ok := slot.expected[r.Instance]; !ok || epoch != r.Epoch {
		return ErrWakeConflict
	}
	if record {
		slot.joined[r.Instance] = true
	} else {
		if m.retiringRelays == nil {
			m.retiringRelays = make(map[RelayIdleReceipt]bool)
		}
		m.retiringRelays[r] = true
	}
	return nil
}

// RelayRetirement is one slot's dispatch fence: the instances that may have
// received a stop, with their role epochs, and the relaunch evidence for each.
type RelayRetirement struct {
	Slot     string
	Targets  map[string]uint64 // instance -> role epoch; zero for an observer
	Rejoined map[string]string // stopped instance -> fresh instance at the same runtime socket
	raw      [2]string         // exact stored fields for the Redis comparison
}

// Relaunched reports whether a fresh process replaced every target at its runtime socket.
func (r RelayRetirement) Relaunched() bool {
	if len(r.Targets) == 0 {
		return false
	}
	for id := range r.Targets {
		if r.Rejoined[id] == "" {
			return false
		}
	}
	return true
}

// RelayRetirementStore lets control reopen dispatch after a slot's stopped
// members relaunched. The clear compares the exact fence and evidence under
// the current control lease and generation while no proposal is open.
type RelayRetirementStore interface {
	RelayRetirements(context.Context) ([]RelayRetirement, error)
	ClearRelayRetirement(context.Context, ControlLease, IdleObservation, RelayRetirement) error
}

// RelayRejoin is the relaunched member's evidence. The caller holds the runtime
// socket lock, which proves the predecessor process at that socket has exited.
// Only a recorded stop target gains evidence, and only while no proposal is open.
type RelayRejoin interface {
	RecordRelayRejoin(ctx context.Context, slot, generation, predecessor, instance string) error
}

func (m *Memory) relayTargetsLocked(slot string) map[string]uint64 {
	var targets map[string]uint64
	for r := range m.retiringRelays {
		if r.Slot == slot {
			if targets == nil {
				targets = make(map[string]uint64)
			}
			targets[r.Instance] = max(targets[r.Instance], r.Epoch)
		}
	}
	return targets
}

func (m *Memory) RecordRelayRejoin(ctx context.Context, slot, generation, predecessor, instance string) error {
	if !validRelayIdleID(slot) || !validRelayIdleID(generation) || !validRelayIdleID(predecessor) || !validRelayIdleID(instance) {
		return ErrWakeConflict
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.wakeGeneration != generation || m.idleProposed {
		return ErrWakeConflict
	}
	if _, target := m.relayTargetsLocked(slot)[predecessor]; !target {
		return nil
	}
	if m.relayRejoins == nil {
		m.relayRejoins = make(map[string]map[string]string)
	}
	if m.relayRejoins[slot] == nil {
		m.relayRejoins[slot] = make(map[string]string)
	}
	m.relayRejoins[slot][predecessor] = instance
	return nil
}

func (m *Memory) RelayRetirements(ctx context.Context) ([]RelayRetirement, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	slots := make(map[string]bool)
	for r := range m.retiringRelays {
		slots[r.Slot] = true
	}
	out := make([]RelayRetirement, 0, len(slots))
	for slot := range slots {
		out = append(out, RelayRetirement{Slot: slot, Targets: m.relayTargetsLocked(slot), Rejoined: maps.Clone(m.relayRejoins[slot])})
	}
	return out, ctx.Err()
}

func (m *Memory) ClearRelayRetirement(ctx context.Context, guard ControlLease, obs IdleObservation, r RelayRetirement) error {
	if obs.Proposed || !r.Relaunched() {
		return ErrWakeConflict
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.holdsControl(guard) {
		return ErrLeaseLost
	}
	if m.wakeGeneration != obs.Generation || m.idleProposed {
		return ErrWakeConflict
	}
	targets := m.relayTargetsLocked(r.Slot)
	if targets == nil && m.relayRejoins[r.Slot] == nil {
		return nil // An earlier clear committed and its reply was lost.
	}
	if !maps.Equal(targets, r.Targets) || !maps.Equal(m.relayRejoins[r.Slot], r.Rejoined) {
		return ErrWakeConflict
	}
	for receipt := range m.retiringRelays {
		if receipt.Slot == r.Slot {
			delete(m.retiringRelays, receipt)
		}
	}
	delete(m.relayRejoins, r.Slot)
	return nil
}
