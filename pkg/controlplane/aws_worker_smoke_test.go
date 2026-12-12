package controlplane_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/relaishq/relais/examples/delayed-loopback/loopback"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

// Exercise the template's boot probe against real private APIs and a memory store.
func TestAWSWorkerSmokeIdentifiesAnsweringAgent(t *testing.T) {
	reg := loopback.Registration()
	custom := mediaworker.AgentConfig{Factory: agenthost.Factory(agenthost.Registration{
		Name: reg.Name, Factory: reg.Factory, Tasks: reg.Tasks,
	})}
	for _, tc := range []struct {
		selected string
		expect   string
		config   mediaworker.AgentConfig
	}{
		{"echo", "echo", mediaworker.AgentConfig{}},
		{reg.Name, reg.Name, custom},
		{"echo", reg.Name, mediaworker.AgentConfig{}},
		{reg.Name, "echo", custom},
	} {
		t.Run(tc.selected+"-expect-"+tc.expect, func(t *testing.T) {
			system := newHTTPSystemWithSettings(t, nil, nil, nil, httpSystemSettings{agent: tc.config}, 1)
			control, err := url.Parse(system.harness.SignalingURL())
			require.NoError(t, err)
			worker, err := url.Parse(system.remote[0].URL)
			require.NoError(t, err)
			settings := filepath.Join(t.TempDir(), "settings")
			require.NoError(t, os.WriteFile(settings, fmt.Appendf(nil,
				"CONTROL_PRIVATE=%s\nCONTROL_HTTP_PORT=%s\nNODE_PRIVATE=%s\nWORKER_HTTP_PORT=%s\nWORKER_NAME=0\nWORKER_AGENT=%s\n",
				control.Hostname(), control.Port(), worker.Hostname(), worker.Port(), tc.expect), 0600))
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, "python3", "../../deploy/aws/boot/worker_smoke.py", settings).CombinedOutput()
			if tc.selected == tc.expect {
				require.NoError(t, err, "%s", out)
				require.Contains(t, string(out), "answered the Opus offer with agent "+tc.expect)
			} else {
				require.Error(t, err)
				require.Contains(t, string(out), "did not instantiate "+tc.expect)
			}
			require.Zero(t, system.workers[0].SessionCount(), "smoke call must be released")
			if tc.selected == reg.Name && tc.expect == reg.Name {
				// The universal boot probe stops at signaling. With a known agent we
				// can also verify its characteristic two-second capture and delayed reply.
				call, err := system.harness.Dial(ctx, callharness.CallOptions{Worker: 0})
				require.NoError(t, err)
				began := time.Now()
				require.NoError(t, call.SendMedia(ctx, 500*time.Millisecond))
				require.Eventually(t, func() bool {
					audio := call.RelaySnapshot().Track("audio")
					return audio != nil && audio.Packets >= 5
				}, 10*time.Second, 50*time.Millisecond)
				report, err := call.Hangup(ctx)
				require.NoError(t, err)
				audio := report.Track("audio")
				require.NotNil(t, audio)
				require.Zero(t, audio.UnmatchedPayloads)
				require.GreaterOrEqual(t, report.StartedAt.Add(audio.FirstArrival).Sub(began), 2300*time.Millisecond)
			}
		})
	}
}
