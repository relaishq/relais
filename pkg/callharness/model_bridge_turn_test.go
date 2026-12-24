package callharness

// ADR 0021 slice 5 gates: a worker whose network lets no UDP out reaches the
// model through the operator's TURN server, over TLS.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/componentcodec"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

const (
	modelTURNUsername   = "relais-test-turn-username"
	modelTURNCredential = "relais-test-turn-credential"
)

// lockedLog collects log text from several goroutines.
type lockedLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func blockModelUDP(t *testing.T) (*realtimetest.BlockedUDP, func(*gptlive.Config)) {
	t.Helper()
	n, err := realtimetest.NewBlockedUDP()
	require.NoError(t, err)
	return n, func(c *gptlive.Config) { c.Net = n }
}

func startTURNServer(t *testing.T) *realtimetest.TURNServer {
	t.Helper()
	server, err := realtimetest.NewTURNServer(modelTURNUsername, modelTURNCredential)
	require.NoError(t, err)
	t.Cleanup(server.Close)
	return server
}

// The model bridge's video gate, with one planned move and one takeover, when
// the model leg has only TCP: through the TURN server, or to the TCP candidate
// that the model offers. Audio goes on in both directions and the caller's
// H.264 to the model.
func TestModelBridgeTCPOnlyGate(t *testing.T) {
	for _, kind := range []string{"move", "takeover"} {
		t.Run("TURN/"+kind, func(t *testing.T) {
			t.Parallel()
			server := startTURNServer(t)
			turn, err := realtime.LoopbackTestTURN(server.URL, server.Username, server.Credential, server.Roots)
			require.NoError(t, err)
			udp, blocked := blockModelUDP(t)
			paths := ownerChanges(t, sessionstore.NewMemory(), kind, 1, blocked, func(c *gptlive.Config) { c.TURN = turn })
			require.Equal(t, []string{"relay udp", "relay udp"}, paths, "every model session uses the TURN server")
			require.EqualValues(t, 2, server.Allocations.Load(), "one allocation per model session")
			require.Zero(t, udp.Sockets.Load(), "the model leg opened a UDP socket")
		})
		t.Run("ICE-TCP/"+kind, func(t *testing.T) {
			t.Parallel()
			_, blocked := blockModelUDP(t)
			paths := ownerChanges(t, sessionstore.NewMemory(), kind, 1, blocked, func(c *gptlive.Config) { c.ICETCP = true })
			require.Equal(t, []string{"prflx tcp", "prflx tcp"}, paths, "every model session uses TCP")
		})
	}
}

// Controls: each way to have no path to the model gives its own internal code
// in the worker's log, brings no media, and the caller stays connected. The
// username and credential are in no log, status or checkpoint.
func TestModelBridgeTURNControls(t *testing.T) {
	for _, tc := range []struct {
		name, credential, code string
		trusted                bool
	}{
		{name: "wrong credential", credential: modelTURNCredential + "-wrong", trusted: true, code: "turn_allocation"},
		{name: "untrusted certificate", credential: modelTURNCredential, code: "turn_certificate"},
		{name: "UDP blocked without TURN", code: "ice_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey})
			require.NoError(t, err)
			t.Cleanup(fake.Close)
			var turn realtime.TURN
			if tc.credential != "" {
				server := startTURNServer(t)
				roots := server.Roots
				if !tc.trusted {
					roots = nil
				}
				turn, err = realtime.LoopbackTestTURN(server.URL, server.Username, tc.credential, roots)
				require.NoError(t, err)
			}
			_, blocked := blockModelUDP(t)
			logs := &lockedLog{}
			r := startModelRig(t, gptAdapter(t, fake.URL, blocked, func(c *gptlive.Config) {
				c.TURN, c.OpenTimeout, c.Logger = turn, time.Second, slog.New(slog.NewTextHandler(logs, nil))
			}), modelRigConfig{renew: 200 * time.Millisecond, video: true})
			call, err := r.h.Dial(ctx, CallOptions{RecordAudioHashes: true, H264Video: true})
			require.NoError(t, err)
			waitFor(t, 15*time.Second, "two failed opens", func() bool { return strings.Count(logs.String(), "model session open failed") >= 2 })
			for line := range strings.Lines(logs.String()) {
				require.Contains(t, line, "reason=network code="+tc.code+"\n")
			}
			status := r.status(t, call)
			require.False(t, status.Live)
			require.Empty(t, status.Unavailable, "the host still tries")
			if tc.credential != "" {
				shown, err := json.Marshal(status)
				require.NoError(t, err)
				tuple, err := r.store.ReadComponents(ctx, call.SessionID())
				require.NoError(t, err)
				value, _, err := componentcodec.UnmarshalTransport(tuple.Components.Transport)
				require.NoError(t, err)
				require.Contains(t, string(value.Host), "model_bridge/v1", "precondition: the checkpoint holds the bridge state")
				sinks := logs.String() + string(shown) + string(value.Host) + fmt.Sprintf("%s%+v", tuple.Components, value)
				require.NotContains(t, sinks, tc.credential)
				require.NotContains(t, sinks, modelTURNUsername)
				require.Zero(t, fake.Requests(), "no create, so nothing is billed")
			}
			require.NoError(t, call.SendAudioPayloads(ctx, realtimetest.FixtureC(25), 20*time.Millisecond))
			require.Empty(t, fake.Received())
			report, err := call.Hangup(ctx)
			require.NoError(t, err)
			require.Empty(t, callerProblems(report), "the caller stays connected")
		})
	}
}
