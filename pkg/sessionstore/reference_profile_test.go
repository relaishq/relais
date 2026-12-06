//go:build storeprofile

package sessionstore

import (
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/stretchr/testify/require"
)

// Verify the dedicated endpoint before any contract fixture writes to it.
func TestReferenceRedisProfile(t *testing.T) {
	addr := redistestenv.Address(t)
	require.NotEmpty(t, addr, "reference qualification requires a dedicated Redis endpoint")
	client := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := t.Context()
	for section, fields := range map[string][]string{
		"server":      {"redis_mode:standalone"},
		"replication": {"role:master", "connected_slaves:0"},
		"persistence": {"aof_enabled:1", "aof_last_write_status:ok"},
	} {
		info, err := client.Info(ctx, section).Result()
		require.NoError(t, err)
		for _, field := range fields {
			require.Contains(t, strings.Split(info, "\r\n"), field)
		}
	}
	for key, want := range map[string]string{
		"appendonly": "yes", "appendfsync": "always",
		"no-appendfsync-on-rewrite": "no", "maxmemory-policy": "noeviction",
	} {
		config, err := client.ConfigGet(ctx, key).Result()
		require.NoError(t, err)
		require.Equal(t, want, config[key], key)
	}
}
