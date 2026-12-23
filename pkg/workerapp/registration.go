package workerapp

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
)

// Registration gives an agent a stable persisted name and versioned task kinds.
// A pool must use the same registration and restore prior state/task schemas.
type Registration struct {
	Name    string
	Factory agent.Factory
	Tasks   map[string]agent.TaskHandler
	// SkipDrainWait lists task kinds whose ReadOnly handlers do not delay the
	// SIGTERM quiescence wait. SideEffecting tasks always count toward the wait.
	// Listed kinds must be nonempty, valid UTF-8 keys in Tasks. This worker-local
	// setting is not persisted; skipped tasks use the existing urgent export.
	SkipDrainWait []string
	Limits        agent.Limits
	// Video, when set, delivers decoded caller video as VideoInput events
	// (ADR 0019). The worker decodes it, so the binary must be built with the
	// noasm build tag; otherwise startup fails with vp8decode.ErrAssemblyBuild.
	// This worker-local setting is not persisted; all workers in a pool must
	// use the same registration.
	Video *agent.VideoInputConfig
	// Model makes this a model-bridge registration (ADR 0021): the worker
	// forwards the caller's Opus audio to a hosted realtime model through the
	// adapter and plays the model's voice back. Factory and Tasks must be
	// empty. It requires -agent-split-checkpoints, and an adapter that
	// declares anything but Opus audio fails startup with codec_unsupported.
	// The adapter interface is internal until the optional SDK decision, so
	// only code in this module can set it.
	Model *ModelBridge
}

// ModelBridge configures a model-bridge registration. Adapter.Name is part of
// the persisted identity; the vendor key stays inside the adapter.
type ModelBridge struct {
	Adapter      realtime.Adapter
	Instructions string
	// Vendor holds adapter-only settings, opaque to the worker.
	Vendor json.RawMessage
}

func registeredAgents(options Options, selected string, limits mediaworker.SnapshotLimits, split ...bool) (mediaworker.AgentConfig, error) {
	factories := make(map[string]legacy.Factory, len(options.Agents))
	for _, r := range options.Agents {
		var model *agenthost.ModelBridge
		if r.Model != nil {
			if r.Factory != nil || len(r.Tasks) > 0 || r.Video != nil || r.Model.Adapter == nil {
				return mediaworker.AgentConfig{}, fmt.Errorf("%w: model bridge %q takes no factory, tasks or video and needs an adapter", agent.ErrIncompatibleAgent, r.Name)
			}
			r.Factory = agenthost.ModelBridgeFactory
			model = &agenthost.ModelBridge{Adapter: r.Model.Adapter, Instructions: r.Model.Instructions, Vendor: r.Model.Vendor}
		}
		if r.Name == "" || !utf8.ValidString(r.Name) || r.Name == "echo" || r.Name == "demo" || factories[r.Name] != nil || r.Factory == nil {
			return mediaworker.AgentConfig{}, fmt.Errorf("%w: invalid or duplicate registration %q", agent.ErrIncompatibleAgent, r.Name)
		}
		bounds := agenthost.Bounds(r.Limits)
		if err := mediaworker.ValidateVideoInput(r.Video); err != nil {
			return mediaworker.AgentConfig{}, fmt.Errorf("registration %q: %w", r.Name, err)
		}
		f := agenthost.Factory(agenthost.Registration{Name: r.Name, Factory: r.Factory, Tasks: r.Tasks, SkipDrainWait: r.SkipDrainWait, Bounds: bounds, Video: r.Video, Model: model})
		for kind, handler := range r.Tasks {
			if kind == "" || !utf8.ValidString(kind) || handler == nil {
				return mediaworker.AgentConfig{}, fmt.Errorf("%w: invalid task kind %q", agent.ErrIncompatibleAgent, kind)
			}
		}
		for _, kind := range r.SkipDrainWait {
			if kind == "" || !utf8.ValidString(kind) || r.Tasks[kind] == nil {
				return mediaworker.AgentConfig{}, fmt.Errorf("%w: invalid skip-drain-wait task kind %q", agent.ErrIncompatibleAgent, kind)
			}
		}
		factories[r.Name] = f
	}
	profile := mediaworker.Config{Agent: mediaworker.AgentConfig{Registrations: factories}, SnapshotLimits: limits, SplitCheckpoints: len(split) > 0 && split[0]}
	if err := mediaworker.ValidateModelBridges(profile); err != nil {
		return mediaworker.AgentConfig{}, err
	}
	if err := mediaworker.ValidateSnapshotProfiles(profile); err != nil {
		return mediaworker.AgentConfig{}, err
	}
	cfg, err := selectAgent(selected)
	if factories[selected] != nil {
		cfg.Default = selected
		err = nil
	}
	if err != nil {
		return cfg, invalidAgentName(selected, factories)
	}
	cfg.Registrations = factories
	return cfg, nil
}
