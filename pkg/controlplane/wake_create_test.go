package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Simulate a lost reply after the actual worker accepted and retained the offer.
type droppedCreateReply struct {
	*mediaworker.Worker
	calls int
	reply mediaworker.CreateReply
}

func (w *droppedCreateReply) CreateKeyed(ctx context.Context, req mediaworker.CreateRequest) (mediaworker.CreateReply, error) {
	w.calls++
	reply, err := w.Worker.CreateKeyed(ctx, req)
	if err != nil {
		return reply, err
	}
	w.reply = reply
	return mediaworker.CreateReply{}, context.DeadlineExceeded
}

func newWakeCreateWorker(t *testing.T, store sessionstore.Store) (*droppedCreateReply, CreateInput) {
	t.Helper()
	addr := netip.MustParseAddrPort("127.0.0.1:1")
	worker, err := mediaworker.New(mediaworker.Config{Name: "a", ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: addr, PublicAddr: addr, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	offer, err := os.ReadFile("../callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	return &droppedCreateReply{Worker: worker}, CreateInput{Caller: "caller", Offer: string(offer), Worker: "a"}
}

func controlForWakeTest(t *testing.T, store sessionstore.Store, w *droppedCreateReply) *Plane {
	t.Helper()
	p := New(&fakeRelay{}, store)
	require.NoError(t, p.register("a", w.LocalAddr(), w, w.StatusSnapshot().Instance, true))
	authorizeLongControl(t, p)
	return p
}

func TestScopedCreateReconciliationKeepsCompletedLocator(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	key := mediaworker.NewCreateKey()
	_, err := p.CreateWithKey(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	require.NoError(t, p.reconcileCreates(ctx))
	records, err := store.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	var intent createIntent
	require.NoError(t, json.Unmarshal(records[key], &intent))
	require.Equal(t, "created", intent.Disposition)
	require.True(t, intent.Retain)
	require.Equal(t, in.binding(), intent.Binding)
	reply, err := p.CreateWithKey(ctx, key, in)
	require.NoError(t, err)
	require.Equal(t, w.reply, reply)
	require.Equal(t, 1, w.calls)
}

func TestDispatchedWakeRecoversAnswerAndSettlesOnControlRestart(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	key := mediaworker.NewCreateKey()
	req := in.WakeRequest(key)
	res, err := store.ReserveWake(ctx, req, 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	first := controlForWakeTest(t, store, w)
	lease := first.restart.guard.Load().lease
	wrong := in
	wrong.Caller = "different principal"
	_, err = first.CreateWithKey(ctx, key, wrong)
	require.ErrorIs(t, err, sessionstore.ErrWakeConflict)
	require.Zero(t, w.calls)
	_, err = first.CreateWithKey(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	marked := res
	marked.Dispatched = true
	pending, err := store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Equal(t, []sessionstore.WakeReservation{marked}, pending)
	records, err := store.ControlRecords(ctx, lease)
	require.NoError(t, err)
	var intent createIntent
	require.NoError(t, json.Unmarshal(records[key], &intent))
	require.Equal(t, &marked, intent.Wake)
	require.Empty(t, intent.Disposition)
	require.NotContains(t, string(records[key]), in.Offer)
	first.BeginShutdown()
	require.NoError(t, store.ReleaseControl(ctx, lease))
	next := controlForWakeTest(t, store, w)
	lease = next.restart.guard.Load().lease
	require.NoError(t, next.reconcileCreates(ctx))
	pending, err = store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, pending, "restart settles without an HTTP retry")
	retry, err := store.ReserveWake(ctx, req, 10*time.Second)
	require.NoError(t, err)
	require.NotEqual(t, res.Attempt, retry.Attempt)
	in.Wake = &retry
	reply, err := next.CreateWithKey(ctx, key, in)
	require.NoError(t, err)
	require.Equal(t, w.reply, reply)
	require.NotEmpty(t, reply.Answer)
	require.Equal(t, 1, w.calls)
	require.Equal(t, 1, w.SessionCount())
	pending, err = store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, pending)
}

type lostWakeAckStore struct {
	*sessionstore.Memory
	loseBegin, loseFinish bool
}

func (s *lostWakeAckStore) BeginWakeCreate(ctx context.Context, lease sessionstore.ControlLease, res sessionstore.WakeReservation, binding string, data json.RawMessage) error {
	if err := s.Memory.BeginWakeCreate(ctx, lease, res, binding, data); err != nil {
		return err
	}
	if s.loseBegin {
		s.loseBegin = false
		return sessionstore.ErrTransient
	}
	return nil
}

func (s *lostWakeAckStore) FinishWakeCreate(ctx context.Context, lease sessionstore.ControlLease, res sessionstore.WakeReservation, data json.RawMessage) error {
	if err := s.Memory.FinishWakeCreate(ctx, lease, res, data); err != nil {
		return err
	}
	if s.loseFinish {
		s.loseFinish = false
		return sessionstore.ErrTransient
	}
	return nil
}

func TestWakeCreateLostStoreAcknowledgements(t *testing.T) {
	for _, phase := range []string{"begin", "finish"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			store := &lostWakeAckStore{Memory: sessionstore.NewMemory(), loseBegin: phase == "begin", loseFinish: phase == "finish"}
			w, in := newWakeCreateWorker(t, store)
			p := controlForWakeTest(t, store, w)
			key := mediaworker.NewCreateKey()
			req := in.WakeRequest(key)
			res, err := store.ReserveWake(ctx, req, 10*time.Second)
			require.NoError(t, err)
			in.Wake = &res
			_, err = p.CreateWithKey(ctx, key, in)
			require.ErrorIs(t, err, mediaworker.ErrCreatePending)
			require.NoError(t, p.reconcileCreates(ctx))
			pending, err := store.PendingWakes(ctx, p.restart.guard.Load().lease)
			require.NoError(t, err)
			if phase == "begin" {
				require.Len(t, pending, 1)
				require.True(t, pending[0].Dispatched)
				_, err = p.CreateWithKey(ctx, key, in)
				require.ErrorIs(t, err, mediaworker.ErrCreatePending)
				require.Zero(t, w.calls, "a retry can only observe an unacknowledged journal write")
				return
			}
			require.Empty(t, pending)
			require.NoError(t, p.reconcileCreates(ctx))
			require.Empty(t, p.restart.creates)
			reply, err := p.CreateWithKey(ctx, key, in)
			require.NoError(t, err)
			require.Equal(t, w.reply, reply)
			require.Equal(t, 1, w.calls)
		})
	}
}

// A crash after the begin transaction can leave a journal with no worker
// command. Only the original worker can attest that the key expired unused.
func TestExpiredUndeliveredWakeSettlesAfterWorkerProof(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	lease := p.restart.guard.Load().lease
	key := fmt.Sprintf("create:k1.%x-%s", time.Now().Add(-2*mediaworker.CreateRetryWindow).UnixMilli(), randomToken())
	res, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	intent := p.scopedIntent(p.workers["a"], in.binding(), "", true)
	res.Dispatched = true
	intent.Wake = &res
	require.NoError(t, p.putCreateIntent(ctx, lease, key, intent))
	require.NoError(t, p.reconcileCreates(ctx))
	rows, err := store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, rows)
	records, err := store.ControlRecords(ctx, lease)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(records[key], &intent))
	require.Equal(t, "expired", intent.Disposition)
	require.Zero(t, w.calls)
}
