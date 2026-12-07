package controlplane

import (
	"context"
	"encoding/json"
	"testing"
	"time"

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
		leases, err := p.store.ListByWorker(ctx, a.addr)
		require.NoError(t, err)
		require.Len(t, leases, 1)
		require.Equal(t, key, leases[0].CreateReservation)
	}
}

// Exercise recovery of reservations written before managed one-shot dispatch used keyed receipts.
func (p *Plane) startCreate(ctx context.Context, worker *registration) (string, error) {
	return p.startCreateIntent(ctx, worker, "create:"+randomToken(), createIntent{Worker: worker.name, Started: time.Now()}, sessionstore.ControlLease{})
}

func (p *Plane) finishCreate(_ context.Context, key string, worker *registration, _ string, cause error) error {
	return p.finishDispatchedCreate(key, worker, sessionstore.Lease{}, cause)
}
