package sessionstore

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"time"
)

// IdleCommit is control's final stop decision for one proposal (ADR 0017
// section 3). Cutoff is on the primary clock and already excludes the
// clock-step margin. Forwarders are the relay instances control last saw
// serving; each must be the forwarder of a released slot of this proposal.
type IdleCommit struct {
	Generation string
	Sequence   uint64
	Cutoff     time.Time
	Forwarders []string
}

// IdleCommitStore commits idle in the deployment slot that orders first-call
// reservations. CommitIdle returns false without effect unless the proposing
// tenure still holds control, the proposal is current, the deployment has no
// pending or live work, and every stop target has its receipt. A commit
// retires the desired generation and releases exactly the committing tenure.
// Epoch history, ended markers, usage facts, stop fences and receipts remain.
type IdleCommitStore interface {
	CommitIdle(context.Context, ControlLease, IdleCommit) (bool, error)
	// IdleCommitted rereads the primary after a lost reply. Only a commit can
	// replace or remove a desired generation.
	IdleCommitted(ctx context.Context, generation string) (bool, error)
	RelayIdleState(context.Context) (RelayIdleState, error)
}

// RelayIdleState is the frozen relay retirement of the latest proposal.
type RelayIdleState struct {
	Generation string
	Sequence   uint64
	Slots      map[string]RelayIdleSlot
}

// RelayIdleSlot is one frozen slot. Members maps each instance to its role
// epoch (zero for an observer). Released follows exact tenure release.
type RelayIdleSlot struct {
	Members  map[string]uint64
	Joined   map[string]bool
	Released bool
}

// Forwarder returns the slot's frozen forwarder instance.
func (s RelayIdleSlot) Forwarder() string {
	for id, epoch := range s.Members {
		if epoch != 0 {
			return id
		}
	}
	return ""
}

func (c IdleCommit) valid() bool {
	if c.Generation == "" || c.Sequence == 0 || len(c.Forwarders) == 0 || len(c.Forwarders) > maxIdleRelaySlots {
		return false
	}
	for _, id := range c.Forwarders {
		if !validRelayIdleID(id) {
			return false
		}
	}
	return true
}

// workerIdleReceipt is the part of mediaworker.IdleWorkerRecord the commit checks.
type workerIdleReceipt struct {
	Target struct {
		Generation string `json:"generation"`
		Sequence   uint64 `json:"sequence"`
	} `json:"target"`
	Confirmed bool `json:"confirmed"`
}

func workerRetired(raw []byte, generation string, sequence uint64) bool {
	var r workerIdleReceipt
	return raw != nil && json.Unmarshal(raw, &r) == nil && r.Confirmed && r.Target.Generation == generation && r.Target.Sequence == sequence
}

func (m *Memory) workerRetiredLocked(name, generation string, sequence uint64) bool {
	return workerRetired(m.controlRecords["idle-worker:"+name], generation, sequence)
}

func (m *Memory) CommitIdle(ctx context.Context, guard ControlLease, c IdleCommit) (bool, error) {
	if !c.valid() {
		return false, errors.New("sessionstore: invalid idle commit")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !m.holdsControl(guard) {
		return false, ErrLeaseLost
	}
	now := time.Now()
	m.pruneWakes(now)
	if m.wakeGeneration != c.Generation || m.idleSequence != c.Sequence || !m.idleProposed || m.idleProposer != guard.Epoch ||
		!now.Before(c.Cutoff) || len(m.wakes)+len(m.liveMembers)+len(m.cleanupRecords) != 0 || len(m.relayRejoins) != 0 {
		return false, nil
	}
	for key := range m.controlRecords {
		if name, ok := strings.CutPrefix(key, "worker:"); ok && !m.workerRetiredLocked(name, c.Generation, c.Sequence) {
			return false, nil
		}
	}
	for name := range m.retiringWorkers {
		if !m.workerRetiredLocked(name, c.Generation, c.Sequence) {
			return false, nil
		}
	}
	header := m.idleRelayHeader
	if len(m.idleRelays) != 0 && (header.Generation != c.Generation || header.Sequence != c.Sequence) {
		return false, nil
	}
	for _, slot := range m.idleRelays {
		if !slot.released {
			return false, nil
		}
	}
	for _, id := range c.Forwarders {
		found := false
		for _, slot := range m.idleRelays {
			found = found || slot.expected[id] != 0
		}
		if !found || header.Generation != c.Generation || header.Sequence != c.Sequence {
			return false, nil
		}
	}
	for r := range m.retiringRelays {
		slot := m.idleRelays[r.Slot]
		if slot == nil || header.Generation != c.Generation || header.Sequence != c.Sequence {
			return false, nil
		}
		if epoch, ok := slot.expected[r.Instance]; !ok || epoch != r.Epoch {
			return false, nil
		}
	}
	m.wakeGeneration = ""
	m.admitIdleRequest()
	m.controlLease.Holder, m.controlLease.ExpiresAt = "", time.Time{}
	return true, nil
}

func (m *Memory) IdleCommitted(ctx context.Context, generation string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wakeGeneration != generation, ctx.Err()
}

func (m *Memory) RelayIdleState(ctx context.Context) (RelayIdleState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := RelayIdleState{Generation: m.idleRelayHeader.Generation, Sequence: m.idleRelayHeader.Sequence, Slots: make(map[string]RelayIdleSlot, len(m.idleRelays))}
	for id, slot := range m.idleRelays {
		state.Slots[id] = RelayIdleSlot{Members: maps.Clone(slot.expected), Joined: maps.Clone(slot.joined), Released: slot.released}
	}
	return state, ctx.Err()
}

func (r *Redis) CommitIdle(ctx context.Context, guard ControlLease, c IdleCommit) (bool, error) {
	if !c.valid() {
		return false, errors.New("sessionstore: invalid idle commit")
	}
	forwarders, err := json.Marshal(c.Forwarders)
	if err != nil {
		return false, err
	}
	reply, err := r.wakeOperation(ctx, "commit_idle", guard, "", c.Generation, strconv.FormatUint(c.Sequence, 10), c.Cutoff.UnixMilli(), string(forwarders))
	if err != nil {
		return false, err
	}
	if len(reply) != 1 || (reply[0] != "0" && reply[0] != "1") {
		return false, errors.New("sessionstore: invalid idle commit reply")
	}
	return reply[0] == "1", nil
}

func (r *Redis) IdleCommitted(ctx context.Context, generation string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	var current []any
	err := r.retryRead(ctx, "idle_committed", func() error {
		var err error
		current, err = r.client.HMGet(ctx, r.controlKey()+":wake", "generation").Result()
		return err
	})
	if err != nil {
		return false, err
	}
	return current[0] != generation, nil
}

func (r *Redis) RelayIdleState(ctx context.Context) (RelayIdleState, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	var fields map[string]string
	err := r.retryRead(ctx, "relay_idle_state", func() error {
		var err error
		fields, err = r.client.HGetAll(ctx, r.controlKey()+":idle-relays").Result()
		return err
	})
	if err != nil {
		return RelayIdleState{}, err
	}
	state := RelayIdleState{Generation: fields["generation"], Slots: make(map[string]RelayIdleSlot)}
	if raw := fields["sequence"]; raw != "" {
		if state.Sequence, err = strconv.ParseUint(raw, 10, 64); err != nil {
			return RelayIdleState{}, err
		}
	}
	for field, raw := range fields {
		id, ok := strings.CutPrefix(field, "roster:")
		if !ok {
			continue
		}
		var epochs map[string]string
		var progress struct {
			Joined   map[string]bool `json:"joined"`
			Released bool            `json:"released"`
		}
		if err := json.Unmarshal([]byte(raw), &epochs); err != nil {
			return RelayIdleState{}, err
		}
		if err := json.Unmarshal([]byte(fields["state:"+id]), &progress); err != nil {
			return RelayIdleState{}, err
		}
		slot := RelayIdleSlot{Members: make(map[string]uint64, len(epochs)), Joined: progress.Joined, Released: progress.Released}
		for member, epoch := range epochs {
			if slot.Members[member], err = strconv.ParseUint(epoch, 10, 64); err != nil {
				return RelayIdleState{}, err
			}
		}
		state.Slots[id] = slot
	}
	return state, nil
}
