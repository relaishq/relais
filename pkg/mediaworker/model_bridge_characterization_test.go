package mediaworker

// Characterization tests for ADR 0021 slice 1b. They pin the behavior the
// model bridge's activation path builds on, before that path changes any
// control flow: the handshake checkpoint, checkpoint readiness, the
// lost-reply readoption path, v2 registration checks and the agent pacer.

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/componentcodec"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// hostRecordingStore records the v2 host envelope of every component commit
// and can refuse commits whose envelope matches refuse.
type hostRecordingStore struct {
	*sessionstore.Memory
	mu     sync.Mutex
	hosts  []v2Envelope
	refuse func(v2Envelope) bool
}

var errWithheldCommit = errors.New("test: component commit withheld")

func (s *hostRecordingStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, c sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	value, _, err := componentcodec.UnmarshalTransport(c.Components.Transport)
	if err != nil {
		return sessionstore.ComponentTuple{}, err
	}
	var host v2Envelope
	if len(value.Host) > 0 {
		if err := json.Unmarshal(value.Host, &host); err != nil {
			return sessionstore.ComponentTuple{}, err
		}
	}
	s.mu.Lock()
	refuse := s.refuse
	s.mu.Unlock()
	if refuse != nil && refuse(host) {
		return sessionstore.ComponentTuple{}, errWithheldCommit
	}
	tuple, err := s.Memory.CommitComponents(ctx, lease, c)
	if err == nil {
		s.mu.Lock()
		s.hosts = append(s.hosts, host)
		s.mu.Unlock()
	}
	return tuple, err
}

func (s *hostRecordingStore) committed() []v2Envelope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]v2Envelope(nil), s.hosts...)
}

func (s *hostRecordingStore) setRefuse(f func(v2Envelope) bool) {
	s.mu.Lock()
	s.refuse = f
	s.mu.Unlock()
}

type characterizationAgent struct {
	mu      sync.Mutex
	resumed int
}

func (a *characterizationAgent) Handle(_ context.Context, e agent.Event) (agent.Effects, error) {
	if e.Kind == agent.Resumed {
		a.mu.Lock()
		a.resumed++
		a.mu.Unlock()
	}
	return agent.Effects{}, nil
}
func (a *characterizationAgent) Save(context.Context) (agent.State, error) {
	return agent.State{Version: 1}, nil
}
func (a *characterizationAgent) Restore(context.Context, agent.State) error { return nil }

func splitV2Workers(t *testing.T, store *hostRecordingStore, factory legacy.Factory, count int) []*Worker {
	t.Helper()
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	var workers []*Worker
	for range count {
		w, err := New(Config{Name: "worker", SplitCheckpoints: true, Agent: AgentConfig{Factory: factory, Registrations: map[string]legacy.Factory{"characterize/v1": factory}}, Relay: &RelayConfig{Owners: store, Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr()}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		require.NoError(t, r.RegisterOwner(w.OwnerID(), w.LocalAddr()))
		workers = append(workers, w)
	}
	return workers
}

func characterizationFactory(a *characterizationAgent) legacy.Factory {
	return agenthost.Factory(agenthost.Registration{Name: "characterize/v1", Factory: func(agent.FactoryArgs) agent.Agent { return a }})
}

// The first durable checkpoint of a new v2 call is the handshake checkpoint.
// It is written before the actor accepts Started, so it never contains it.
// A later checkpoint contains the accepted Started.
func TestCharacterizeHandshakeCheckpointPrecedesStarted(t *testing.T) {
	store := &hostRecordingStore{Memory: sessionstore.NewMemory()}
	w := splitV2Workers(t, store, characterizationFactory(&characterizationAgent{}), 1)[0]
	call, _ := dialDTLSCaller(t, w)
	s := w.session(call.id)
	// The store records a commit before the worker acknowledges it, so wait
	// for both observations.
	require.Eventually(t, func() bool {
		hosts := store.committed()
		s.mu.Lock()
		durable := s.unit.checkpoint.durableAgent.V2
		s.mu.Unlock()
		return len(hosts) > 0 && hosts[len(hosts)-1].Started && durable != nil && durable.Started
	}, 5*time.Second, 5*time.Millisecond)
	hosts := store.committed()
	require.False(t, hosts[0].Started, "the handshake checkpoint precedes the accepted Started")
}

// Checkpoint readiness reports only that some checkpoint is durable: it is
// true while every checkpoint that contains Started is refused.
func TestCharacterizeCheckpointReadinessIsAnyCheckpoint(t *testing.T) {
	store := &hostRecordingStore{Memory: sessionstore.NewMemory()}
	store.setRefuse(func(h v2Envelope) bool { return h.Started })
	w := splitV2Workers(t, store, characterizationFactory(&characterizationAgent{}), 1)[0]
	call, _ := dialDTLSCaller(t, w)
	s := w.session(call.id)
	require.Eventually(t, func() bool { return checkpointKnown(s) }, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.unit.agent.latest.V2.Started
	}, 5*time.Second, 5*time.Millisecond, "the actor accepted Started")
	time.Sleep(400 * time.Millisecond) // several snapshot intervals (100 ms default)
	s.mu.Lock()
	durableStarted := s.unit.checkpoint.durableAgent.V2.Started
	s.mu.Unlock()
	require.True(t, checkpointKnown(s))
	require.False(t, durableStarted, "readiness does not prove that Started is durable")
	store.setRefuse(nil)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.unit.checkpoint.durableAgent.V2.Started
	}, 5*time.Second, 5*time.Millisecond)
}

// A retried adoption for the same session, worker and epoch acknowledges the
// existing tenure (handover.go, lost reply): no second restore and no second
// Resumed event.
func TestCharacterizeLostReplyReadoption(t *testing.T) {
	store := &hostRecordingStore{Memory: sessionstore.NewMemory()}
	source := &characterizationAgent{}
	target := &characterizationAgent{}
	sourceWorker := splitV2Workers(t, store, characterizationFactory(source), 1)[0]
	targetWorker := splitV2Workers(t, store, characterizationFactory(target), 1)[0]
	call, _ := dialDTLSCaller(t, sourceWorker)
	s := sourceWorker.session(call.id)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.unit.checkpoint.durableAgent.V2 != nil && s.unit.checkpoint.durableAgent.V2.Started
	}, 5*time.Second, 5*time.Millisecond)
	state, err := sourceWorker.ExportSession(call.id)
	require.NoError(t, err)
	lease, err := store.Get(context.Background(), call.id)
	require.NoError(t, err)
	lease, err = store.Transfer(context.Background(), lease, targetWorker.OwnerID(), time.Minute)
	require.NoError(t, err)
	id, err := targetWorker.ResumeSession(state, ResumeOptions{Lease: lease})
	require.NoError(t, err)
	require.Equal(t, call.id, id)
	require.Eventually(t, func() bool { target.mu.Lock(); defer target.mu.Unlock(); return target.resumed == 1 }, 5*time.Second, 5*time.Millisecond)
	again, err := targetWorker.ResumeSession(state, ResumeOptions{Lease: lease})
	require.NoError(t, err, "a lost reply's retry acknowledges the adopted tenure")
	require.Equal(t, call.id, again)
	time.Sleep(50 * time.Millisecond)
	target.mu.Lock()
	defer target.mu.Unlock()
	require.Equal(t, 1, target.resumed, "the retry delivers no second Resumed")
	require.Equal(t, 1, targetWorker.SessionCount())
}

// The Python bridge's split-checkpoint requirement is checked per session, not
// at worker startup: New accepts the registration and the call fails.
func TestCharacterizeV2RegistrationChecks(t *testing.T) {
	bridge := agenthost.Factory(agenthost.Registration{Name: "bridge", Factory: func(agent.FactoryArgs) agent.Agent { return &characterizationAgent{} }, Bounds: agenthost.Bounds{MaxPendingBytes: v2HostMetadataBytes}})
	w, err := New(Config{Agent: AgentConfig{Factory: bridge}})
	require.NoError(t, err, "startup does not check the bridge's split requirement")
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	_, _, err = w.CreateSession(context.Background(), testOffer(testOfferAttrs{}))
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
	require.ErrorContains(t, err, "bridge requires split checkpoints")

	for _, name := range []string{"", "echo", "demo"} {
		f := agenthost.Factory(agenthost.Registration{Name: name, Factory: func(agent.FactoryArgs) agent.Agent { return &characterizationAgent{} }})
		w, err := New(Config{Agent: AgentConfig{Factory: f}})
		require.NoError(t, err)
		_, _, err = w.CreateSession(context.Background(), testOffer(testOfferAttrs{}))
		require.ErrorIs(t, err, agent.ErrIncompatibleAgent, "name %q", name)
		require.NoError(t, w.Close())
	}
}

// The v2 pacer sends nothing while the actor is paused or the session is
// fenced, and each send stores the agent state it is given as the published
// pair: a stale copy would replace newer host state.
func TestCharacterizeAgentPacerGatesAndCarriedState(t *testing.T) {
	rig := catchUpPlaybackRig(t, false, 3)
	s := rig.s
	s.mu.Lock()
	s.unit.agent.paused = true
	s.mu.Unlock()
	delay, err := s.paceOne()
	require.NoError(t, err)
	require.Equal(t, time.Hour, delay)
	require.Zero(t, s.state.Audio.Packets)
	s.mu.Lock()
	s.unit.agent.paused = false
	s.mu.Unlock()
	s.fenced.Store(true)
	delay, err = s.paceOne()
	require.NoError(t, err)
	require.Equal(t, time.Hour, delay)
	require.Zero(t, s.state.Audio.Packets)
	s.fenced.Store(false)

	_, err = s.paceOne()
	require.NoError(t, err)
	require.EqualValues(t, 1, s.state.Audio.Packets)

	s.mu.Lock()
	defer s.mu.Unlock()
	stale := cloneAgentState(s.unit.agentState)
	s.unit.agentState.V2.TimerGeneration = 7
	require.NoError(t, s.sendAgentAudioLocked(rtp.Header{Version: 2, PayloadType: s.state.Audio.PayloadType, SSRC: s.state.Audio.SSRC}, nil, stale))
	require.Zero(t, s.unit.agentState.V2.TimerGeneration, "a send publishes the state it carries")
}

type declaredModelAdapter struct{ caps realtime.Capabilities }

func (declaredModelAdapter) Name() string                          { return "declared/v1" }
func (a declaredModelAdapter) Capabilities() realtime.Capabilities { return a.caps }
func (declaredModelAdapter) Open(context.Context, realtime.OpenRequest, realtime.Sink) (realtime.Session, error) {
	return nil, errors.New("test: not opened")
}

// Gate 10 at the worker boundary the harness uses: New refuses a model
// bridge without split checkpoints, without a relay, or declaring PCM.
func TestModelBridgeWorkerStartupRefusals(t *testing.T) {
	opus := realtime.AudioFormat{Encoding: realtime.EncodingOpus, Framing: realtime.FramingRTP, Channels: 2}
	caps := realtime.Capabilities{Input: opus, Output: opus, Commands: []realtime.CommandKind{realtime.CommandClose}}
	config := func(caps realtime.Capabilities, split bool) Config {
		f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: declaredModelAdapter{caps}}})
		store := sessionstore.NewMemory()
		return Config{SplitCheckpoints: split, Agent: AgentConfig{Factory: f, Registrations: map[string]legacy.Factory{"model/v1": f}},
			Relay: &RelayConfig{Owners: store, Addr: netip.MustParseAddrPort("127.0.0.1:9"), PublicAddr: netip.MustParseAddrPort("127.0.0.1:9")}}
	}
	_, err := New(config(caps, false))
	require.ErrorContains(t, err, "requires split checkpoints")
	noRelay := config(caps, true)
	noRelay.Relay = nil
	_, err = New(noRelay)
	require.ErrorContains(t, err, "requires a relay")
	pcm := caps
	pcm.Output.Encoding = "pcm16"
	_, err = New(config(pcm, true))
	var failure *realtime.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, realtime.ReasonCodecUnsupported, failure.Reason)
	w, err := New(config(caps, true))
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

// Characterization (ADR 0021 slice 2a, before the close path changes):
// endModelScope ends only the current scope. A stale scope changes nothing;
// the current one clears the live session, drops buffered model audio and
// revokes the permit.
func TestModelBridgeEndScopeCharacterization(t *testing.T) {
	adapter := newScriptAdapter(opusModelCaps())
	_, s := startModelWorker(t, adapter, ModelBridgeConfig{})
	open := adapter.next(t)
	t.Cleanup(open.session.Close)
	scope := open.req.Scope
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.unit.agent.v2.model.live != nil
	}, 5*time.Second, 5*time.Millisecond)
	// A 3 s raw burst: the pacer sends a few packets, the rest stay buffered.
	for _, p := range realtimetest.FixtureM(150, realtimetest.TOC20ms) {
		open.sink.Audio(scope, realtime.Packet{Payload: p})
	}
	s.mu.Lock()
	m := s.unit.agent.v2.model
	buffered, seq := m.playout.Buffered(), m.grantSeq
	s.mu.Unlock()
	require.Greater(t, buffered, 2*time.Second)

	type view struct {
		current  realtime.Scope
		live     bool
		buffered time.Duration
		grantSeq uint64
		permit   bool
	}
	read := func() view {
		s.mu.Lock()
		defer s.mu.Unlock()
		return view{m.current, m.live != nil, m.playout.Buffered(), m.grantSeq, !m.permit.deadline.IsZero()}
	}
	stale := scope
	stale.Generation++
	s.endModelScope(stale)
	v := read()
	require.Equal(t, scope, v.current, "a stale scope changes nothing")
	require.True(t, v.live)
	require.Positive(t, v.buffered)
	require.Equal(t, seq, v.grantSeq)

	s.endModelScope(scope)
	require.Equal(t, view{grantSeq: seq + 1}, read(), "no scope, no live session, nothing buffered, permit revoked")
}
