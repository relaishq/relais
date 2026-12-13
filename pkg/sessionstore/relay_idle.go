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

func (m *Memory) currentRelayIdle(p RelayIdleProposal) bool {
	return m.idleProposed && m.wakeGeneration == p.Generation && m.idleSequence == p.Sequence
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
