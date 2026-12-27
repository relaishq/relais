package controlplane

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type preparingStore struct {
	sessionstore.Store
	sequence  *moveSequence
	err       error
	abandoned []sessionstore.Lease
}

func (s *preparingStore) PrepareTransfer(_ context.Context, from sessionstore.Lease, to sessionstore.OwnerID, _ time.Duration) (sessionstore.Lease, error) {
	s.sequence.note("prepare")
	return sessionstore.Lease{SessionID: from.SessionID, Worker: to, Epoch: from.Epoch + 1}, s.err
}
func (s *preparingStore) AbandonTransfer(candidate sessionstore.Lease) {
	s.abandoned = append(s.abandoned, candidate)
}
func (s *preparingStore) Transfer(ctx context.Context, from sessionstore.Lease, to sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	s.sequence.note("transfer")
	return s.Store.Transfer(ctx, from, to, ttl)
}

// Store writes that grant nothing finish before the relay holds the caller.
func TestMovePreparesTransferBeforeHold(t *testing.T) {
	failed := errors.New("store down")
	for _, tc := range []struct {
		name            string
		prepare, export error
		want            error
		events          []string
		abandoned       int
	}{
		{name: "move", events: []string{"prepare", "hold", "source-export", "transfer", "output-drain", "route", "release"}},
		{name: "prepare-fails", prepare: failed, want: failed, events: []string{"prepare"}},
		{name: "export-refused", export: mediaworker.ErrNotEstablished, want: mediaworker.ErrNotEstablished, events: []string{"prepare", "hold", "source-export", "release"}, abandoned: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, a, b, r := setup(t)
			id, _, err := p.Create(t.Context(), "offer", "a")
			require.NoError(t, err)
			sequence := &moveSequence{}
			var source identifiedTestWorker = &exportingWorker{fakeWorker: a}
			if tc.export != nil {
				source = &exportErrorWorker{fakeWorker: a, err: tc.export}
			}
			p.workers["a"].worker = &sequenceWorker{identifiedTestWorker: source, sequence: sequence, role: "source"}
			p.workers["b"].worker = &observedResumeWorker{fakeWorker: b}
			p.relay = &sequenceRelay{fakeRelay: r, sequence: sequence, recipient: b}
			store := &preparingStore{Store: p.store, sequence: sequence, err: tc.prepare}
			p.store = store
			result, err := p.Move(t.Context(), id, "b")
			require.Equal(t, id, result.ID, "the reply names the call")
			require.Equal(t, "a", result.From)
			require.Equal(t, "b", result.To)
			if tc.want == nil {
				require.NoError(t, err)
				require.True(t, b.runs(id))
			} else {
				require.ErrorIs(t, err, tc.want)
				require.True(t, a.runs(id), "the call stays on its worker")
			}
			require.Equal(t, tc.events, sequence.events)
			require.Len(t, store.abandoned, tc.abandoned)
		})
	}
}
