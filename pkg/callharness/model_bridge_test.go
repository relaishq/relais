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
	agent "github.com/relaishq/relais/pkg/agent/v2"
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
	// holdRenew, when set, holds the next renewal in flight until it is
	// closed; heldRenew is closed when one is held. The held renewal then
	// runs as a delayed reply, past the worker's own request timeout, and
	// reports its result on heldResult.
	holdRenew  chan struct{}
	heldRenew  chan struct{}
	heldResult chan error
}

// storedHost is the part of the v2 host envelope the gates read: the actor's
// accepted Started and the model bridge state.
type storedHost struct {
	Started bool
	Model   *struct {
		Generation uint64 `json:"g"`
		Epoch      uint64 `json:"e"`
		Creates    uint64 `json:"c"`

		Unavailable string `json:"u"`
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
	withhold, hold, held, result := s.withholdRenew, s.holdRenew, s.heldRenew, s.heldResult
	if hold != nil {
		s.holdRenew = nil
	}
	s.mu.Unlock()
	if hold == nil && withhold {
		return sessionstore.Lease{}, errGateWithheld
	}
	if hold != nil {
		close(held)
		<-hold // every test releases its hold on cleanup
		renewed, err := s.Memory.Renew(context.WithoutCancel(ctx), lease, ttl)
		result <- err
		return renewed, err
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

type modelRigConfig struct {
	workers int
	budget  mediaworker.ModelBridgeConfig
	renew   time.Duration // lease renewal interval; zero keeps one second
	actor   agent.Factory // the registration's actor; nil is ModelBridgeFactory
	bounds  agenthost.Bounds
	video   bool // callers' offers can answer H.264: the bridge is the default agent
	dialOut []int
}

func startModelRig(t *testing.T, adapter realtime.Adapter, cfg modelRigConfig) modelRig {
	t.Helper()
	store := &modelGateStore{Memory: sessionstore.NewMemory()}
	actor := cfg.actor
	if actor == nil {
		actor = agenthost.ModelBridgeFactory
	}
	factory := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: actor, Bounds: cfg.bounds, Model: &agenthost.ModelBridge{Adapter: adapter}})
	h, err := Start(Options{Relay: true, SplitCheckpoints: true, Workers: max(cfg.workers, 1), SessionStore: store, LeaseRenewInterval: cfg.renew, DialOutWorkers: cfg.dialOut, Agent: func(string) mediaworker.AgentConfig {
		if cfg.video {
			return mediaworker.AgentConfig{Default: "model/v1", Registrations: map[string]legacy.Factory{"model/v1": factory}, ModelBridge: cfg.budget}
		}
		return mediaworker.AgentConfig{Factory: factory, Registrations: map[string]legacy.Factory{"model/v1": factory}, ModelBridge: cfg.budget}
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	return modelRig{h: h, store: store}
}

func gptAdapter(t *testing.T, url string, options ...func(*gptlive.Config)) *gptlive.Adapter {
	t.Helper()
	endpoint, err := realtime.LoopbackTestEndpoint(url)
	require.NoError(t, err)
	cfg := gptlive.Config{Endpoint: endpoint, Key: realtime.NewKey(modelTestKey), CloseTimeout: 2 * time.Second}
	for _, option := range options {
		option(&cfg)
	}
	a, err := gptlive.New(cfg)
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

func (r modelRig) dial(t *testing.T, ctx context.Context, worker int) *Call {
	t.Helper()
	call, err := r.h.Dial(ctx, CallOptions{Worker: worker, RecordAudioHashes: true})
	require.NoError(t, err)
	return call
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
	call := r.dial(t, ctx, 0)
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
		r := startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{})
		roundTrip(t, r, fake.Received, c, m)
		require.Len(t, fake.Creates(), 1)
	})
	t.Run("opusws", func(t *testing.T) {
		m := realtimetest.FixtureM(30, realtimetest.TOC10ms)
		fake := opuswsfake.New(opuswsfake.Options{Key: modelTestKey, Output: m, BurstPackets: 10, BurstInterval: 50 * time.Millisecond})
		t.Cleanup(fake.Close)
		r := startModelRig(t, opusAdapter(t, fake.URL), modelRigConfig{})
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
	r = startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{})
	r.store.set(withhold)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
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
	r := startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{})
	_, _, err = r.h.workers.list[0].CreateSession(context.Background(), modelTestOffer(t, true, false))
	require.NoError(t, err)
	time.Sleep(2500 * time.Millisecond)
	require.Positive(t, r.store.renewals(), "precondition: the session holds a renewed lease")
	require.Zero(t, fake.Requests())
}

// After a planned move the target starts exactly one new generation in its
// own epoch, through the normal activation path (never from Resumed), and
// the source closes its model session. Slice 1 pinned the opposite (the
// target made no vendor request); ADR 0021 slice 2 requires the new
// generation.
func TestModelBridgeGate5ActivationAfterMove(t *testing.T) {
	var r modelRig
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Generation: func() uint64 { return r.store.durableHost().generation() }})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r = startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{workers: 2})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	waitFor(t, 10*time.Second, "model session live", func() bool { return r.status(t, call).Live })
	require.NoError(t, call.Handover(HandoverOptions{To: 1}))
	id, err := call.sessionID()
	require.NoError(t, err)
	waitFor(t, 10*time.Second, "the target's model session live", func() bool {
		status, err := r.h.workers.list[1].ModelBridgeStatus(id)
		return err == nil && status.Live
	})
	time.Sleep(1500 * time.Millisecond)
	require.Equal(t, 2, fake.Requests(), "the target made exactly one vendor request")
	require.Equal(t, uint64(2), fake.Creates()[1].Generation, "the store held the new generation at the create")
	status, err := r.h.workers.list[1].ModelBridgeStatus(id)
	require.NoError(t, err)
	require.Equal(t, uint64(2), status.Generation)
	require.Equal(t, uint64(2), status.Creates, "the restored spend counters count both creates")
	require.Greater(t, status.Epoch, uint64(1))
	waitFor(t, 5*time.Second, "the source closed its model session", func() bool { return fake.CloseRequests() == 1 })
}

// Gate 7: a model-bridge worker refuses a video-only offer and an offer whose
// audio is not Opus before any model work.
func TestModelBridgeGate7OpusAdmission(t *testing.T) {
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r := startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{})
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

// createLog records, at the moment each create reaches the fake, the store's
// durable model state and the time.
type createLog struct {
	mu     sync.Mutex
	r      *modelRig
	times  []time.Time
	gens   []uint64
	epochs []uint64
}

func (l *createLog) generation() uint64 {
	h := l.r.store.durableHost()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.times = append(l.times, time.Now())
	l.gens = append(l.gens, h.generation())
	if h.Model != nil {
		l.epochs = append(l.epochs, h.Model.Epoch)
	}
	return h.generation()
}

func (l *createLog) snapshot() ([]time.Time, []uint64, []uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.times), slices.Clone(l.gens), slices.Clone(l.epochs)
}

// heldOpen holds the first Open before the wrapped adapter runs, so a test
// can let the permit lapse or place the export fence while the host is
// already committed to opening.
type heldOpen struct {
	realtime.Adapter
	once    sync.Once
	entered chan context.Context // buffered: the send never waits for the test
	release chan struct{}
}

func (a *heldOpen) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	a.once.Do(func() {
		a.entered <- ctx
		<-a.release
	})
	return a.Adapter.Open(ctx, req, sink)
}

// Gate 5: the permit is rechecked at create time. Open is held after the
// host decided to open; the permit then lapses, or the export fence is
// placed. The open context ends and no create is sent.
func TestModelBridgeGate5PermitRecheckedAtCreate(t *testing.T) {
	run := func(t *testing.T, lapse func(r modelRig, call *Call, openCtx context.Context)) (*gptlivefake.Server, modelRig, *Call) {
		fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey})
		require.NoError(t, err)
		t.Cleanup(fake.Close)
		held := &heldOpen{Adapter: gptAdapter(t, fake.URL), entered: make(chan context.Context, 1), release: make(chan struct{})}
		r := startModelRig(t, held, modelRigConfig{})
		var released sync.Once
		release := func() { released.Do(func() { close(held.release) }) }
		t.Cleanup(release) // before the harness closes on a failure
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		call := r.dial(t, ctx, 0)
		var openCtx context.Context
		select {
		case openCtx = <-held.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the host never opened")
		}
		lapse(r, call, openCtx)
		// Still inside Open, before the adapter runs: the context has ended.
		require.Error(t, openCtx.Err(), "the open context ended with the permit")
		release()
		time.Sleep(1500 * time.Millisecond)
		require.Zero(t, fake.Requests(), "no create after the permit lapsed")
		return fake, r, call
	}
	t.Run("permit-expired", func(t *testing.T) {
		fake, r, call := run(t, func(r modelRig, _ *Call, openCtx context.Context) {
			r.store.set(func(s *modelGateStore) { s.withholdRenew = true })
			// A failed renewal revokes the permit at once, well inside the
			// 5 s cap of the last successful one.
			waitFor(t, 2500*time.Millisecond, "the failed renewal ended the open", func() bool { return openCtx.Err() != nil })
			time.Sleep(4 * time.Second) // past any permit: 5 s cap from the last renewal start
		})
		// Nothing was sent for generation 1, so the next permit opens it.
		r.store.set(func(s *modelGateStore) { s.withholdRenew = false })
		waitFor(t, 10*time.Second, "one create after renewals resume", func() bool { return fake.Requests() == 1 })
		require.Equal(t, uint64(1), r.status(t, call).Generation)
	})
	t.Run("export-fence", func(t *testing.T) {
		run(t, func(r modelRig, call *Call, _ context.Context) {
			id, err := call.sessionID()
			require.NoError(t, err)
			_, err = r.h.workers.list[0].ExportSession(id)
			require.NoError(t, err)
		})
	})
}

// startRefusingAgent's Save after Started exceeds the state limit, so the
// host's own snapshot admission refuses Started. The refusal path records a
// capacity refusal and a checkpoint whose Started is true, although the
// actor rolled back: that Started was never accepted.
type startRefusingAgent struct {
	mu  sync.Mutex
	big bool
}

func (a *startRefusingAgent) Handle(_ context.Context, e agent.Event) (agent.Effects, error) {
	if e.Kind == agent.Started {
		a.mu.Lock()
		a.big = true
		a.mu.Unlock()
	}
	return agent.Effects{}, nil
}

func (a *startRefusingAgent) Save(context.Context) (agent.State, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.big {
		return agent.State{Version: 1, Bytes: make([]byte, 8<<10)}, nil
	}
	return agent.State{Version: 1}, nil
}

func (a *startRefusingAgent) Restore(context.Context, agent.State) error {
	a.mu.Lock()
	a.big = false
	a.mu.Unlock()
	return nil
}

// Gate 5: a Started refused by local snapshot admission never authorizes
// activation, although a durable checkpoint then says Started; nor does it
// after a planned move, whose target restores that checkpoint.
func TestModelBridgeGate5LocalAdmissionRefusal(t *testing.T) {
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r := startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{workers: 2, actor: func(agent.FactoryArgs) agent.Agent { return &startRefusingAgent{} }})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	waitFor(t, 5*time.Second, "precondition: the refusal checkpoint is durable", func() bool { return r.store.durableHost().Started })
	time.Sleep(2500 * time.Millisecond)
	require.Positive(t, r.store.renewals(), "precondition: the permit is granted")
	require.Zero(t, r.status(t, call).Generation, "no generation intent from a refused Started")
	require.Zero(t, fake.Requests())

	require.NoError(t, call.Handover(HandoverOptions{To: 1}))
	id, err := call.sessionID()
	require.NoError(t, err)
	renewals := r.store.renewals()
	time.Sleep(2500 * time.Millisecond)
	require.Greater(t, r.store.renewals(), renewals, "precondition: the target's permit is granted")
	status, err := r.h.workers.list[1].ModelBridgeStatus(id)
	require.NoError(t, err)
	require.Zero(t, status.Generation, "no generation intent on the target either")
	require.Zero(t, fake.Requests())
}

// Gate 6: a model connection lost inside one tenure is retried, after the
// backoff, as one new generation in the same epoch, durable before its
// create. While generation 2 is held open, a callback from generation 1
// never reaches the caller and one from generation 2 does. A spent budget
// ends in model_unavailable while the caller stays connected.
func TestModelBridgeGate6SameTenureRetry(t *testing.T) {
	const backoff = time.Second
	var (
		r       modelRig
		mu      sync.Mutex
		closed1 time.Time
		holdG2  = make(chan struct{})
	)
	log := &createLog{r: &r}
	// Generation 2 speaks its own packet, never part of M; the old
	// generation's packet is injected later through its stale scope.
	all := realtimetest.FixtureM(7, realtimetest.TOC20ms)
	m, staleMark, currentMark := all[:5], all[5], all[6]
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Fault: gptlivefake.FaultDropAfterOutput, Generation: log.generation,
		OutputFor: func(create int) [][]byte {
			if create == 2 {
				return [][]byte{currentMark}
			}
			return m
		},
		BeforeDrop: func(create int) {
			if create == 2 {
				<-holdG2
			}
		},
		AfterDrop: func(create int) {
			if create == 1 {
				mu.Lock()
				closed1 = time.Now() // the backoff starts at the actual close
				mu.Unlock()
			}
		}})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	adapter := &openRecorder{Adapter: gptAdapter(t, fake.URL)}
	r = startModelRig(t, adapter, modelRigConfig{renew: 100 * time.Millisecond, budget: mediaworker.ModelBridgeConfig{CreatesPerWindow: 3, Backoff: []time.Duration{backoff}}})
	var g2Released sync.Once
	releaseG2 := func() { g2Released.Do(func() { close(holdG2) }) }
	t.Cleanup(releaseG2) // before the harness and the fake close
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)

	currentHash, staleHash := realtimetest.Hashes([][]byte{currentMark})[0], realtimetest.Hashes([][]byte{staleMark})[0]
	waitFor(t, 15*time.Second, "generation 2's own packet reached the caller over RTP", func() bool {
		return slices.Contains(call.ReceivedAudio(), currentHash)
	})
	status := r.status(t, call)
	require.Equal(t, uint64(2), status.Generation)
	require.True(t, status.Live)
	times, _, _ := log.snapshot()
	require.Len(t, times, 2)
	mu.Lock()
	require.False(t, closed1.IsZero(), "generation 1's connection was closed")
	require.GreaterOrEqual(t, times[1].Sub(closed1), backoff, "the retry waited for its backoff after the close")
	mu.Unlock()
	opens := adapter.recorded()
	require.Len(t, opens, 2)
	old, current := opens[0], opens[1]
	require.Equal(t, uint64(1), old.scope.Generation)
	require.Equal(t, uint64(2), current.scope.Generation)
	require.Equal(t, old.scope.Epoch, current.scope.Epoch, "same tenure, same epoch")

	// An untimed packet would play at once if accepted.
	before := r.status(t, call).StaleCallbacks
	old.sink.Audio(old.scope, realtime.Packet{Payload: staleMark})
	time.Sleep(300 * time.Millisecond)
	require.False(t, slices.Contains(call.ReceivedAudio(), staleHash), "the old generation's packet never reached the caller")
	require.Equal(t, before+1, r.status(t, call).StaleCallbacks)
	releaseG2() // controls done: generation 2 drops

	waitFor(t, 20*time.Second, "model_unavailable after the window budget", func() bool { return r.status(t, call).Unavailable != "" })
	time.Sleep(time.Second)
	status = r.status(t, call)
	require.Equal(t, "spend_budget", status.Unavailable)
	require.Equal(t, uint64(3), status.Creates)
	require.Equal(t, 3, fake.Requests(), "no create beyond the budget")
	_, gens, epochs := log.snapshot()
	require.Equal(t, []uint64{1, 2, 3}, gens, "each create's generation was durable when it arrived")
	require.Equal(t, []uint64{old.scope.Epoch, old.scope.Epoch, old.scope.Epoch}, epochs, "durable epoch at each create")
	require.False(t, slices.Contains(call.ReceivedAudio(), staleHash))
	require.Equal(t, webrtc.PeerConnectionStateConnected, call.pc.ConnectionState(), "the caller stays connected")
	require.Equal(t, 1, r.h.workers.list[0].SessionCount())
}

// Gate 6: a new generation cannot borrow a renewal issued before its
// intent. A renewal is held in flight, then succeeds as a delayed reply
// while the next renewal is held. Two cases: the held renewal spans the end
// of generation 1, or it spans generation 2's intent.
func TestModelBridgeGate6RetryCannotBorrowRenewal(t *testing.T) {
	type rig struct {
		r       modelRig
		log     *createLog
		call    *Call
		fake    *gptlivefake.Server
		dropG1  chan struct{}
		dropped sync.Once
		drop    func() // lets generation 1 drop; idempotent
	}
	start := func(t *testing.T, backoff time.Duration) *rig {
		g := &rig{dropG1: make(chan struct{})}
		g.drop = func() { g.dropped.Do(func() { close(g.dropG1) }) }
		g.log = &createLog{r: &g.r}
		fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Output: realtimetest.FixtureM(3, realtimetest.TOC20ms), Fault: gptlivefake.FaultDropAfterOutput,
			Generation: g.log.generation, BeforeDrop: func(create int) {
				if create == 1 {
					<-g.dropG1
				}
			}})
		require.NoError(t, err)
		t.Cleanup(fake.Close)
		g.fake = fake
		g.r = startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{budget: mediaworker.ModelBridgeConfig{Backoff: []time.Duration{backoff}}})
		t.Cleanup(g.drop) // a failed test must not leave the fake waiting
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		t.Cleanup(cancel)
		g.call = g.r.dial(t, ctx, 0)
		waitFor(t, 10*time.Second, "generation 1 live", func() bool { return g.r.status(t, g.call).Live })
		return g
	}
	// armRenewalHold holds the next renewal in flight. release lets it
	// succeed as a delayed reply; result reports that it did.
	armRenewalHold := func(t *testing.T, r modelRig) (release func(), result func() error, held chan struct{}) {
		hold, done := make(chan struct{}), make(chan error, 1)
		held = make(chan struct{})
		var released sync.Once
		release = func() { released.Do(func() { close(hold) }) }
		t.Cleanup(release) // a failed test must not hold a renewal
		r.store.set(func(s *modelGateStore) { s.holdRenew, s.heldRenew, s.heldResult = hold, held, done })
		return release, func() error {
			select {
			case err := <-done:
				return err
			case <-time.After(5 * time.Second):
				return errors.New("the held renewal never returned")
			}
		}, held
	}
	holdNextRenewal := func(t *testing.T, r modelRig) (release func(), result func() error) {
		release, result, held := armRenewalHold(t, r)
		select {
		case <-held:
		case <-time.After(3 * time.Second):
			t.Fatal("no renewal started")
		}
		return release, result
	}
	// finish lets the held renewal succeed while the next renewal is held in
	// turn, so nothing else grants or revokes a permit: the stale reply must
	// grant nothing. Then renewals resume.
	finish := func(t *testing.T, g *rig, release func(), result func() error, generation uint64) {
		releaseNext, resultNext, heldNext := armRenewalHold(t, g.r)
		release()
		require.NoError(t, result(), "the held renewal itself succeeded")
		select {
		case <-heldNext:
		case <-time.After(3 * time.Second):
			t.Fatal("no renewal after the held one")
		}
		time.Sleep(time.Second) // the worker has applied the stale reply; an intent would follow within 10 ms
		require.Equal(t, generation, g.r.status(t, g.call).Generation, "the stale reply wrote no intent")
		require.Len(t, g.fake.Creates(), 1, "generation 2 waits for a renewal issued after its intent")
		releaseNext()
		require.NoError(t, resultNext())
		waitFor(t, 10*time.Second, "generation 2 after renewals resume", func() bool { return len(g.fake.Creates()) == 2 })
		_, gens, _ := g.log.snapshot()
		require.Equal(t, []uint64{1, 2}, gens)
	}
	t.Run("across-scope-end", func(t *testing.T) {
		g := start(t, 300*time.Millisecond)
		release, result := holdNextRenewal(t, g.r)
		g.drop()
		waitFor(t, time.Second, "generation 1 ended", func() bool { return !g.r.status(t, g.call).Live })
		// The end of generation 1 revoked its permit, and the only renewal
		// is held: no intent for generation 2 past its backoff.
		time.Sleep(500 * time.Millisecond)
		require.Equal(t, uint64(1), g.r.status(t, g.call).Generation, "no intent on a revoked permit")
		// The held renewal started before the scope ended, for the same
		// generation: only the grant sequence tells its reply is stale.
		finish(t, g, release, result, 1)
	})
	t.Run("across-intent", func(t *testing.T) {
		g := start(t, 2500*time.Millisecond)
		g.drop()
		waitFor(t, time.Second, "generation 1 ended", func() bool { return !g.r.status(t, g.call).Live })
		renewed := g.r.store.renewals()
		waitFor(t, 2*time.Second, "a renewal after generation 1 ended", func() bool { return g.r.store.renewals() > renewed })
		release, result := holdNextRenewal(t, g.r) // starts before generation 2's intent
		require.Equal(t, uint64(1), g.r.status(t, g.call).Generation, "precondition: held before the intent")
		waitFor(t, 3*time.Second, "generation 2 intent while the renewal is held", func() bool { return g.r.status(t, g.call).Generation == 2 })
		finish(t, g, release, result, 2)
	})
}

// Gate 6: after an ambiguous create (reply lost, possibly billed), the next
// create waits until the original open deadline has passed.
func TestModelBridgeGate6AmbiguousCreateWaitsOpenDeadline(t *testing.T) {
	const openTimeout = 2 * time.Second
	var r modelRig
	log := &createLog{r: &r}
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Fault: gptlivefake.FaultLostReply, Generation: log.generation})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r = startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{renew: 100 * time.Millisecond,
		budget: mediaworker.ModelBridgeConfig{OpenTimeout: openTimeout, Backoff: []time.Duration{100 * time.Millisecond}}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.dial(t, ctx, 0)
	waitFor(t, 15*time.Second, "a second create", func() bool { return len(fake.Creates()) >= 2 })
	times, gens, _ := log.snapshot()
	require.Equal(t, []uint64{1, 2}, gens[:2])
	require.GreaterOrEqual(t, times[1].Sub(times[0]), openTimeout-200*time.Millisecond, "the next create waited for the first one's open deadline")
}

// Gate 6: the rolling spend window counts creates when they happen, not
// when their intent was written. The first generation's checkpoint is held
// for 1.8 s of a 2 s window; the model then drops at once.
func TestModelBridgeGate6SpendWindowCountsCreates(t *testing.T) {
	const window = 2 * time.Second
	var r modelRig
	log := &createLog{r: &r}
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Fault: gptlivefake.FaultDropAfterOutput, Generation: log.generation})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r = startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{renew: 100 * time.Millisecond,
		budget: mediaworker.ModelBridgeConfig{CreatesPerWindow: 1, Window: window, Backoff: []time.Duration{500 * time.Millisecond}}})
	r.store.set(func(s *modelGateStore) { s.refuse = func(h storedHost) bool { return h.generation() > 0 } })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	waitFor(t, 10*time.Second, "generation intent", func() bool { return r.status(t, call).Generation == 1 })
	time.Sleep(1800 * time.Millisecond)
	r.store.set(func(s *modelGateStore) { s.refuse = nil })
	waitFor(t, 5*time.Second, "first create", func() bool { return len(fake.Creates()) == 1 })
	time.Sleep(4 * time.Second)
	times, _, _ := log.snapshot()
	for i := 1; i < len(times); i++ {
		require.GreaterOrEqual(t, times[i].Sub(times[i-1]), window, "two creates inside one window")
	}
	require.Len(t, times, 1)
	require.Equal(t, "spend_budget", r.status(t, call).Unavailable)
}

// A model packet over the RTP MTU is dropped and counted; it never ends the
// call. The raw WebSocket packet is valid Opus framing: code 3, eight 2.5 ms
// CELT frames of 1,100 bytes each.
func TestModelBridgeOversizedModelPacket(t *testing.T) {
	m := realtimetest.FixtureM(3, realtimetest.TOC10ms)
	big := append([]byte{0x83, 0x08}, make([]byte, 8800)...)
	fake := opuswsfake.New(opuswsfake.Options{Key: modelTestKey, Output: [][]byte{m[0], big, m[1], m[2]}, BurstPackets: 4, BurstInterval: 50 * time.Millisecond})
	t.Cleanup(fake.Close)
	r := startModelRig(t, opusAdapter(t, fake.URL), modelRigConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	waitFor(t, 10*time.Second, "the valid packets at the caller", func() bool { return len(call.ReceivedAudio()) >= len(m) })
	time.Sleep(500 * time.Millisecond)
	require.Empty(t, realtimetest.CompareHashes(call.ReceivedAudio(), realtimetest.Hashes(m)))
	require.Equal(t, uint64(1), r.status(t, call).OversizedPackets)
	require.Equal(t, webrtc.PeerConnectionStateConnected, call.pc.ConnectionState())
	require.Equal(t, 1, r.h.workers.list[0].SessionCount())
}
