package workerapp

import (
	"testing"

	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

// Characterization for ADR 0021 slice 1b: the worker flags a model-bridge
// registration depends on, pinned before the registration path changes.
func TestCharacterizeWorkerFlagDefaults(t *testing.T) {
	require.False(t, SplitCheckpoints(nil), "split checkpoints are off by default")
	flags, f := newWorkerFlags(Options{})
	require.NoError(t, flags.Parse(nil))
	require.Equal(t, "echo", *f.agentName)
	require.False(t, *f.split)
	flags, f = newWorkerFlags(Options{DefaultAgent: "custom/v1"})
	require.NoError(t, flags.Parse(nil))
	require.Equal(t, "custom/v1", *f.agentName)
	require.Equal(t, f.limits.SplitDefaults(), (&workerFlags{split: ptr(true), limits: f.limits}).snapshotLimits())
	require.Equal(t, f.limits.LegacyDefaults(), (&workerFlags{split: ptr(false), limits: f.limits}).snapshotLimits())

	// A registration needs a factory, and the selected name must be registered.
	_, err := registeredAgents(Options{Agents: []Registration{{Name: "custom/v1"}}}, "echo", mediaworker.SnapshotLimits{})
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
	_, err = registeredAgents(Options{}, "missing/v1", mediaworker.SnapshotLimits{})
	require.ErrorContains(t, err, `invalid -agent "missing/v1"`)
}

func ptr[T any](v T) *T { return &v }
