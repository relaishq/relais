package mediaworker

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"

	"github.com/relaishq/relais/internal/agenthost"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

// The established DTLS fixture uses one owner tenure and an observed datagram
// sink. ResumeSession still owns registration, restore, memory admission,
// required checkpointing and adoption; this helper replaces only socket I/O.
func bridgeResumeWorker(cfg Config, owner sessionstore.OwnerID) (*Worker, *dtlsWireConn) {
	wire := &dtlsWireConn{packets: make(chan []byte, 256)}
	cfg.Name = owner.Name
	return &Worker{cfg: cfg, instance: owner.Instance, conn: wire, localAddr: netip.MustParseAddrPort("127.0.0.1:10001"), sessions: map[string]*session{}, byAddr: map[netip.AddrPort]*session{}, byAddrConsent: map[netip.AddrPort]time.Time{}}, wire
}
func stopBridgeResumeWorker(w *Worker, id string) {
	if s := w.session(id); s != nil {
		s.fenced.Store(true)
		s.cancel()
		s.close()
	}
	w.running.Wait()
}
func TestBridgeOutputResumeReservesBridgeOnlyScratch(t *testing.T) {
	t.Run("default limits", func(t *testing.T) { resumeBridgeOnly(t, SnapshotLimits{}, BridgeOutputLimits{}) })
	// The smallest worker budget of a small session limit is below the export
	// reserve of the default session limit.
	t.Run("small session limit", func(t *testing.T) {
		limits := SnapshotLimits{MoveBytesPerSession: 256 << 10, MoveBytesTotal: 24 * 256 << 10}
		require.NoError(t, limits.splitDefaults().Validate())
		resumeBridgeOnly(t, limits, BridgeOutputLimits{ActorReserveBytes: 4 << 10, ExportHeadroomBytes: 4 << 10, ObserverRequestBytes: 4 << 10, ObserverMailboxBytes: 4 << 10, AdapterMoveOnlyBytes: 1 << 10})
	})
}
func resumeBridgeOnly(t *testing.T, limits SnapshotLimits, profile BridgeOutputLimits) {
	t.Helper()
	rig, scope := newBridgeRig(t, false)
	s := rig.s
	s.worker.cfg.Agent.CallbackTimeout = time.Hour
	s.worker.paused.Store(true)
	require.Equal(t, "admitted", s.admitBridgePacket(bridgeRequest(scope, 1, time.Now())).Outcome)
	// Source export uses a controlled clock in other tests. This test needs only
	// the real exact image, so capture the already accepted cut without pausing.
	image, err := s.saveV2MoveOnly(s.ctx)
	require.NoError(t, err)
	data, err := s.unit.checkpoint.capture(checkpointExact, &movePayload{Bridge: image.bridge})
	require.NoError(t, err)
	var seen atomic.Int64
	cfg := s.worker.cfg
	cfg.SplitCheckpoints = true
	cfg.Relay.LeaseTTL = time.Hour
	cfg.SnapshotLimits = limits.defaults()
	cfg.Agent.BridgeOutput = profile.Defaults()
	target, _ := bridgeResumeWorker(cfg, s.worker.OwnerID())
	target.splitLimits = limits.splitDefaults()
	target.paused.Store(true)
	t.Cleanup(func() { stopBridgeResumeWorker(target, s.id) })
	target.cfg.Agent.Factory = agenthost.Factory(agenthost.Registration{Name: "bridge", Factory: func(agent.FactoryArgs) agent.Agent {
		seen.Store(target.moveBytes.Load())
		return &acceptedEventAgent{}
	}})
	id, err := target.ResumeSession(data, ResumeOptions{Lease: s.unit.lease})
	require.NoError(t, err)
	require.Equal(t, s.id, id)
	require.Equal(t, int64(bridgeRecordCharge+160), seen.Load(), "bridge-only move must reserve its restore copy before constructing the agent")
	dst := target.session(id)
	require.NotNil(t, dst.unit.agent.v2.bridge)
	require.Equal(t, int64(bridgeRecordCharge+160), dst.unit.agent.v2.bridge.recordMemory.Load())
	dst.mu.Lock()
	require.Len(t, dst.unit.agent.v2.playback.bridgeQueue, 1)
	dst.mu.Unlock()
	// The adopted agent loop owns the task list. Stop it before reading.
	stopBridgeResumeWorker(target, s.id)
	require.Empty(t, dst.unit.agent.v2.tasks)
}
