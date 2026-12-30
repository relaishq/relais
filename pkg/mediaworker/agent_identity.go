package mediaworker

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"runtime/debug"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/pkg/agent/v2"
)

// opaqueAgent names a legacy factory, which has no registration to compare.
const opaqueAgent = "legacy"

// agentIdentity names the agent of new calls. Workers with the same identity
// can take over each other's calls: it covers what a restore compares, and the
// build, because only the application knows its state version. The built-in
// echo agent has no identity.
func agentIdentity(cfg Config) string {
	if cfg.Agent.Default == "" {
		if cfg.Agent.Factory == nil {
			return ""
		}
		return opaqueAgent
	}
	r := cfg.Agent.Registrations[cfg.Agent.Default]("").(*agenthost.Adapter).Registration
	limits := cfg.SnapshotLimits.defaults()
	if cfg.SplitCheckpoints {
		limits = cfg.SnapshotLimits.splitDefaults()
	}
	id := struct {
		Name, Contract, Model, Build string
		TaskKinds                    []string
		Declared                     agent.Limits
		Bounds                       agenthost.Bounds
		SnapshotBytes                int
		Split                        bool
	}{Name: r.Name, Contract: v2Contract, TaskKinds: r.TaskKinds, Declared: r.Declared,
		Bounds: effectiveAgentBounds(r.Declared, limits, cfg.SplitCheckpoints), SnapshotBytes: limits.MaxBytes, Split: cfg.SplitCheckpoints}
	if r.Model != nil {
		id.Model = r.Model.Adapter.Name()
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		id.Build = info.Main.Path + "@" + info.Main.Version
	}
	data, err := json.Marshal(id)
	if err != nil {
		panic(err) // plain strings and numbers
	}
	return fmt.Sprintf("%s#%x", r.Name, sha256.Sum256(data))[:len(r.Name)+13]
}
