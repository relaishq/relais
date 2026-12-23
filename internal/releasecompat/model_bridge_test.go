package releasecompat

import (
	"maps"
	"strings"
	"testing"
)

// withModelBridge is m as the reviewed manifest of a custom build that
// registers a model bridge as model/v1. The published manifest lists neither
// the agent nor the profile, because no released binary registers one.
func withModelBridge(m Manifest) Manifest {
	m.Agents = append(m.Agents, Agent{Name: "model/v1", Identity: "model-bridge:adapter/v1", Limits: "default", Reads: []uint32{1}, Writes: []uint32{1}})
	m.Roles["worker"]["model-bridge"] = Profile{Formats: maps.Clone(m.Roles["worker"]["split"].Formats)}
	return m
}

// modelPool is testPool with the two workers' profiles. A model-bridge worker
// lists its registration.
func modelPool(m Manifest, target string, profiles ...string) Pool {
	p := testPool(m)
	p.TargetWorkerProfile = target
	for i := range p.Participants {
		if w := &p.Participants[i]; w.Role == "worker" {
			w.Profile, profiles = profiles[0], profiles[1:]
			if w.Profile == "model-bridge" {
				w.Agents = []string{"echo", "model/v1"}
			}
		}
	}
	return p
}

// ADR 0021 "Compatibility": a pool has the model bridge on every worker or on
// none, in the inventory and at every step of the plan.
func TestModelBridgePoolIsNeverMixed(t *testing.T) {
	m, next := withModelBridge(testManifest(t, "0.3.1")), withModelBridge(testManifest(t, "0.4.0"))
	for _, tc := range []struct {
		name    string
		target  string
		workers [2]string
		refused string
	}{
		{"every worker", "model-bridge", [2]string{"model-bridge", "model-bridge"}, ""},
		{"no worker", "split", [2]string{"split", "split"}, ""},
		{"one worker, kept", "model-bridge", [2]string{"model-bridge", "split"}, "agent_incompatible"},
		{"one worker, removed", "split", [2]string{"split", "model-bridge"}, "agent_incompatible"},
		{"rolled into a live pool", "model-bridge", [2]string{"split", "split"}, "agent_incompatible"},
		{"rolled out of a live pool", "split", [2]string{"model-bridge", "model-bridge"}, "agent_incompatible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, op := range []struct {
				name     string
				from, to Manifest
			}{{"upgrade", m, next}, {"rollback", next, m}} {
				v := Preflight(modelPool(op.from, tc.target, tc.workers[:]...), op.to, op.name)
				if tc.refused != "" {
					requireRefused(t, v, tc.refused)
				} else if !v.Allowed || len(v.Steps) != 6 {
					t.Fatalf("%s: %+v", op.name, v.Refusal)
				}
				for _, step := range v.Steps {
					if step.Role == "worker" && step.Profile != tc.target {
						t.Fatalf("%s: %s runs as %s, not %s", op.name, step.Participant, step.Profile, tc.target)
					}
				}
			}
		})
	}
}

// The agent inventory refuses a mixed pool too, when the workers keep the
// split profile.
func TestMixedModelBridgeAgentsRefuse(t *testing.T) {
	m, next := withModelBridge(testManifest(t, "0.3.1")), withModelBridge(testManifest(t, "0.4.0"))
	pool := modelPool(m, "split", "split", "split")
	for i := range pool.Participants {
		if pool.Participants[i].Role == "worker" {
			pool.Participants[i].Agents = []string{"echo", "model/v1"}
			break
		}
	}
	requireRefused(t, Preflight(pool, next, "upgrade"), "agent_incompatible")
}

// v0.5.0 has no model bridge: it cannot take over a model-bridge pool, in
// place or as one worker of it. This release's own manifest does not offer the
// profile either, because its worker registers no model bridge.
func TestModelBridgePoolRefusesPublishedV050(t *testing.T) {
	old := publishedManifest(t, "0.5.0")
	stock, err := Generate("../..", "0.5.1", strings.Repeat("f", 40), old.OS, old.Arch)
	if err != nil {
		t.Fatal(err)
	}
	requireRefused(t, Preflight(modelPool(stock, "model-bridge", "model-bridge", "model-bridge"), stock, "upgrade"), "unknown_profile")

	next := withModelBridge(stock)
	pool := modelPool(next, "model-bridge", "model-bridge", "model-bridge")
	if v := Preflight(pool, next, "upgrade"); !v.Allowed {
		t.Fatal(v.Refusal)
	}
	requireRefused(t, Preflight(pool, old, "rollback"), "unknown_profile")

	mixed := modelPool(next, "model-bridge", "model-bridge", "split")
	for i := range mixed.Participants {
		if p := &mixed.Participants[i]; p.Profile == "split" {
			p.Version, p.Commit, p.Manifest = old.Version, old.Commit, old
		}
	}
	requireRefused(t, Preflight(mixed, next, "upgrade"), "agent_incompatible")
}
