package workerapp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/realtime"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

// declaredAdapter declares capabilities and is never opened: startup checks
// refuse it first.
type declaredAdapter struct{ caps realtime.Capabilities }

func (declaredAdapter) Name() string                          { return "declared/v1" }
func (a declaredAdapter) Capabilities() realtime.Capabilities { return a.caps }
func (declaredAdapter) Open(context.Context, realtime.OpenRequest, realtime.Sink) (realtime.Session, error) {
	return nil, errors.New("test: not opened")
}

func opusCaps() realtime.Capabilities {
	opus := realtime.AudioFormat{Encoding: realtime.EncodingOpus, Framing: realtime.FramingRTP, Channels: 2}
	return realtime.Capabilities{Input: opus, Output: opus, Commands: []realtime.CommandKind{realtime.CommandClose}}
}

// Gate 10 (worker half): a model-bridge registration without split checkpoints,
// or one whose adapter declares PCM, fails worker startup before any listener
// or store opens. A valid one passes the same preflight.
func TestModelBridgeGate10StartupRefusals(t *testing.T) {
	model := func(caps realtime.Capabilities) Options {
		return Options{Agents: []Registration{{Name: "model/v1", Model: &ModelBridge{Adapter: declaredAdapter{caps}}}}, DefaultAgent: "model/v1"}
	}
	err := Run(context.Background(), nil, model(opusCaps()))
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
	require.ErrorContains(t, err, "requires split checkpoints")

	pcm := opusCaps()
	pcm.Input.Encoding = "pcm16"
	err = Run(context.Background(), []string{"-agent-split-checkpoints"}, model(pcm))
	var failure *realtime.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, realtime.ReasonCodecUnsupported, failure.Reason)

	cfg, err := registeredAgents(model(opusCaps()), "model/v1", mediaworker.SnapshotLimits{}, true)
	require.NoError(t, err, "a valid model bridge passes the startup preflight")
	require.Equal(t, "model/v1", cfg.Default, "the caller codec policy needs the registration, not an opaque factory")
	cfg, err = registeredAgents(model(opusCaps()), "echo", mediaworker.SnapshotLimits{}, true)
	require.NoError(t, err)
	require.Empty(t, cfg.Default, "echo calls keep the VP8 policy on a worker that registers a model bridge")

	bad := model(opusCaps())
	bad.Agents[0].Factory = func(agent.FactoryArgs) agent.Agent { return nil }
	_, err = registeredAgents(bad, "model/v1", mediaworker.SnapshotLimits{}, true)
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent, "a model bridge takes no application factory")
}

// The worst-case host metadata check through the application entry point:
// the 320-byte counterexample and a 1,734-character name are refused, a
// short name at 1,024 bytes is accepted.
func TestModelBridgeMetadataProfileAtStartup(t *testing.T) {
	options := func(name string, pending int) Options {
		return Options{Agents: []Registration{{Name: name, Limits: agent.Limits{MaxPendingBytes: pending}, Model: &ModelBridge{Adapter: declaredAdapter{opusCaps()}}}}, DefaultAgent: name}
	}
	_, err := registeredAgents(options("model/v1", 320), "model/v1", mediaworker.SnapshotLimits{}, true)
	require.ErrorIs(t, err, agent.ErrCapacity)
	require.ErrorContains(t, err, "model bridge host metadata")
	_, err = registeredAgents(options("model/v1", 1024), "model/v1", mediaworker.SnapshotLimits{}, true)
	require.NoError(t, err)
	long := strings.Repeat("m", 1734)
	_, err = registeredAgents(options(long, 2048), long, mediaworker.SnapshotLimits{}, true)
	require.ErrorIs(t, err, agent.ErrCapacity)
	require.ErrorContains(t, err, "model bridge host metadata")
}
