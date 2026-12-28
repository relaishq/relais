package sessionstore

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// RequirementState is what one startup check could establish. A setting that
// the service hides is unverified, never met.
type RequirementState string

const (
	RequirementMet        RequirementState = "met"
	RequirementNotMet     RequirementState = "not-met"
	RequirementUnverified RequirementState = "unverified"
)

// Requirement is one store requirement of ADR 0017 and the reason for its state.
type Requirement struct {
	State  RequirementState `json:"state"`
	Detail string           `json:"detail"`
}

// Requirements reports what a store shows about itself at one moment. It can
// find a gap; it cannot prove command routing, failover behavior, clock skew or
// latency.
type Requirements struct {
	// Level is no-known-gap, weaker-during-failover, unsupported or unverified.
	Level     string    `json:"level"`
	CheckedAt time.Time `json:"checked_at"`
	// Eviction: the store never evicts state to free memory.
	Eviction Requirement `json:"eviction"`
	// PrimaryRole: the nodes that answered call themselves primaries.
	PrimaryRole Requirement `json:"primary_role"`
	// Durability: no setting shows that acknowledged writes can be lost.
	Durability Requirement `json:"durability"`
}

// requirementsLimit bounds the whole check, because it delays a control
// restart. An unfinished check is unverified.
const requirementsLimit = time.Second

// Requirements reads the settings that every primary shows through INFO and
// CONFIG GET. A refused or failed read is not an error: it leaves the
// requirement unverified.
func (r *Redis) Requirements(ctx context.Context) Requirements {
	ctx, cancel := context.WithTimeout(ctx, requirementsLimit)
	defer cancel()
	var mu sync.Mutex
	var nodes []Requirements
	check := func(ctx context.Context, node *redis.Client) error {
		found := nodeRequirements(readNodeSettings(ctx, node))
		mu.Lock()
		defer mu.Unlock()
		nodes = append(nodes, found)
		return nil
	}
	var err error
	switch client := r.client.(type) {
	case *redis.ClusterClient:
		err = client.ForEachMaster(ctx, check)
	case *redis.Client:
		err = check(ctx, client)
	}
	if err == nil && len(nodes) == 0 {
		err = errors.New("no primary found")
	}
	if err != nil {
		unread := Requirement{RequirementUnverified, "cannot list the store's primaries"}
		nodes = []Requirements{{Eviction: unread, PrimaryRole: unread, Durability: unread}}
	}
	worst := nodes[0]
	for _, node := range nodes[1:] {
		worst.Eviction = worse(worst.Eviction, node.Eviction)
		worst.PrimaryRole = worse(worst.PrimaryRole, node.PrimaryRole)
		worst.Durability = worse(worst.Durability, node.Durability)
	}
	worst.Level, worst.CheckedAt = worst.level(), time.Now().UTC()
	return worst
}

func worse(a, b Requirement) Requirement {
	rank := map[RequirementState]int{RequirementUnverified: 1, RequirementNotMet: 2}
	if rank[b.State] > rank[a.State] {
		return b
	}
	return a
}

func (r Requirements) level() string {
	switch {
	case r.Eviction.State == RequirementNotMet || r.PrimaryRole.State == RequirementNotMet:
		return "unsupported"
	case r.Durability.State == RequirementNotMet:
		return "weaker-during-failover"
	case r.Eviction.State == RequirementUnverified || r.PrimaryRole.State == RequirementUnverified || r.Durability.State == RequirementUnverified:
		return "unverified"
	}
	return "no-known-gap"
}

// readNodeSettings returns the INFO fields and CONFIG values one primary shows,
// and why a command showed none.
func readNodeSettings(ctx context.Context, node *redis.Client) (settings map[string]string, info, config string) {
	settings = map[string]string{}
	pipe := node.Pipeline()
	text := pipe.Info(ctx)
	// Two globs: servers before Redis 7 take one pattern in each command.
	policy, appendFile := pipe.ConfigGet(ctx, "maxmemory-policy"), pipe.ConfigGet(ctx, "*append*")
	_, _ = pipe.Exec(ctx) // each command keeps its own error
	for line := range strings.Lines(text.Val()) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			settings[key] = value
		}
	}
	if value := settings["maxmemory_policy"]; value != "" {
		settings["maxmemory-policy"] = value
	}
	maps.Copy(settings, policy.Val())
	maps.Copy(settings, appendFile.Val())
	return settings, unreadReason("INFO", text.Err()), unreadReason("CONFIG GET", appendFile.Err())
}

// unreadReason omits the service's own error text, which can hold a secret.
func unreadReason(command string, err error) string {
	var refused redis.Error
	switch {
	case err == nil:
		return "the store does not show this setting in " + command
	case errors.As(err, &refused):
		return "the store refused " + command
	}
	return "the store did not answer " + command
}

func nodeRequirements(settings map[string]string, info, config string) Requirements {
	r := Requirements{
		Eviction:    Requirement{RequirementUnverified, info},
		PrimaryRole: Requirement{RequirementUnverified, info},
		Durability:  Requirement{RequirementMet, "every write is synced to disk, no replica connected"},
	}
	switch policy := settings["maxmemory-policy"]; policy {
	case "":
	case "noeviction":
		r.Eviction = Requirement{RequirementMet, "maxmemory-policy=noeviction"}
	default:
		r.Eviction = Requirement{RequirementNotMet, "maxmemory-policy=" + policy + " can delete call state"}
	}
	switch role := settings["role"]; role {
	case "":
	case "master":
		r.PrimaryRole = Requirement{RequirementMet, "role=master"}
	default:
		r.PrimaryRole = Requirement{RequirementNotMet, "role=" + role}
	}
	// A known gap decides before a hidden setting does.
	var gaps, hidden []string
	for _, want := range []struct{ name, value, source string }{
		{"appendonly", "yes", config},
		{"appendfsync", "always", config},
		{"no-appendfsync-on-rewrite", "no", config},
		{"aof_enabled", "1", info},
		{"aof_last_write_status", "ok", info},
		{"connected_slaves", "0", info},
	} {
		switch value := settings[want.name]; value {
		case want.value:
		case "":
			hidden = append(hidden, want.source)
		default:
			gaps = append(gaps, want.name+"="+value)
		}
	}
	if len(gaps) > 0 {
		r.Durability = Requirement{RequirementNotMet, "a crash or failover can lose acknowledged writes: " + strings.Join(gaps, " ")}
	} else if len(hidden) > 0 {
		r.Durability = Requirement{RequirementUnverified, hidden[0]}
	}
	return r
}
