package mediaworker

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/pkg/agent/v2"
)

// agentIdentity names the agent of new calls. Workers with the same identity
// can take over each other's calls: it covers what a restore can refuse, and
// the build, because only the application knows its state version. The built-in
// echo agent has no identity.
func agentIdentity(cfg Config) string {
	id := struct {
		Contract, Model, Build string
		TaskKinds              []string
		Declared               agent.Limits
		Bounds                 agenthost.Bounds
		Limits                 SnapshotLimits
		Split                  bool
	}{Limits: cfg.SnapshotLimits.defaults(), Split: cfg.SplitCheckpoints}
	if cfg.SplitCheckpoints {
		id.Limits = cfg.SnapshotLimits.splitDefaults()
	}
	name := cfg.Agent.Default
	switch {
	case name != "":
		r := cfg.Agent.Registrations[name]("").(*agenthost.Adapter).Registration
		name, id.Contract, id.TaskKinds, id.Declared = r.Name, v2Contract, r.TaskKinds, r.Declared
		id.Bounds = effectiveAgentBounds(r.Declared, id.Limits, cfg.SplitCheckpoints)
		if r.Model != nil {
			id.Model = r.Model.Adapter.Name()
		}
	case cfg.Agent.Factory != nil:
		name = "legacy" // it has no registration to compare
		id.Bounds.MaxStateBytes = cfg.Agent.defaults().MaxStateBytes
	default:
		return ""
	}
	id.Build = runningBuild()
	data, err := json.Marshal(id)
	if err != nil {
		panic(err) // plain strings and numbers
	}
	return fmt.Sprintf("%s#%x", name, sha256.Sum256(data))[:len(name)+13]
}

var runningBuild = sync.OnceValue(func() string {
	info, _ := debug.ReadBuildInfo()
	return buildIdentity(info, os.Executable)
})

// buildIdentity is the program and module version of a release. Other builds can have the
// same version and different source, so their executable is compared.
func buildIdentity(info *debug.BuildInfo, executable func() (string, error)) string {
	if info != nil && info.Main.Version != "" && info.Main.Version != "(devel)" && !strings.HasSuffix(info.Main.Version, "+dirty") {
		modified := false
		for _, setting := range info.Settings {
			modified = modified || setting.Key == "vcs.modified" && setting.Value == "true"
		}
		if !modified {
			return info.Path + "@" + info.Main.Version
		}
	}
	unknown := rand.Text() // equal to no other build
	path, err := executable()
	if err != nil {
		return unknown
	}
	file, err := os.Open(path)
	if err != nil {
		return unknown
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return unknown
	}
	return fmt.Sprintf("%x", digest.Sum(nil))
}
