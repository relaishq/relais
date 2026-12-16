package sessionstore

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"time"
)

// IdleObservation is a fenced snapshot of the deployment admission gate.
// A new reservation advances Sequence and withdraws the proposal.
// Outstanding stop intents independently fence dispatch.
// Generation remains the supervisor's desired generation throughout.
type IdleObservation struct {
	Generation string
	Sequence   uint64
	Proposed   bool
	// Proposer is the control epoch that last proposed or adopted this
	// proposal. Only that tenure can commit it.
	Proposer  uint64
	Busy      bool
	StoreTime time.Time
}

// ErrIdleCommitted reports that a committed idle stop retired the desired
// generation. Control exits; the next reservation starts a new generation.
var ErrIdleCommitted = errors.New("sessionstore: idle stop committed; no desired generation")

// IdleStore controls proposed retirement in the same deployment slot as admission.
type IdleStore interface {
	ObserveIdle(context.Context, ControlLease) (IdleObservation, error)
	WithdrawIdle(context.Context, ControlLease, IdleObservation) error
	// ProposeIdle compares generation and sequence, rechecks deployment work,
	// and refuses execution outside the supplied interval on the primary clock.
	// On an open proposal it records the calling tenure as the proposer.
	ProposeIdle(context.Context, ControlLease, IdleObservation, time.Time) (bool, error)
}

// The first observation installs the gate. After a committed stop the gate
// keeps its sequence but has no generation until the next reservation.
func (m *Memory) observeIdleLocked(now time.Time) (IdleObservation, error) {
	if m.wakeGeneration == "" {
		if m.idleSequence != 0 {
			return IdleObservation{}, ErrIdleCommitted
		}
		m.wakeGeneration = rand.Text()
	}
	if m.idleSequence == 0 {
		m.idleSequence = 1
	}
	m.pruneWakes(now)
	obs := IdleObservation{Generation: m.wakeGeneration, Sequence: m.idleSequence, Proposed: m.idleProposed,
		Busy: len(m.wakes)+len(m.liveMembers)+len(m.cleanupRecords) != 0, StoreTime: now}
	if obs.Proposed {
		obs.Proposer = m.idleProposer
	}
	return obs, nil
}

func (m *Memory) ObserveIdle(ctx context.Context, guard ControlLease) (IdleObservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return IdleObservation{}, err
	}
	if !m.holdsControl(guard) {
		return IdleObservation{}, ErrLeaseLost
	}
	return m.observeIdleLocked(time.Now())
}

func (m *Memory) ProposeIdle(ctx context.Context, guard ControlLease, observed IdleObservation, cutoff time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !m.holdsControl(guard) {
		return false, ErrLeaseLost
	}
	current, err := m.observeIdleLocked(time.Now())
	if errors.Is(err, ErrIdleCommitted) {
		return false, nil
	}
	if (!current.Proposed && m.dispatchFenced()) || current.Busy || current.Generation != observed.Generation || current.Sequence != observed.Sequence ||
		current.StoreTime.Before(observed.StoreTime) || !current.StoreTime.Before(cutoff) {
		return false, nil
	}
	m.idleProposed, m.idleProposer = true, guard.Epoch
	return true, nil
}

// WithdrawIdle discards only the observed proposal when reconciliation loses
// evidence. A delayed observation cannot withdraw a later proposal.
func (m *Memory) WithdrawIdle(ctx context.Context, guard ControlLease, observed IdleObservation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.holdsControl(guard) {
		return ErrLeaseLost
	}
	if m.idleProposed && m.wakeGeneration == observed.Generation && m.idleSequence == observed.Sequence {
		m.admitIdleRequest()
	}
	return nil
}

func (r *Redis) WithdrawIdle(ctx context.Context, guard ControlLease, observed IdleObservation) error {
	_, err := r.wakeOperation(ctx, "withdraw_idle", guard, "", observed.Generation, strconv.FormatUint(observed.Sequence, 10))
	return err
}

// Stop intents outlive withdrawal and the request that won the race.
func (m *Memory) dispatchFenced() bool {
	return len(m.retiringWorkers) != 0 || len(m.retiringRelays) != 0
}

func (m *Memory) admitIdleRequest() {
	if m.idleSequence != 0 {
		m.idleSequence++
		m.idleProposed = false
	}
}

func (r *Redis) ObserveIdle(ctx context.Context, guard ControlLease) (IdleObservation, error) {
	values, err := r.wakeOperation(ctx, "observe_idle", guard, "", rand.Text())
	if err != nil {
		return IdleObservation{}, err
	}
	if len(values) != 6 || values[0] == "" || (values[2] != "0" && values[2] != "1") || (values[3] != "0" && values[3] != "1") {
		return IdleObservation{}, errors.New("sessionstore: invalid idle observation")
	}
	seq, err := strconv.ParseUint(values[1], 10, 64)
	if err != nil {
		return IdleObservation{}, err
	}
	ms, err := strconv.ParseInt(values[4], 10, 64)
	if err != nil {
		return IdleObservation{}, err
	}
	obs := IdleObservation{Generation: values[0], Sequence: seq, Proposed: values[2] == "1", Busy: values[3] == "1", StoreTime: time.UnixMilli(ms)}
	if obs.Proposed {
		if obs.Proposer, err = strconv.ParseUint(values[5], 10, 64); err != nil {
			return IdleObservation{}, err
		}
	}
	return obs, nil
}

func (r *Redis) ProposeIdle(ctx context.Context, guard ControlLease, observed IdleObservation, cutoff time.Time) (bool, error) {
	reply, err := r.wakeOperation(ctx, "propose_idle", guard, "", observed.Generation, strconv.FormatUint(observed.Sequence, 10), observed.StoreTime.UnixMilli(), cutoff.UnixMilli())
	if err != nil {
		return false, err
	}
	if len(reply) != 1 || (reply[0] != "0" && reply[0] != "1") {
		return false, errors.New("sessionstore: invalid idle proposal reply")
	}
	return reply[0] == "1", nil
}

// RetirementReadiness reads existing gate state without reserving, pruning or
// initializing a generation. Dispatch still makes its own atomic decision.
type RetirementReadiness interface {
	HasIdleHistory(context.Context) (bool, error)
	DispatchFenced(context.Context) (bool, error)
}

func (m *Memory) HasIdleHistory(ctx context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.idleSequence != 0, ctx.Err()
}

func (m *Memory) DispatchFenced(ctx context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dispatchFenced(), ctx.Err()
}

func (r *Redis) HasIdleHistory(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	var fields []any
	err := r.retryRead(ctx, "idle_history", func() error {
		var err error
		fields, err = r.client.HMGet(ctx, r.controlKey()+":wake", "sequence").Result()
		return err
	})
	if err != nil {
		return false, err
	}
	return fields[0] != nil, nil
}

func (r *Redis) DispatchFenced(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	var count int64
	err := r.retryRead(ctx, "dispatch_fence", func() error {
		var err error
		count, err = r.client.HLen(ctx, r.retirementKey()).Result()
		return err
	})
	return count != 0, err
}
