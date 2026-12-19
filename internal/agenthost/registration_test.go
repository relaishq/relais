package agenthost

import (
	"context"
	"testing"

	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

// The model-bridge actor keeps the history the host sets through Restore,
// so every later Save, and so every later accepted event, carries it.
func TestModelBridgeActorKeepsHistory(t *testing.T) {
	ctx := context.Background()
	a := ModelBridgeFactory(agent.FactoryArgs{})
	state, err := a.Save(ctx)
	require.NoError(t, err)
	require.Equal(t, agent.State{Version: 1}, state)
	history := []byte(`[{"s":"user","t":"hi","g":1,"m":0}]`)
	require.NoError(t, a.Restore(ctx, agent.State{Version: 1, History: history}))
	history[0] = 'x' // the actor keeps its own copy
	state, err = a.Save(ctx)
	require.NoError(t, err)
	require.Equal(t, `[{"s":"user","t":"hi","g":1,"m":0}]`, string(state.History))
	_, err = a.Handle(ctx, agent.Event{Kind: agent.Started})
	require.NoError(t, err)
	state, _ = a.Save(ctx)
	require.Equal(t, `[{"s":"user","t":"hi","g":1,"m":0}]`, string(state.History), "events do not drop it")
	require.ErrorIs(t, a.Restore(ctx, agent.State{Version: 2}), agent.ErrVersion)
	require.ErrorIs(t, a.Restore(ctx, agent.State{Version: 1, Bytes: []byte{1}}), agent.ErrVersion)
}
