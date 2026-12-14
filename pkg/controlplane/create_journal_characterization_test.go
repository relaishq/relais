package controlplane

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"

	"github.com/stretchr/testify/require"
)

// Observe the journal at the dispatch boundary, before the worker can publish
// either its lease or its answer.
func TestCreateJournalsSelectedWorkerBeforePublication(t *testing.T) {
	ctx := context.Background()
	p, a, _, _ := setup(t)
	authorizeTestControl(t, p)
	a.createStarted = make(chan struct{})
	a.createGate = make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, _, err := p.Create(ctx, "offer", "a")
		done <- err
	}()
	<-a.createStarted
	records, err := p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
	close(a.createGate)
	require.NoError(t, <-done)
	require.NoError(t, err)
	require.Len(t, records, 1)
	for key, data := range records {
		var intent createIntent
		require.NoError(t, json.Unmarshal(data, &intent))
		require.Equal(t, "a", intent.Worker)
		leases, err := p.store.ListByWorker(ctx, a.OwnerID())
		require.NoError(t, err)
		require.Len(t, leases, 1)
		require.Equal(t, key, leases[0].CreateReservation)
	}
}

// Losing the HTTP reply leaves a live worker and a pending dispatch. Report
// the interruption only once control has acknowledged journal settlement.
func TestInterruptedOneShotReportsAcknowledgedSettlement(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	first := controlForWakeTest(t, store, w)
	_, _, err := first.Create(ctx, in.Offer, "a")
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	claim, err := store.Get(ctx, w.reply.ID)
	require.NoError(t, err)
	require.NotEmpty(t, claim.CreateReservation)
	require.NoError(t, first.ReleaseControl(ctx))

	next := controlForWakeTest(t, store, w)
	journal := &failingControlJournal{Memory: store}
	next.restart.store = journal
	journal.fail.Store(true)
	require.NoError(t, next.reconcileCreates(ctx))
	pending, err := next.pendingMembership(ctx, claim.CreateReservation)
	require.NoError(t, err)
	require.True(t, pending)
	require.Empty(t, next.RebuildStatus().Outcomes)

	journal.fail.Store(false)
	require.NoError(t, next.reconcileCreates(ctx))
	require.NoError(t, next.reconcileCreates(ctx))
	pending, err = next.pendingMembership(ctx, claim.CreateReservation)
	require.NoError(t, err)
	require.False(t, pending)
	require.Equal(t, 1, w.calls)
	require.Equal(t, []RestartOutcome{{
		Operation: "create", ID: strings.TrimPrefix(claim.CreateReservation, "create:"), Outcome: "reconciled", Code: "interrupted",
	}}, next.RebuildStatus().Outcomes)
}

func TestAcknowledgedOneShotJournalRetryKeepsRestartOutcomesEmpty(t *testing.T) {
	p, a, _, _ := setup(t)
	authorizeTestControl(t, p)
	journal := &failingControlJournal{Memory: p.store.(*sessionstore.Memory)}
	p.restart.store = journal
	a.createStarted, a.createGate = make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	ctx := t.Context()
	go func() {
		_, _, err := p.Create(ctx, "offer", "a")
		done <- err
	}()
	<-a.createStarted
	journal.fail.Store(true)
	close(a.createGate)
	require.NoError(t, <-done)
	require.Equal(t, 1, p.RebuildStatus().PendingReservations)
	journal.fail.Store(false)
	require.NoError(t, p.reconcileCreates(ctx))
	require.Zero(t, p.RebuildStatus().PendingReservations)
	require.Empty(t, p.RebuildStatus().Outcomes)
}

// Exercise recovery of reservations written before managed one-shot dispatch used keyed receipts.
func (p *Plane) startCreate(ctx context.Context, worker *registration) (string, error) {
	return p.startCreateIntent(ctx, worker, "create:"+randomToken(), createIntent{Worker: worker.name, Started: time.Now()}, sessionstore.ControlLease{})
}

func (p *Plane) finishCreate(_ context.Context, key string, worker *registration, _ string, cause error) error {
	return p.finishDispatchedCreate(key, worker, sessionstore.Lease{}, cause)
}
