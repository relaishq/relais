package sessionstore

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

func TestRedisOwnersNeedsNoSnapshotKey(t *testing.T) {
	full := testRedis(t)
	t.Setenv("RELAIS_SESSIONSTORE_KEY", "not-an-encryption-key")
	owners, err := NewRedisOwners(context.Background(), storage.RedisConfig{Addr: full.client.(*redis.Client).Options().Addr, Prefix: full.prefix})
	require.NoError(t, err)
	defer func() { require.NoError(t, owners.Close()) }()
	_, hasStateAPI := any(owners).(Store)
	require.False(t, hasStateAPI)
	require.Empty(t, owners.leases.keysByID, "owner reader has no decryption keys")
	ctx := context.Background()
	a := fixtureOwner("w11111")
	b := fixtureOwner("w11112")
	lease, err := full.Claim(ctx, "owner-only", a, time.Minute)
	require.NoError(t, err)
	require.NoError(t, full.PutState(ctx, lease, []byte("encrypted state")))
	addr, err := owners.Owner(ctx, lease.SessionID)
	require.NoError(t, err)
	require.Equal(t, a, addr)
	lease, err = full.Transfer(ctx, lease, b, time.Minute)
	require.NoError(t, err)
	addr, err = owners.Owner(ctx, lease.SessionID)
	require.NoError(t, err)
	require.Equal(t, b, addr)
	_, err = full.Renew(ctx, lease, time.Millisecond)
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)
	_, err = owners.Owner(ctx, lease.SessionID)
	require.ErrorIs(t, err, ErrNotFound)
}

// Only a gate that no reservation has used, or that a committed stop closed,
// has no generation. A host turns itself off on that answer, so every other
// shape is an error and not an idle store.
func TestIdleGateRefusesUnknownStates(t *testing.T) {
	r := testRedis(t)
	owners, key := &RedisOwners{leases: r}, r.controlKey()+":wake"
	for name, tc := range map[string]struct {
		fields []any
		want   IdleObservation
		bad    bool
	}{
		"unused":                                {},
		"committed stop":                        {fields: []any{"sequence", "3", "proposed", "0"}, want: IdleObservation{Sequence: 3}},
		"first reservation":                     {fields: []any{"generation", "g"}, want: IdleObservation{Generation: "g"}},
		"active":                                {fields: []any{"generation", "g", "sequence", "3", "proposed", "0"}, want: IdleObservation{Generation: "g", Sequence: 3}},
		"open proposal":                         {fields: []any{"generation", "g", "sequence", "3", "proposed", "1"}, want: IdleObservation{Generation: "g", Sequence: 3, Proposed: true}},
		"interrupted commit":                    {fields: []any{"sequence", "3", "proposed", "1"}, bad: true},
		"no generation, no proposal state":      {fields: []any{"sequence", "3"}, bad: true},
		"no generation, proposal, no sequence":  {fields: []any{"proposed", "1"}, bad: true},
		"no generation, only a closed proposal": {fields: []any{"proposed", "0"}, bad: true},
		"empty generation":                      {fields: []any{"generation", "", "sequence", "3", "proposed", "0"}, bad: true},
		"unknown proposal state":                {fields: []any{"generation", "g", "sequence", "3", "proposed", "yes"}, bad: true},
		"unknown sequence":                      {fields: []any{"sequence", "x", "proposed", "0"}, bad: true},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, r.client.Del(t.Context(), key).Err())
			if len(tc.fields) != 0 {
				require.NoError(t, r.client.HSet(t.Context(), key, tc.fields...).Err())
			}
			got, err := owners.IdleGate(t.Context())
			require.Equal(t, tc.bad, err != nil, "%v", err)
			require.Equal(t, tc.want, got)
		})
	}
}
