package sessionstore

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Supply an unsigned candidate at the script boundary. The normal Redis INCR
// allocator is signed. This checks parsing and fencing of stored epochs.
func TestRedisUnsignedEpochFencesAdjacentOwner(t *testing.T) {
	r := testRedis(t)
	ctx := t.Context()
	const epoch = uint64(1<<63 + 1)
	_, err := r.run(ctx, "claim", "unsigned", fixtureOwner("w1234").String(), strconv.FormatUint(epoch, 10), time.Minute)
	require.NoError(t, err)
	current, err := r.Get(ctx, "unsigned")
	require.NoError(t, err)
	require.Equal(t, epoch, current.Epoch)
	require.NoError(t, r.PutState(ctx, current, []byte("current")))
	stale := current
	stale.Epoch--
	require.ErrorIs(t, r.PutState(ctx, stale, []byte("stale")), ErrLeaseLost)
	require.NoError(t, r.Release(ctx, stale))
	got, err := r.GetState(ctx, "unsigned")
	require.NoError(t, err)
	require.Equal(t, []byte("current"), got)
	require.NoError(t, r.Release(ctx, current))
	ended, err := r.Get(ctx, "unsigned")
	require.ErrorIs(t, err, ErrEnded)
	require.Equal(t, epoch, ended.Epoch)
}
