package mediaworker

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/netip"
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

// A model bridge that is only the default Factory, with no Registrations
// map, gets the same codec check at startup.
func TestModelBridgeFactoryOnlyCodecCheck(t *testing.T) {
	pcm := opusModelCaps()
	pcm.Input.Encoding = "pcm16"
	f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: namedModelAdapter{"pcm/v1", pcm}}})
	_, err := New(modelWorkerConfig(AgentConfig{Factory: f}))
	var failure *realtime.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, realtime.ReasonCodecUnsupported, failure.Reason)
}

// The review's counterexample: model/v1 with raw-opus-ws/v1 and
// MaxPendingBytes 320. The host metadata fits before activation but not
// after the first generation is written, and restore enforces the limit. So
// startup refuses any model bridge below the full host metadata profile.
func TestModelBridgeMetadataNeedsFullHostProfile(t *testing.T) {
	declared := agent.Limits{MaxPendingBytes: 320}
	quota := &snapshotQuota{Version: 1, Balance: quotaBalance(math.MaxUint32), At: time.Now().UTC()}
	before, err := json.Marshal(v2Envelope{Name: "model/v1", Contract: v2Contract, Limits: &declared, Quota: quota, Started: true, Model: &modelBridgeState{Adapter: "raw-opus-ws/v1"}})
	require.NoError(t, err)
	after, err := json.Marshal(v2Envelope{Name: "model/v1", Contract: v2Contract, Limits: &declared, Quota: quota, Started: true,
		Model: &modelBridgeState{Adapter: "raw-opus-ws/v1", Generation: 1, Epoch: 1, Creates: 1}})
	require.NoError(t, err)
	worst, err := json.Marshal(v2Envelope{Name: "model/v1", Contract: v2Contract, Limits: &declared, Quota: quota, Started: true,
		Model: &modelBridgeState{Adapter: "raw-opus-ws/v1", Generation: math.MaxUint64, Epoch: math.MaxUint64, Creates: math.MaxUint64, Unavailable: realtime.ReasonCodecUnsupported}})
	require.NoError(t, err)
	t.Logf("metadata bytes: after Started %d, at generation 1 %d, worst case %d", len(before), len(after), len(worst))
	require.Greater(t, len(worst), 320, "the counterexample: activation outgrows a 320-byte limit")
	require.Less(t, len(worst), v2HostMetadataBytes/2, "the full profile holds the worst case with margin")

	f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Bounds: agenthost.Bounds{MaxPendingBytes: 320},
		Model: &agenthost.ModelBridge{Adapter: namedModelAdapter{"raw-opus-ws/v1", opusModelCaps()}}})
	_, err = New(modelWorkerConfig(AgentConfig{Factory: f, Registrations: map[string]legacy.Factory{"model/v1": f}}))
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
	require.ErrorContains(t, err, "full host metadata profile")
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
	adapter := &gateAdapter{entered: make(chan gateOpen), release: make(chan struct{})}
	store := &hostRecordingStore{Memory: sessionstore.NewMemory()}
	f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: adapter}})
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	w, err := New(Config{Name: "worker", SplitCheckpoints: true, Agent: AgentConfig{Factory: f, Registrations: map[string]legacy.Factory{"model/v1": f}},
		Relay: &RelayConfig{Owners: store, Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr()}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	require.NoError(t, r.RegisterOwner(w.OwnerID(), w.LocalAddr()))
	var released sync.Once
	release := func() { released.Do(func() { close(adapter.release) }) }
	t.Cleanup(release) // runs before w.Close, which waits for the model loop
	call, _ := dialDTLSCaller(t, w)
	var open gateOpen
	select {
	case open = <-adapter.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the host never opened")
	}
	s := w.session(call.id)
	s.fenced.Store(true) // as the export capture does, before the transfer
	t.Cleanup(func() { s.fenced.Store(false) })
	// The adapter is still gathering: the fence must end its context now.
	require.Eventually(t, func() bool { return open.ctx.Err() != nil }, 2*time.Second, 5*time.Millisecond, "the open context ends at the fence")
	release()
	require.NotNil(t, open.req.Authorize, "the open carries the last permit check")
	require.Error(t, open.req.Authorize())
	require.Zero(t, adapter.sent.Load(), "no create under the fence")
}
