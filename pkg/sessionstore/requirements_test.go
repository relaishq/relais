package sessionstore

import (
	"context"
	"crypto/rand"
	"maps"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRequirementsFromNodeSettings(t *testing.T) {
	const met, notMet, unverified = RequirementMet, RequirementNotMet, RequirementUnverified
	for _, tc := range []struct {
		name                       string
		change                     map[string]string // "" hides a setting
		eviction, role, durability RequirementState
		level                      string
	}{
		{"synced single primary", nil, met, met, met, "no-known-gap"},
		{"append file off", map[string]string{"appendonly": "no"}, met, met, notMet, "weaker-during-failover"},
		{"append file not active", map[string]string{"aof_enabled": "0"}, met, met, notMet, "weaker-during-failover"},
		{"append file write failed", map[string]string{"aof_last_write_status": "err"}, met, met, notMet, "weaker-during-failover"},
		{"synced each second", map[string]string{"appendfsync": "everysec"}, met, met, notMet, "weaker-during-failover"},
		{"no sync during a rewrite", map[string]string{"no-appendfsync-on-rewrite": "yes"}, met, met, notMet, "weaker-during-failover"},
		{"replica connected", map[string]string{"connected_slaves": "1"}, met, met, notMet, "weaker-during-failover"},
		{"hidden sync mode", map[string]string{"appendfsync": ""}, met, met, unverified, "unverified"},
		{"hidden replicas", map[string]string{"connected_slaves": ""}, met, met, unverified, "unverified"},
		{"known gap beside a hidden setting", map[string]string{"appendonly": "no", "appendfsync": ""}, met, met, notMet, "weaker-during-failover"},
		{"known gap beside a hidden role", map[string]string{"appendonly": "no", "role": ""}, met, unverified, notMet, "weaker-during-failover"},
		{"eviction on", map[string]string{"maxmemory-policy": "volatile-lru"}, notMet, met, met, "unsupported"},
		{"eviction hidden", map[string]string{"maxmemory-policy": ""}, unverified, met, met, "unverified"},
		{"replica endpoint", map[string]string{"role": "slave"}, met, notMet, met, "unsupported"},
		{"role hidden", map[string]string{"role": ""}, met, unverified, met, "unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := map[string]string{
				"maxmemory-policy": "noeviction", "role": "master", "connected_slaves": "0", "aof_enabled": "1", "aof_last_write_status": "ok",
				"appendonly": "yes", "appendfsync": "always", "no-appendfsync-on-rewrite": "no",
			}
			maps.Copy(settings, tc.change)
			got := nodeRequirements(settings, "", "")
			require.Equal(t, tc.eviction, got.Eviction.State)
			require.Equal(t, tc.role, got.PrimaryRole.State)
			require.Equal(t, tc.durability, got.Durability.State)
			require.Equal(t, tc.level, got.level())
		})
	}
}

func TestWorstNodeDecidesRequirement(t *testing.T) {
	met, hidden, notMet := Requirement{State: RequirementMet}, Requirement{State: RequirementUnverified}, Requirement{State: RequirementNotMet}
	require.Equal(t, hidden, worse(met, hidden))
	require.Equal(t, notMet, worse(notMet, hidden))
	require.Equal(t, notMet, worse(hidden, notMet))
}

func TestRedisRequirements(t *testing.T) {
	forComponentRedis(t, func(t *testing.T, r *Redis) {
		got := r.Requirements(t.Context())
		require.Equal(t, RequirementMet, got.Eviction.State, got.Eviction.Detail)
		require.Equal(t, RequirementMet, got.PrimaryRole.State, got.PrimaryRole.Detail)
		// Only the reference profile has an append file, and it syncs every write.
		want := RequirementNotMet
		if single, ok := r.client.(*redis.Client); ok && single.ConfigGet(t.Context(), "appendonly").Val()["appendonly"] == "yes" {
			want = RequirementMet
		}
		require.Equal(t, want, got.Durability.State, got.Durability.Detail)
		require.False(t, got.CheckedAt.IsZero())
	})
}

// A managed service or a restricted user can refuse both reads.
func TestRedisRequirementsWithoutPermission(t *testing.T) {
	r := testRedis(t)
	admin := r.client.(*redis.Client)
	user, password := "limited-"+rand.Text(), rand.Text()
	require.NoError(t, admin.Do(t.Context(), "ACL", "SETUSER", user, "on", ">"+password, "-@all", "+ping").Err())
	t.Cleanup(func() { _ = admin.Do(t.Context(), "ACL", "DELUSER", user).Err() })
	options := *admin.Options()
	options.Username, options.Password = user, password
	limited := redis.NewClient(&options)
	t.Cleanup(func() { _ = limited.Close() })
	r = &Redis{client: limited}
	got := r.Requirements(t.Context())
	require.Equal(t, "unverified", got.Level)
	require.Equal(t, Requirement{RequirementUnverified, "the store refused INFO"}, got.Eviction)
	require.Equal(t, got.Eviction, got.PrimaryRole)
	require.Equal(t, Requirement{RequirementUnverified, "the store refused CONFIG GET"}, got.Durability)

	// A service can refuse INFO and still show its eviction policy in CONFIG.
	require.NoError(t, admin.Do(t.Context(), "ACL", "SETUSER", user, "+config|get").Err())
	got = r.Requirements(t.Context())
	require.Equal(t, RequirementMet, got.Eviction.State, got.Eviction.Detail)
	require.Equal(t, RequirementUnverified, got.PrimaryRole.State)

	stopped, stop := context.WithCancel(t.Context())
	stop()
	require.Equal(t, "the store did not answer INFO", r.Requirements(stopped).Eviction.Detail)
}
