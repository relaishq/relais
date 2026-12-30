package mediaworker

import (
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/agent/v2"
	"github.com/stretchr/testify/require"
)

func TestAgentIdentity(t *testing.T) {
	config := func(change func(*Config, *agenthost.Registration)) Config {
		r := agenthost.Registration{Name: "voice/v1", Tasks: map[string]agent.TaskHandler{"reply": nil}}
		var cfg Config
		change(&cfg, &r)
		cfg.Agent.Default, cfg.Agent.Registrations = r.Name, map[string]legacy.Factory{r.Name: agenthost.Factory(r)}
		return cfg
	}
	base := agentIdentity(config(func(*Config, *agenthost.Registration) {}))
	require.True(t, strings.HasPrefix(base, "voice/v1#"), base)
	require.Len(t, base, len("voice/v1#")+12)
	require.Equal(t, base, agentIdentity(config(func(c *Config, _ *agenthost.Registration) {
		c.SnapshotLimits = SnapshotLimits{}.defaults()
	})), "the written defaults are the same settings")
	seen := map[string]string{base: "base"}
	for name, change := range map[string]func(*Config, *agenthost.Registration){
		"name":     func(_ *Config, r *agenthost.Registration) { r.Name = "voice/v2" },
		"tasks":    func(_ *Config, r *agenthost.Registration) { r.TaskKinds = []string{"speech"} },
		"limits":   func(_ *Config, r *agenthost.Registration) { r.Bounds.MaxStateBytes = 512 },
		"split":    func(c *Config, _ *agenthost.Registration) { c.SplitCheckpoints = true },
		"snapshot": func(c *Config, _ *agenthost.Registration) { c.SnapshotLimits.MaxBytes = 7000 },
	} {
		id := agentIdentity(config(change))
		require.Empty(t, seen[id], "%s has the identity of another agent", name)
		seen[id] = name
	}
	require.Empty(t, agentIdentity(Config{}), "echo reports nothing, so its status is unchanged")
	require.Equal(t, opaqueAgent, agentIdentity(Config{Agent: AgentConfig{Factory: func(string) legacy.Agent {
		t.Fatal("probed a legacy factory")
		return nil
	}}}))

	w, err := New(config(func(*Config, *agenthost.Registration) {}))
	require.NoError(t, err)
	defer w.Close()
	require.Equal(t, base, w.StatusSnapshot().Agent)
}
