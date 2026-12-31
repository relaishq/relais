package mediaworker

import (
	"os"
	"path/filepath"
	"runtime/debug"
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
		"moves":    func(c *Config, _ *agenthost.Registration) { c.SnapshotLimits.MoveBytesTotal = 8 << 20 },
	} {
		id := agentIdentity(config(change))
		require.Empty(t, seen[id], "%s has the identity of another agent", name)
		seen[id] = name
	}
	require.Empty(t, agentIdentity(Config{}), "echo reports nothing, so its status is unchanged")
	opaque := Config{Agent: AgentConfig{Factory: func(string) legacy.Agent {
		t.Fatal("probed a legacy factory")
		return nil
	}}}
	require.Regexp(t, "^legacy#[0-9a-f]{12}$", agentIdentity(opaque))
	state := opaque
	state.Agent.MaxStateBytes = legacy.DefaultMaxStateBytes
	require.Equal(t, agentIdentity(opaque), agentIdentity(state), "the written default is the same setting")
	state.Agent.MaxStateBytes++
	require.NotEqual(t, agentIdentity(opaque), agentIdentity(state))
	split := opaque
	split.SplitCheckpoints = true
	require.NotEqual(t, agentIdentity(opaque), agentIdentity(split))

	w, err := New(config(func(*Config, *agenthost.Registration) {}))
	require.NoError(t, err)
	defer w.Close()
	require.Equal(t, base, w.StatusSnapshot().Agent)
}

// Two development builds have the same version and can have different source.
func TestBuildIdentity(t *testing.T) {
	executable := func(content string) func() (string, error) {
		path := filepath.Join(t.TempDir(), "worker")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return func() (string, error) { return path, nil }
	}
	build := func(version, modified string) *debug.BuildInfo {
		return &debug.BuildInfo{Path: "example.com/app/cmd/worker", Main: debug.Module{Path: "example.com/app", Version: version}, Settings: []debug.BuildSetting{{Key: "vcs.modified", Value: modified}}}
	}
	release := build("v1.2.3", "false")
	require.Equal(t, "example.com/app/cmd/worker@v1.2.3", buildIdentity(release, executable("a")))
	release.Path = "example.com/app/cmd/other"
	require.Equal(t, "example.com/app/cmd/other@v1.2.3", buildIdentity(release, executable("a")), "one module can have more programs")
	for name, info := range map[string]*debug.BuildInfo{
		"missing": nil, "no-version": build("", "false"), "devel": build("(devel)", "false"),
		"modified": build("v1.2.3", "true"), "dirty": build("v1.2.3+dirty", "false"),
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, buildIdentity(info, executable("a")), buildIdentity(info, executable("a")))
			require.NotEqual(t, buildIdentity(info, executable("a")), buildIdentity(info, executable("b")))
		})
	}
	unreadable := func() (string, error) { return "", os.ErrNotExist }
	require.NotEqual(t, buildIdentity(nil, unreadable), buildIdentity(nil, unreadable), "an unknown build equals no other")
}
