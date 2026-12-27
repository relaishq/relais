package mediaworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
)

func validateV2Effects(kind agent.EventKind, e agent.Effects) error {
	if kind == agent.Resumed && len(e.StartTasks) != 0 {
		return errors.New("agent: StartTasks from Resumed is forbidden")
	}

	return nil
}

// acceptedEvents owns the complete local event transaction. The actor serializes
// submit; adoption submits before readiness. Its observations are the published
// pair, receipts, export and playback, not the staging implementation.
//
// Handle/Save and admission stay off the packet lock and share the existing
// deadline. A late callback settles before rollback. Commit retains the live
// pacer cursor and uses the existing lock acquisitions; local acceptance is not
// checkpoint acknowledgement. No stage or mutable bookkeeping escapes submit.
type acceptedEvents struct{ session *session }
type eventMode bool

const (
	eventLive     eventMode = false
	eventAdoption eventMode = true
)

func (m acceptedEvents) submit(event agent.Event, mode eventMode) (agent.ControlReceipt, error) {
	if event.Kind == agent.Control {
		if event.Control == nil {
			return agent.ControlReceipt{}, agent.ErrControlInvalid
		}
		return m.control(*event.Control, mode)
	}
	return agent.ControlReceipt{}, m.accept(event, mode, nil)
}

func (m acceptedEvents) accept(event agent.Event, mode eventMode, control *v2Envelope) error {
	s := m.session
	adoption := mode == eventAdoption

	// Future kinds have no delivery route. Do not call
	// the agent or Save, so an unknown event cannot alter accepted state.
	switch event.Kind {
	case agent.Started, agent.AudioInput, agent.VideoInput, agent.Resumed, agent.TaskMessage, agent.TimerFired, agent.PlaybackFinished, agent.Control:
	default:
		return nil
	}
	if event.Kind == agent.Control {
		if event.Control == nil {
			return agent.ErrControlInvalid
		}
		owned := *event.Control
		owned.Data = slices.Clone(owned.Data)
		event.Control = &owned
	}
	h := s.unit.agent
	if !adoption && len(h.v2.receiptRetries) > 0 && s.receiptEventThrottled(event) {
		return errControlReceiptBackpressure
	}

	event.At = s.taskNow()
	before := cloneAgentState(h.latest)
	if control != nil {
		before.V2.Controls, before.V2.ControlFloor = control.Controls, control.ControlFloor
	}
	// The actor can stop attempts as soon as session cancellation releases
	// agentCall, even if its callback goroutine is still running. Copy task
	// nodes before dispatch so its staging never copies live attempt bookkeeping.
	// Payloads are immutable here; only their headers and task fields need copies.
	base := slices.Clone(h.v2.tasks)
	for i, t := range base {
		node := *t
		base[i] = &node
	}
	var saved agent.State
	var effects agent.Effects
	var tasks []*localTask
	var saving atomic.Bool
	var saveFailed atomic.Bool // Save returned an error before the deadline
	var handleFailed atomic.Bool
	var refusals []taskRefusal
	var timers []hostTimer
	var timerGeneration uint64
	var candidate agentState
	err := s.agentCall(func(ctx context.Context) error {
		var err error
		s.worker.metrics.agentEvents.Add(1)
		callbackEvent := event
		if event.Control != nil {
			message := *event.Control
			message.Data = slices.Clone(message.Data)
			callbackEvent.Control = &message
		}
		// ADR 0019: Handle alone gets a short deadline for VideoInput, so video
		// delays audio by at most one short callback. Task preparation, Save
		// and admission keep the full CallbackTimeout.
		handleCtx := ctx
		if event.Kind == agent.VideoInput {
			var cancel context.CancelFunc
			handleCtx, cancel = context.WithTimeout(ctx, videoHandleTimeout)
			defer cancel()
		}
		effects, err = h.v2.instance.Handle(handleCtx, callbackEvent)
		if err != nil {
			handleFailed.Store(true)
			return err
		}
		if err := handleCtx.Err(); err != nil {
			if event.Kind == agent.VideoInput && ctx.Err() == nil {
				s.worker.video.handleDeadlines.Add(1)
			}
			return err
		}
		if err := validateV2Effects(event.Kind, effects); err != nil {
			return err
		}
		effects = filterAudioEffects(effects, before.V2.CancelFloor)
		timers, timerGeneration, err = prepareTimers(before.V2.Timers, before.V2.TimerGeneration, event, effects, s.taskNow())
		if err != nil {
			return err
		}
		// Validate the pre-callback task copy before preparing task effects.
		// Submissions are serialized, so staged and live tasks agree at this point.
		if err = s.validateAudioEffects(effects, event, base); err != nil {
			return err
		}
		s.mu.Lock()
		projection := s.projectedPlaybackLocked(effects, event).snapshot()
		s.mu.Unlock()
		// Refusals are compact terminal intents, delivered as later transactions.
		// Never recursively call Handle while accepting another callback's effects.
		refusals = uniqueTaskRefusals(before.V2.Capacity)
		if event.Kind == agent.TaskMessage && len(refusals) > 0 && refusals[0].ID == event.Result.TaskID {
			refusals = refusals[1:]
		}
		var refused []agent.TaskResult
		tasks, refused, err = s.prepareTaskEffects(*before.V2, event, effects, base, refusals, projection)
		if err != nil {
			return err
		}
		for _, r := range refused {
			refusals = append(refusals, taskRefusal{ID: r.TaskID, Turn: r.Turn})
		}
		// Stage consumption on an owned node before checking the complete metadata.
		// The accepted cursor must not make a previously checked envelope overflow.
		if event.Kind == agent.TaskMessage {
			for i, t := range tasks {
				if t.intent.ID == event.Result.TaskID {
					next := *t
					next.intent.Cursor = event.Result.Sequence
					if t.results[0].Chunk.Audio != nil {
						next.audio = append(slices.Clone(t.audio), t.results[0])
						next.mailboxBytes -= taskAudioRefBytes(t.results[0])
					} else {
						next.mailboxBytes -= taskResultBytes(t.results[0])
					}
					next.results = t.results[1:]
					s.retireTaskRequest(&next)
					tasks[i] = &next
				}
			}
		}
		prior := uniqueTaskRefusals(before.V2.Capacity)
		if event.Kind == agent.TaskMessage && len(prior) > 0 && prior[0].ID == event.Result.TaskID {
			prior = prior[1:]
		}
		tasks, refusals, err = s.fitTaskRefusals(*before.V2, base, tasks, prior, refusals, projection)
		if err != nil {
			return err
		}
		saving.Store(true)
		saved, err = s.measuredSave(ctx, h.v2.instance)
		if err != nil {
			saveFailed.Store(ctx.Err() == nil)
			return fmt.Errorf("%w: %w", legacy.ErrSave, err)
		}
		if err := s.validateV2StateMetadata(saved); err != nil {
			if errors.Is(err, agent.ErrStateTooLarge) || errors.Is(err, agent.ErrHistoryTooLarge) {
				return fmt.Errorf("%w: %w", errSnapshotAdmissionCapacity, err)
			}
			return err
		}
		if err := s.hostEffectsBudget(*before.V2, effects, event, timers, tasks, refusals, saved.MoveOnlyLength, timerGeneration); err != nil {
			return err
		}
		candidate = cloneAgentState(before)
		candidate.State = legacy.State{Version: saved.Version, Bytes: saved.Bytes}
		candidate.History = saved.History
		candidate.V2.HasMoveOnly, candidate.V2.MoveOnlyLength = saved.HasMoveOnly, saved.MoveOnlyLength
		candidate.V2.Timers, candidate.V2.TimerGeneration = timers, timerGeneration
		candidate.V2.Playback = projection
		candidate.V2.Capacity = refusals
		candidate.V2.Tasks = make([]taskIntent, len(tasks))
		for i, t := range tasks {
			candidate.V2.Tasks[i] = t.intent
		}
		if effects.CancelBefore != nil {
			candidate.V2.CancelFloor = max(candidate.V2.CancelFloor, *effects.CancelBefore)
		}
		if event.Kind == agent.Started {
			candidate.V2.Started = true
		}
		if event.Kind == agent.AudioInput {
			candidate.Progress = event.Input.Progress
			candidate.Progress.Consumed = before.Progress.Consumed + 1
		}
		stageControl(candidate.V2, event)
		// Reserve future task terminal fields as well as the immediate effects.
		// Compaction remains local until the whole callback transaction commits.
		if len(candidate.V2.Controls) > 0 {
			guarded := taskMetadataGuard(*candidate.V2)
			s.compactControlMetadata(&guarded, min(h.v2.registration.Bounds.MaxPendingBytes, v2HostMetadataBytes))
			candidate.V2.Controls, candidate.V2.ControlFloor = guarded.Controls, guarded.ControlFloor
		}
		candidate.Revision++
		_, err = s.unit.checkpoint.admit(checkpointAdmission{candidate: candidate, prior: before, event: true, sideEffect: slices.ContainsFunc(effects.StartTasks, func(t agent.TaskSpec) bool { return t.Class == agent.SideEffecting })})
		if err != nil {
			return err
		}
		saved = cloneV2State(saved)
		candidate.State = legacy.State{Version: saved.Version, Bytes: saved.Bytes}
		candidate.History = saved.History
		return nil
	}, !adoption)
	if err != nil {
		if adoption && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return err
		}
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if restoreErr := s.agentCall(func(ctx context.Context) error { return h.v2.instance.Restore(ctx, cloneV2State(v2State(before))) }); restoreErr != nil {
			return fmt.Errorf("%w: %w", legacy.ErrRestore, restoreErr)
		}
		s.unit.checkpoint.rollback(before)
		if reserveErr := s.taskBudgetWithRefusals(*before.V2, h.v2.tasks, before.V2.MoveOnlyLength, before.V2.Capacity); reserveErr != nil {
			if h.v2.bridge == nil {
				return reserveErr
			}
			return fmt.Errorf("%w: rollback reservation: %v", legacy.ErrRestore, reserveErr)
		}
		if event.Kind == agent.Control && errors.Is(err, errSnapshotAdmissionCapacity) {
			return agent.ErrCapacity
		}
		// A stall of the host during Save must not end a call whose agent is
		// healthy. The accepted state is back, so one input is dropped like
		// input with a late Handle. A second late Save in a row is terminal:
		// that agent cannot save. An error that Save returned in time stays
		// terminal, also when it is a deadline of its own.
		if !adoption && (event.Kind == agent.AudioInput || event.Kind == agent.VideoInput) &&
			errors.Is(err, context.DeadlineExceeded) && saving.Load() && !saveFailed.Load() && !h.v2.lateSave {
			h.v2.lateSave = true
			if event.Kind == agent.VideoInput {
				return errVideoDropped
			}
			s.worker.agents.drops.Add(1)
			return nil
		}
		// VideoInput follows the AudioInput rule. Video has no consumed-input
		// progress, so a frame whose state admission refuses is dropped too,
		// rather than queued as a Capacity refusal; the actor counts both.
		if !adoption && event.Kind == agent.VideoInput && (errors.Is(err, errSnapshotAdmissionCapacity) || errors.Is(err, context.DeadlineExceeded) && !saving.Load()) {
			return errVideoDropped
		}
		if errors.Is(err, errSnapshotAdmissionCapacity) && !adoption && h.v2.bridge != nil && event.Kind == agent.TaskMessage {
			if hook, ok := h.v2.instance.(agenthost.BridgeDeferral); ok {
				hook.Deferred(*event.Result)
			}
			return errTaskAdmissionBackpressure
		}
		if errors.Is(err, errSnapshotAdmissionCapacity) && !adoption {
			return s.refuseSnapshotEvent(event, before)
		}
		// Control has no consumed input cursor. Quarantine a failed Handle and
		// restore accepted state before refusing without advancing its sequence.
		// Save/Restore failures and invalid effects remain terminal.
		if event.Kind == agent.Control && !saving.Load() && (handleFailed.Load() || errors.Is(err, context.DeadlineExceeded)) {
			return fmt.Errorf("%w: %v", agent.ErrControlRejected, err)
		}
		// A late AudioInput Handle is quarantined before Restore, just as in the
		// legacy host. It cannot advance accepted state or consumed-input progress.
		// Capacity TaskMessages get their own transaction and fail closed too.
		if !adoption && event.Kind == agent.AudioInput && errors.Is(err, context.DeadlineExceeded) && !saving.Load() {
			s.worker.agents.drops.Add(1)
			return nil
		}
		// Other Save deadlines and callback failures, invalid state and rejected effects
		// remain terminal. No later event may publish a rejected callback's changes.
		if errors.Is(err, context.DeadlineExceeded) && saving.Load() {
			return fmt.Errorf("%w: %w", legacy.ErrSave, err)
		}
		if !adoption && errors.Is(err, errControlReceiptBackpressure) {
			s.throttleReceiptEvent(event)
		}
		return err
	}
	h.v2.lateSave = false
	// Finalize the same admitted candidate. Playback is intentionally projected
	// from the live runtime here: the pacer may have sent packets during Save.
	// Cancellation removes only unconsumed payloads, under its original locks,
	// inside this commit; it cannot invalidate a queued playback reference.
	intents := s.acceptTaskEffects(tasks, effects, *before.V2)
	s.mu.Lock()
	h.v2.playback = s.projectedPlaybackLocked(effects, event)
	if h.v2.bridge != nil && h.v2.bridge.state != nil {
		if effects.CancelBefore != nil {
			s.interruptBridgeLocked(*effects.CancelBefore, true, false)
		}
		if effects.ClearAudioBefore != nil {
			s.interruptBridgeLocked(*effects.ClearAudioBefore, false, true)
		}
		if event.Kind == agent.PlaybackFinished {
			s.bridgeFinishedLocked(event.Playback.Turn)
		}
		s.projectBridgeLocked(candidate.V2)
	}
	if h.v2.model != nil && event.Kind == agent.Started {
		h.v2.model.state.Started = true // accepted, not a snapshot-capacity refusal
	}
	s.projectModelLocked(candidate.V2)
	candidate.V2.Playback = s.playbackSnapshotLocked()
	candidate.V2.Tasks = cloneTaskIntents(intents)
	h.latest = candidate
	published := !s.fenced.Load() && s.ctx.Err() == nil
	if published {
		s.unit.agentState = cloneAgentState(candidate)
	}
	s.mu.Unlock()
	if published && h.v2.bridge != nil {
		if hooks, ok := h.v2.instance.(agenthost.BridgeHooks); ok {
			hooks.Accepted()
		}
	}
	s.wakePacer()
	if !agentStateEqual(before, candidate) {
		s.unit.checkpoint.request()
	}
	return nil
}
