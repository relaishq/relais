package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// The worker receipt can outlive the call. It cannot attest to the outcome
// of subsequent signaling, including an End after capability persistence.
func TestWorkerCreateReceiptSurvivesSignalingEnd(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	ctx := t.Context()
	key := mediaworker.NewCreateKey()
	_, err := p.CreateWithKey(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	reply, err := p.CreateWithKey(ctx, key, in)
	require.NoError(t, err)
	require.NoError(t, p.End(ctx, reply.ID))
	again, err := p.CreateWithKey(ctx, key, in)
	require.NoError(t, err)
	require.Equal(t, reply, again)
	require.Equal(t, 1, w.calls)
	require.Zero(t, w.SessionCount())
	records, err := store.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	var intent createIntent
	require.NoError(t, json.Unmarshal(records[key], &intent))
	require.Equal(t, "created", intent.Disposition)
	require.NotContains(t, string(records[key]), reply.Answer)
}

// Each command has completed on the original worker, but control has received
// neither reply. No HTTP waiter participates in successor reconciliation.
func TestPublicCreatesFinalizeIndependentlyAfterControlLoss(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	first := controlForWakeTest(t, store, w)
	configureRelayFixture(t, first, relayTestSlots())
	inputs := []CreateInput{in, in}
	inputs[0].RelayChange, inputs[0].MediaProgress = true, true
	inputs[1].Offer = strings.Replace(inputs[1].Offer, "a=ice-ufrag:", "a=ice-ufrag:b", 1)
	keys := []string{mediaworker.NewCreateKey(), mediaworker.NewCreateKey()}
	want := make([]mediaworker.CreateReply, len(keys))
	for i, key := range keys {
		res, err := store.ReserveWake(ctx, inputs[i].WakeRequest(key), 10*time.Second)
		require.NoError(t, err)
		inputs[i].Wake = &res
		answer, err := first.publicCreate(ctx, key, inputs[i])
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
		require.Empty(t, answer)
		want[i] = w.reply
		_, mode, err := store.RelayConfirmation(ctx, w.reply.ID)
		require.NoError(t, err)
		require.Empty(t, mode.Mode)
	}
	require.NotEqual(t, want[0].ID, want[1].ID)
	require.NotEqual(t, want[0].Answer, want[1].Answer)
	lease := first.restart.guard.Load().lease
	rows, err := store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.True(t, row.Dispatched)
	}
	first.BeginShutdown()
	require.NoError(t, store.ReleaseControl(ctx, lease))
	next := controlForWakeTest(t, store, w)
	configureRelayFixture(t, next, relayTestSlots())
	require.NoError(t, next.reconcileCreates(ctx))
	lease = next.restart.guard.Load().lease
	rows, err = store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Equal(t, 2, w.SessionCount())
	for i, key := range keys {
		// Replay must use only the published answer, even after a real hangup.
		require.NoError(t, next.End(ctx, want[i].ID))
		answer, err := next.publicCreate(ctx, key, inputs[i])
		require.NoError(t, err)
		require.Equal(t, ReservedAnswer{ID: want[i].ID, Answer: want[i].Answer, RelayChange: i == 0, MediaProgress: i == 0}, answer)
	}
	require.Equal(t, 2, w.calls)
}

// Inject failure at the actual capability persistence boundary. Lose the
// decision acknowledgment once, then recover the chosen End in a new term.
type failCreateMode struct {
	*sessionstore.Memory
	lost   bool
	writes int
}

func (s *failCreateMode) CASRelayConfirmation(ctx context.Context, id string, at sessionstore.RelayAssignment, from, to sessionstore.RelayConfirmation, before, after time.Time) error {
	if to.Mode != "" && from.Mode == "" {
		s.writes++
		return sessionstore.ErrTransient
	}
	return s.Memory.CASRelayConfirmation(ctx, id, at, from, to, before, after)
}
func (s *failCreateMode) AdvancePublicCreate(ctx context.Context, lease sessionstore.ControlLease, res sessionstore.WakeReservation, prior, next json.RawMessage, final bool, answer string, expiry time.Time) error {
	if err := s.Memory.AdvancePublicCreate(ctx, lease, res, prior, next, final, answer, expiry); err != nil {
		return err
	}
	if !final && !s.lost {
		s.lost = true
		return sessionstore.ErrTransient
	}
	return nil
}

func TestPublicCreatePersistenceFailureReplaysAfterEnd(t *testing.T) {
	ctx := t.Context()
	store := &failCreateMode{Memory: sessionstore.NewMemory()}
	w, in := newWakeCreateWorker(t, store)
	in.RelayChange = true
	p := controlForWakeTest(t, store, w)
	configureRelayFixture(t, p, relayTestSlots())
	key := mediaworker.NewCreateKey()
	_, err := p.publicCreate(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	_, err = p.publicCreate(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending, "lost end-decision acknowledgment")
	require.True(t, store.lost)
	require.Equal(t, 1, w.SessionCount())
	lease := p.restart.guard.Load().lease
	p.BeginShutdown()
	require.NoError(t, store.ReleaseControl(ctx, lease))
	logged := captureLog(t)
	next := controlForWakeTest(t, store, w)
	require.NoError(t, next.reconcileCreates(ctx))
	require.Zero(t, w.SessionCount())
	for range 2 {
		answer, err := next.publicCreate(ctx, key, in)
		require.ErrorIs(t, err, mediaworker.ErrCreateFailed)
		require.Empty(t, answer)
	}
	_, err = store.Get(ctx, w.reply.ID)
	require.ErrorIs(t, err, sessionstore.ErrEnded)
	require.Equal(t, 1, w.calls)
	require.Equal(t, 1, store.writes)
	require.Equal(t, `warning: call setup failed reason=relay_confirmation worker="a"`, setupLines(logged),
		"the next control names the first one's reason")
}

type refusePublicSettlement struct {
	*sessionstore.Memory
	blocked bool
}

func (s *refusePublicSettlement) AdvancePublicCreate(ctx context.Context, lease sessionstore.ControlLease, res sessionstore.WakeReservation, prior, next json.RawMessage, final bool, answer string, expiry time.Time) error {
	if s.blocked {
		return sessionstore.ErrTransient
	}
	return s.Memory.AdvancePublicCreate(ctx, lease, res, prior, next, final, answer, expiry)
}

func TestPublicWorkerRefusalWaitsForDurableDisposition(t *testing.T) {
	ctx := t.Context()
	store := &refusePublicSettlement{Memory: sessionstore.NewMemory(), blocked: true}
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	in.Offer = "unsupported"
	key := mediaworker.NewCreateKey()
	_, err := p.publicCreate(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	store.blocked = false
	require.NoError(t, p.reconcileCreates(ctx))
	_, err = p.publicCreate(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrUnsupportedOffer)
	require.Equal(t, 1, w.calls)
}

func TestColdNoTargetKeepsUndispatchedReceipt(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	key := mediaworker.NewCreateKey()
	in.Worker = "no-such-worker"
	res, err := store.ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	_, err = p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, ErrNoTarget)
	rows, err := store.PendingWakes(t.Context(), p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Equal(t, []sessionstore.WakeReservation{res}, rows)
	require.Zero(t, w.calls)
}

// Worker-receipt callers and public signaling bind the same input, but the
// worker receipt cannot stand in for a negotiated public result.
func TestWorkerAndPublicCreateCannotAdoptEachOthersJournal(t *testing.T) {
	for _, publicFirst := range []bool{true, false} {
		store := sessionstore.NewMemory()
		w, in := newWakeCreateWorker(t, store)
		p := controlForWakeTest(t, store, w)
		key := mediaworker.NewCreateKey()
		public := func() error { _, err := p.publicCreate(t.Context(), key, in); return err }
		worker := func() error { _, err := p.CreateWithKey(t.Context(), key, in); return err }
		first, other := public, worker
		if !publicFirst {
			first, other = worker, public
		}
		require.ErrorIs(t, first(), mediaworker.ErrCreatePending)
		require.ErrorIs(t, other(), mediaworker.ErrCreateConflict)
		require.NoError(t, first())
		require.ErrorIs(t, other(), mediaworker.ErrCreateConflict)
		require.Equal(t, 1, w.calls)
	}
}

func TestWarmPublicCreateAtColdQuota(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	for range sessionstore.MaxWakeReservations {
		_, err := store.ReserveWake(t.Context(), in.WakeRequest(mediaworker.NewCreateKey()), 10*time.Second)
		require.NoError(t, err)
	}
	key := mediaworker.NewCreateKey()
	_, err := p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	_, err = p.publicCreate(t.Context(), key, in)
	require.NoError(t, err)
	require.Equal(t, 1, w.calls)
}

func TestPublicCreateCallEndsBeforeFinalization(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	key := mediaworker.NewCreateKey()
	_, err := p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	require.NoError(t, w.EndSession(w.reply.ID))
	for range 2 {
		_, err = p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, mediaworker.ErrCreateFailed)
	}
	require.Equal(t, 1, w.calls)
}

func TestFullCreateJournalRefusesBeforeDispatchAndFreesWake(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	lease := p.restart.guard.Load().lease
	ctx := t.Context()
	for i := range sessionstore.MaxCreateRecords {
		require.NoError(t, store.PutControlRecord(ctx, lease, fmt.Sprintf("create:%d", i), json.RawMessage(`true`)))
	}
	key := mediaworker.NewCreateKey()
	res, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	_, err = p.publicCreate(ctx, key, in)
	require.ErrorIs(t, err, ErrAtCapacity)
	rows, err := store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Zero(t, w.calls)
}

func TestPlacementRefusalPreservesDifferentlyBoundColdReceipt(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	key := mediaworker.NewCreateKey()
	res, err := store.ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Worker = "another"
	_, err = p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, sessionstore.ErrWakeConflict)
	rows, err := store.PendingWakes(t.Context(), p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Equal(t, []sessionstore.WakeReservation{res}, rows)
	require.Zero(t, w.calls)
}
