package workerapp

import (
	"context"
	"fmt"
	"testing"

	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/vp8decode"
	"github.com/stretchr/testify/require"
)

func TestRegistrationStartupAdmission(t *testing.T) {
	factory := func(agent.FactoryArgs) agent.Agent { return nil }
	limits := mediaworker.SnapshotLimits{MaxBytes: 7168, BytesPerSecond: 81920, BurstBytes: 28672, MoveBytesPerSession: 1 << 20, MoveBytesTotal: 64 << 20}
	for _, name := range []string{"echo", "demo", ""} {
		_, err := registeredAgents(Options{Agents: []Registration{{Name: name, Factory: factory}}}, "echo", limits)
		require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
	}
	reg := Registration{Name: "external/v1", Factory: factory}
	_, err := registeredAgents(Options{Agents: []Registration{reg, reg}}, reg.Name, limits)
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
	reg.Limits.MaxStateBytes = 1025
	_, err = registeredAgents(Options{Agents: []Registration{reg}}, reg.Name, limits)
	require.NoError(t, err)
	reg.Limits.MaxStateBytes = 8192
	// Exercise Run: refusal must occur before opening listeners/stores, and even
	// when this registration is not the default selected for new calls.
	err = Run(context.Background(), nil, Options{Agents: []Registration{reg}})
	require.ErrorIs(t, err, agent.ErrStateTooLarge)
	reg.Limits.MaxStateBytes = 1024
	reg.Limits.MaxPendingBytes, reg.Limits.MaxMailboxBytes, reg.Limits.MaxActiveTasks = 1<<20, 16<<20, 100
	cfg, err := registeredAgents(Options{Agents: []Registration{reg}}, reg.Name, limits)
	require.NoError(t, err)
	require.Len(t, cfg.Registrations, 1)
}

func TestRegistrationSkipDrainWaitAdmission(t *testing.T) {
	for _, kind := range []string{"known/v1", "unknown/v1", "", string([]byte{0xff})} {
		t.Run(fmt.Sprintf("%q", kind), func(t *testing.T) {
			reg := Registration{Name: "external/v1", Factory: func(agent.FactoryArgs) agent.Agent { return nil },
				Tasks:         map[string]agent.TaskHandler{"known/v1": func(context.Context, *agent.TaskRun) error { return nil }},
				SkipDrainWait: []string{kind}}
			_, err := registeredAgents(Options{Agents: []Registration{reg}}, reg.Name, mediaworker.SnapshotLimits{})
			if kind == "known/v1" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
				require.ErrorContains(t, err, "skip-drain-wait")
			}
		})
	}
}

// TestRegistrationVideoStartupGuard: a Go registration that decodes video
// fails startup unless the binary is built with the noasm tag (ADR 0019).
// CI builds with noasm; run this test without the tag to see the refusal.
func TestRegistrationVideoStartupGuard(t *testing.T) {
	reg := Registration{Name: "video/v1", Factory: func(agent.FactoryArgs) agent.Agent { return nil }, Video: &agent.VideoInputConfig{Rate: 2}}
	cfg, err := registeredAgents(Options{Agents: []Registration{reg}}, reg.Name, mediaworker.SnapshotLimits{})
	if vp8decode.BuiltWithNoAsm {
		require.NoError(t, err)
		require.Len(t, cfg.Registrations, 1)
	} else {
		require.ErrorIs(t, err, vp8decode.ErrAssemblyBuild)
		require.ErrorIs(t, Run(context.Background(), nil, Options{Agents: []Registration{reg}}), vp8decode.ErrAssemblyBuild)
	}
	reg.Video.Rate = -1
	_, err = registeredAgents(Options{Agents: []Registration{reg}}, reg.Name, mediaworker.SnapshotLimits{})
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
}
