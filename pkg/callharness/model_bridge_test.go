package callharness

// ADR 0021 slice 1b gates: the realtime model bridge through the media worker,
// with a Pion caller, a relay, split checkpoints and the loopback fakes.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/componentcodec"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/opusws"
	"github.com/relaishq/relais/internal/realtime/opusws/opuswsfake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

const modelTestKey = "relais-test-key"

// modelGateStore is the relay topology's store with the gates' fault points:
// it records claimed sessions, can withhold lease renewals and can refuse
// checkpoint commits by their host envelope.
type modelGateStore struct {
	*sessionstore.Memory
	mu            sync.Mutex
	claimed       []string
	withholdRenew bool
	refuse        func(storedHost) bool
	refusals      int
	renewed       int
}

// storedHost is the part of the v2 host envelope the gates read: the actor's
// accepted Started and the model bridge state.
type storedHost struct {
	Started bool
	Model   *struct {
		Generation uint64 `json:"g"`
		Epoch      uint64 `json:"e"`
		Creates    uint64 `json:"c"`
	} `json:"model_bridge/v1"`
}

func (h storedHost) generation() uint64 {
	if h.Model == nil {
		return 0
	}
	return h.Model.Generation
}

var errGateWithheld = errors.New("model gate: withheld")

func (s *modelGateStore) Claim(ctx context.Context, id string, worker sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	lease, err := s.Memory.Claim(ctx, id, worker, ttl)
	if err == nil {
		s.mu.Lock()
		s.claimed = append(s.claimed, id)
		s.mu.Unlock()
	}
	return lease, err
}

func (s *modelGateStore) Renew(ctx context.Context, lease sessionstore.Lease, ttl time.Duration) (sessionstore.Lease, error) {
	s.mu.Lock()
	withhold := s.withholdRenew
	s.mu.Unlock()
	if withhold {
		return sessionstore.Lease{}, errGateWithheld
	}
	renewed, err := s.Memory.Renew(ctx, lease, ttl)
	if err == nil {
		s.mu.Lock()
		s.renewed++
		s.mu.Unlock()
	}
	return renewed, err
}

func decodeHost(transport []byte) (storedHost, error) {
	value, _, err := componentcodec.UnmarshalTransport(transport)
	if err != nil {
		return storedHost{}, err
	}
	var host storedHost
	if len(value.Host) > 0 {
		err = json.Unmarshal(value.Host, &host)
	}
	return host, err
}

func (s *modelGateStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, c sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	host, err := decodeHost(c.Components.Transport)
	if err != nil {
		return sessionstore.ComponentTuple{}, err
	}
	s.mu.Lock()
	refuse := s.refuse
	s.mu.Unlock()
	if refuse != nil && refuse(host) {
		s.mu.Lock()
		s.refusals++
		s.mu.Unlock()
		return sessionstore.ComponentTuple{}, errGateWithheld
	}
	return s.Memory.CommitComponents(ctx, lease, c)
}

func (s *modelGateStore) set(f func(*modelGateStore)) {
	s.mu.Lock()
	f(s)
	s.mu.Unlock()
}

// durableHost reads the newest call's stored checkpoint, as a vendor-side
// observer would: from the store, not from the worker.
func (s *modelGateStore) durableHost() storedHost {
	s.mu.Lock()
	var id string
	if len(s.claimed) > 0 {
		id = s.claimed[len(s.claimed)-1]
	}
	s.mu.Unlock()
	if id == "" {
		return storedHost{}
	}
	tuple, err := s.ReadComponents(context.Background(), id)
	if err != nil {
		return storedHost{}
	}
	host, _ := decodeHost(tuple.Components.Transport)
	return host
}

type modelRig struct {
	h     *Harness
	store *modelGateStore
}

func modelRegistration(adapter realtime.Adapter) legacy.Factory {
	return agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: adapter}})
}

func startModelRig(t *testing.T, adapter realtime.Adapter, workers int, budget mediaworker.ModelBridgeConfig) modelRig {
	t.Helper()
	store := &modelGateStore{Memory: sessionstore.NewMemory()}
	factory := modelRegistration(adapter)
	h, err := Start(Options{Relay: true, SplitCheckpoints: true, Workers: workers, SessionStore: store, Agent: func(string) mediaworker.AgentConfig {
		return mediaworker.AgentConfig{Factory: factory, Registrations: map[string]legacy.Factory{"model/v1": factory}, ModelBridge: budget}
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	return modelRig{h: h, store: store}
}

func gptAdapter(t *testing.T, url string) *gptlive.Adapter {
	t.Helper()
	endpoint, err := realtime.LoopbackTestEndpoint(url)
	require.NoError(t, err)
	a, err := gptlive.New(gptlive.Config{Endpoint: endpoint, Key: realtime.NewKey(modelTestKey), CloseTimeout: 2 * time.Second})
	require.NoError(t, err)
	return a
}

func opusAdapter(t *testing.T, url string) *opusws.Adapter {
	t.Helper()
	endpoint, err := realtime.LoopbackTestEndpoint(strings.Replace(url, "http://", "ws://", 1))
	require.NoError(t, err)
	a, err := opusws.New(opusws.Config{Endpoint: endpoint, Key: realtime.NewKey(modelTestKey), CloseTimeout: 2 * time.Second})
	require.NoError(t, err)
	return a
}

func (r modelRig) status(t *testing.T, call *Call) mediaworker.ModelBridgeStatus {
	t.Helper()
	id, err := call.sessionID()
	require.NoError(t, err)
	for _, w := range r.h.workers.list {
		if status, err := w.ModelBridgeStatus(id); err == nil {
			return status
		}
	}
	return mediaworker.ModelBridgeStatus{}
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	require.True(t, realtimetest.WaitFor(timeout, cond), what)
}

// roundTrip runs gate 1 on one call: the caller sends fixture C once the
// model is live; the model's fixture M must reach the caller exactly, and C
// must reach the model exactly.
func roundTrip(t *testing.T, r modelRig, received func() [][32]byte, c, m [][]byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call, err := r.h.Dial(ctx, CallOptions{})
	require.NoError(t, err)
	waitFor(t, 10*time.Second, "model session live", func() bool { return r.status(t, call).Live })
	require.NoError(t, call.SendAudioPayloads(ctx, c, 20*time.Millisecond))
	want := realtimetest.Hashes(c)
	waitFor(t, 5*time.Second, "fixture C at the model", func() bool { return len(received()) >= len(want) })
	require.Empty(t, realtimetest.CompareHashes(received(), want), "fixture C at the model")
	wantM := realtimetest.Hashes(m)
	waitFor(t, 10*time.Second, "fixture M at the caller", func() bool { return len(call.ReceivedAudio()) >= len(wantM) })
	time.Sleep(200 * time.Millisecond) // a duplicate or late extra would arrive by now
	require.Empty(t, realtimetest.CompareHashes(call.ReceivedAudio(), wantM), "fixture M at the caller")
	require.Equal(t, uint64(1), r.status(t, call).Generation)
}

// Gate 1: round trip through the worker against both fakes.
func TestModelBridgeGate1RoundTrip(t *testing.T) {
	c := realtimetest.FixtureC(25)
	t.Run("gptlive", func(t *testing.T) {
		m := realtimetest.FixtureM(20, realtimetest.TOC20ms)
		seqs := make([]uint16, len(m))
		for i := range seqs {
			seqs[i] = uint16(100 + i)
		}
		// The fake sends sequence 100, 102, 101: the reorder buffer must
		// restore M's order at the caller.
		seqs[1], seqs[2] = 102, 101
		wire := slices.Clone(m)
		wire[1], wire[2] = m[2], m[1]
		fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Output: wire, OutputSeqs: seqs})
		require.NoError(t, err)
		t.Cleanup(fake.Close)
		r := startModelRig(t, gptAdapter(t, fake.URL), 1, mediaworker.ModelBridgeConfig{})
		roundTrip(t, r, fake.Received, c, m)
		require.Len(t, fake.Creates(), 1)
	})
	t.Run("opusws", func(t *testing.T) {
		m := realtimetest.FixtureM(30, realtimetest.TOC10ms)
		fake := opuswsfake.New(opuswsfake.Options{Key: modelTestKey, Output: m, BurstPackets: 10, BurstInterval: 50 * time.Millisecond})
		t.Cleanup(fake.Close)
		r := startModelRig(t, opusAdapter(t, fake.URL), 1, mediaworker.ModelBridgeConfig{})
		roundTrip(t, r, fake.Received, c, m)
		require.Equal(t, 1, fake.Requests())
	})
}

func (s *modelGateStore) renewals() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewed
}

func (s *modelGateStore) refused() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refusals
}

// activationRun is one gate 5 run: the withheld step keeps vendor requests at
// zero; after release exactly one create arrives, and the generation the fake
// reads from the store at that moment equals the request's generation.
func activationRun(t *testing.T, withhold func(*modelGateStore), precondition func(*testing.T, modelRig, *Call)) {
	t.Helper()
	var r modelRig
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Generation: func() uint64 { return r.store.durableHost().generation() }})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r = startModelRig(t, gptAdapter(t, fake.URL), 1, mediaworker.ModelBridgeConfig{})
	r.store.set(withhold)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call, err := r.h.Dial(ctx, CallOptions{})
	require.NoError(t, err)
	time.Sleep(2500 * time.Millisecond) // two lease renewal intervals
	precondition(t, r, call)
	require.Zero(t, fake.Requests(), "no vendor request while withheld")
	r.store.set(func(s *modelGateStore) { s.withholdRenew, s.refuse = false, nil })
	waitFor(t, 10*time.Second, "one create after release", func() bool { return len(fake.Creates()) == 1 })
	time.Sleep(500 * time.Millisecond)
	require.Equal(t, 1, fake.Requests(), "exactly one vendor request")
	create := fake.Creates()[0]
	require.Equal(t, uint64(1), create.Generation, "the store held the request's generation when the create arrived")
	status := r.status(t, call)
	require.Equal(t, uint64(1), status.Generation)
	require.Equal(t, create.Generation, status.Generation)
	waitFor(t, 5*time.Second, "model session live", func() bool { return r.status(t, call).Live })
}

// Gate 5: durable activation, each step withheld in its own run.
func TestModelBridgeGate5DurableActivation(t *testing.T) {
	t.Run("renewal", func(t *testing.T) {
		activationRun(t, func(s *modelGateStore) { s.withholdRenew = true }, func(t *testing.T, r modelRig, call *Call) {
			require.True(t, r.store.durableHost().Started, "precondition: Started is durable; only the permit is missing")
			require.Zero(t, r.status(t, call).Generation, "no generation intent without a permit")
		})
	})
	t.Run("started-checkpoint", func(t *testing.T) {
		activationRun(t, func(s *modelGateStore) { s.refuse = func(h storedHost) bool { return h.Started } }, func(t *testing.T, r modelRig, call *Call) {
			require.Positive(t, r.store.renewals(), "precondition: renewals succeed, so the permit is granted")
			require.Positive(t, r.store.refused(), "precondition: a checkpoint containing Started was attempted")
			require.False(t, r.store.durableHost().Started)
			require.NotEmpty(t, r.store.claimedIDs(), "precondition: the handshake checkpoint path ran")
			// The handshake checkpoint is stored, so checkpoint readiness holds;
			// it must not stand in for a durable Started.
			require.Zero(t, r.status(t, call).Generation, "no generation intent before Started is durable")
		})
	})
	t.Run("generation-checkpoint", func(t *testing.T) {
		activationRun(t, func(s *modelGateStore) { s.refuse = func(h storedHost) bool { return h.generation() > 0 } }, func(t *testing.T, r modelRig, call *Call) {
			require.True(t, r.store.durableHost().Started, "precondition: Started is durable")
			require.Positive(t, r.store.refused(), "precondition: a checkpoint containing the generation was attempted and refused")
			require.Equal(t, uint64(1), r.status(t, call).Generation, "precondition: the generation intent exists")
			require.Zero(t, r.store.durableHost().generation())
		})
	})
}

func (s *modelGateStore) claimedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.claimed)
}

// A failed handshake never reaches the vendor: the caller's offer is answered,
// but no DTLS handshake follows.
func TestModelBridgeGate5FailedHandshake(t *testing.T) {
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r := startModelRig(t, gptAdapter(t, fake.URL), 1, mediaworker.ModelBridgeConfig{})
	_, _, err = r.h.workers.list[0].CreateSession(context.Background(), modelTestOffer(t, true, false))
	require.NoError(t, err)
	time.Sleep(2500 * time.Millisecond)
	require.Positive(t, r.store.renewals(), "precondition: the session holds a renewed lease")
	require.Zero(t, fake.Requests())
}

// Slice 1 keeps one tenure per call: after a planned move the target never
// starts a model session (cross-epoch replacement is slice 2), and the
// activation never runs from Resumed.
func TestModelBridgeGate5NoActivationAfterMove(t *testing.T) {
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r := startModelRig(t, gptAdapter(t, fake.URL), 2, mediaworker.ModelBridgeConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call, err := r.h.Dial(ctx, CallOptions{Worker: 0})
	require.NoError(t, err)
	waitFor(t, 10*time.Second, "model session live", func() bool { return r.status(t, call).Live })
	require.NoError(t, call.Handover(HandoverOptions{To: 1}))
	id, err := call.sessionID()
	require.NoError(t, err)
	waitFor(t, 5*time.Second, "the target adopted the call", func() bool { _, err := r.h.workers.list[1].ModelBridgeStatus(id); return err == nil })
	time.Sleep(2500 * time.Millisecond)
	require.Equal(t, 1, fake.Requests(), "the target made no vendor request")
	status, err := r.h.workers.list[1].ModelBridgeStatus(id)
	require.NoError(t, err)
	require.False(t, status.Live)
	require.Equal(t, uint64(1), status.Generation, "the restored state keeps its spend counters")
	waitFor(t, 5*time.Second, "the source closed its model session", func() bool { return fake.CloseRequests() == 1 })
}

// Gate 7: a model-bridge worker refuses a video-only offer and an offer whose
// audio is not Opus before any model work.
func TestModelBridgeGate7OpusAdmission(t *testing.T) {
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r := startModelRig(t, gptAdapter(t, fake.URL), 1, mediaworker.ModelBridgeConfig{})
	w := r.h.workers.list[0]
	_, _, err = w.CreateSession(context.Background(), modelTestOffer(t, false, true))
	require.ErrorIs(t, err, mediaworker.ErrUnsupportedOffer, "video-only offer")
	_, _, err = w.CreateSession(context.Background(), modelPCMUOffer(t))
	require.ErrorIs(t, err, mediaworker.ErrUnsupportedOffer, "PCMU audio and VP8 video")
	time.Sleep(1500 * time.Millisecond)
	require.Zero(t, fake.Requests())
	require.Zero(t, w.SessionCount())
}

// modelOffer is a gathered offer from a Pion peer that never connects.
func modelOffer(t *testing.T, audio *webrtc.RTPCodecParameters, video bool) string {
	t.Helper()
	m := &webrtc.MediaEngine{}
	if audio != nil {
		require.NoError(t, m.RegisterCodec(*audio, webrtc.RTPCodecTypeAudio))
	}
	if video {
		require.NoError(t, m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, PayloadType: 96}, webrtc.RTPCodecTypeVideo))
	}
	se := webrtc.SettingEngine{}
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	if audio != nil {
		_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv})
		require.NoError(t, err)
	}
	if video {
		_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv})
		require.NoError(t, err)
	}
	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	gathered := webrtc.GatheringCompletePromise(pc)
	require.NoError(t, pc.SetLocalDescription(offer))
	<-gathered
	return pc.LocalDescription().SDP
}

func modelTestOffer(t *testing.T, audio, video bool) string {
	var opus *webrtc.RTPCodecParameters
	if audio {
		opus = &webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, PayloadType: 111}
	}
	return modelOffer(t, opus, video)
}

func modelPCMUOffer(t *testing.T) string {
	return modelOffer(t, &webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000}, PayloadType: 0}, true)
}

// openRecorder remembers every Open's scope and sink, so a test can replay a
// late callback from a generation that has ended.
type openRecorder struct {
	realtime.Adapter
	mu    sync.Mutex
	opens []recordedOpen
}

type recordedOpen struct {
	scope realtime.Scope
	sink  realtime.Sink
}

func (a *openRecorder) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	a.mu.Lock()
	a.opens = append(a.opens, recordedOpen{req.Scope, sink})
	a.mu.Unlock()
	return a.Adapter.Open(ctx, req, sink)
}

func (a *openRecorder) recorded() []recordedOpen {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.opens)
}

// Gate 6: a model connection lost inside one tenure is retried as one new
// generation in the same epoch, durable before its create; a late callback
// from the old generation never reaches the caller; a spent budget ends in
// model_unavailable while the caller stays connected.
func TestModelBridgeGate6SameTenureRetry(t *testing.T) {
	var (
		r      modelRig
		mu     sync.Mutex
		epochs []uint64
	)
	// Each model session speaks for about a second, then its connection drops.
	m := realtimetest.FixtureM(50, realtimetest.TOC20ms)
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Output: m, OutputInterval: 20 * time.Millisecond, Fault: gptlivefake.FaultDropAfterOutput, Generation: func() uint64 {
		h := r.store.durableHost()
		mu.Lock()
		if h.Model != nil {
			epochs = append(epochs, h.Model.Epoch)
		}
		mu.Unlock()
		return h.generation()
	}})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	adapter := &openRecorder{Adapter: gptAdapter(t, fake.URL)}
	r = startModelRig(t, adapter, 1, mediaworker.ModelBridgeConfig{CreatesPerWindow: 3, Backoff: []time.Duration{300 * time.Millisecond}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call, err := r.h.Dial(ctx, CallOptions{})
	require.NoError(t, err)

	waitFor(t, 15*time.Second, "generation 2 live after the first connection loss", func() bool {
		s := r.status(t, call)
		return s.Generation == 2 && s.Live
	})
	opens := adapter.recorded()
	require.Len(t, opens, 2)
	old := opens[0]
	require.Equal(t, uint64(1), old.scope.Generation)
	require.Equal(t, old.scope.Epoch, opens[1].scope.Epoch, "same tenure, same epoch")
	stale := realtimetest.FixtureM(1, realtimetest.TOC10ms)[0] // 10 ms framing: never part of M
	before := r.status(t, call).StaleCallbacks
	old.sink.Audio(old.scope, realtime.Packet{Payload: stale}) // untimed: it would play at once
	time.Sleep(500 * time.Millisecond)
	staleHash := realtimetest.Hashes([][]byte{stale})[0]
	require.False(t, slices.Contains(call.ReceivedAudio(), staleHash), "the old generation's packet never reached the caller")
	require.Equal(t, before+1, r.status(t, call).StaleCallbacks)

	waitFor(t, 20*time.Second, "model_unavailable after the window budget", func() bool { return r.status(t, call).Unavailable != "" })
	time.Sleep(time.Second)
	status := r.status(t, call)
	require.Equal(t, "spend_budget", status.Unavailable)
	require.Equal(t, uint64(3), status.Creates)
	require.Equal(t, 3, fake.Requests(), "no create beyond the budget")
	var generations []uint64
	for _, c := range fake.Creates() {
		generations = append(generations, c.Generation)
	}
	require.Equal(t, []uint64{1, 2, 3}, generations, "each create's generation was durable when it arrived")
	mu.Lock()
	require.Equal(t, []uint64{old.scope.Epoch, old.scope.Epoch, old.scope.Epoch}, epochs, "durable epoch at each create")
	mu.Unlock()
	require.False(t, slices.Contains(call.ReceivedAudio(), staleHash))
	require.Equal(t, webrtc.PeerConnectionStateConnected, call.pc.ConnectionState(), "the caller stays connected")
	require.Equal(t, 1, r.h.workers.list[0].SessionCount())
}
