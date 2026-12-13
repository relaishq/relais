package sessionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
)

// WorkerIdleStore changes a participant record only for the observed admission
// generation and exact previous bytes. Writes under a proposal require its
// exact sequence. Clearing under an open gate tolerates intervening reservations.
// Comparing a record to itself is read-only.
type WorkerIdleStore interface {
	SwapWorkerIdle(context.Context, ControlLease, IdleObservation, string, json.RawMessage, json.RawMessage) error
}

func validIdleSwap(obs IdleObservation, name string, from, to json.RawMessage) bool {
	return name != "" && obs.Generation != "" && obs.Sequence != 0 && obs.Proposed == (len(to) != 0) &&
		recordValid("idle-worker:"+name, from, maxControlKeyBytes) && recordValid("idle-worker:"+name, to, maxControlKeyBytes)
}

func (m *Memory) SwapWorkerIdle(ctx context.Context, guard ControlLease, obs IdleObservation, name string, from, to json.RawMessage) error {
	if !validIdleSwap(obs, name, from, to) {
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
	k := "idle-worker:" + name
	if m.wakeGeneration != obs.Generation || (obs.Proposed && m.idleSequence != obs.Sequence) || m.idleProposed != obs.Proposed || !bytes.Equal(m.controlRecords[k], from) {
		return ErrWakeConflict
	}
	if bytes.Equal(from, to) {
		return nil
	}
	if len(to) == 0 {
		delete(m.retiringWorkers, name)
		delete(m.controlRecords, k)
		return nil
	}
	if len(from) == 0 && len(m.controlRecords) >= MaxControlRecords {
		return ErrControlLimit
	}
	if m.controlRecords == nil {
		m.controlRecords = make(map[string]json.RawMessage)
	}
	if m.retiringWorkers == nil {
		m.retiringWorkers = make(map[string]bool)
	}
	m.retiringWorkers[name] = true
	m.controlRecords[k] = bytes.Clone(to)
	return nil
}

func (r *Redis) SwapWorkerIdle(ctx context.Context, guard ControlLease, obs IdleObservation, name string, from, to json.RawMessage) error {
	if !validIdleSwap(obs, name, from, to) {
		return ErrWakeConflict
	}
	proposed := "0"
	if obs.Proposed {
		proposed = "1"
	}
	_, err := r.wakeOperation(ctx, "worker_idle", guard, name, obs.Generation, strconv.FormatUint(obs.Sequence, 10), proposed, string(from), string(to), MaxControlRecords)
	return err
}
