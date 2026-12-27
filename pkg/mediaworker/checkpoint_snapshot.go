package mediaworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/workerprobe"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/metrics"
	"github.com/relaishq/relais/pkg/sessionstore"
)

func (c *sessionCheckpoint) snapshotBytes() ([]byte, error) {
	return c.snapshotBytesAt(time.Time{})
}

func (c *sessionCheckpoint) snapshotBytesAt(captured time.Time) ([]byte, error) {
	data, _, err := c.captureSnapshotAt(captured)
	return data, err
}

// captureSnapshotAt returns the exact owned pair encoded in this snapshot.
func (c *sessionCheckpoint) captureSnapshotAt(captured time.Time) ([]byte, agentState, error) {
	return c.captureSnapshotCandidate(captured, nil)
}

func (c *sessionCheckpoint) captureSnapshotCandidate(captured time.Time, candidate *agentState) ([]byte, agentState, error) {
	data, pair, _, err := c.captureSnapshotCandidateMode(captured, candidate, false)
	return data, pair, err
}

func (c *sessionCheckpoint) captureSnapshotCandidateMode(captured time.Time, candidate *agentState, writing bool) ([]byte, agentState, dtlsSequenceCheckpoint, error) {
	s := c.session
	s.mu.Lock()
	if s.pendingRestart != nil && s.state.ICE.LocalUfrag == s.pendingRestart.ice.LocalUfrag {
		s.mu.Unlock()
		return nil, agentState{}, dtlsSequenceCheckpoint{}, ErrNotEstablished
	}
	if s.fenced.Load() || s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, agentState{}, dtlsSequenceCheckpoint{}, errHandedOver
	}
	if s.dtlsConn == nil || s.srtpIn == nil {
		s.mu.Unlock()
		return nil, agentState{}, dtlsSequenceCheckpoint{}, ErrNotEstablished
	}
	dtlsState, ok := s.dtlsConn.ConnectionState()
	var binary []byte
	var next dtlsSequenceCheckpoint
	// Arm at the capture boundary, before releasing the packet lock. Waiting
	// until encoding or PutState would leave an unbounded tail before the
	// first write can commit. Read-only snapshots and admission do not arm it.
	if ok && writing && !c.dtls.armed() {
		var err error
		binary, err = dtlsState.MarshalBinary()
		if err != nil {
			s.mu.Unlock()
			return nil, agentState{}, dtlsSequenceCheckpoint{}, fmt.Errorf("mediaworker: snapshot DTLS: %w", err)
		}
		serialized, err := decodeDTLSSerializedState(binary)
		if err != nil {
			s.mu.Unlock()
			return nil, agentState{}, dtlsSequenceCheckpoint{}, err
		}
		next = dtlsSequenceCheckpoint{epoch: serialized.LocalEpoch, next: serialized.SequenceNumber}
		if err := c.dtls.arm(next); err != nil {
			s.mu.Unlock()
			return nil, agentState{}, dtlsSequenceCheckpoint{}, err
		}
	}
	state := s.snapshotState()
	if !captured.IsZero() {
		state.Checkpoint.CapturedAt = captured
		state.Checkpoint.Successes++ // only durable if this put succeeds
		if !c.lastCheckpoint.IsZero() {
			state.Checkpoint.AgeAtCapture = time.Since(c.lastCheckpoint)
		}
	}
	s.checkpointRates(&state.Checkpoint)
	state.SRTP.Inbound = maps.Clone(state.SRTP.Inbound)
	state.SRTP.Received = maps.Clone(state.SRTP.Received)
	if candidate != nil {
		state.Agent = cloneAgentState(*candidate)
	} else {
		state.Agent = cloneAgentState(state.Agent)
	}
	if s.unit.agent != nil && s.unit.agent.v2 != nil && s.unit.agent.v2.bridge != nil {
		s.projectBridgeLocked(state.Agent.V2)
	}
	s.projectModelLocked(state.Agent.V2)
	s.projectModelInputLocked(&state.Agent)
	var split *componentSnapshotState
	if s.componentMode {
		history := s.componentHistory
		if state.Agent.V2 != nil {
			history = state.Agent.History
		}
		split = &componentSnapshotState{history: bytes.Clone(history)}
	}
	// Certificate/key byte slices are immutable throughout a session.
	s.mu.Unlock()
	if !ok {
		return nil, agentState{}, dtlsSequenceCheckpoint{}, errors.New("mediaworker: DTLS connection state unavailable")
	}
	if binary == nil {
		var err error
		binary, err = dtlsState.MarshalBinary()
		if err != nil {
			return nil, agentState{}, dtlsSequenceCheckpoint{}, fmt.Errorf("mediaworker: snapshot DTLS: %w", err)
		}
		if writing {
			serialized, err := decodeDTLSSerializedState(binary)
			if err != nil {
				return nil, agentState{}, dtlsSequenceCheckpoint{}, err
			}
			next = dtlsSequenceCheckpoint{epoch: serialized.LocalEpoch, next: serialized.SequenceNumber}
		}
	}
	now := captured
	if now.IsZero() {
		now = s.taskNow()
	}
	if state.Agent.V2 != nil {
		state.Agent.V2.Quota = c.captureSnapshotQuota(now)
	}
	value := snapshot{Version: state.Version, State: state, DTLSConnection: binary, split: split}
	data, err := json.Marshal(value)
	if err == nil && state.Agent.V2 != nil && !captured.IsZero() && split == nil {
		// The fixed-width balance has the same encoded size before/after debit.
		// Commit it only if the enclosing fenced write succeeds.
		quota := state.Agent.V2.Quota
		available, parseErr := quota.balance()
		if parseErr != nil {
			return nil, agentState{}, dtlsSequenceCheckpoint{}, parseErr
		}
		cost := uint64(len(data) + snapshotEnvelopeBytes)
		if available > cost {
			quota.Balance = quotaBalance(available - cost)
		} else {
			quota.Balance = quotaBalance(0)
		}
		data, err = json.Marshal(value)
	}
	if err == nil && (state.Agent.V2 != nil || split != nil) {
		err = c.checkSnapshotSize(data)
	}
	// Return the counter from this owned connection-state capture, never a live
	// counter read after PutState or a second parse of the full snapshot JSON.
	return data, state.Agent, next, err
}

// Snapshot ordering: copy+put is serialized by snapshotMu, preventing an old
// copy from overwriting a newer one. Copy under mu; encode/store outside it.
// Persist after handshake/resume, every configurable 100 ms, and on ROC or
// first-packet changes. Wakeups coalesce without storage on the packet path.

// errCheckpointSkipped is not a durable acknowledgment. Resume and replay
// reservations use force=true and cannot skip their required checkpoint.
var errCheckpointSkipped = errors.New("mediaworker: checkpoint rate limited")

func (c *sessionCheckpoint) persistSnapshotBudget(parent context.Context, force, intent bool) error {
	return c.persistSnapshotBudgetMode(parent, force, intent, nil)
}

// Restart holds snapshotMu across conversation selection and its lineage write.
// Notifications are returned to that owner and run only after unlock.
func (c *sessionCheckpoint) persistSnapshotBudgetMode(parent context.Context, force, intent bool, notifications *[]func()) error {
	s := c.session
	forcedStarted := time.Now()
	measuredForced := false
	defer func() {
		if measuredForced {
			ns := uint64(time.Since(forcedStarted))
			s.worker.metrics.forcedWallNS.Add(ns)
			for {
				old := s.worker.metrics.forcedMaxNS.Load()
				if ns <= old || s.worker.metrics.forcedMaxNS.CompareAndSwap(old, ns) {
					break
				}
			}
		}
	}()

	if s.worker.cfg.Relay == nil {
		return nil
	}
	// Serialize copy+put so an older copy cannot overwrite a newer one. The
	// packet lock is never held during encoding or the fenced store operation.
	if notifications == nil {
		c.snapshotMu.Lock()
	}
	var settled, acknowledged func()
	defer func() {
		if notifications == nil {
			c.snapshotMu.Unlock()
		}
		for _, notify := range []func(){settled, acknowledged} {
			if notify == nil {
				continue
			}
			if notifications != nil {
				*notifications = append(*notifications, notify)
			} else {
				notify()
			}
		}
	}()
	if c.componentPending != nil {
		ctx, cancel := context.WithTimeout(parent, ownershipTimeout)
		var err error
		settled, err = c.settleComponentWrite(ctx)
		cancel()
		if err != nil {
			c.fenceLostLease(err)
			return err
		}
	}
	s.mu.Lock()
	if notifications == nil && s.unit.agent != nil && s.unit.agent.v2 != nil && s.unit.agent.v2.bridge != nil && s.unit.agent.v2.bridge.restart != nil {
		request := *s.unit.agent.v2.bridge.restart
		request.ctx = s.ctx
		request.done = make(chan error, 1)
		s.mu.Unlock()
		select {
		case s.unit.agent.v2.bridge.restarts <- request:
		default:
		}
		return errCheckpointSkipped
	}
	v2 := s.unit.agentState.V2 != nil
	if v2 && (s.fenced.Load() || s.ctx.Err() != nil) {
		s.mu.Unlock()
		return errHandedOver
	}
	changed := !agentStateEqual(s.unit.agentState, c.durableAgent)
	tooSoon := c.snapshotStored.Load() && time.Since(c.lastCheckpoint) < s.worker.cfg.Agent.SaveInterval
	if !force && changed && tooSoon {
		s.mu.Unlock()
		return c.noteSnapshotSkip(checkpointSkipInterval)
	}
	if v2 {
		c.snapshotBudgetMu.Lock()
		c.snapshotWriteInFlight = true
		c.snapshotBudgetMu.Unlock()
	}
	s.mu.Unlock()
	if v2 {
		defer func() {
			c.snapshotBudgetMu.Lock()
			// An unresolved write may still publish. Its maximum reservation survives
			// the local timeout until tuple settlement proves its outcome.
			c.snapshotWriteInFlight = c.componentPending != nil
			c.snapshotBudgetMu.Unlock()
		}()
	}
	ctx, cancel := context.WithTimeout(parent, ownershipTimeout)
	defer cancel()
	s.mu.Lock()
	s.state.Checkpoint.Attempts++
	if v2 && intent {
		s.worker.metrics.forcedAttempts.Add(1)
		measuredForced = true
	}
	s.mu.Unlock()
	clockSent := time.Now()
	sequence, captured, err := c.captureClock(ctx)
	if err == nil {
		s.mu.Lock()
		s.unit.observeStoreClock(captured, clockSent)
		s.mu.Unlock()
	}
	var state []byte
	var pair agentState
	var dtlsNext dtlsSequenceCheckpoint
	if err == nil {
		state, pair, dtlsNext, err = c.captureSnapshotCandidateMode(captured, nil, true)
	}
	if err != nil {
		s.mu.Lock()
		s.state.Checkpoint.Failures++
		if v2 && intent {
			s.worker.metrics.forcedFailures.Add(1)
		}
		s.mu.Unlock()
		metrics.CheckpointWrites.WithLabelValues("failure").Inc()
		c.fenceLostLease(err)
		return err
	}
	// Clock may wait while a callback publishes new state. Apply the cap to
	// the actual captured pair too, rather than only the pre-Clock observation.
	s.mu.Lock()
	capturedChanged := !agentStateEqual(pair, c.durableAgent)
	capturedTooSoon := c.snapshotStored.Load() && time.Since(c.lastCheckpoint) < s.worker.cfg.Agent.SaveInterval
	lease := s.unit.lease
	s.mu.Unlock()
	if !force && capturedChanged && capturedTooSoon {
		s.mu.Lock()
		s.state.Checkpoint.Attempts-- // discarded capture is not a write attempt
		s.mu.Unlock()
		return c.noteSnapshotSkip(checkpointSkipInterval)
	}
	wireBytes := len(state) + snapshotEnvelopeBytes
	if pair.V2 != nil && !s.componentMode {
		if err := c.checkSnapshotSize(state); err != nil {
			return err
		}
		c.snapshotBudgetMu.Lock()
		available := c.snapshotBytesBudget.available(s.snapshotLimits(), captured)
		c.snapshotBudgetMu.Unlock()
		required := wireBytes
		if intent {
			required += s.snapshotLimits().MaxBytes
		}
		if available < float64(required) {
			if intent {
				return c.noteSnapshotSkip(checkpointSkipBudget)
			}
			return fmt.Errorf("%w: required v2 snapshot byte budget", agent.ErrCapacity)
		}
	}
	if s.componentMode {
		wireBytes, err = c.writeComponents(ctx, lease, sequence, state, pair, dtlsNext, captured, intent)
	} else {
		err = s.worker.cfg.Relay.Owners.PutState(ctx, lease, state)
	}
	if err == nil {
		acknowledged = c.ackSnapshot(pair, dtlsNext, captured, wireBytes, intent)
	} else if errors.Is(err, errCheckpointSkipped) {
		err = c.noteSnapshotSkip(checkpointSkipBudget)
	} else if c.componentPending == nil {
		c.failSnapshot(v2, intent)
	}
	c.fenceLostLease(err)
	return err
}

// captureClock samples the store clock before a capture. For a component commit
// it also reserves the put sequence when the store can do both in one command.
func (c *sessionCheckpoint) captureClock(ctx context.Context) (uint64, time.Time, error) {
	s := c.session
	if store, ok := s.worker.cfg.Relay.Owners.(sessionstore.CheckpointReserver); ok && s.componentMode {
		s.mu.Lock()
		lease := s.unit.lease
		s.mu.Unlock()
		return store.ReserveCheckpoint(ctx, lease)
	}
	now, err := s.worker.cfg.Relay.Owners.Clock(ctx, s.id)
	return 0, now, err
}

func (c *sessionCheckpoint) fenceLostLease(err error) {
	if !errors.Is(err, sessionstore.ErrLeaseLost) {
		return
	}
	s := c.session
	s.mu.Lock()
	s.fenced.Store(true)
	s.mu.Unlock()
	s.close()
}

const (
	checkpointSkipBudget   = "budget"
	checkpointSkipInterval = "interval"
)

func (c *sessionCheckpoint) noteSnapshotSkip(reason string) error {
	s := c.session
	if reason == checkpointSkipInterval {
		s.worker.metrics.snapshotIntervalSkips.Add(1)
	} else {
		s.worker.metrics.snapshotBudgetSkips.Add(1)
	}
	metrics.CheckpointWrites.WithLabelValues("skipped-" + reason).Inc()
	return errCheckpointSkipped
}

// Unknown component outcomes are counted only when settlement resolves them.
func (c *sessionCheckpoint) failSnapshot(v2, intent bool) {
	s := c.session
	s.mu.Lock()
	s.state.Checkpoint.Failures++
	if v2 && intent {
		s.worker.metrics.forcedFailures.Add(1)
	}
	s.mu.Unlock()
	metrics.CheckpointWrites.WithLabelValues("failure").Inc()
}

func (c *sessionCheckpoint) request() {
	select {
	case c.snapshotWanted <- struct{}{}:
	default:
	}
}

func (c *sessionCheckpoint) run(parent context.Context) {
	s := c.session
	if s.worker.cfg.Relay == nil {
		return
	}
	ticker := time.NewTicker(s.worker.cfg.SnapshotInterval)
	defer ticker.Stop()
	for {
		select {
		case <-parent.Done():
			return
		case <-ticker.C:
		case <-c.snapshotWanted:
		}
		if s.worker.paused.Load() {
			continue
		}
		if workerprobe.Enabled() {
			c.beforeSnapshot(parent)
		}
		if parent.Err() != nil {
			return
		}
		// A held track's Opened mark predates this capture; force the write.
		s.mu.Lock()
		audio, video := s.openingAudio, s.openingVideo
		s.mu.Unlock()
		mode := checkpointOptional
		if audio || video {
			mode = checkpointRequired
		}
		err := c.persist(parent, mode)
		if err == nil && (audio || video) {
			s.opened(audio, video)
		}
		if err != nil && !errors.Is(err, ErrNotEstablished) && !errors.Is(err, errCheckpointSkipped) && parent.Err() == nil {
			c.warnSnapshot(err)
			if errors.Is(err, agent.ErrCapacity) {
				s.agentFailed(err)
				return
			}
		}
	}
}

// beforeSnapshot runs the test snapshot gate for a copy that is not a
// track-opened mark write. A mark request ends the gate's wait, since the
// held track cannot send until its mark is durable (#738).
func (c *sessionCheckpoint) beforeSnapshot(parent context.Context) {
	s := c.session
	gate, cancel := context.WithCancel(parent)
	defer cancel()
	s.mu.Lock()
	opening := s.openingAudio || s.openingVideo
	if !opening {
		s.markGate = cancel
	}
	s.mu.Unlock()
	if opening {
		return
	}
	workerprobe.BeforeSnapshot(s.worker.localAddr, gate, s.id)
	s.mu.Lock()
	s.markGate = nil
	s.mu.Unlock()
}

// warnSnapshot is called outside the packet lock. Repeated invalid captures
// remain refused, with one visible warning rather than a 100 ms log flood.
func (c *sessionCheckpoint) warnSnapshot(err error) {
	s := c.session
	warn := func() { s.log.Warnf("session %s: snapshot: %v", s.id, err) }
	if errors.Is(err, errDTLSCheckpointEpoch) {
		c.dtls.epochWarning.Do(warn)
		return
	}
	warn()
}

// The returned notification owns this capture and runs after snapshotMu unlocks.
func (c *sessionCheckpoint) ackSnapshot(pair agentState, dtlsNext dtlsSequenceCheckpoint, captured time.Time, wireBytes int, intent bool) func() {
	s := c.session
	if pair.V2 != nil {
		c.snapshotBudgetMu.Lock()
		c.snapshotBytesBudget.debit(s.snapshotLimits(), wireBytes, captured)
		if c.snapshotHistoryHold.matches(pair) {
			c.snapshotHistoryHold = nil
		}
		s.worker.metrics.snapshotDebitBytes.Add(uint64(wireBytes))
		if intent {
			s.worker.metrics.forcedSuccesses.Add(1)
		}
		c.snapshotWriteInFlight = false
		c.snapshotBudgetMu.Unlock()
	}
	c.snapshotStored.Store(true)
	s.mu.Lock()
	c.dtls.acknowledge(dtlsNext)
	s.state.Checkpoint.Successes++
	s.state.Checkpoint.CapturedAt = captured
	s.checkpointRates(&s.state.Checkpoint)
	c.durableAgent = pair
	if s.unit.agent != nil && s.unit.agent.v2 != nil {
		s.bridgeCheckpointedLocked(pair, s.state.Checkpoint.Successes)
	}
	if pair.V2 != nil {
		c.controlAck = max(c.controlAck, pair.V2.ControlHigh)
	}
	c.lastCheckpoint = time.Now()
	sequence := s.state.Checkpoint.Successes
	s.mu.Unlock()
	metrics.CheckpointWrites.WithLabelValues("success").Inc()
	if s.unit.agent != nil && s.unit.agent.v2 != nil && s.unit.agent.v2.bridge != nil && pair.V2 != nil {
		if hooks, ok := s.unit.agent.v2.instance.(agenthost.BridgeHooks); ok {
			return func() {
				output, _ := json.Marshal(pair.V2.Bridge)
				hooks.Checkpointed(agenthost.BridgeCheckpoint{State: cloneV2State(v2State(pair)), Progress: pair.Progress, Sequence: sequence, Output: output})
			}
		}
	}
	return nil
}
