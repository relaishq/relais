package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type cleanupWriteFault struct {
	sessionstore.CleanupJournal
	armed bool
}

func (f *cleanupWriteFault) PutCleanupRecord(ctx context.Context, guard sessionstore.ControlLease, key string, data json.RawMessage) error {
	if f.armed {
		return sessionstore.ErrTransient
	}
	return f.CleanupJournal.PutCleanupRecord(ctx, guard, key, data)
}

// The caller hangs up on the worker while a move starts. The live membership
// of the call must go without a rebuild, or the host never stops when idle.
func TestMoveOfEndedCallReleasesIdleStop(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		p, a, _, base := setup(t)
		p.store, a.store = store, store
		r := &idleTestRelay{terminalTenureRelay: terminalTenureRelay{fakeRelay: base}}
		p.SetRelay(r)
		p.config.IdleQuietInterval = time.Hour
		authorizeLongControl(t, p)
		p.SetRelayReady(true)
		guard := p.restart.guard.Load().lease
		fault := &cleanupWriteFault{CleanupJournal: p.restart.cleanupJournal, armed: true}
		p.restart.cleanupJournal = fault
		id, _, err := p.Create(ctx, "offer", "a")
		require.NoError(t, err)
		old, err := store.Get(ctx, id)
		require.NoError(t, err)
		p.workers["a"].worker = &endedExportWorker{a, func(string) { require.NoError(t, store.Release(ctx, old)) }}
		moved, err := p.Move(ctx, id, "b")
		require.ErrorIs(t, err, mediaworker.ErrUnknownSession)
		require.False(t, moved.Lost, "a hangup is not a loss")
		require.Zero(t, p.lostCount)

		// A new call takes the ID while the store refuses the cleanup.
		p.reconcileOwnership(ctx)
		p.workers["a"].worker = a
		a.next = 0
		reused, _, err := p.Create(ctx, "offer", "a")
		require.NoError(t, err)
		require.Equal(t, id, reused)
		live, err := store.(sessionstore.MembershipJournal).LiveTenures(ctx, guard)
		require.NoError(t, err)
		require.Len(t, live, 2, "the failed handoff keeps the old membership")

		fault.armed = false
		for _, job := range p.restart.cleanups {
			job.cleanupAfter = time.Time{} // the retry is due
		}
		p.reconcileOwnership(ctx)
		live, err = store.(sessionstore.MembershipJournal).LiveTenures(ctx, guard)
		require.NoError(t, err)
		require.Len(t, live, 1)
		require.Greater(t, live[0].Epoch, old.Epoch, "only the new call is live")
		require.Len(t, r.forgottenTenures, 1)
		require.True(t, sameTenure(old, r.forgottenTenures[0]))
		c, err := p.lookup(id)
		require.NoError(t, err)
		require.False(t, c.hungUp.Load())

		require.NoError(t, p.End(ctx, id))
		p.reconcileOwnership(ctx)
		clear(p.workers) // Only the calls can still hold back the proposal.
		_, err = p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		quiet := idleWindow{}
		require.NoError(t, p.checkIdle(ctx, nil, &quiet))
		quiet.start = quiet.start.Add(-p.config.IdleQuietInterval)
		require.NoError(t, p.checkIdle(ctx, nil, &quiet))
		obs, err := store.(sessionstore.IdleStore).ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.True(t, obs.Proposed)
	})
}

// Control cannot count an expired call while its own lease is not current. The
// move must not report the loss before the count.
func TestMoveReportsOnlyCountedExpiry(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		p, a, _, _ := setup(t)
		p.store, a.store = store, store
		authorizeLongControl(t, p)
		guard := p.restart.guard.Load()
		id, _, err := p.Create(ctx, "offer", "a")
		require.NoError(t, err)
		old, err := store.Get(ctx, id)
		require.NoError(t, err)
		p.workers["a"].worker = &endedExportWorker{a, func(string) {
			_, err := store.Renew(ctx, old, time.Millisecond)
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				_, err := store.Get(ctx, id)
				return errors.Is(err, sessionstore.ErrNotFound)
			}, time.Second, time.Millisecond)
			p.restart.guard.Store(&controlGuard{lease: guard.lease})
		}}
		moved, err := p.Move(ctx, id, "b")
		require.ErrorIs(t, err, mediaworker.ErrUnknownSession)
		require.False(t, moved.Lost)
		require.Empty(t, moved.LossCause)
		require.Zero(t, p.lostCount)
		p.restart.guard.Store(guard)
		p.reconcileOwnership(ctx)
		require.EqualValues(t, 1, p.lostCount)
	})
}
