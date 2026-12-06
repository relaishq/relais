package sessionstore

import (
	"context"
	"encoding/json"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestControlLeaseFencesMetadataAndRetainsEpoch(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		control := store.(ControlStore)
		first, err := control.ClaimControl(ctx, "first", time.Second)
		require.NoError(t, err)
		forged := first
		forged.Epoch++
		_, err = control.RenewControl(ctx, forged, time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
		require.ErrorIs(t, control.PutControlRecord(ctx, forged, "drain:forged", json.RawMessage(`true`)), ErrLeaseLost)
		_, err = control.ClaimControl(ctx, "second", time.Second)
		require.ErrorIs(t, err, ErrLeaseHeld)
		require.NoError(t, control.PutControlRecord(ctx, first, "drain:a", json.RawMessage(`true`)))
		renewed, err := control.RenewControl(ctx, first, time.Second)
		require.NoError(t, err)
		require.Equal(t, first.Epoch, renewed.Epoch)
		require.NoError(t, control.ReleaseControl(ctx, first))
		next, err := control.ClaimControl(ctx, "second", time.Second)
		require.NoError(t, err)
		require.Greater(t, next.Epoch, first.Epoch)
		require.ErrorIs(t, control.PutControlRecord(ctx, first, "drain:a", nil), ErrLeaseLost)
		_, err = control.RenewControl(ctx, first, time.Second)
		require.ErrorIs(t, err, ErrLeaseLost)
		require.ErrorIs(t, control.ReleaseControl(ctx, first), ErrLeaseLost)
		records, err := control.ControlRecords(ctx, next)
		require.NoError(t, err)
		require.JSONEq(t, `true`, string(records["drain:a"]))
		require.NoError(t, control.PutControlRecord(ctx, next, "worker:a", json.RawMessage(`{}`)))
		require.ErrorIs(t, control.DeleteWorkerRegistration(ctx, first, "a"), ErrLeaseLost)
		records, err = control.ControlRecords(ctx, next)
		require.NoError(t, err)
		require.Contains(t, records, "worker:a")
		require.Contains(t, records, "drain:a")
		require.NoError(t, control.DeleteWorkerRegistration(ctx, next, "a"))
		records, err = control.ControlRecords(ctx, next)
		require.NoError(t, err)
		require.NotContains(t, records, "worker:a")
		require.NotContains(t, records, "drain:a")
	})
}
func TestControlLeaseExpiryCannotBeRenewed(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		control := store.(ControlStore)
		first, err := control.ClaimControl(ctx, "first", 10*time.Millisecond)
		require.NoError(t, err)
		require.Eventually(t, func() bool { _, err := control.RenewControl(ctx, first, time.Millisecond); return err == ErrLeaseLost }, time.Second, 20*time.Millisecond)
		next, err := control.ClaimControl(ctx, "second", time.Second)
		require.NoError(t, err)
		require.Greater(t, next.Epoch, first.Epoch)
	})
}
func TestControlIntentPersistsCandidateBeforeTransfer(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		control := store.(ControlStore)
		a, b := netip.MustParseAddrPort("127.0.0.1:23456"), netip.MustParseAddrPort("127.0.0.1:23457")
		lease, err := store.Claim(ctx, "intent{slot}", a, time.Minute)
		require.NoError(t, err)
		intent := ControlIntent{ID: lease.SessionID, Token: "first", Kind: "move", Started: time.Now(), Lease: lease}
		require.NoError(t, control.PutControlIntent(ctx, intent))
		other := intent
		other.Token = "other"
		require.ErrorIs(t, control.PutControlIntent(ctx, other), ErrLeaseHeld)
		moved, err := store.Transfer(WithTransitionIntent(ctx, intent.ID, intent.Token), lease, b, time.Minute)
		require.NoError(t, err)
		intents, err := control.ControlIntents(ctx)
		require.NoError(t, err)
		require.Len(t, intents, 1)
		require.NotNil(t, intents[0].Candidate)
		require.Equal(t, moved.Worker, intents[0].Candidate.Worker)
		require.Equal(t, moved.Epoch, intents[0].Candidate.Epoch)
		settled, committed, err := store.(TransitionResolver).Settle(ctx, *intents[0].Candidate)
		require.NoError(t, err)
		require.True(t, committed)
		require.Equal(t, moved.Epoch, settled.Epoch)
		require.ErrorIs(t, control.DeleteControlIntent(ctx, intent.ID, "stale"), ErrLeaseLost)
		require.NoError(t, control.DeleteControlIntent(ctx, intent.ID, intent.Token))
		_, err = store.Transfer(WithTransitionIntent(ctx, intent.ID, intent.Token), moved, a, time.Minute)
		require.ErrorIs(t, err, ErrLeaseLost)
		current, err := store.Get(ctx, intent.ID)
		require.NoError(t, err)
		require.Equal(t, moved.Epoch, current.Epoch)
	})
}
func TestControlRecordsAreBounded(t *testing.T) {
	t.Attr("store.backend", "memory")
	store := NewMemory()
	ctx := context.Background()
	lease, err := store.ClaimControl(ctx, "holder", time.Second)
	require.NoError(t, err)
	require.ErrorIs(t, store.PutControlRecord(ctx, lease, "large", make([]byte, MaxControlRecordBytes+1)), ErrControlLimit)
	for i := range MaxControlRecords {
		require.NoError(t, store.PutControlRecord(ctx, lease, time.Duration(i).String(), json.RawMessage(`true`)))
	}
	require.ErrorIs(t, store.PutControlRecord(ctx, lease, "overflow", json.RawMessage(`true`)), ErrControlLimit)
}

// A lost initial claim reply must not let a retry overstate authority locally:
// the same-holder retry refreshes TTL atomically without changing the epoch.
func TestControlClaimRetryRefreshesSameTenure(t *testing.T) {
	forComponentStores(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		control := store.(ControlStore)
		first, err := control.ClaimControl(ctx, "same-holder", time.Second)
		require.NoError(t, err)
		retry, err := control.ClaimControl(ctx, "same-holder", 2*time.Second)
		require.NoError(t, err)
		require.Equal(t, first.Epoch, retry.Epoch)
		require.True(t, retry.ExpiresAt.After(first.ExpiresAt.Add(900*time.Millisecond)))
		_, err = control.ClaimControl(ctx, "contender", time.Second)
		require.ErrorIs(t, err, ErrLeaseHeld)
	})
}

func TestCleanupJournalUsesDeploymentAuthorityAndIndependentCapacity(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		journal := s.(CleanupJournal)
		first, err := journal.ClaimControl(ctx, "first", 30*time.Second)
		require.NoError(t, err)
		for i := range MaxControlRecords {
			require.NoError(t, journal.PutControlRecord(ctx, first, strconv.Itoa(i), json.RawMessage("true")))
		}
		const key = "cleanup:observed:7:retired"
		body := json.RawMessage(`{"epoch":7}`)
		require.NoError(t, journal.PutCleanupRecord(ctx, first, key, body))
		records, err := journal.ControlRecords(ctx, first)
		require.NoError(t, err)
		require.NotContains(t, records, key)
		require.NoError(t, journal.ReleaseControl(ctx, first))
		next, err := journal.ClaimControl(ctx, "next", time.Second)
		require.NoError(t, err)
		require.ErrorIs(t, journal.PutCleanupRecord(ctx, first, key, nil), ErrLeaseLost)
		_, err = journal.CleanupRecords(ctx, first)
		require.ErrorIs(t, err, ErrLeaseLost)
		debts, err := journal.CleanupRecords(ctx, next)
		require.NoError(t, err)
		require.Equal(t, map[string]json.RawMessage{key: body}, debts)
		require.NoError(t, journal.PutCleanupRecord(ctx, next, key, nil))
		debts, err = journal.CleanupRecords(ctx, next)
		require.NoError(t, err)
		require.Empty(t, debts)
	})
}
