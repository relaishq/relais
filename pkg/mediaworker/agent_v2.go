package mediaworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/vp8decode"
)

const (
	v2SessionStateVersion      = 8
	controlSessionStateVersion = 9
	v2Contract                 = "agent/v2"
	v2MoveSessionBytes         = 1 << 20
	v2MoveWorkerBytes          = 64 << 20
	v2MaxWireBytes             = 4 << 20
	v2HostMetadataBytes        = 2 << 10
	// Keep one export's worst-case copy/base64 scratch available at admission.
	v2ExportScratchBytes = 8 * v2MoveSessionBytes
)

// Versions 8 and 9 contain this subtree. The legacy state/progress encoding is unchanged.
type v2Envelope struct {
	Bridge          *bridgeOutputState `json:"bridge_output/v1,omitempty"`
	Model           *modelBridgeState  `json:"model_bridge/v1,omitempty"`
	Controls        []controlRecord    `json:"ct,omitempty"`
	ControlFloor    uint64             `json:"cl,omitempty"`
	ControlHigh     uint64             `json:"ch,omitempty"`
	Quota           *snapshotQuota     `json:"sq,omitempty"`
	Name            string
	Contract        string
	TaskKinds       []string
	Bounds          agenthost.Bounds `json:",omitzero"` // main f6428f2 legacy v8 identity
	Limits          *agent.Limits    `json:"limits,omitempty"`
	HasMoveOnly     bool
	MoveOnlyLength  int
	Started         bool
	Tasks           []taskIntent  `json:",omitempty"`
	Capacity        []taskRefusal `json:",omitempty"`
	CancelFloor     agent.Turn    `json:"cf,omitempty"`
	TimerGeneration uint64        `json:"tg,omitempty"`
	Timers          []hostTimer   `json:"tm,omitempty"`
	Playback        playbackState `json:"pb,omitzero"`
}

type v2Host struct {
	bridge         *bridgeOutputHost
	model          *modelHost // ADR 0021 model bridge; nil for other registrations
	instance       agent.Agent
	registration   agenthost.Registration
	ready          chan struct{}
	tasks          []*localTask   // actor-owned
	receiptRetries []receiptRetry // actor-owned; only receipt-blocked events wait
	pendingInput   *agentInput    // one backpressured, unconsumed input; actor-owned
	emissions      chan taskEmission
	playback       playbackRuntime // guarded by session.mu
	wakePlayback   chan struct{}
	controls       chan controlRequest
	force          chan struct{}
	videoDecoder   *vp8decode.Decoder // owned by the session's video decode goroutine
}

// movePayload exists only in exact exports, including an empty exact export.
// A checkpoint never includes this field or calls SaveMoveOnly.
type movePayload struct {
	Bridge     *bridgeOutputMove `json:"bridge_output/v1,omitempty"`
	ControlAck uint64            `json:",omitempty"`
	Bytes      []byte
	Tasks      []taskMove    `json:",omitempty"`
	Audio      []agent.Audio `json:",omitempty"`
	Model      *modelMove    `json:"model_bridge/v1,omitempty"`
}

func (s *session) initV2Agent(r *agenthost.Adapter, restoring bool, opts ResumeOptions, move *movePayload) error {
	reg := r.Registration
	// The legacy Factory field is opaque until it returns an adapter. Public
	// registrations are checked in New; factory-only v2 hosts are checked here.
	if err := s.snapshotLimits().ValidateForInterval(s.worker.cfg.SnapshotInterval); err != nil {
		return err
	}
	if opts.Kind == legacy.Takeover || opts.SequenceMargin > 0 {
		move = nil
	}
	legacyBounds := reg.Bounds
	reg.Bounds = effectiveAgentBounds(reg.Declared, s.snapshotLimits(), s.componentMode)
	if reg.Name == "bridge" {
		if reg.Bounds.MaxPendingBytes < v2HostMetadataBytes {
			return fmt.Errorf("%w: bridge requires the full host metadata profile", agent.ErrIncompatibleAgent)
		}
		if !s.componentMode {
			return fmt.Errorf("%w: bridge requires split checkpoints", agent.ErrIncompatibleAgent)
		}
		profile := s.worker.cfg.Agent.BridgeOutput.Defaults()
		if profile.ActorReserveBytes+profile.ExportHeadroomBytes >= min(reg.Bounds.MaxMailboxBytes, s.snapshotLimits().MoveBytesPerSession) {
			return fmt.Errorf("%w: bridge actor reserve and export headroom must fit move/mailbox budget", agent.ErrCapacity)
		}
		if err := s.worker.cfg.Agent.BridgeOutput.Validate(); err != nil {
			return err
		}
		reg.Bounds.MaxStateBytes = min(reg.Bounds.MaxStateBytes, 3072-v2HostMetadataBytes)
		if reg.Declared.MaxAudioBytes == 0 {
			reg.Bounds.MaxAudioBytes = min(s.worker.cfg.Agent.BridgeOutput.AudioBytes, reg.Bounds.MaxMailboxBytes)
		}
		if reg.Declared.MaxAudioDuration == 0 {
			reg.Bounds.MaxAudioDuration = s.worker.cfg.Agent.BridgeOutput.AudioDuration
		}
	}
	if reg.Model != nil {
		if err := validateModelRegistration(reg, s.componentMode, s.worker.cfg.Agent.ModelBridge); err != nil {
			return s.agentError(err)
		}
		if s.worker.cfg.Relay == nil {
			return s.agentError(fmt.Errorf("%w: model bridge requires a relay", agent.ErrIncompatibleAgent))
		}
	}
	if reg.Name == "" || reg.Name == "echo" || reg.Name == "demo" || reg.Factory == nil ||
		reg.Declared.MaxHistoryBytes < 0 || reg.Declared.MaxHistoryBytes > componentMaxHistoryBytes || reg.Bounds.MaxStateBytes <= 0 || reg.Bounds.MaxStateBytes > 64<<10 || reg.Bounds.MaxPendingBytes <= 0 ||
		reg.Bounds.MaxMailboxBytes <= 0 || reg.Bounds.MaxMailboxBytes > s.snapshotLimits().MoveBytesPerSession || reg.Bounds.MaxActiveTasks <= 0 ||
		reg.Bounds.MaxAudioBytes < 0 || reg.Bounds.MaxAudioDuration < 0 {
		return s.agentError(fmt.Errorf("%w: invalid internal registration", agent.ErrIncompatibleAgent))
	}
	if s.componentMode && reg.Bounds.MaxStateBytes+6+componentCipherOverhead > s.snapshotLimits().MaxBytes {
		return s.agentError(fmt.Errorf("%w: declared working component cannot fit operator hot cap", agent.ErrStateTooLarge))
	}
	for _, kind := range reg.TaskKinds {
		if kind == "" {
			return s.agentError(fmt.Errorf("%w: empty task kind", agent.ErrIncompatibleAgent))
		}
	}
	if restoring {
		e := s.unit.agentState.V2
		if e == nil || e.Contract != v2Contract || e.Name != reg.Name || !slices.Equal(e.TaskKinds, reg.TaskKinds) || (e.Limits != nil && *e.Limits != reg.Declared) || (e.Limits == nil && e.Bounds != legacyBounds) ||
			(e.Model == nil) != (reg.Model == nil) || (e.Model != nil && e.Model.Adapter != reg.Model.Adapter.Name()) {
			return s.agentError(fmt.Errorf("%w: %w", legacy.ErrRestore, agent.ErrIncompatibleAgent))
		}
		if err := s.validateRestoredAgentBounds(reg.Bounds, move != nil); err != nil {
			return s.v2RestoreError(err)
		}
	} else {
		s.state.Version = v2SessionStateVersion
		s.unit.agentState.V2 = &v2Envelope{Name: reg.Name, Contract: v2Contract, TaskKinds: slices.Clone(reg.TaskKinds), Limits: &reg.Declared}
	}
	metadata, err := json.Marshal(v2Envelope{Name: reg.Name, Contract: v2Contract, TaskKinds: reg.TaskKinds, Limits: &reg.Declared})
	if err != nil {
		return s.agentError(err)
	}
	if len(metadata) > min(reg.Bounds.MaxPendingBytes, v2HostMetadataBytes) {
		return s.agentError(fmt.Errorf("%w: registration metadata exceeds internal host budget", agent.ErrIncompatibleAgent))
	}
	// Crash metadata has no payload to copy or reserve. Exact restores only
	// reserve the one move-payload copy they make, for its actual byte length.
	if restoring && move != nil && (len(move.Bytes) > 0 || len(move.Tasks) > 0 || (len(move.Audio) > 0 || move.Bridge != nil) || (move.Model != nil && len(move.Model.Audio) > 0)) {
		scratch := moveScratchBytes(move)
		if scratch > int64(reg.Bounds.MaxMailboxBytes) {
			return s.v2RestoreError(agent.ErrCapacity)
		}
		if !s.worker.reserveMoveBytes(scratch) {
			return ErrMoveBudget
		}
		defer s.worker.moveBytes.Add(-scratch)
	}

	h := &v2Host{controls: make(chan controlRequest), registration: reg, ready: make(chan struct{}), emissions: make(chan taskEmission), force: make(chan struct{}, 1), wakePlayback: make(chan struct{}, 1)}
	s.unit.agent.v2 = h
	if h.videoDecoder, err = s.initVideoTap(reg, opts); err != nil {
		return err
	}
	if reg.Name == "bridge" {
		profile := s.worker.cfg.Agent.BridgeOutput
		profile.AudioBytes = min(profile.AudioBytes, reg.Bounds.MaxAudioBytes)
		profile.AudioDuration = min(profile.AudioDuration, reg.Bounds.MaxAudioDuration)
		h.bridge = newBridgeOutputHost(profile)
		h.playback.bridge = h.bridge
		if total, _ := s.bridgeMoveCost(0, 0); total+bridgeCreditRecordCost(BridgeOutputScope{}, 1)+5*bridgeBinaryBytes > s.bridgeLookaheadBudget() {
			return fmt.Errorf("%w: bridge actor envelope leaves no output credit", agent.ErrCapacity)
		}
	}
	if reg.Model != nil {
		h.model = newModelHost(*reg.Model, s.worker.cfg.Agent.ModelBridge, s.state.Audio.InitialTS, reg.Bounds.MaxHistoryBytes)
		if restoring {
			if err := s.restoreModelHost(h.model, move); err != nil {
				return s.v2RestoreError(err)
			}
		}
		h.model.workerDrops = &s.worker.agents.drops
		s.projectModelLocked(s.unit.agentState.V2)
	} else if restoring && move != nil && move.Model != nil {
		return s.v2RestoreError(agent.ErrIncompatibleAgent)
	}
	if restoring && s.unit.agentState.V2.Bridge != nil && h.bridge == nil {
		return s.v2RestoreError(agent.ErrIncompatibleAgent)
	}
	if err := s.unit.checkpoint.restore(checkpointRestore{profile: true}); err != nil {
		return err
	}

	if restoring && s.worker.cfg.Relay != nil {
		ctx, cancel := context.WithTimeout(s.ctx, ownershipTimeout)
		sent := time.Now()
		now, err := s.worker.cfg.Relay.Owners.Clock(ctx, s.id)
		cancel()
		if err != nil {
			return err
		}
		// Restoration is exclusive here, before callbacks and packet adoption.
		capturedAt := s.unit.checkpoint.progress(checkpointProgressRequest{}).observations.CapturedAt
		if now.Before(capturedAt) {
			return sessionstore.ErrUnsafeCheckpointClock
		}
		s.unit.observeStoreClock(now, sent)
		if h.model != nil {
			// The transfer committed before this read, which the store took
			// no later than its reply's arrival: the transfer's store time
			// plus the permit cap has passed by this local deadline. A create
			// the predecessor may still have open ends by its durable
			// deadline, mapped at the same lower bound on the store's time,
			// so it falls no earlier here than in the store.
			clock := moveClock{local: s.unit.storeClockAt, store: s.unit.storeClock}
			h.model.replaceAfter = clock.local.Add(BridgePermitCap)
			if at := h.model.state.NotBefore; !at.IsZero() {
				h.model.notBefore = clock.local.Add(at.Sub(clock.store))
			}
			if move != nil && move.Model != nil {
				h.model.restoreModelMoveTime(move.Model, clock)
			} else if move == nil {
				h.model.restoreModelTakeoverTime(clock, sent, s.state.Audio.InitialTS, capturedAt)
			}
		}
	} else if restoring && h.model != nil && move != nil && move.Model != nil {
		// Shared-socket moves stay on one host, whose clock both sides read.
		now := time.Now()
		h.model.restoreModelMoveTime(move.Model, moveClock{local: now, store: now})
	}
	if restoring {
		if err := s.unit.checkpoint.restore(checkpointRestore{quota: s.unit.agentState.V2.Quota}); err != nil {
			return s.v2RestoreError(err)
		}
	}
	// Factory follows the legacy factory rule: quick, nonblocking construction.
	h.instance = reg.Factory(agent.FactoryArgs{SessionID: s.id, AgentName: reg.Name, MaxStateBytes: reg.Bounds.MaxStateBytes, MaxHistoryBytes: reg.Bounds.MaxHistoryBytes})
	if h.instance == nil {
		return s.agentError(errors.New("agent: nil v2 factory result"))
	}
	if restoring {
		state := v2State(s.unit.agentState)
		if err := s.validateV2StateMetadata(state, move == nil); err != nil {
			return s.v2RestoreError(err)
		}
		if move != nil {
			if err := s.reserveMoveBytes(int64(state.MoveOnlyLength)); err != nil {
				return err
			}
		}
		var ack *uint64
		if move != nil {
			ack = &move.ControlAck
		}
		if err := s.unit.checkpoint.restore(checkpointRestore{pair: &s.unit.agentState, controlAck: ack}); err != nil {
			return s.v2RestoreError(err)
		}
		if err := s.agentCall(func(ctx context.Context) error { return h.instance.Restore(ctx, cloneV2State(state)) }); err != nil {
			return s.v2RestoreError(err)
		}
		outcome := agent.OK
		if move == nil {
			for _, t := range s.unit.agentState.V2.Tasks {
				if (t.Class == agent.ReadOnly && t.RequestLength > 0 && (!t.Final || t.Cursor != t.Published)) || t.Published > t.Cursor {
					outcome = agent.OutcomeUnknown
					break
				}
			}
		}
		if move == nil && s.unit.agentState.V2.Playback.Pending > 0 {
			outcome = agent.OutcomeUnknown
		}
		if state.HasMoveOnly {
			if move != nil {
				if len(move.Bytes) != state.MoveOnlyLength {
					return s.agentError(fmt.Errorf("%w: move-only length mismatch", legacy.ErrRestore))
				}
				if err := s.agentCall(func(ctx context.Context) error {
					return h.instance.(agent.MoveOnlyState).RestoreMoveOnly(ctx, slices.Clone(move.Bytes))
				}); err != nil {
					return s.v2RestoreError(err)
				}
			} else {
				outcome = agent.OutcomeUnknown
			}
		} else if move != nil && len(move.Bytes) != 0 {
			return s.agentError(fmt.Errorf("%w: unexpected move-only payload", legacy.ErrRestore))
		}
		kind := opts.Kind
		if kind == "" {
			kind = legacy.PlannedMove
			if opts.SequenceMargin > 0 {
				kind = legacy.Takeover
			}
		}
		notice := &agent.ResumeNotice{ResumeNotice: legacy.ResumeNotice{Kind: kind, CheckpointAge: opts.CheckpointAge, SnapshotAge: opts.SnapshotAge,
			InputMayBeDuplicated: opts.InputMayBeDuplicated, DuplicateWindows: slices.Clone(opts.DuplicateWindows), Progress: s.unit.agentState.Progress}, MoveOnly: outcome}
		s.unit.agent.latest = cloneAgentState(s.unit.agentState)
		if err := s.restoreTasks(move); err != nil {
			return s.v2RestoreError(err)
		}
		if err := s.restoreBridgeOutput(move); err != nil {
			return s.v2RestoreError(err)
		}
		if err := s.restorePlayback(move); err != nil {
			return s.v2RestoreError(err)
		}
		s.publishTaskIntents(s.unit.agent.latest.V2)
		// Resumed is per adoption attempt. It is not a durable task cause.
		attempt, err := randomString(16)
		if err != nil {
			return err
		}
		if _, err := (acceptedEvents{s}).submit(agent.Event{ID: agent.EventID("resumed/" + s.id + "/" + attempt), Kind: agent.Resumed, Resume: notice}, eventAdoption); err != nil {
			return s.v2RestoreError(err)
		}
		close(h.ready)
	} else {
		var saved agent.State
		if err := s.agentCall(func(ctx context.Context) error {
			var err error
			saved, err = s.measuredSave(ctx, h.instance)
			if err != nil {
				return fmt.Errorf("%w: %w", legacy.ErrSave, err)
			}
			if err = s.validateV2State(saved); err != nil {
				return err
			}
			saved = cloneV2State(saved)
			return nil
		}); err != nil {
			return s.agentError(err)
		}
		s.acceptV2State(saved)
		s.unit.agent.latest = cloneAgentState(s.unit.agentState)
	}
	return nil
}

func cloneV2State(state agent.State) agent.State {
	state.Bytes = slices.Clone(state.Bytes)
	state.History = slices.Clone(state.History)
	return state
}
func v2State(pair agentState) agent.State {
	return agent.State{Version: pair.State.Version, Bytes: pair.State.Bytes, History: pair.History, HasMoveOnly: pair.V2.HasMoveOnly, MoveOnlyLength: pair.V2.MoveOnlyLength}
}
func (s *session) v2RestoreError(err error) error {
	if errors.Is(err, ErrMoveBudget) {
		return err
	}
	return s.agentError(fmt.Errorf("%w: %w", legacy.ErrRestore, err))
}

func (s *session) validateV2State(state agent.State) error {
	if err := s.validateV2StateMetadata(state); err != nil {
		return err
	}
	if s.unit.agent.latest.V2 != nil {
		return s.taskBudget(s.unit.agent.v2.tasks, state.MoveOnlyLength)
	}
	return s.reserveMoveBytes(int64(state.MoveOnlyLength))
}
func (s *session) validateV2StateMetadata(state agent.State, lostMoveData ...bool) error {
	if state.Version == 0 {
		return agent.ErrVersion
	}
	if len(state.Bytes) > s.unit.agent.v2.registration.Bounds.MaxStateBytes {
		return agent.ErrStateTooLarge
	}
	if len(state.History) > s.unit.agent.v2.registration.Bounds.MaxHistoryBytes || (!s.componentMode && len(state.History) != 0) {
		return fmt.Errorf("%w: %w", agent.ErrCapacity, agent.ErrHistoryTooLarge)
	}
	if state.MoveOnlyLength < 0 || (!state.HasMoveOnly && state.MoveOnlyLength != 0) {
		return errors.New("agent: invalid move-only metadata")
	}
	if (len(lostMoveData) == 0 || !lostMoveData[0]) && (state.MoveOnlyLength > s.unit.agent.v2.registration.Bounds.MaxMailboxBytes || state.MoveOnlyLength > s.snapshotLimits().MoveBytesPerSession) {
		return fmt.Errorf("%w: move-only data exceeds session budget", agent.ErrCapacity)
	}
	if s.unit.agent.v2.bridge != nil && state.MoveOnlyLength > s.unit.agent.v2.bridge.limits.AdapterMoveOnlyBytes {
		return fmt.Errorf("%w: %w: bridge move-only adapter bound", legacy.ErrSave, agent.ErrCapacity)
	}
	if state.HasMoveOnly {
		if _, ok := s.unit.agent.v2.instance.(agent.MoveOnlyState); !ok {
			return errors.New("agent: HasMoveOnly requires MoveOnlyState")
		}
	}
	return nil
}

// Reservation tracks admitted move data without reading it during Save. Close
// and callback acceptance synchronize so a late callback cannot leak a reserve.
func (s *session) reserveMoveBytes(n int64, requestBytes ...int64) error {
	s.unit.moveMu.Lock()
	defer s.unit.moveMu.Unlock()
	if s.unit.moveClosed {
		return context.Canceled
	}
	if s.unit.agent != nil && s.unit.agent.v2 != nil && s.unit.agent.v2.bridge != nil && n+s.unit.agent.v2.bridge.memory.Load() > int64(s.unit.agent.v2.registration.Bounds.MaxMailboxBytes) {
		return errTaskAdmissionBackpressure
	}
	requests := int64(0)
	if len(requestBytes) > 0 {
		requests = requestBytes[0]
	}
	delta := n - s.unit.moveReserved
	var scratchDelta int64
	if s.unit.exportScratch != nil {
		var desired int64
		if s.unit.agent != nil && s.unit.agent.v2 != nil && s.unit.agent.v2.bridge != nil {
			total, scratch := s.bridgeMoveCost(n, requests)
			desired = scratch
			if total > s.bridgeLookaheadBudget() {
				return s.actorMovePressure(ErrMoveBudget)
			}
		} else {
			desired = s.exportScratchBytes(n)
		}

		scratchDelta = max(0, desired-s.unit.exportScratch.bytes.Load())
	}
	if scratchDelta > 0 {
		if !s.worker.reserveMoveBytes(scratchDelta) {
			return s.actorMovePressure(ErrMoveBudget)
		}
	}
	if delta > 0 && !s.worker.reserveMoveBytesWithin(delta, s.snapshotLimits().MoveBytesTotal-int64(8*s.snapshotLimits().MoveBytesPerSession)) {
		s.worker.moveBytes.Add(-scratchDelta)
		return s.actorMovePressure(ErrMoveBudget)
	}
	if delta < 0 {
		s.worker.moveBytes.Add(delta)
	}
	if scratchDelta > 0 {
		s.unit.exportScratch.bytes.Add(scratchDelta)
	}
	s.unit.moveReserved = n
	s.unit.moveRequestBytes.Store(requests)
	return nil
}

// moveScratchBytes is the copy a restore makes of a move payload; restore
// refuses a payload over the registration's MaxMailboxBytes.
func moveScratchBytes(move *movePayload) int64 {
	if move == nil {
		return 0
	}
	scratch := int64(len(move.Bytes) + audioRefsBytes(move.Audio))
	if move.Model != nil {
		scratch += int64(modelMoveBytes(move.Model.Audio))
	}
	if move.Bridge != nil {
		for _, r := range move.Bridge.Records {
			scratch += int64(bridgeRecordCharge + len(r.Payload))
		}
	}
	for _, t := range move.Tasks {
		scratch += int64(len(t.Request))
		for _, r := range t.Results {
			scratch += int64(taskResultBytes(r))
		}
		for _, r := range t.Audio {
			scratch += int64(taskRetainedAudioBytes(r))
		}
	}
	return scratch
}

func (w *Worker) reserveMoveBytes(n int64) bool {
	return w.reserveMoveBytesWithin(n, w.cfg.SnapshotLimits.MoveBytesTotal)
}
func (w *Worker) reserveMoveBytesWithin(n, limit int64) bool {
	for {
		old := w.moveBytes.Load()
		if n > limit-old {
			return false
		}
		if w.moveBytes.CompareAndSwap(old, old+n) {
			return true
		}
	}
}
func (s *session) releaseMoveBytes() {
	s.unit.moveMu.Lock()
	defer s.unit.moveMu.Unlock()
	s.unit.moveClosed = true
	s.worker.moveBytes.Add(-s.unit.moveReserved)
	if s.unit.agent != nil && s.unit.agent.v2 != nil && s.unit.agent.v2.bridge != nil {
		s.worker.moveBytes.Add(-s.unit.agent.v2.bridge.memory.Swap(0))
	}
	s.unit.moveReserved = 0
	s.unit.moveRequestBytes.Store(0)
	if s.unit.exportScratch != nil {
		s.unit.exportScratch.release()
		s.unit.exportScratch = nil
	}
}
func (s *session) acceptV2State(saved agent.State) {
	s.unit.agentState.State = legacy.State{Version: saved.Version, Bytes: saved.Bytes}
	s.unit.agentState.History = saved.History
	s.unit.agentState.V2.HasMoveOnly = saved.HasMoveOnly
	s.unit.agentState.V2.MoveOnlyLength = saved.MoveOnlyLength
	s.unit.agentState.Revision++
}

func (s *session) processV2Audio(in agentInput) error {
	in.input.Progress.Consumed = s.unit.agent.latest.Progress.Consumed + 1
	id := "audio/" + strconv.FormatUint(uint64(in.input.Progress.SSRC), 10) + "/" + strconv.FormatUint(in.input.Progress.Index, 10)
	_, err := (acceptedEvents{s}).submit(agent.Event{ID: agent.EventID(id), Kind: agent.AudioInput, Input: &in.input}, eventLive)
	return err
}

// Scratch stays unit-owned until export claims it. Close also handles a
// successful actor reply abandoned by a cancelled flush caller.
type moveScratch struct {
	release func()
	bytes   atomic.Int64
}

// The actor reserves actual accepted payloads before pausing. If queued work
// grows them, reserveMoveBytes grows this hold before accepting that work.
func (s *session) reserveV2ExportScratch() error {
	// session.mu serializes this pre-pause admission with StopBridgePermits.
	// A pending successor is retryable; a revoked generation is a definite refusal.
	if err := s.bridgeExportRefusalLocked(); err != nil {
		return err
	}
	s.unit.moveMu.Lock()
	defer s.unit.moveMu.Unlock()
	if s.unit.moveClosed {
		return context.Canceled
	}
	if s.unit.exportScratch != nil {
		return nil
	}
	var scratch int64
	if s.unit.agent.v2.bridge != nil {
		total, required := s.bridgeMoveCost(s.unit.moveReserved, s.unit.moveRequestBytes.Load())
		if total > s.bridgeLookaheadBudget() {
			return ErrExportNotFlushed
		}
		scratch = required
	} else {
		n := s.unit.agent.latest.V2.MoveOnlyLength + audioRefsBytes(s.unit.agent.v2.playback.queue)
		if m := s.unit.agent.v2.model; m != nil {
			// Paused audio is never authenticated, so the queue cannot grow
			// before capture copies it.
			n += modelMoveBytes(m.input)
		}
		for _, t := range s.unit.agent.v2.tasks {
			n += len(t.request) + t.mailboxBytes + len(t.intent.ID) + 64
		}
		scratch = s.exportScratchBytes(int64(n))
	}

	if !s.worker.reserveMoveBytes(scratch) {
		return ErrExportNotFlushed
	}
	hold := &moveScratch{}
	hold.bytes.Store(scratch)
	hold.release = sync.OnceFunc(func() { s.worker.moveBytes.Add(-hold.bytes.Swap(0)) })
	s.unit.exportScratch = hold
	return nil
}
func (s *session) claimV2ExportScratch() (func(), error) {
	s.unit.moveMu.Lock()
	defer s.unit.moveMu.Unlock()
	if s.unit.moveClosed || s.unit.exportScratch == nil {
		return func() {}, context.Canceled
	}
	release := s.unit.exportScratch.release
	s.unit.exportScratch = nil
	return release, nil
}

// Called by the paused actor exactly once per export request, after the last
// accepted Save. The scratch was reserved before queue draining began.
func (s *session) saveV2MoveOnly(deadline context.Context) (agentMoveExport, error) {
	s.mu.Lock()
	audio := slices.Clone(s.unit.agent.v2.playback.queue)
	s.mu.Unlock()
	export := agentMoveExport{tasks: s.exportTasks(), audio: audio}
	if s.unit.agent.v2.bridge != nil {
		s.mu.Lock()
		export.bridge = s.exportBridgeLocked()
		s.mu.Unlock()
	}
	state := v2State(s.unit.agent.latest)
	if !state.HasMoveOnly {
		return export, nil
	}
	err := s.agentCall(func(ctx context.Context) error {
		if limit, ok := deadline.Deadline(); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, limit)
			defer cancel()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := s.unit.agent.v2.instance.(agent.MoveOnlyState).SaveMoveOnly(ctx)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(data) != state.MoveOnlyLength {
			return errors.New("agent: move-only length differs from accepted Save")
		}
		export.payload = slices.Clone(data)
		return nil
	}, true)
	if err != nil {
		return agentMoveExport{}, err
	}
	return export, nil
}

func v2EnvelopeEqual(a, b *v2Envelope) bool {
	if a == nil || b == nil {
		return a == b
	}
	return bridgeStateEqual(a.Bridge, b.Bridge) && modelStateEqual(a.Model, b.Model) && a.Name == b.Name && a.Contract == b.Contract && slices.Equal(a.TaskKinds, b.TaskKinds) && a.Bounds == b.Bounds && limitsEqual(a.Limits, b.Limits) &&
		a.HasMoveOnly == b.HasMoveOnly && a.MoveOnlyLength == b.MoveOnlyLength && a.Started == b.Started && taskIntentsEqual(a.Tasks, b.Tasks) && slices.Equal(a.Capacity, b.Capacity) &&
		a.ControlHigh == b.ControlHigh && a.ControlFloor == b.ControlFloor && slices.Equal(a.Controls, b.Controls) &&
		a.CancelFloor == b.CancelFloor && a.TimerGeneration == b.TimerGeneration && slices.Equal(a.Timers, b.Timers) && playbackEqual(a.Playback, b.Playback)
}

// modelStateEqual ignores the caller timestamp clock, which every capture
// projects afresh, as agentStateEqual ignores Progress.
func modelStateEqual(a, b *modelBridgeState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Version == b.Version && a.Adapter == b.Adapter && a.Generation == b.Generation && a.Epoch == b.Epoch && a.Creates == b.Creates &&
		a.Unavailable == b.Unavailable && a.Started == b.Started && a.Attempt == b.Attempt && a.NotBefore.Equal(b.NotBefore) &&
		slices.EqualFunc(a.Recent, b.Recent, time.Time.Equal)
}

func limitsEqual(a, b *agent.Limits) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func validateV2Wire(data []byte) error {
	// Size includes nested base64 wrapping at the real private HTTP boundary.
	for _, value := range []any{ExportReply{State: data}, ResumeRequest{State: data}} {
		wire, err := json.Marshal(value)
		if err != nil {
			return err
		}
		// Leave room for lease, margins, ages and replay metadata on actual resume.
		if len(wire) >= v2MaxWireBytes-(64<<10) {
			return fmt.Errorf("%w: exact export exceeds private API wire budget", agent.ErrCapacity)
		}
	}
	return nil
}

// The bridge shares its session allowance with frozen images and encoding
// scratch, as well as the worker-wide reservation. Other v2 profiles retain
// their existing export policy. Fixed checkpoint/history copies are bounded
// separately from the retained audio/receipt image.
func (s *session) exportScratchBytes(live int64) int64 {
	if s.unit.agent == nil || s.unit.agent.v2 == nil || s.unit.agent.v2.bridge == nil {
		return 8 * live
	}
	_, scratch := s.bridgeMoveCost(max(0, live-s.unit.agent.v2.bridge.memory.Load()), s.unit.moveRequestBytes.Load())
	return scratch
}

func (s *session) actorMovePressure(err error) error {
	if s.unit.agent != nil && s.unit.agent.v2 != nil && s.unit.agent.v2.bridge != nil {
		return fmt.Errorf("%w: %w", errTaskAdmissionBackpressure, err)
	}
	return err
}
