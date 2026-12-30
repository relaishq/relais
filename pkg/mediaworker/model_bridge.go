package mediaworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/opuspacket"
	"github.com/relaishq/relais/internal/realtime"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
)

// The model bridge (ADR 0021) joins the caller leg to a hosted realtime model
// through a realtime.Adapter. Caller audio goes from the packet path straight
// to the model session, outside the actor; model audio goes through a
// per-generation playout buffer to the existing agent pacer. The actor keeps
// the call's accepted events and checkpoints, and the host state below rides
// in the v2 envelope.
//
// A new owner after a planned move or a crash takeover activates a new
// generation once the predecessor's permit is gone (confirmed by the
// export, or expired) and any create it may still have open has reached
// its open deadline.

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
	// OpenTimeout bounds each model open (default 10 s). After an ambiguous
	// create the next one waits until this deadline has passed.
	OpenTimeout time.Duration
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
	if c.OpenTimeout <= 0 {
		c.OpenTimeout = 10 * time.Second
	}
	return c
}

// ReasonModelUnavailable is the typed outcome when the model is gone for good:
// a failure that is not retryable, or a spent budget. The caller stays
// connected; the application decides whether to end the call.
const ReasonModelUnavailable = "model_unavailable"

// modelBridgeState is host-owned bridge state in the v2 envelope. The
// generation, its activation epoch, the spend counter and the open deadline
// are written before a model session is created (intent before start).
// Version is mandatory: state without it is refused. Started is the actor's
// accepted Started, not a snapshot-capacity refusal.
//
// Attempt counts the open attempts armed for the call; each writes
// NotBefore, the store time by which its open ends: until its outcome is
// known, a create may be in flight, so no later owner opens a generation
// before it. It is cleared once the outcome is known, unless the create's
// reply was lost. Recent is each create still inside the rolling spend
// window, at most CreatesPerWindow, one per generation: the store time it
// was sent, or, for a create a crashed owner may have sent, when a later
// owner found it (restoreModelTakeoverTime). Clock is the caller timestamp
// clock (realtime.Playout.Clock) with its due time as store time; every
// capture projects it.
//
// Times a later owner waits out (NotBefore, Recent) are upper bounds on
// store time (ownedUnit.storeLatest); Clock.Due is a lower bound, so a later
// owner's timestamps never run behind.
type modelBridgeState struct {
	Version     int              `json:"v"`
	Adapter     string           `json:"a"`
	Generation  uint64           `json:"g,omitempty"`
	Epoch       uint64           `json:"e,omitempty"`
	Creates     uint64           `json:"c,omitempty"`
	Unavailable string           `json:"u,omitempty"` // failure class once the model is gone for good
	Started     bool             `json:"s,omitempty"`
	Attempt     uint64           `json:"t,omitempty"`
	NotBefore   time.Time        `json:"n,omitzero"`
	Recent      []modelCreate    `json:"w,omitempty"`
	Clock       *modelStoreClock `json:"k,omitempty"`
	Video       *modelVideo      `json:"h,omitempty"` // the call's H.264 selection
}

const modelStateVersion = 2

// modelCreate is one create in the rolling spend window: its generation and
// the store time it counts from.
type modelCreate struct {
	Generation uint64    `json:"g"`
	At         time.Time `json:"t"`
}

// worstModelState is the bridge state at its largest encoding for this
// adapter and budget: maximum counters, the longest unavailable reason, a
// full spend window, the caller timestamp clock and, for an adapter that
// takes video, an H.264 selection. Metadata admission reserves it, as the state grows after admission. The
// budget's window is bounded first (validateModelRegistration).
func worstModelState(adapter realtime.Adapter, budget ModelBridgeConfig) modelBridgeState {
	reason := "spend_budget"
	for _, r := range realtime.Reasons() {
		if len(r) > len(reason) {
			reason = r
		}
	}
	longest := time.Date(2000, 1, 1, 0, 0, 0, 999999999, time.UTC)
	var video *modelVideo
	if len(adapter.Capabilities().Video) > 0 {
		video = &modelVideo{Policy: modelVideoPolicy, PayloadType: math.MaxUint8, Mode: 1, Profile: "ffff", Level: "ff", Asymmetry: true}
	}
	return modelBridgeState{Version: modelStateVersion, Adapter: adapter.Name(), Generation: math.MaxUint64, Epoch: math.MaxUint64, Creates: math.MaxUint64,
		Unavailable: reason, Started: true, Attempt: math.MaxUint64, NotBefore: longest,
		Recent: slices.Repeat([]modelCreate{{Generation: math.MaxUint64, At: longest}}, budget.defaults().CreatesPerWindow), Clock: &modelStoreClock{TS: math.MaxUint32, Due: longest},
		Video: video}
}

// modelStoreClock is the caller timestamp clock in bridge state: the next
// packet's timestamp, and the store time it fell due.
type modelStoreClock struct {
	TS  uint32    `json:"t"`
	Due time.Time `json:"d"`
}

// modelPermit is a renewal-derived permit for one (epoch, generation). It
// comes only from a renewal issued after that generation's intent: a
// renewal captures the generation and grant sequence at its request start,
// and its reply counts only if neither changed. A failed renewal or the end
// of a scope drops the permit and advances the sequence (ADR 0014: a new
// generation cannot borrow an old generation's renewal).
type modelPermit struct {
	epoch      uint64
	generation uint64
	deadline   time.Time
}

// modelRenewal is what a renewal captured at its request start.
type modelRenewal struct {
	generation, seq uint64
}

type modelHost struct {
	config agenthost.ModelBridge
	caps   realtime.Capabilities
	budget ModelBridgeConfig
	// inert: a restored model already gone for good never activates.
	inert bool

	// Guarded by session.mu.
	state     modelBridgeState
	permit    modelPermit
	grantSeq  uint64           // advanced whenever permits are revoked
	pending   uint64           // a durable-or-pending generation not yet sent
	notBefore time.Time        // after an ambiguous create: no intent before this
	openBy    time.Time        // the worker-clock form of state.NotBefore
	current   realtime.Scope   // the one authorized scope; zero when none
	live      realtime.Session // nil until Open returns for current
	playout   *realtime.Playout
	recent    []time.Time      // creates sent inside the rate window, never later than now
	worst     modelBridgeState // worstModelState, reserved by control admission
	stale     uint64           // sink callbacks dropped for an old scope
	dropped   uint64           // caller packets not handed to a model session
	oversize  uint64           // model packets over the RTP MTU, dropped
	warning   string           // the last vendor warning: an adapter's internal code
	// workerDrops is the worker's lifetime input-drop counter: each drop
	// counts there too.
	workerDrops *atomic.Uint64

	// Text history (ADR 0021 "Text history"). The actor holds the admitted
	// copy; historyRev counts transcript changes and historySaved the one the
	// actor last admitted. now is the worker clock for silence expiry and
	// history transactions; tests replace it.
	transcript   *realtime.Transcript
	historyRev   uint64
	historySaved uint64
	historyAt    time.Time // the last history transaction
	historyRetry uint64    // transactions refused for capacity, retried later
	now          func() time.Time

	// Model input (ADR 0021 "Model input and duplicates"). input is caller
	// audio already authenticated but not yet accepted by a model session,
	// oldest first, bounded by modelInputDuration and modelInputBytes.
	// cursor is the highest caller audio index the adapter accepted; every
	// capture projects it into Progress. modelFeedLoop hands the queue over
	// at up to 2x real time: feedSent of encoded audio since feedStart.
	input      []modelInput
	inputBytes int
	inputTime  time.Duration
	cursor     legacy.Progress
	feed       chan struct{}
	feedStart  time.Time
	feedSent   time.Duration
	video      modelVideoFeed // caller H.264 for the live session

	// Cross-epoch replacement. A restored generation from an earlier epoch
	// may still hold the predecessor's permit: the new owner needs its
	// confirmed revocation (revoked, from the move payload) or the worker
	// clock (now) at replaceAfter, the transfer's store time plus the
	// pool's maximum permit cap.
	revoked      bool
	replaceAfter time.Time
}

// Queued caller audio is bounded by both time and bytes (ADR 0021: 2 s and
// 32 KiB). Each packet is charged its payload plus modelInputCharge, which
// covers its move-payload fields; a packet whose duration cannot be read
// counts only its bytes.
const (
	modelInputDuration = 2 * time.Second
	modelInputBytes    = 32 << 10
	modelInputCharge   = 64
)

// modelInput is one caller audio packet not yet handed to a model session.
type modelInput struct {
	SSRC    uint32 `json:"s"`
	Index   uint64 `json:"i"` // extended RTP index
	RTPTime uint32 `json:"t"`
	Marker  bool   `json:"m,omitempty"`
	Payload []byte `json:"p"`
}

// modelMove is the model bridge's move-only state in a planned move's
// export. Revoked is the source's report that it stopped granting permits
// for that exact (Epoch, Generation) and invalidated its scope; it is
// absent when the source cannot vouch for every earlier owner. Audio is the
// caller audio the source authenticated but never handed over: the relay
// treats it as consumed, so only this payload can deliver it. Started is
// the source's accepted Started: a refused one also reads Started in the
// envelope. Dropped counts the call's queued caller audio dropped so far,
// the export's own cut included.
//
// Times cross hosts only as store time: At is the store time of the export,
// and Recent (the creates still inside the rolling spend window) and the
// caller timestamp clock are durations before it on the source's clock. The
// target adds the store time that passed until its restore (moveClock).
// Version is mandatory: a payload without it is refused.
type modelMove struct {
	Version int             `json:"v"`
	Revoked *modelScopeID   `json:"r,omitempty"`
	Audio   []modelInput    `json:"a,omitempty"`
	Started bool            `json:"s,omitempty"`
	Dropped uint64          `json:"d,omitempty"`
	At      time.Time       `json:"t"`
	Recent  []time.Duration `json:"w,omitempty"`
	Clock   *modelClock     `json:"c,omitempty"`
}

const modelMoveVersion = 1

// modelClock is the caller timestamp clock (realtime.Playout.Clock): the
// next packet's timestamp, and how long before the export it fell due.
type modelClock struct {
	TS  uint32        `json:"t"`
	Due time.Duration `json:"d"`
}

// moveClock pairs one reading of a host's own clock with the store clock.
type moveClock struct{ local, store time.Time }

// before is the local time ago before an export taken at store time at:
// the store time since the export counts as elapsed. A store clock that
// stepped back counts none.
func (c moveClock) before(at time.Time, ago time.Duration) time.Time {
	return c.local.Add(-(max(0, c.store.Sub(at)) + ago))
}

type modelScopeID struct {
	Epoch      uint64 `json:"e"`
	Generation uint64 `json:"g"`
}

// newModelHost bounds the transcript by the registration's effective
// MaxHistoryBytes: what exceeds it could never be admitted.
func newModelHost(cfg agenthost.ModelBridge, budget ModelBridgeConfig, initialTS uint32, maxHistoryBytes int) *modelHost {
	caps := cfg.Adapter.Capabilities()
	return &modelHost{config: cfg, caps: caps, budget: budget.defaults(), worst: worstModelState(cfg.Adapter, budget),
		state: modelBridgeState{Version: modelStateVersion, Adapter: cfg.Adapter.Name()}, playout: realtime.NewPlayout(realtime.DefaultPlayoutConfig(caps.Output.Framing), 0, initialTS),
		transcript: realtime.NewTranscript(maxHistoryBytes, modelHistoryItemOverhead), now: time.Now, feed: make(chan struct{}, 1)}
}

// modelAdapters resolves the named model-bridge registrations of cfg, each
// under its own key. Registered factories are host registrations, which take
// no session ID. The default Factory is opaque: a legacy factory is called
// once per session (agent.go), so it is checked when a session resolves it.
func modelAdapters(cfg AgentConfig) map[string]*agenthost.Adapter {
	found := map[string]*agenthost.Adapter{}
	for name, factory := range cfg.Registrations {
		if factory == nil {
			continue
		}
		if adapter, ok := factory("").(*agenthost.Adapter); ok && adapter != nil && adapter.Registration.Model != nil {
			found[name] = adapter
		}
	}
	return found
}

// validateModelRegistration is the one model-bridge check, at startup and
// again when a session builds its host. v1 has no codec plug-in, so an
// adapter that declares PCM, G.711 or image input fails with
// codec_unsupported. The bridge needs the split checkpoint profile, and its
// worst-case host metadata must fit MaxPendingBytes: the bridge state grows
// in the host envelope as generations are written, and restore enforces the
// limit, so a smaller limit could persist a checkpoint this configuration
// refuses to restore, or never write the generation at all. Each window
// create encodes to more than a byte, so a window of more creates than the
// host metadata has bytes is refused before its worst case is built.
func validateModelRegistration(reg agenthost.Registration, split bool, budget ModelBridgeConfig) error {
	switch {
	case reg.Model.Adapter == nil:
		return fmt.Errorf("%w: model bridge has no adapter", agent.ErrIncompatibleAgent)
	case !split:
		return fmt.Errorf("%w: model bridge requires split checkpoints", agent.ErrIncompatibleAgent)
	case budget.CreatesPerWindow > v2HostMetadataBytes:
		return fmt.Errorf("%w: model bridge spend window of %d creates", agent.ErrCapacity, budget.CreatesPerWindow)
	}
	if err := realtime.ValidateCapabilities(reg.Model.Adapter.Capabilities()); err != nil {
		return err
	}
	limit := min(agenthost.Bounds(reg.Declared).Defaults().MaxPendingBytes, v2HostMetadataBytes)
	if need := modelMetadataBytes(reg, budget); need > limit {
		return fmt.Errorf("%w: model bridge host metadata needs %d bytes; MaxPendingBytes is %d", agent.ErrCapacity, need, limit)
	}
	return nil
}

// modelMetadataBytes encodes the registration's worst-case host envelope:
// its name and declared limits, the snapshot quota, an accepted Started, and
// the worst-case model state (worstModelState).
func modelMetadataBytes(reg agenthost.Registration, budget ModelBridgeConfig) int {
	declared := reg.Declared
	worst := worstModelState(reg.Model.Adapter, budget)
	envelope := v2Envelope{Name: reg.Name, Contract: v2Contract, TaskKinds: reg.TaskKinds, Limits: &declared, Started: true,
		Quota: &snapshotQuota{Version: 1, Balance: quotaBalance(0), At: worst.NotBefore}, Model: &worst}
	metadata, err := json.Marshal(envelope)
	if err != nil {
		return math.MaxInt
	}
	return len(metadata)
}

// withWorstModel is e with silence and a model bridge's state at their worst
// case: what metadata admitted now must leave room for, as the state grows
// later without admission. The host's worst case is fixed when it is built.
func withWorstModel(s *session, e v2Envelope) v2Envelope {
	e = s.withSilence(e)
	if m := s.unit.agent.v2.model; m != nil {
		worst := m.worst
		e.Model = &worst
	}
	return e
}

// ValidateModelBridges checks every named model-bridge registration at
// worker startup.
func ValidateModelBridges(cfg Config) error {
	for name, adapter := range modelAdapters(cfg.Agent) {
		if err := validateModelRegistration(adapter.Registration, cfg.SplitCheckpoints, cfg.Agent.ModelBridge); err != nil {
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
	for name := range modelAdapters(cfg.Agent) {
		return fmt.Errorf("registration %q: %w: model bridge requires a relay", name, agent.ErrIncompatibleAgent)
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
// erase a generation the host already wrote. The caller timestamp clock is
// read at the projection: any reading is a valid point to go on from, as
// the clock runs no faster than real time between readings.
func (s *session) projectModelLocked(e *v2Envelope) {
	m := s.modelHostLocked()
	if m == nil || e == nil {
		return
	}
	state := m.state
	state.Recent = slices.Clone(state.Recent)
	state.Clock = nil
	if at, ok := s.unit.storeNow(); ok {
		if ts, due, started := m.playout.Clock(); started {
			state.Clock = &modelStoreClock{TS: ts, Due: at.Add(time.Until(due)).UTC()}
		}
	}
	e.Model = &state
}

// modelRenewalLocked captures, at a renewal's request start, what its
// permit may authorize.
func (s *session) modelRenewalLocked() modelRenewal {
	m := s.modelHostLocked()
	if m == nil {
		return modelRenewal{}
	}
	return modelRenewal{generation: m.state.Generation, seq: m.grantSeq}
}

// cacheModelRenewal derives the permit from a successful renewal only: its
// deadline is the renewal's request start plus min(5 s, lease TTL), so a late
// reply cannot extend it. A reply whose generation or grant sequence changed
// while it was in flight grants nothing; a failed renewal revokes the permit.
// Called under session.mu after the lease update.
func (s *session) cacheModelRenewal(r modelRenewal, start time.Time, success bool) {
	m := s.modelHostLocked()
	if m == nil {
		return
	}
	if !success {
		m.revokePermitLocked()
		return
	}
	if r.seq != m.grantSeq || r.generation != m.state.Generation {
		return
	}
	m.permit = modelPermit{epoch: s.unit.lease.Epoch, generation: r.generation, deadline: start.Add(min(BridgePermitCap, s.worker.cfg.Relay.LeaseTTL))}
}

func (m *modelHost) revokePermitLocked() {
	m.permit = modelPermit{}
	m.grantSeq++
}

// modelPermitLocked: the session may act for generation now. It is owned, not
// fenced or paused, and holds a permit from a renewal issued after that
// generation's intent.
func (s *session) modelPermitLocked(generation uint64, now time.Time) bool {
	m := s.unit.agent.v2.model
	return s.ctx.Err() == nil && !s.fenced.Load() && !s.unit.agent.paused && !m.permit.deadline.IsZero() &&
		m.permit.epoch == s.unit.lease.Epoch && m.permit.generation == generation && now.Before(m.permit.deadline)
}

// modelStartedDurableLocked: a successful fenced checkpoint contains the
// accepted Started. The handshake checkpoint precedes Started, and checkpoint
// readiness only proves that some checkpoint exists, so neither counts. A
// Started refused by snapshot admission also writes Started into a durable
// checkpoint, but the actor rolled it back; only the accept commit sets
// started.
func (s *session) modelStartedDurableLocked() bool {
	d := s.unit.checkpoint.durableAgent.V2
	return s.unit.agent.v2.model.state.Started && d != nil && d.Started
}

// modelGenerationDurableLocked: a checkpoint of this epoch holds generation
// and the current attempt, with that attempt's open deadline. Only the
// attempt number tells it from an earlier attempt's: a store clock that
// stepped back can give a later attempt an earlier deadline.
func (s *session) modelGenerationDurableLocked(generation uint64) bool {
	d := s.unit.checkpoint.durableAgent.V2
	m := s.unit.agent.v2.model
	return d != nil && d.Model != nil && d.Model.Generation == generation && d.Model.Epoch == s.unit.lease.Epoch && d.Model.Attempt == m.state.Attempt
}

// modelLoop is the one activation path. It runs on its own goroutine, never
// inside Resumed or any actor callback.
func (s *session) modelLoop() {
	s.mu.Lock()
	m := s.unit.agent.v2.model
	inert := m.inert
	s.mu.Unlock()
	if inert {
		<-s.ctx.Done()
		return
	}
	retries := 0
	for {
		generation, ok := s.awaitModelActivation()
		if !ok {
			return
		}
		out := s.runModelSession(generation)
		if s.ctx.Err() != nil {
			return
		}
		if out.unavailable != "" {
			s.modelUnavailable(out.unavailable)
			<-s.ctx.Done()
			return
		}
		if out.opened {
			retries = 0
		}
		// An open that sent nothing keeps its generation pending: the retry
		// reuses it, under a permit from a later renewal.
		if !out.failure.Retryable {
			s.modelUnavailable(out.failure.Reason)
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
// accepted Started, then writes the next generation with its spend counters
// and activation epoch, and waits until a checkpoint contains it and a
// renewal issued after it grants its permit. A failed renewal, refused
// admission or store error only delays; nothing reaches the vendor.
//
// Each attempt, a new generation or a retry of a pending one, is armed
// first: a new attempt number and its open deadline, written into the same
// state (armModelAttempt). An attempt that cannot enter its open by
// authorizeBy is armed again, before anything is sent, with an allowance
// longer by OpenTimeout, up to modelMaxAllowance: checkpoints slower than
// OpenTimeout delay activation, and a later owner's wait stays bounded.
// Arming again spends no create.
func (s *session) awaitModelActivation() (uint64, bool) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var authorizeBy time.Time // the armed attempt's allowance ends; zero before the first arm
	var allowance time.Duration
	for {
		now := time.Now()
		s.mu.Lock()
		m := s.unit.agent.v2.model
		if m.pending == 0 && s.modelPermitLocked(m.state.Generation, now) && s.modelStartedDurableLocked() && !now.Before(m.notBefore) && s.modelPredecessorGoneLocked() {
			if !s.modelBudgetLocked(now) {
				s.mu.Unlock()
				s.modelUnavailable("spend_budget")
				<-s.ctx.Done()
				return 0, false
			}
			m.state.Generation++
			m.state.Epoch = s.unit.lease.Epoch
			m.state.Creates++
			m.pending = m.state.Generation
		}
		if m.pending != 0 && (authorizeBy.IsZero() || !now.Before(authorizeBy)) {
			if at, ok := s.unit.storeLatest(); ok {
				allowance = min(allowance+m.budget.OpenTimeout, modelMaxAllowance*m.budget.OpenTimeout)
				m.state.Attempt++
				m.state.NotBefore, m.openBy, authorizeBy = armModelAttempt(now, at, allowance, m.budget.OpenTimeout)
				s.projectModelLocked(s.unit.agentState.V2)
				s.unit.checkpoint.request()
			}
		}
		pending := m.pending
		ready := now.Before(authorizeBy) && s.modelGenerationDurableLocked(pending) && s.modelPermitLocked(pending, now)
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

// modelMaxAllowance caps an attempt's authorization allowance, in
// OpenTimeouts: an armed deadline is at most 4 OpenTimeouts after the store
// time it was armed at.
const modelMaxAllowance = 3

// armModelAttempt is one attempt's deadlines, armed at local time now with
// at an upper bound on the store's time. notBefore, published as store
// time, is at plus the allowance plus OpenTimeout. openBy, when the open
// must end here, is that span shortened for clock slew (slewShorter), so it
// ends no later in real time than the store's time reaches notBefore.
// authorizeBy gates entry into the open: an attempt entering before it gets
// the full OpenTimeout, and the open itself ends by openBy.
func armModelAttempt(now, at time.Time, allowance, openTimeout time.Duration) (notBefore, openBy, authorizeBy time.Time) {
	span := allowance + openTimeout
	openBy = now.Add(slewShorter(span))
	return at.Add(span).UTC(), openBy, openBy.Add(-openTimeout)
}

// maxClockSlewPPM is how much faster or slower than real time a host's
// clock may run: chrony's default maxslewrate, 83,333 ppm, which also moves
// CLOCK_MONOTONIC (ADR 0002 "Hold bound"; OpenHoldBound covers the same
// slew with a rounded 20%).
const maxClockSlewPPM = 83_333

// slewLonger is how long a local wait must be to outlast d measured on
// another host's clock: d·(1+s)/(1−s), both clocks slewed the worst way.
func slewLonger(d time.Duration) time.Duration {
	return time.Duration(math.Ceil(float64(d) * (1e6 + maxClockSlewPPM) / (1e6 - maxClockSlewPPM)))
}

// slewShorter is how long a local duration may be to end before d passes on
// another host's clock: d·(1−s)/(1+s).
func slewShorter(d time.Duration) time.Duration {
	return time.Duration(math.Floor(float64(d) * (1e6 - maxClockSlewPPM) / (1e6 + maxClockSlewPPM)))
}

// takeoverWaits places a new owner's waits on its own clock, once its
// restore read the store clock (c: the reply arrived at c.local, and
// c.store is a lower bound on the store's time then). The transfer
// committed before that read, and the predecessor's permit, counted on its
// own clock from a renewal issued before the transfer, lasts at most
// BridgePermitCap there: replaceAfter outlasts it. openEnds outlasts the
// store time left until notBefore, the deadline of a create the
// predecessor may still have open; zero when there is none.
func takeoverWaits(c moveClock, notBefore time.Time) (replaceAfter, openEnds time.Time) {
	replaceAfter = c.local.Add(slewLonger(BridgePermitCap))
	if !notBefore.IsZero() {
		openEnds = c.local.Add(slewLonger(notBefore.Sub(c.store)))
	}
	return replaceAfter, openEnds
}

// modelPredecessorGoneLocked: no earlier owner can still hold a permit for
// the restored generation (ADR 0021 "Cross-epoch replacement"). It holds
// when no generation was written, when this epoch wrote it, after the
// predecessor's confirmed revocation, or once its permit has expired.
func (s *session) modelPredecessorGoneLocked() bool {
	m := s.unit.agent.v2.model
	return m.state.Generation == 0 || m.state.Epoch == s.unit.lease.Epoch || m.revoked || !m.now().Before(m.replaceAfter)
}

// modelBudgetLocked: at most CreatesPerWindow creates sent in any Window, and
// CreatesPerCall intents per call. The lifetime count is written with the
// intent, so a crash between intent and create counts; the window counts
// creates when they are sent.
func (s *session) modelBudgetLocked(now time.Time) bool {
	m := s.unit.agent.v2.model
	return m.state.Creates < uint64(m.budget.CreatesPerCall) && m.windowOpenLocked(now)
}

func (m *modelHost) windowOpenLocked(now time.Time) bool {
	m.recent = slices.DeleteFunc(m.recent, func(at time.Time) bool { return now.Sub(at) >= m.budget.Window })
	return len(m.recent) < m.budget.CreatesPerWindow
}

// recordCreateLocked writes generation's create, counted from store time
// at, into the bridge state's window: the creates still inside it, newest
// last, at most CreatesPerWindow. A new slice, as projections share the old
// one.
func (m *modelHost) recordCreateLocked(generation uint64, at time.Time) {
	var kept []modelCreate
	for _, created := range m.state.Recent {
		if at.Sub(created.At) < m.budget.Window {
			kept = append(kept, created)
		}
	}
	kept = append(kept, modelCreate{Generation: generation, At: at.UTC()})
	m.state.Recent = kept[max(0, len(kept)-m.budget.CreatesPerWindow):]
}

type modelOutcome struct {
	failure     *realtime.Failure
	sent        bool   // Authorize passed: a create may have reached the vendor
	opened      bool   // the model session was live
	unavailable string // the budget ended the bridge before any create
}

// runModelSession opens the durable generation and runs it until it ends.
// Network I/O never holds session.mu. Until the adapter's Authorize passes,
// immediately before the create's first byte, the open context ends when the
// permit lapses or the export fence is placed; after it, only the session's
// end or the open deadline ends it.
func (s *session) runModelSession(generation uint64) modelOutcome {
	s.mu.Lock()
	m := s.unit.agent.v2.model
	scope := realtime.Scope{Call: s.id, Epoch: m.state.Epoch, Generation: generation}
	m.current = scope
	m.playout.Reset(generation)
	var video *realtime.VideoFormat
	if selected := m.state.Video; selected != nil {
		video = selected.format()
	}
	// The open ends by openBy, before the store reaches the durable deadline
	// a later owner waits for; an attempt entering before authorizeBy gets
	// the full OpenTimeout.
	deadline := time.Now().Add(m.budget.OpenTimeout)
	if m.openBy.Before(deadline) {
		deadline = m.openBy
	}
	items := m.transcript.Snapshot()
	maxHistory := s.unit.agent.v2.registration.Bounds.MaxHistoryBytes
	s.mu.Unlock()
	kept, _ := encodeModelHistory(items, maxHistory)
	history := realtime.OpenHistory(kept, m.caps.History)

	ctx, cancel := context.WithDeadline(s.ctx, deadline)
	defer cancel()
	// Authorize runs on the adapter's connection, immediately before the
	// create's first byte. It and the export fence are both placed under
	// session.mu, so a create is either refused or sent before the fence.
	// The window slot is taken here, when the create is sent.
	var out modelOutcome
	request := realtime.OpenRequest{Scope: scope, Instructions: m.config.Instructions, History: history, Video: video, Vendor: slices.Clone(m.config.Vendor), Authorize: func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		now := time.Now()
		switch {
		case ctx.Err() != nil || m.current != scope || !s.modelPermitLocked(generation, now):
			return errors.New("model permit lapsed")
		case !m.windowOpenLocked(now):
			out.unavailable = "spend_budget"
			return errors.New("model spend window full")
		}
		m.recent = append(m.recent, now)
		at, _ := s.unit.storeLatest() // observed: the attempt was armed with it
		m.recordCreateLocked(generation, at)
		m.pending, out.sent = 0, true
		return nil
	}}
	opening := make(chan struct{})
	go s.watchModelOpen(ctx, cancel, scope, &out, opening)
	session, err := m.config.Adapter.Open(ctx, request, modelSink{s})
	close(opening)
	var failure *realtime.Failure
	if err != nil && !errors.As(err, &failure) {
		failure = realtime.NewFailure(realtime.ReasonNetwork, "open")
	}
	s.mu.Lock()
	sent, unavailable := out.sent, out.unavailable
	if failure == nil && (s.ctx.Err() != nil || m.current != scope) {
		failure = realtime.NewFailure(realtime.ReasonNetwork, "superseded")
	}
	if failure == nil {
		m.live = session
		// Queued audio goes first: the backlog, or what a planned move's
		// source authenticated and never handed over. The feed holds it
		// while the export fence or flush pause is set.
		m.wakeFeed()
		if video != nil && !m.video.rejected {
			m.video.start()
			s.worker.running.Add(1)
			go func() { defer s.worker.running.Done(); s.modelVideoLoop(scope, session) }()
		}
	}
	if failure != nil && failure.Reason == realtime.ReasonBillingUncertain {
		// A billed session may exist; no new generation before the deadline,
		// here or, through the durable state.NotBefore, on a later owner.
		m.notBefore = deadline
	} else {
		// The create's outcome is known: a later owner need not wait for it.
		m.state.NotBefore = time.Time{}
		s.projectModelLocked(s.unit.agentState.V2)
		s.unit.checkpoint.request()
	}
	s.mu.Unlock()
	if failure != nil {
		if session != nil {
			session.Close()
		}
		s.endModelScope(scope)
		return modelOutcome{failure: failure, sent: sent, unavailable: unavailable}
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
	return modelOutcome{failure: failure, sent: true, opened: true}
}

// watchModelOpen ends the open context as soon as the open is no longer
// authorized: permit lapsed, fence placed, or scope ended. Once Authorize
// has passed, the create is sent and the watch ends: ADR 0021 "Freeze at
// export" keeps a started model session through the fence, and only the
// session's own end (a successful export closes it) or the open deadline
// stops it. Canceling it would turn a sent create into an ambiguous one.
func (s *session) watchModelOpen(ctx context.Context, cancel context.CancelFunc, scope realtime.Scope, out *modelOutcome, opening <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-opening:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		sent := out.sent
		ok := s.unit.agent.v2.model.current == scope && s.modelPermitLocked(scope.Generation, time.Now())
		s.mu.Unlock()
		if sent {
			return
		}
		if !ok {
			cancel()
			return
		}
	}
}

// endModelScope invalidates scope: later sink calls and buffered output from
// it are dropped, and its permits are revoked. The session's open
// utterances commit.
func (s *session) endModelScope(scope realtime.Scope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.unit.agent.v2.model
	if m.current == scope {
		m.current, m.live = realtime.Scope{}, nil
		m.feedStart = time.Time{} // the next generation's backlog is paced from its start
		m.playout.Reset(0)
		m.video.reset()
		m.revokePermitLocked()
		m.transcript.Close()
		m.historyRev++
	}
}

// modelHistoryInterval spaces history transactions: each reserves a full
// history checkpoint from the snapshot byte budget.
const modelHistoryInterval = 500 * time.Millisecond

// modelHistoryItem is one item of the model bridge's encoded history, the
// actor's State.History (version 1). Its smallest encoding, a user item with
// empty text, generation 1 and start 0, is 31 bytes; with its separator in
// the array, 32: modelHistoryItemOverhead.
type modelHistoryItem struct {
	Speaker    realtime.Speaker `json:"s"`
	Text       string           `json:"t"`
	Generation uint64           `json:"g"`
	StartMS    int64            `json:"m"`
	Partial    bool             `json:"p,omitempty"`
}

const modelHistoryItemOverhead = 32

// encodeModelHistory sorts items into history order and keeps the newest
// whose encoding, a JSON array, fits limit bytes: trimming drops the oldest
// first. No item encodes as nil. It sorts items in place.
func encodeModelHistory(items []realtime.HistoryItem, limit int) ([]realtime.HistoryItem, []byte) {
	realtime.SortHistory(items)
	parts := make([][]byte, len(items))
	for i, it := range items {
		parts[i], _ = json.Marshal(modelHistoryItem{Speaker: it.Speaker, Text: it.Text, Generation: it.Generation, StartMS: it.StartMS, Partial: it.Partial})
	}
	// n items encode as 1 + sum(len) + n bytes: brackets and n-1 commas.
	start, size := len(items), 1
	for start > 0 && size+len(parts[start-1])+1 <= limit {
		start--
		size += len(parts[start]) + 1
	}
	if start == len(items) {
		return nil, nil
	}
	encoded := make([]byte, 0, size)
	encoded = append(encoded, '[')
	encoded = append(encoded, bytes.Join(parts[start:], []byte{','})...)
	return items[start:], append(encoded, ']')
}

// commitModelHistory runs on the actor goroutine. It first commits open
// utterances whose speaker fell silent on the worker clock. Then it moves
// the transcript into the actor's history: trimmed to MaxHistoryBytes before
// admission, set on the actor, admitted like any accepted state, then
// published. Only a bounded copy is taken under session.mu; sorting and
// encoding run outside it. Trimming never changes the transcript, so a
// refused admission (the snapshot byte budget) loses nothing: the next try
// encodes it again.
func (s *session) commitModelHistory() error {
	h := s.unit.agent
	m := h.v2.model
	if m == nil {
		return nil
	}
	s.mu.Lock()
	now := m.now()
	if m.transcript.Idle(now) {
		m.historyRev++
	}
	if m.historyRev == m.historySaved || now.Sub(m.historyAt) < modelHistoryInterval {
		s.mu.Unlock()
		return nil
	}
	rev := m.historyRev
	m.historyAt = now
	items := m.transcript.Snapshot()
	s.mu.Unlock()
	_, encoded := encodeModelHistory(items, h.v2.registration.Bounds.MaxHistoryBytes)
	before := cloneAgentState(h.latest)
	if !bytes.Equal(before.History, encoded) {
		candidate := cloneAgentState(before)
		candidate.History = encoded
		candidate.Revision++
		set := func(pair agentState) error {
			return s.agentCall(func(ctx context.Context) error { return h.v2.instance.Restore(ctx, cloneV2State(v2State(pair))) }, true)
		}
		if err := set(candidate); err != nil {
			return fmt.Errorf("%w: %w", legacy.ErrRestore, err)
		}
		if _, err := s.unit.checkpoint.admit(checkpointAdmission{candidate: candidate, prior: before}); err != nil {
			if restoreErr := set(before); restoreErr != nil {
				return fmt.Errorf("%w: %w", legacy.ErrRestore, restoreErr)
			}
			s.unit.checkpoint.rollback(before)
			if errors.Is(err, agent.ErrCapacity) {
				s.mu.Lock()
				m.historyRetry++
				s.mu.Unlock()
				return nil
			}
			return err
		}
		s.mu.Lock()
		h.latest = candidate
		if !s.fenced.Load() && s.ctx.Err() == nil {
			s.unit.agentState = cloneAgentState(candidate)
			s.unit.agentState.V2.Playback = s.playbackSnapshotLocked()
			s.projectModelLocked(s.unit.agentState.V2)
		}
		s.mu.Unlock()
		s.unit.checkpoint.request()
	}
	s.mu.Lock()
	m.historySaved = rev
	s.mu.Unlock()
	return nil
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
// WriteAudio never blocks. The packet is queued instead while there is no
// live, unfrozen session, while earlier audio is still queued, or when the
// adapter refuses it.
func (s *session) forwardModelAudioLocked(in *rtp.Packet) {
	m := s.unit.agent.v2.model
	p := modelInput{SSRC: in.SSRC, Index: extendIndex(s.state.SRTP.Inbound[in.SSRC], in.SequenceNumber), RTPTime: in.Timestamp, Marker: in.Marker, Payload: slices.Clone(in.Payload)}
	if m.live == nil || len(m.input) > 0 || s.modelFrozenLocked() || !m.handLocked(p) {
		m.queueLocked(p)
		m.wakeFeed()
	}
}

// modelFrozenLocked: the export flush or fence holds caller audio back.
func (s *session) modelFrozenLocked() bool {
	return s.unit.agent.paused || s.fenced.Load() || s.ctx.Err() != nil
}

// queueLocked appends p to the queued audio and drops the oldest, counted,
// while the queue is over its bounds. Dropped audio stays consumed.
func (m *modelHost) queueLocked(p modelInput) {
	m.input = append(m.input, p)
	m.inputBytes += len(p.Payload) + modelInputCharge
	m.inputTime += inputDuration(p.Payload)
	m.dropOldestLocked(func() bool { return m.inputBytes > modelInputBytes || m.inputTime > modelInputDuration })
}

// dropOldestLocked drops the oldest queued audio, counted, while over.
func (m *modelHost) dropOldestLocked(over func() bool) {
	drop := 0
	for ; drop < len(m.input) && over(); drop++ {
		m.inputBytes -= len(m.input[drop].Payload) + modelInputCharge
		m.inputTime -= inputDuration(m.input[drop].Payload)
	}
	m.input = slices.Delete(m.input, 0, drop)
	m.dropped += uint64(drop)
	if m.workerDrops != nil {
		m.workerDrops.Add(uint64(drop))
	}
}

func inputDuration(payload []byte) time.Duration {
	d, err := opuspacket.Duration(payload)
	if err != nil {
		return 0
	}
	return d
}

func (m *modelHost) wakeFeed() {
	select {
	case m.feed <- struct{}{}:
	default:
	}
}

// modelFeedRetry is how soon the feed tries again after the adapter refused
// a packet or the export froze the bridge.
const modelFeedRetry = 10 * time.Millisecond

// modelFeedLoop hands queued caller audio to the live model session, oldest
// first, at up to 2x real time (ADR 0021 "Backlog while a session opens").
// Each wake takes the packet lock only for the packets then due.
func (s *session) modelFeedLoop() {
	s.mu.Lock()
	m := s.unit.agent.v2.model
	inert := m.inert
	s.mu.Unlock()
	if inert {
		return
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		s.mu.Lock()
		wait := s.feedModelLocked(m.now())
		s.mu.Unlock()
		if wait <= 0 {
			wait = time.Hour // until a wake
		}
		timer.Reset(wait)
		select {
		case <-s.ctx.Done():
			return
		case <-m.feed:
		case <-timer.C:
		}
	}
}

// feedModelLocked hands over the queued packets that are due: a packet is
// due once twice the time since the backlog started covers the audio sent
// before it. A packet the adapter refuses stays queued, and the pace starts
// again after the stall, as after a freeze. It returns when to try again;
// zero waits for a wake.
func (s *session) feedModelLocked(now time.Time) time.Duration {
	m := s.unit.agent.v2.model
	switch {
	case len(m.input) == 0:
		m.feedStart = time.Time{}
		return 0
	case m.live == nil:
		return 0 // runModelSession wakes the feed once a session is live
	case s.modelFrozenLocked():
		m.feedStart = time.Time{}
		return modelFeedRetry // a failed export unfreezes the bridge
	}
	if m.feedStart.IsZero() {
		m.feedStart, m.feedSent = now, 0
	}
	for len(m.input) > 0 {
		if ahead := m.feedSent - 2*now.Sub(m.feedStart); ahead > 0 {
			return (ahead + 1) / 2
		}
		p := m.input[0]
		if !m.handLocked(p) {
			m.feedStart = time.Time{}
			return modelFeedRetry
		}
		d := inputDuration(p.Payload)
		m.input[0] = modelInput{}
		m.input = m.input[1:]
		m.inputBytes -= len(p.Payload) + modelInputCharge
		m.inputTime -= d
		m.feedSent += d
	}
	m.input, m.feedStart = nil, time.Time{}
	return 0
}

// handLocked hands one packet to the live session. Only a packet the adapter
// accepted advances the cursor to the highest index handed over.
func (m *modelHost) handLocked(p modelInput) bool {
	if !m.live.WriteAudio(realtime.Packet{Payload: p.Payload, Seq: p.Index, RTPTime: p.RTPTime, Timing: true, Marker: p.Marker}) {
		return false
	}
	if m.cursor.Consumed == 0 || p.SSRC != m.cursor.SSRC || p.Index > m.cursor.Index {
		m.cursor.SSRC, m.cursor.Index, m.cursor.Timestamp = p.SSRC, p.Index, p.RTPTime
	}
	m.cursor.Consumed++
	return true
}

// projectModelInputLocked copies the live model-input cursor into a
// capture's Progress, under the packet lock that also guards the transport
// counters the capture copies. The cursor is a host field: the actor's copy
// of the pair, which publication restores, would be behind it.
func (s *session) projectModelInputLocked(a *agentState) {
	if m := s.modelHostLocked(); m != nil {
		a.Progress = m.cursor
	}
}

// exportModelLocked is the model bridge's part of a planned move's payload,
// taken under the export fence. The fence already stops every permit,
// create and forward; the export closes the session once it succeeds.
// Revoked names the restored or written generation only when no earlier
// owner can still hold its permit. The queued audio is first cut, oldest
// first and counted, to what the target's restore admits next to the rest
// of payload: the same registration on the target, or on this worker for a
// rollback, would otherwise refuse the move and lose the call.
func (s *session) exportModelLocked(payload *movePayload) *modelMove {
	m := s.modelHostLocked()
	if m == nil {
		return nil
	}
	allowance := int64(s.unit.agent.v2.registration.Bounds.MaxMailboxBytes) - moveScratchBytes(payload)
	// inputBytes charges each packet as modelMoveBytes does, at half.
	m.dropOldestLocked(func() bool { return 2*int64(m.inputBytes) > allowance })
	now := time.Now()
	at, ok := s.unit.storeNow()
	if !ok {
		at = now
	}
	m.windowOpenLocked(now) // prune creates outside the window
	move := &modelMove{Version: modelMoveVersion, Audio: slices.Clone(m.input), Started: m.state.Started, Dropped: m.dropped, At: at}
	for _, created := range m.recent {
		move.Recent = append(move.Recent, now.Sub(created))
	}
	if ts, due, ok := m.playout.Clock(); ok {
		move.Clock = &modelClock{TS: ts, Due: now.Sub(due)}
	}
	if s.modelPredecessorGoneLocked() {
		move.Revoked = &modelScopeID{Epoch: m.state.Epoch, Generation: m.state.Generation}
	}
	return move
}

// endModelAtExport ends this tenure's model work once its export succeeded,
// before the session is removed: no scope and no permit remain, so nothing
// of it can act for the call again, even when the control plane resumes the
// same epoch here (a rollback). The model session itself closes on its own
// goroutine, outside session.mu.
func (s *session) endModelAtExport() {
	s.mu.Lock()
	m := s.modelHostLocked()
	if m == nil {
		s.mu.Unlock()
		return
	}
	scope := m.current
	m.revokePermitLocked()
	s.mu.Unlock()
	if scope != (realtime.Scope{}) {
		s.endModelScope(scope)
	}
}

// modelMoveBytes bounds the encoded size of queued audio in a move payload:
// base64 payloads plus their fields, which the charge per packet covers.
func modelMoveBytes(input []modelInput) int {
	n := 0
	for _, p := range input {
		n += len(p.Payload) + modelInputCharge
	}
	return 2 * n
}

// restoreModelHost restores the model bridge on a resumed session: the
// spend counters, accepted Started, the open deadline, the cursor and the
// decoded history. The new owner activates later through the normal path.
// A planned move's payload also carries the source's revocation,
// rolling-window creates, caller timestamp clock and queued audio; without
// one (a crash takeover, or an export whose reply was lost) the new owner
// waits for the predecessor's permit to expire, and takes the window and
// the clock from the bridge state (restoreModelTakeoverTime). Only a model
// already gone for good stays inert. Restored data is checked here, once;
// bridge state of another version is refused.
func (s *session) restoreModelHost(m *modelHost, move *movePayload) error {
	v2 := s.unit.agentState.V2
	if v2.Model == nil || v2.Model.Version != modelStateVersion {
		return fmt.Errorf("%w: model bridge state missing or of another version", agent.ErrIncompatibleAgent)
	}
	if err := validateModelState(*v2.Model, m.budget, m.caps.Video); err != nil {
		return err
	}
	m.state = *v2.Model
	m.cursor = s.unit.agentState.Progress
	if len(s.unit.agentState.History) > 0 {
		var items []modelHistoryItem
		if err := json.Unmarshal(s.unit.agentState.History, &items); err != nil {
			return fmt.Errorf("%w: model history: %w", legacy.ErrRestore, err)
		}
		restored := make([]realtime.HistoryItem, len(items))
		for i, it := range items {
			if it.Speaker != realtime.SpeakerUser && it.Speaker != realtime.SpeakerAssistant {
				return fmt.Errorf("%w: model history speaker %q", agent.ErrIncompatibleAgent, it.Speaker)
			}
			restored[i] = realtime.HistoryItem{Speaker: it.Speaker, Text: it.Text, Generation: it.Generation, StartMS: it.StartMS, Partial: it.Partial}
		}
		m.transcript.Restore(restored)
	}
	if m.state.Unavailable != "" {
		m.inert = true
		return nil
	}
	if move == nil {
		return nil
	}
	if move.Model == nil || move.Model.Version != modelMoveVersion {
		return fmt.Errorf("%w: model move state missing or of another version", agent.ErrIncompatibleAgent)
	}
	if err := s.validateModelMove(move.Model); err != nil {
		return err
	}
	m.state.Started = move.Model.Started
	if r := move.Model.Revoked; r != nil {
		m.revoked = *r == modelScopeID{Epoch: m.state.Epoch, Generation: m.state.Generation}
	}
	for _, p := range move.Model.Audio {
		m.queueLocked(p)
	}
	if m.dropped > 0 {
		return fmt.Errorf("%w: queued model input exceeds its bounds", agent.ErrIncompatibleAgent)
	}
	m.dropped = move.Model.Dropped
	return nil
}

// validateModelState checks restored bridge state's invariants: a create
// spends a generation, so there are no more creates than generations; the
// window holds at most CreatesPerWindow creates, one per generation written,
// in generation order, each with a time; a caller timestamp clock has its
// due time; an H.264 selection is one this registration's policy makes.
func validateModelState(state modelBridgeState, budget ModelBridgeConfig, video []realtime.VideoFormat) error {
	bad := func(what string) error {
		return fmt.Errorf("%w: model bridge state %s", agent.ErrIncompatibleAgent, what)
	}
	if state.Creates > state.Generation {
		return bad("has more creates than generations")
	}
	if len(state.Recent) > budget.CreatesPerWindow {
		return bad("window above its limit")
	}
	var last uint64
	for _, created := range state.Recent {
		if created.Generation <= last || created.Generation > state.Generation || created.At.IsZero() {
			return bad("window create out of order")
		}
		last = created.Generation
	}
	if state.Clock != nil && state.Clock.Due.IsZero() {
		return bad("caller clock without its due time")
	}
	if state.Video != nil && !state.Video.declared(video) {
		return bad("caller video of another codec policy")
	}
	return nil
}

// restoreModelMoveTime places a move's spend-window creates and caller
// timestamp clock on this host's clock, once the restore has read the store
// clock (c): the store time since the export counts as elapsed, so neither
// the transfer's duration nor a difference between host clocks distorts
// them.
func (m *modelHost) restoreModelMoveTime(move *modelMove, c moveClock) {
	for _, age := range move.Recent {
		m.recent = append(m.recent, c.before(move.At, age))
	}
	if k := move.Clock; k != nil {
		due := c.before(move.At, k.Due)
		if due.After(c.local) {
			due = c.local // due later on the source: not a reason to wait here
		}
		m.playout.ContinueClock(k.TS, due)
	}
}

// restoreModelTakeoverTime places the bridge state's times on this host's
// clock after a takeover, once the restore has read the store clock (c, its
// reply arriving at c.local; the read's request started at sent).
//
// The rolling window's creates map at c.store, a lower bound on the store's
// time at c.local, so they fall no earlier here than in the store, and none
// later than now: the predecessor sent each before this restore. A create
// the predecessor may have sent (an open deadline in the state) and that
// the window does not hold yet, by its generation, joins it at the earlier
// of that deadline and c.store: the predecessor is gone, so it was sent, if
// at all, before this restore. The window in the bridge state holds it too,
// so every later owner counts the same create once.
//
// The caller timestamp clock maps at the upper bound, so its due time falls
// no later here than it did. Without one (nothing sent by that checkpoint)
// the clock starts at the initial timestamp, due at the checkpoint's
// capture: the predecessor's first send came after it.
func (m *modelHost) restoreModelTakeoverTime(c moveClock, sent time.Time, initialTS uint32, capturedAt time.Time) {
	if !m.state.NotBefore.IsZero() && !slices.ContainsFunc(m.state.Recent, func(r modelCreate) bool { return r.Generation == m.state.Generation }) {
		m.recordCreateLocked(m.state.Generation, minTime(m.state.NotBefore, c.store))
	}
	for _, created := range m.state.Recent {
		m.recent = append(m.recent, c.local.Add(minTime(created.At, c.store).Sub(c.store)))
	}
	ts, due := initialTS, capturedAt
	if k := m.state.Clock; k != nil {
		ts, due = k.TS, k.Due
	}
	latest := c.store.Add(c.local.Sub(sent) + storeClockResolution)
	at := c.local.Add(due.Sub(latest))
	if at.After(c.local) {
		at = c.local // due later: not a reason to wait here
	}
	m.playout.ContinueClock(ts, at)
}

// validateModelMove checks a move's model state against the restored
// transport state. Queued audio is caller audio on the anchored audio SSRC,
// each packet once, never above the receive high-water mark and, inside the
// receive window, marked received: a clear bit would let the relay deliver
// the same packet again. The cursor names a packet the adapter accepted, so
// no queued packet can be it. Window creates are no more than the call's.
func (s *session) validateModelMove(move *modelMove) error {
	bad := func(what string) error { return fmt.Errorf("%w: model move %s", agent.ErrIncompatibleAgent, what) }
	audio := s.state.Audio
	high, haveHigh := s.state.SRTP.Inbound[audio.InboundSSRC]
	window, exact := s.state.SRTP.Received[audio.InboundSSRC]
	if !exact {
		window = ^uint64(0) // an inexact window counts every index as received
	}
	cursor := s.unit.agentState.Progress
	received := func(index uint64) bool {
		return high-index >= replayWindow || window&(1<<(high-index)) != 0
	}
	if cursor.Consumed > 0 && (!audio.Anchored || cursor.SSRC != audio.InboundSSRC || !haveHigh || cursor.Index > high || !received(cursor.Index)) {
		return bad("cursor outside the received audio")
	}
	seen := make(map[uint64]bool, len(move.Audio))
	for _, p := range move.Audio {
		switch {
		case !audio.Anchored || !haveHigh || p.SSRC != audio.InboundSSRC:
			return bad("audio on another SSRC")
		case p.Index > high:
			return bad("audio above the transport counters")
		case !received(p.Index):
			return bad("audio outside the receive window")
		case seen[p.Index]:
			return bad("duplicate audio")
		case cursor.Consumed > 0 && p.Index == cursor.Index:
			return bad("audio at the cursor")
		}
		seen[p.Index] = true
	}
	for _, age := range move.Recent {
		if age < 0 {
			return bad("window create in the future")
		}
	}
	if uint64(len(move.Recent)) > s.unit.agentState.V2.Model.Creates {
		return bad("more window creates than creates")
	}
	return nil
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
	if len(p.Payload) > opusPacketMTU {
		// It cannot fit one RTP packet; sending it would fail the call.
		m.oversize++
		s.mu.Unlock()
		return
	}
	m.playout.Push(time.Now(), scope.Generation, p)
	s.mu.Unlock()
	s.wakePacer()
}

// KeyframeRequest is pending until a complete keyframe arrives; the caller's
// next video packet sends it (modelVideoFeed).
func (k modelSink) KeyframeRequest(scope realtime.Scope) {
	k.s.mu.Lock()
	defer k.s.mu.Unlock()
	m := k.s.unit.agent.v2.model
	if scope != m.current {
		m.stale++
		return
	}
	m.video.request()
}

func (k modelSink) Event(scope realtime.Scope, ev realtime.Event) {
	s := k.s
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.unit.agent.v2.model
	switch {
	case scope != m.current:
		m.stale++
	case ev.Kind == realtime.EventWarning:
		m.warning = ev.Warning
		m.video.rejected = m.video.rejected || ev.Warning == realtime.WarningVideoRejected
	case ev.Kind == realtime.EventTranscript:
		m.transcript.Fragment(m.now(), scope.Generation, *ev.Transcript)
		m.historyRev++
	case ev.Kind == realtime.EventSpeechStarted:
		// Caller barge-in: the rest of a raw-framed reply must not play.
		m.playout.Flush()
	}
	// Failures arrive through Result.
}

// ModelBridgeStatus is private diagnostic metadata with internal codes only.
type ModelBridgeStatus struct {
	Adapter           string                   `json:"adapter"`
	Generation        uint64                   `json:"generation"`
	Epoch             uint64                   `json:"epoch"`
	Creates           uint64                   `json:"creates"`
	DurableGeneration uint64                   `json:"durable_generation"`
	Live              bool                     `json:"live"`
	Unavailable       string                   `json:"unavailable,omitempty"` // the failure class, once a stored checkpoint holds it
	StaleCallbacks    uint64                   `json:"stale_callbacks"`
	OversizedPackets  uint64                   `json:"oversized_packets"`
	Warning           string                   `json:"warning,omitempty"` // the last vendor warning or a caller video warning, as an internal code
	InputDrops        uint64                   `json:"input_drops"`
	Playout           realtime.PlayoutCounters `json:"playout"`
}

func (s *session) modelStatusLocked() *ModelBridgeStatus {
	m := s.modelHostLocked()
	if m == nil {
		return nil
	}
	status := &ModelBridgeStatus{Adapter: m.state.Adapter, Generation: m.state.Generation, Epoch: m.state.Epoch, Creates: m.state.Creates, Live: m.live != nil,
		StaleCallbacks: m.stale, OversizedPackets: m.oversize, Warning: m.warning, InputDrops: m.dropped, Playout: m.playout.Counters()}
	if d := s.unit.checkpoint.durableAgent.V2; d != nil && d.Model != nil {
		// Before the class is stored, a crash loses it, and the next owner
		// tries the model again.
		status.DurableGeneration, status.Unavailable = d.Model.Generation, d.Model.Unavailable
	}
	return status
}

// ErrNoModelBridge: the call's agent is not a model bridge, and never will be.
var ErrNoModelBridge = errors.New("mediaworker: not a model-bridge call")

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
		return ModelBridgeStatus{}, ErrNoModelBridge
	}
	return *status, nil
}

// ModelUnavailable is the failure class of a call whose model is gone for
// good, once a stored checkpoint holds it, or empty.
func (w *Worker) ModelUnavailable(_ context.Context, id string) (string, error) {
	status, err := w.ModelBridgeStatus(id)
	return status.Unavailable, err
}

var _ realtime.Sink = modelSink{}
