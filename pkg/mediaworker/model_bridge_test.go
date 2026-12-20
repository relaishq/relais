package mediaworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type namedModelAdapter struct {
	name string
	caps realtime.Capabilities
}

func (a namedModelAdapter) Name() string                        { return a.name }
func (a namedModelAdapter) Capabilities() realtime.Capabilities { return a.caps }
func (namedModelAdapter) Open(context.Context, realtime.OpenRequest, realtime.Sink) (realtime.Session, error) {
	return nil, errors.New("test: not opened")
}

func opusModelCaps() realtime.Capabilities {
	opus := realtime.AudioFormat{Encoding: realtime.EncodingOpus, Framing: realtime.FramingRaw, Channels: 1}
	return realtime.Capabilities{Input: opus, Output: opus, Commands: []realtime.CommandKind{realtime.CommandClose}}
}

func modelWorkerConfig(cfg AgentConfig) Config {
	store := sessionstore.NewMemory()
	return Config{SplitCheckpoints: true, Agent: cfg,
		Relay: &RelayConfig{Owners: store, Addr: netip.MustParseAddrPort("127.0.0.1:9"), PublicAddr: netip.MustParseAddrPort("127.0.0.1:9")}}
}

// Startup never calls an opaque legacy factory: the factory contract is one
// call per session, and a valid one may index its session ID.
func TestModelBridgeStartupNeverCallsOpaqueFactory(t *testing.T) {
	shard := func(id string) legacy.Agent {
		_ = id[0] // selects a shard by the session ID's first byte
		return &legacy.Echo{}
	}
	w, err := New(Config{Agent: AgentConfig{Factory: shard}})
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

// A model bridge that is only the default Factory is opaque at startup; the
// session that resolves it gets the codec check before any model work.
func TestModelBridgeFactoryOnlyCodecCheck(t *testing.T) {
	pcm := opusModelCaps()
	pcm.Input.Encoding = "pcm16"
	f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: namedModelAdapter{"pcm/v1", pcm}}})
	w, err := New(modelWorkerConfig(AgentConfig{Factory: f}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	_, _, err = w.CreateSession(context.Background(), testOffer(testOfferAttrs{}))
	var failure *realtime.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, realtime.ReasonCodecUnsupported, failure.Reason)
	require.Zero(t, w.SessionCount())
}

// A default Factory and a named registration with the same name: startup
// checks the named registration, always, and never the opaque default.
func TestModelBridgeSameNameRegistrations(t *testing.T) {
	pcm := opusModelCaps()
	pcm.Input.Encoding = "pcm16"
	registration := func(caps realtime.Capabilities) legacy.Factory {
		return agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: namedModelAdapter{"adapter/v1", caps}}})
	}
	for range 20 { // map order must not decide
		w, err := New(modelWorkerConfig(AgentConfig{Factory: registration(pcm), Registrations: map[string]legacy.Factory{"model/v1": registration(opusModelCaps())}}))
		require.NoError(t, err)
		require.NoError(t, w.Close())
		_, err = New(modelWorkerConfig(AgentConfig{Factory: registration(opusModelCaps()), Registrations: map[string]legacy.Factory{"model/v1": registration(pcm)}}))
		var failure *realtime.Failure
		require.ErrorAs(t, err, &failure)
	}
}

// Startup encodes each registration's worst-case host metadata (its name,
// maximum counters and full model state) and requires it to fit the
// effective MaxPendingBytes, which restore enforces.
func TestModelBridgeMetadataFitsPendingLimit(t *testing.T) {
	config := func(name string, pending int) Config {
		f := agenthost.Factory(agenthost.Registration{Name: name, Factory: agenthost.ModelBridgeFactory, Bounds: agenthost.Bounds{MaxPendingBytes: pending},
			Model: &agenthost.ModelBridge{Adapter: namedModelAdapter{"raw-opus-ws/v1", opusModelCaps()}}})
		return modelWorkerConfig(AgentConfig{Registrations: map[string]legacy.Factory{name: f}})
	}
	worst := func(name string) int {
		return modelMetadataBytes(config(name, 0).Agent.Registrations[name]("").(*agenthost.Adapter).Registration, ModelBridgeConfig{})
	}
	t.Logf("worst-case host metadata: model/v1 %d bytes, 1,734-character name %d bytes", worst("model/v1"), worst(strings.Repeat("m", 1734)))
	// The review's counterexample: fits after Started (314 bytes), not
	// after the first generation (332).
	_, err := New(config("model/v1", 320))
	require.ErrorIs(t, err, agent.ErrCapacity)
	require.ErrorContains(t, err, "model bridge host metadata")
	w, err := New(config("model/v1", 1024))
	require.NoError(t, err, "the worst case fits 1,024 bytes")
	require.NoError(t, w.Close())
	long := strings.Repeat("m", 1734) // 2,041 bytes after Started, 2,059 at generation 1
	_, err = New(config(long, v2HostMetadataBytes))
	require.ErrorIs(t, err, agent.ErrCapacity)
	require.ErrorContains(t, err, "model bridge host metadata")
}

// A spend window of more creates than host metadata has bytes is refused at
// startup, before its worst case is built (Codex R2).
func TestModelBridgeRefusesUnboundedSpendWindow(t *testing.T) {
	f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory,
		Model: &agenthost.ModelBridge{Adapter: namedModelAdapter{"raw-opus-ws/v1", opusModelCaps()}}})
	_, err := New(modelWorkerConfig(AgentConfig{Registrations: map[string]legacy.Factory{"model/v1": f}, ModelBridge: ModelBridgeConfig{CreatesPerWindow: math.MaxInt}}))
	require.ErrorIs(t, err, agent.ErrCapacity)
	require.ErrorContains(t, err, "spend window")
}

// Control receipts are admitted only next to the model bridge state's worst
// case (Codex R2): the state grows after admission, as generations, window
// creates and the caller clock are written, and restore enforces
// MaxPendingBytes. With room for that worst case and less than one receipt,
// a control is refused; with room for one receipt, every control admitted
// leaves room for the worst case, so every later checkpoint restores.
func TestModelBridgeControlReservesModelState(t *testing.T) {
	registration := func(adapter realtime.Adapter) agenthost.Registration {
		f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: adapter}})
		return f("").(*agenthost.Adapter).Registration
	}
	worst := modelMetadataBytes(registration(newScriptAdapter(opusModelCaps())), ModelBridgeConfig{})
	one := controlMetadataBytes(1)
	for name, pending := range map[string]int{"no room": worst + one/2, "one receipt": worst + 2*one} {
		t.Run(name, func(t *testing.T) {
			adapter := newScriptAdapter(opusModelCaps())
			w, s := startModelWorkerBounds(t, adapter, ModelBridgeConfig{}, agenthost.Bounds{MaxPendingBytes: pending})
			liveModel(t, adapter, s)
			accepted := 0
			for seq := uint64(1); seq <= 3; seq++ {
				_, err := w.AgentControl(context.Background(), s.id, agent.ControlMessage{ID: fmt.Sprint(seq), Sequence: seq, Name: "note"})
				if err != nil {
					require.True(t, errors.Is(err, agent.ErrCapacity) || errors.Is(err, agent.ErrControlUnsupported), "control %d: %v", seq, err)
					break
				}
				accepted++
				var envelope v2Envelope
				require.Eventually(t, func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					d := s.unit.checkpoint.durableAgent.V2
					if d != nil && d.ControlHigh == seq {
						envelope = withWorstModel(s, *d)
					}
					return d != nil && d.ControlHigh == seq
				}, 5*time.Second, 5*time.Millisecond, "control %d is checkpointed", seq)
				metadata, err := json.Marshal(envelope)
				require.NoError(t, err)
				require.LessOrEqual(t, len(metadata), pending, "control %d leaves room for the bridge state's worst case", seq)
			}
			t.Logf("MaxPendingBytes %d (worst case %d, one receipt %d): %d controls admitted", pending, worst, one, accepted)
			if name == "no room" {
				require.Zero(t, accepted)
			} else {
				require.Positive(t, accepted)
			}
		})
	}
}

// startModelWorker runs one relayed worker with adapter as its model bridge
// and dials one caller to it.
func startModelWorker(t *testing.T, adapter realtime.Adapter, budget ModelBridgeConfig) (*Worker, *session) {
	t.Helper()
	return startModelWorkerBounds(t, adapter, budget, agenthost.Bounds{})
}

// startModelWorkerBounds is startModelWorker with declared registration
// bounds.
func startModelWorkerBounds(t *testing.T, adapter realtime.Adapter, budget ModelBridgeConfig, bounds agenthost.Bounds) (*Worker, *session) {
	t.Helper()
	store := &hostRecordingStore{Memory: sessionstore.NewMemory()}
	f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Bounds: bounds, Model: &agenthost.ModelBridge{Adapter: adapter}})
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	w, err := New(Config{Name: "worker", SplitCheckpoints: true, Agent: AgentConfig{Factory: f, Registrations: map[string]legacy.Factory{"model/v1": f}, ModelBridge: budget},
		Relay: &RelayConfig{Owners: store, Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr()}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	require.NoError(t, r.RegisterOwner(w.OwnerID(), w.LocalAddr()))
	call, _ := dialDTLSCaller(t, w)
	return w, w.session(call.id)
}

// placeFence sets or clears the export fence under session.mu, as export
// capture does (and clears it again when the export fails).
func placeFence(s *session, fenced bool) {
	s.mu.Lock()
	s.fenced.Store(fenced)
	s.mu.Unlock()
}

// gateAdapter stands in for a vendor adapter: Open reports its context and
// request, waits for the test, then applies the host's Authorize as a real
// adapter does immediately before its create.
type gateAdapter struct {
	entered chan gateOpen
	release chan struct{}
	sent    atomic.Int32
}

type gateOpen struct {
	ctx context.Context
	req realtime.OpenRequest
}

func (a *gateAdapter) Name() string                        { return "gate/v1" }
func (a *gateAdapter) Capabilities() realtime.Capabilities { return opusModelCaps() }
func (a *gateAdapter) Open(ctx context.Context, req realtime.OpenRequest, _ realtime.Sink) (realtime.Session, error) {
	select {
	case a.entered <- gateOpen{ctx, req}:
		<-a.release
	default: // only the first open is held
	}
	if req.Authorize != nil {
		if err := req.Authorize(); err != nil {
			return nil, realtime.NewFailure(realtime.ReasonNetwork, "not_authorized")
		}
	}
	if ctx.Err() != nil {
		return nil, realtime.NewFailure(realtime.ReasonNetwork, "canceled")
	}
	a.sent.Add(1)
	return nil, realtime.NewFailure(realtime.ReasonRejected, "test_create")
}

// The export fence placed while the host is opening ends the open context,
// and the last check before the create refuses it.
func TestModelBridgeFenceDuringOpenSendsNothing(t *testing.T) {
	adapter := &gateAdapter{entered: make(chan gateOpen, 1), release: make(chan struct{})}
	var released sync.Once
	release := func() { released.Do(func() { close(adapter.release) }) }
	_, s := startModelWorker(t, adapter, ModelBridgeConfig{})
	t.Cleanup(release) // runs before w.Close, which waits for the model loop
	var open gateOpen
	select {
	case open = <-adapter.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the host never opened")
	}
	placeFence(s, true) // as the export capture does, before the transfer
	t.Cleanup(func() { placeFence(s, false) })
	// The adapter is still gathering: the fence must end its context now.
	require.Eventually(t, func() bool { return open.ctx.Err() != nil }, 2*time.Second, 5*time.Millisecond, "the open context ends at the fence")
	release()
	require.NotNil(t, open.req.Authorize, "the open carries the last permit check")
	require.Error(t, open.req.Authorize())
	require.Zero(t, adapter.sent.Load(), "no create under the fence")
}

// authorizedAdapter checks the permit first, then holds, as a transport
// does between the host's last check and the vendor's reply. A canceled
// context aborts the create, as a real transport does.
type authorizedAdapter struct {
	entered chan context.Context
	release chan struct{}
	sent    atomic.Int32
}

func (a *authorizedAdapter) Name() string                        { return "authorized/v1" }
func (a *authorizedAdapter) Capabilities() realtime.Capabilities { return opusModelCaps() }
func (a *authorizedAdapter) Open(ctx context.Context, req realtime.OpenRequest, _ realtime.Sink) (realtime.Session, error) {
	if err := req.Authorize(); err != nil {
		return nil, realtime.NewFailure(realtime.ReasonNetwork, "not_authorized")
	}
	select {
	case a.entered <- ctx:
	default:
	}
	select {
	case <-a.release:
	case <-ctx.Done():
		return nil, realtime.NewFailure(realtime.ReasonNetwork, "canceled")
	}
	a.sent.Add(1)
	return nil, realtime.NewFailure(realtime.ReasonRejected, "test_create")
}

// ADR 0021 "Freeze at export": the fence starts nothing, but an authorized
// create is already started. The fence placed after Authorize keeps it;
// when the export fails and the fence clears, the same generation goes on.
func TestModelBridgeFenceAfterAuthorizeKeepsCreate(t *testing.T) {
	adapter := &authorizedAdapter{entered: make(chan context.Context, 1), release: make(chan struct{})}
	var released sync.Once
	release := func() { released.Do(func() { close(adapter.release) }) }
	w, s := startModelWorker(t, adapter, ModelBridgeConfig{})
	t.Cleanup(release)
	var ctx context.Context
	select {
	case ctx = <-adapter.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the host never authorized a create")
	}
	placeFence(s, true)
	time.Sleep(300 * time.Millisecond) // many watcher ticks
	require.NoError(t, ctx.Err(), "the fence does not cancel an authorized create")
	placeFence(s, false) // the export failed
	release()
	require.Eventually(t, func() bool {
		status, err := w.ModelBridgeStatus(s.id)
		return err == nil && status.Unavailable == realtime.ReasonRejected
	}, 5*time.Second, 10*time.Millisecond)
	status, err := w.ModelBridgeStatus(s.id)
	require.NoError(t, err)
	require.Equal(t, int32(1), adapter.sent.Load(), "the authorized create reached the vendor")
	require.Equal(t, uint64(1), status.Generation, "no second generation")
}

// lateAdapter calls Authorize only after its open context has ended.
type lateAdapter struct{ authorized chan error }

func (a *lateAdapter) Name() string                        { return "late/v1" }
func (a *lateAdapter) Capabilities() realtime.Capabilities { return opusModelCaps() }
func (a *lateAdapter) Open(ctx context.Context, req realtime.OpenRequest, _ realtime.Sink) (realtime.Session, error) {
	<-ctx.Done()
	select {
	case a.authorized <- req.Authorize():
	default:
	}
	return nil, realtime.NewFailure(realtime.ReasonNetwork, "canceled")
}

// A create attempted after its open context ended (the open deadline here)
// is refused and takes no slot in the spend window.
func TestModelBridgeAuthorizeAfterOpenDeadline(t *testing.T) {
	adapter := &lateAdapter{authorized: make(chan error, 1)}
	startModelWorker(t, adapter, ModelBridgeConfig{OpenTimeout: 300 * time.Millisecond})
	select {
	case err := <-adapter.authorized:
		require.Error(t, err, "no create after the open deadline")
	case <-time.After(10 * time.Second):
		t.Fatal("the host never opened")
	}
}
