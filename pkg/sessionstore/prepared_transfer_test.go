package sessionstore

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Preparing a transfer grants nothing, Transfer commits exactly the prepared
// candidate, and a candidate settled in between is fenced and replaced.
func TestPreparedTransfer(t *testing.T) {
	r := testRedis(t)
	ctx := t.Context()
	a, b := fixtureOwner("w1"), fixtureOwner("w2")
	prepare := func(id string) (context.Context, Lease, Lease) {
		from, err := r.Claim(ctx, id, a, time.Minute)
		require.NoError(t, err)
		intent := ControlIntent{ID: id, Token: "move", Kind: "move", Started: time.Now(), Lease: from}
		require.NoError(t, r.PutControlIntent(ctx, intent))
		linked := WithTransitionIntent(ctx, id, intent.Token)
		candidate, err := r.PrepareTransfer(linked, from, b, time.Minute)
		require.NoError(t, err)
		current, err := r.Get(ctx, id)
		require.NoError(t, err)
		require.Equal(t, from.Worker, current.Worker)
		require.Equal(t, from.Epoch, current.Epoch)
		_, err = r.Renew(ctx, from, time.Minute)
		require.NoError(t, err, "the source keeps its lease")
		return WithPreparedTransfer(linked, candidate), from, candidate
	}
	saved := func(id string) Lease {
		intents, err := r.ControlIntents(ctx)
		require.NoError(t, err)
		for _, intent := range intents {
			if intent.ID == id {
				require.NotNil(t, intent.Candidate)
				return *intent.Candidate
			}
		}
		t.Fatalf("no intent for %s", id)
		return Lease{}
	}

	linked, from, candidate := prepare("commits")
	require.Equal(t, candidate.Epoch, saved("commits").Epoch)
	moved, err := r.Transfer(linked, from, b, time.Minute)
	require.NoError(t, err)
	require.Equal(t, candidate.Epoch, moved.Epoch)
	require.Equal(t, b, moved.Worker)

	linked, from, candidate = prepare("settled")
	_, committed, err := r.Settle(ctx, candidate)
	require.NoError(t, err)
	require.False(t, committed)
	moved, err = r.Transfer(linked, from, b, time.Minute)
	require.NoError(t, err)
	require.Greater(t, moved.Epoch, candidate.Epoch)
	require.Equal(t, moved.Epoch, saved("settled").Epoch, "the intent names the new candidate")

	indexed := func(candidate Lease) error {
		r.maintenance.Wait()
		return r.client.ZScore(ctx, r.indexKey(b), indexMember(candidate)).Err()
	}
	_, _, candidate = prepare("abandoned")
	require.NoError(t, indexed(candidate))
	r.AbandonTransfer(candidate)
	require.ErrorIs(t, indexed(candidate), redis.Nil)

	linked, from, candidate = prepare("cancelled")
	cancelled, cancel := context.WithCancel(linked)
	cancel()
	_, err = r.Transfer(cancelled, from, b, time.Minute)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, indexed(candidate), redis.Nil, "an unused candidate leaves no index entry")
}
