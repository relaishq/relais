package mediaworker

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/pion/rtp"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	agent "github.com/relaishq/relais/pkg/agent/v2"
)

// The model bridge (ADR 0021) joins the caller leg to a hosted realtime model
// through a realtime.Adapter. Caller audio goes from the packet path straight
// to the model session, outside the actor; model audio goes through a
// per-generation playout buffer to the existing agent pacer. The actor keeps
// the call's accepted events and checkpoints, and the host state below rides
// in the v2 envelope.
//
// Slice 1 keeps one tenure per call: a restored session never activates a
// model session, because cross-epoch replacement (predecessor revocation or
// permit expiry) is slice 2 work.

// ModelBridgeConfig is the operator's per-call spend budget and retry policy.
type ModelBridgeConfig struct {
	// CreatesPerWindow model sessions may start in any Window (default 3 per
	// 60 s); CreatesPerCall over the call's lifetime (default 12), counting
	// drops and uncertain creates.
	CreatesPerWindow int
	Window           time.Duration
	CreatesPerCall   int
	// Backoff is the wait before each retry after a retryable model drop
	// (default 0.5 s, 1 s, 2 s; the last value repeats).
	Backoff []time.Duration
}

func (c ModelBridgeConfig) defaults() ModelBridgeConfig {
	if c.CreatesPerWindow <= 0 {
		c.CreatesPerWindow = 3
	}
	if c.Window <= 0 {
		c.Window = time.Minute
	}
	if c.CreatesPerCall <= 0 {
		c.CreatesPerCall = 12
	}
	if len(c.Backoff) == 0 {
		c.Backoff = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	}
	return c
}

// ReasonModelUnavailable is the typed outcome when the model is gone for good:
// a failure that is not retryable, or a spent budget. The caller stays
// connected; the application decides whether to end the call.
const ReasonModelUnavailable = "model_unavailable"

// modelBridgeState is host-owned bridge state in the v2 envelope. The
// generation, its activation epoch and the spend counter are written before
// a model session is created (intent before start).
type modelBridgeState struct {
	Adapter     string `json:"a"`
	Generation  uint64 `json:"g,omitempty"`
	Epoch       uint64 `json:"e,omitempty"`
	Creates     uint64 `json:"c,omitempty"`
	Unavailable string `json:"u,omitempty"` // failure class once the model is gone for good
}

type modelPermit struct {
	epoch    uint64
	deadline time.Time
}

type modelHost struct {
	config   agenthost.ModelBridge
	caps     realtime.Capabilities
	budget   ModelBridgeConfig
	restored bool

	// Guarded by session.mu.
	state   modelBridgeState
	permit  modelPermit
	current realtime.Scope   // the one authorized scope; zero when none
	live    realtime.Session // nil until Open returns for current
	playout *realtime.Playout
	recent  []time.Time // create intents inside the rate window
	stale   uint64      // sink callbacks dropped for an old scope
	dropped uint64      // caller packets not handed to a model session
}

func newModelHost(cfg agenthost.ModelBridge, budget ModelBridgeConfig, initialTS uint32) *modelHost {
	caps := cfg.Adapter.Capabilities()
	return &modelHost{config: cfg, caps: caps, budget: budget.defaults(),
		state: modelBridgeState{Adapter: cfg.Adapter.Name()}, playout: realtime.NewPlayout(realtime.DefaultPlayoutConfig(caps.Output.Framing), 0, initialTS)}
}

// ValidateModelBridges checks every model-bridge registration at worker
// startup: v1 has no codec plug-in, so an adapter that declares PCM, G.711 or
// image input fails with codec_unsupported; and text history needs the split
// checkpoint profile, as the Python bridge does.
func ValidateModelBridges(cfg Config) error {
	for name, factory := range cfg.Agent.Registrations {
		if factory == nil {
			continue
		}
		adapter, ok := factory("").(*agenthost.Adapter)
		if !ok || adapter == nil || adapter.Registration.Model == nil {
			continue
		}
		if adapter.Registration.Model.Adapter == nil {
			return fmt.Errorf("registration %q: %w: model bridge has no adapter", name, agent.ErrIncompatibleAgent)
		}
		if !cfg.SplitCheckpoints {
			return fmt.Errorf("registration %q: %w: model bridge requires split checkpoints", name, agent.ErrIncompatibleAgent)
		}
		if err := realtime.ValidateCapabilities(adapter.Registration.Model.Adapter.Capabilities()); err != nil {
			return fmt.Errorf("registration %q: %w", name, err)
		}
	}
	return nil
}

// validateModelBridgeWorker adds the worker's own requirement: permits derive
// from lease renewal, so a model bridge needs a relay.
func validateModelBridgeWorker(cfg Config) error {
	if err := ValidateModelBridges(cfg); err != nil {
		return err
	}
	if cfg.Relay != nil {
		return nil
	}
	for name, factory := range cfg.Agent.Registrations {
		if factory == nil {
			continue
		}
		if adapter, ok := factory("").(*agenthost.Adapter); ok && adapter != nil && adapter.Registration.Model != nil {
			return fmt.Errorf("registration %q: %w: model bridge requires a relay", name, agent.ErrIncompatibleAgent)
		}
	}
	return nil
}

func (s *session) modelHostLocked() *modelHost {
	if s.unit.agent == nil || s.unit.agent.v2 == nil {
		return nil
	}
	return s.unit.agent.v2.model
}

// projectModelLocked copies the live host state into an envelope. Every
// publication and capture projects it, so a newer actor publication cannot
// erase a generation the host already wrote.
func (s *session) projectModelLocked(e *v2Envelope) {
	m := s.modelHostLocked()
	if m == nil || e == nil {
		return
	}
	state := m.state
	e.Model = &state
}

// cacheModelRenewal derives the permit from a successful renewal only: its
// deadline is the renewal's request start plus min(5 s, lease TTL), so a late
// reply cannot extend it. Called under session.mu after the lease update.
func (s *session) cacheModelRenewal(start time.Time, success bool) {
	m := s.modelHostLocked()
	if m == nil || !success {
		return
	}
	m.permit = modelPermit{epoch: s.unit.lease.Epoch, deadline: start.Add(min(BridgePermitCap, s.worker.cfg.Relay.LeaseTTL))}
}

func (s *session) modelPermitLocked(now time.Time) bool {
	m := s.unit.agent.v2.model
	return s.ctx.Err() == nil && !s.fenced.Load() && !s.unit.agent.paused && m.permit.epoch == s.unit.lease.Epoch && now.Before(m.permit.deadline)
}

// modelStartedDurableLocked: a successful fenced checkpoint contains the
// accepted Started. The handshake checkpoint precedes Started, and checkpoint
// readiness only proves that some checkpoint exists, so neither counts.
func (s *session) modelStartedDurableLocked() bool {
	d := s.unit.checkpoint.durableAgent.V2
	return d != nil && d.Started
}

func (s *session) modelGenerationDurableLocked(generation uint64) bool {
	d := s.unit.checkpoint.durableAgent.V2
	return d != nil && d.Model != nil && d.Model.Generation >= generation && d.Model.Epoch == s.unit.lease.Epoch
}

// modelLoop is the one activation path. It runs on its own goroutine, never
// inside Resumed or any actor callback.
func (s *session) modelLoop() {
	s.mu.Lock()
	m := s.unit.agent.v2.model
	restored := m.restored
	s.mu.Unlock()
	if restored {
		<-s.ctx.Done()
		return
	}
	retries := 0
	for {
		generation, ok := s.awaitModelActivation()
		if !ok {
			return
		}
		failure, opened := s.runModelSession(generation)
		if s.ctx.Err() != nil {
			return
		}
		if opened {
			retries = 0
		}
		if !failure.Retryable {
			s.modelUnavailable(failure.Reason)
			<-s.ctx.Done()
			return
		}
		wait := m.budget.Backoff[min(retries, len(m.budget.Backoff)-1)]
		retries++
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// awaitModelActivation checks, in order: a renewal-derived permit, a durable
// Started, then writes the next generation with its spend counters and
// activation epoch and waits until a checkpoint contains it. A failed renewal,
// refused admission or store error only delays; nothing reaches the vendor.
func (s *session) awaitModelActivation() (uint64, bool) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var pending uint64
	for {
		now := time.Now()
		s.mu.Lock()
		m := s.unit.agent.v2.model
		permitted := s.modelPermitLocked(now)
		if pending == 0 && permitted && s.modelStartedDurableLocked() {
			if !s.modelBudgetLocked(now) {
				s.mu.Unlock()
				s.modelUnavailable("spend_budget")
				<-s.ctx.Done()
				return 0, false
			}
			m.state.Generation++
			m.state.Epoch = s.unit.lease.Epoch
			m.state.Creates++
			m.recent = append(m.recent, now)
			pending = m.state.Generation
			s.projectModelLocked(s.unit.agentState.V2)
			s.unit.checkpoint.request()
		}
		ready := pending != 0 && permitted && s.modelGenerationDurableLocked(pending)
		s.mu.Unlock()
		if ready {
			return pending, true
		}
		select {
		case <-s.ctx.Done():
			return 0, false
		case <-ticker.C:
		}
	}
}

// modelBudgetLocked: at most CreatesPerWindow in any Window and CreatesPerCall
// per call, counted at intent, so a crash between intent and create counts.
func (s *session) modelBudgetLocked(now time.Time) bool {
	m := s.unit.agent.v2.model
	m.recent = slices.DeleteFunc(m.recent, func(at time.Time) bool { return now.Sub(at) >= m.budget.Window })
	return int(m.state.Creates) < m.budget.CreatesPerCall && len(m.recent) < m.budget.CreatesPerWindow
}

// runModelSession opens the durable generation and runs it until it ends.
// Network I/O never holds session.mu.
func (s *session) runModelSession(generation uint64) (*realtime.Failure, bool) {
	s.mu.Lock()
	m := s.unit.agent.v2.model
	scope := realtime.Scope{Call: s.id, Epoch: m.state.Epoch, Generation: generation}
	m.current = scope
	m.playout.Reset(generation)
	request := realtime.OpenRequest{Scope: scope, Instructions: m.config.Instructions, Vendor: slices.Clone(m.config.Vendor)}
	s.mu.Unlock()

	session, err := m.config.Adapter.Open(s.ctx, request, modelSink{s})
	var failure *realtime.Failure
	if err != nil && !errors.As(err, &failure) {
		failure = realtime.NewFailure(realtime.ReasonNetwork, "open")
	}
	s.mu.Lock()
	if failure == nil && (s.ctx.Err() != nil || m.current != scope) {
		failure = realtime.NewFailure(realtime.ReasonNetwork, "superseded")
	}
	if failure == nil {
		m.live = session
	}
	s.mu.Unlock()
	if failure != nil {
		if session != nil {
			session.Close()
		}
		s.endModelScope(scope)
		return failure, false
	}
	select {
	case <-session.Done():
	case <-s.ctx.Done():
	}
	s.endModelScope(scope)
	session.Close() // graceful; a no-op wait when the session already ended
	if failure = session.Result().Failure; failure == nil {
		failure = realtime.NewFailure(realtime.ReasonRemoteHangup, "ended")
	}
	return failure, true
}

// endModelScope invalidates scope: later sink calls and buffered output from
// it are dropped.
func (s *session) endModelScope(scope realtime.Scope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.unit.agent.v2.model
	if m.current == scope {
		m.current, m.live = realtime.Scope{}, nil
		m.playout.Reset(0)
	}
}

func (s *session) modelUnavailable(reason string) {
	s.mu.Lock()
	m := s.unit.agent.v2.model
	m.state.Unavailable = reason
	s.projectModelLocked(s.unit.agentState.V2)
	s.unit.checkpoint.request()
	s.mu.Unlock()
	s.log.Warnf("session %s: %s (%s); the caller stays connected", s.id, ReasonModelUnavailable, reason)
}

// forwardModelAudioLocked hands one caller packet to the live model session.
// WriteAudio never blocks. Packets before the model is ready are dropped.
func (s *session) forwardModelAudioLocked(in *rtp.Packet) {
	m := s.unit.agent.v2.model
	if m.live == nil || s.unit.agent.paused || s.fenced.Load() || s.ctx.Err() != nil {
		m.dropped++
		return
	}
	m.live.WriteAudio(realtime.Packet{Payload: slices.Clone(in.Payload), Seq: extendIndex(s.state.SRTP.Inbound[in.SSRC], in.SequenceNumber),
		RTPTime: in.Timestamp, Timing: true, Marker: in.Marker})
}

// paceModelLocked sends due model audio behind paceOne's pause, fence and
// Opened checks. Each send carries the current published agent state.
func (s *session) paceModelLocked() (time.Duration, error) {
	m := s.unit.agent.v2.model
	now := time.Now()
	sends, next := m.playout.Due(now)
	for _, out := range sends {
		header := rtp.Header{Version: 2, PayloadType: s.state.Audio.PayloadType, SSRC: s.state.Audio.SSRC, Timestamp: out.Timestamp, Marker: out.Marker}
		if err := s.sendAgentAudioLocked(header, out.Payload, s.unit.agentState); err != nil {
			return 0, fmt.Errorf("model audio encryption: %w", err)
		}
	}
	if next.IsZero() {
		return time.Hour, nil
	}
	return max(0, next.Sub(now)), nil
}

// modelSink receives adapter callbacks. A callback whose scope is not the
// current one is dropped: an old generation can never reach the caller.
type modelSink struct{ s *session }

func (k modelSink) Audio(scope realtime.Scope, p realtime.Packet) {
	s := k.s
	s.mu.Lock()
	m := s.unit.agent.v2.model
	if scope != m.current || scope.Generation == 0 {
		m.stale++
		s.mu.Unlock()
		return
	}
	m.playout.Push(time.Now(), scope.Generation, p)
	s.mu.Unlock()
	s.wakePacer()
}

func (k modelSink) KeyframeRequest(realtime.Scope) {} // no model video in slice 1

func (k modelSink) Event(scope realtime.Scope, ev realtime.Event) {
	s := k.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.unit.agent.v2.model; scope != m.current {
		m.stale++
	}
	// Transcripts and history are slice 2. Failures arrive through Result.
}

// ModelBridgeStatus is private diagnostic metadata with internal codes only.
type ModelBridgeStatus struct {
	Adapter           string                   `json:"adapter"`
	Generation        uint64                   `json:"generation"`
	Epoch             uint64                   `json:"epoch"`
	Creates           uint64                   `json:"creates"`
	DurableGeneration uint64                   `json:"durable_generation"`
	Live              bool                     `json:"live"`
	Unavailable       string                   `json:"unavailable,omitempty"`
	StaleCallbacks    uint64                   `json:"stale_callbacks"`
	InputDrops        uint64                   `json:"input_drops"`
	Playout           realtime.PlayoutCounters `json:"playout"`
}

func (s *session) modelStatusLocked() *ModelBridgeStatus {
	m := s.modelHostLocked()
	if m == nil {
		return nil
	}
	status := &ModelBridgeStatus{Adapter: m.state.Adapter, Generation: m.state.Generation, Epoch: m.state.Epoch, Creates: m.state.Creates, Live: m.live != nil,
		Unavailable: m.state.Unavailable, StaleCallbacks: m.stale, InputDrops: m.dropped, Playout: m.playout.Counters()}
	if d := s.unit.checkpoint.durableAgent.V2; d != nil && d.Model != nil {
		status.DurableGeneration = d.Model.Generation
	}
	return status
}

// ModelBridgeStatus reports a model-bridge call's host state.
func (w *Worker) ModelBridgeStatus(id string) (ModelBridgeStatus, error) {
	s := w.session(id)
	if s == nil {
		return ModelBridgeStatus{}, ErrUnknownSession
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	status := s.modelStatusLocked()
	if status == nil {
		return ModelBridgeStatus{}, fmt.Errorf("%w: not a model-bridge call", ErrUnknownSession)
	}
	return *status, nil
}

var _ realtime.Sink = modelSink{}
