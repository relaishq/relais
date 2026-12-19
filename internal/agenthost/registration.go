// Package agenthost carries public workerapp registrations to the v2 host.
package agenthost

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
)

// Bounds are the resolved effective registration limits.
type Bounds struct {
	MaxStateBytes    int
	MaxHistoryBytes  int `json:",omitempty"`
	MaxPendingBytes  int
	MaxMailboxBytes  int
	MaxActiveTasks   int
	MaxAudioBytes    int
	MaxAudioDuration time.Duration
}

type Registration struct {
	Name          string
	Factory       agent.Factory
	TaskKinds     []string
	Tasks         map[string]agent.TaskHandler
	SkipDrainWait []string
	Bounds        Bounds
	// Declared retains the app declaration before resolving host defaults.
	Declared agent.Limits
	// Video declares decoded video input (ADR 0019). It is worker-local: it is
	// not part of the persisted registration identity.
	Video *agent.VideoInputConfig
	// Model makes this a model-bridge registration (ADR 0021): the host joins
	// the caller to a hosted realtime model and Factory is ModelBridgeFactory.
	Model *ModelBridge
}

// ModelBridge is a model-bridge registration's worker-local configuration.
// The adapter's Name is part of the persisted identity; the key it holds
// never leaves the worker.
type ModelBridge struct {
	Adapter      realtime.Adapter
	Instructions string
	// Vendor is adapter-only and opaque to the host (realtime.OpenRequest).
	Vendor json.RawMessage
}

// ModelBridgeFactory is the actor agent of a model-bridge registration. The
// host owns the model session outside the actor; the actor accepts the
// call's lifecycle events and keeps the call's encoded text history, which
// the host sets through Restore, so every Save carries it.
func ModelBridgeFactory(agent.FactoryArgs) agent.Agent { return &modelBridgeAgent{} }

type modelBridgeAgent struct{ history []byte }

func (*modelBridgeAgent) Handle(context.Context, agent.Event) (agent.Effects, error) {
	return agent.Effects{}, nil
}
func (a *modelBridgeAgent) Save(context.Context) (agent.State, error) {
	return agent.State{Version: 1, History: slices.Clone(a.history)}, nil
}
func (a *modelBridgeAgent) Restore(_ context.Context, state agent.State) error {
	if state.Version != 1 || len(state.Bytes) != 0 {
		return agent.ErrVersion
	}
	a.history = slices.Clone(state.History)
	return nil
}

// Factory carries a registration through the existing legacy configuration
// field. Only the v2 host unwraps it; it cannot accidentally behave like Echo.
func Factory(r Registration) legacy.Factory {
	r.Declared = agent.Limits(r.Bounds)
	r.Tasks = maps.Clone(r.Tasks)
	if r.Video != nil {
		video := *r.Video
		r.Video = &video
	}
	if r.Model != nil {
		model := *r.Model
		model.Vendor = slices.Clone(model.Vendor)
		r.Model = &model
	}
	r.SkipDrainWait = slices.Clone(r.SkipDrainWait)
	r.TaskKinds = slices.Clone(r.TaskKinds)
	for kind := range r.Tasks {
		r.TaskKinds = append(r.TaskKinds, kind)
	}
	slices.Sort(r.TaskKinds)
	r.TaskKinds = slices.Compact(r.TaskKinds)
	r.Bounds = r.Bounds.Defaults()
	return func(string) legacy.Agent { return &Adapter{Registration: r} }
}

// Defaults resolves the host defaults while retaining the original declaration.
func (b Bounds) Defaults() Bounds {
	if b.MaxStateBytes == 0 {
		b.MaxStateBytes = 1 << 10
	}
	if b.MaxPendingBytes == 0 {
		b.MaxPendingBytes = 2 << 10
	}
	if b.MaxMailboxBytes == 0 {
		b.MaxMailboxBytes = 1 << 20
	}
	if b.MaxActiveTasks == 0 {
		b.MaxActiveTasks = 4
	}
	return b
}

type Adapter struct{ Registration Registration }

var errAdapter = errors.New("agent: v2 requires the event host")

func (*Adapter) Process(context.Context, legacy.Input) (legacy.Output, error) {
	return legacy.Output{}, errAdapter
}
func (*Adapter) Save(context.Context) (legacy.State, error)        { return legacy.State{}, errAdapter }
func (*Adapter) Restore(context.Context, legacy.State) error       { return errAdapter }
func (*Adapter) Resume(context.Context, legacy.ResumeNotice) error { return errAdapter }
