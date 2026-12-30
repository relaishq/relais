package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	calls  int
	reply  mediaworker.CreateReply
	silent bool // never sends a heartbeat, like a dead worker
}

func (w *droppedCreateReply) StartHeartbeats(h mediaworker.Heartbeats) {
	if !w.silent {
		w.Worker.StartHeartbeats(h)
	}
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
	require.NoError(t, p.register("a", w.LocalAddr(), w, w.StatusSnapshot().Instance, "", true))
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

// The plane can retain a usable placement from an earlier poll. Exercise both
// views after retirement, using a real keyed worker to count commands.
func TestCreateDuringParticipantRetirement(t *testing.T) {
	for _, path := range []string{"warm-public", "keyed", "cold"} {
		for _, ready := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/placement-ready=%t", path, ready), func(t *testing.T) {
				ctx := t.Context()
				store := sessionstore.NewMemory()
				w, in := newWakeCreateWorker(t, store)
				p := controlForWakeTest(t, store, w)
				guard := p.restart.guard.Load().lease
				obs, err := store.ObserveIdle(ctx, guard)
				require.NoError(t, err)
				ok, err := store.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
				require.NoError(t, err)
				require.True(t, ok)
				proposal := sessionstore.RelayIdleProposal{Slot: "one", Generation: obs.Generation, Sequence: obs.Sequence}
				roster := sessionstore.RelayIdleRoster{RelayIdleProposal: proposal, Members: []string{"f", "s"}, Forwarder: "f", Epoch: 3}
				require.NoError(t, store.FreezeRelayIdle(ctx, guard, roster))
				obs.Proposed = true
				retired := mediaworker.IdleWorkerRecord{Target: mediaworker.IdleWorkerTarget{Name: "retired", Generation: obs.Generation, Sequence: obs.Sequence, Instance: "retired-1", Address: w.LocalAddr()}, Confirmed: true}
				require.NoError(t, store.SwapWorkerIdle(ctx, guard, obs, "retired", nil, retired.Bytes()))
				require.NoError(t, store.RecordRelayIdleReceipt(ctx, sessionstore.RelayIdleReceipt{RelayIdleProposal: proposal, Instance: "s"}))
				require.NoError(t, store.RecordRelayIdleReceipt(ctx, sessionstore.RelayIdleReceipt{RelayIdleProposal: proposal, Instance: "f", Epoch: 3}))
				p.bootstrap = true
				p.SetRelayReady(ready)
				key := mediaworker.NewCreateKey()
				if path == "cold" {
					res, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
					require.NoError(t, err)
					in.Wake = &res
				}
				if path == "keyed" {
					_, err = p.CreateWithKey(ctx, key, in)
				} else {
					_, err = p.publicCreate(ctx, key, in)
				}
				current, readErr := store.ObserveIdle(ctx, guard)
				require.NoError(t, readErr)
				require.Equal(t, obs.Generation, current.Generation)
				require.ErrorIs(t, err, mediaworker.ErrCreatePending)
				require.Zero(t, w.calls)
				require.False(t, current.Proposed)
				pending, err := store.PendingWakes(ctx, guard)
				require.NoError(t, err)
				require.Len(t, pending, 1)
				require.Equal(t, key, pending[0].RequestID)
				require.Equal(t, obs.Generation, pending[0].Generation)
				require.False(t, pending[0].Dispatched)
				if in.Wake != nil {
					require.Equal(t, *in.Wake, pending[0])
				}
			})
		}
	}
}

// A later retry can omit the launcher's receipt. It must still use the original
// reservation and observe the first worker effect after a lost worker reply.
func TestRetirementRetryUsesOriginalRequestKey(t *testing.T) {
	for _, path := range []string{"warm-public", "keyed", "cold"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			store := sessionstore.NewMemory()
			worker, in := newWakeCreateWorker(t, store)
			plane := controlForWakeTest(t, store, worker)
			guard := plane.restart.guard.Load().lease
			obs, err := store.ObserveIdle(ctx, guard)
			require.NoError(t, err)
			ok, err := store.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
			require.NoError(t, err)
			require.True(t, ok)
			obs.Proposed = true
			target := mediaworker.IdleWorkerRecord{Target: mediaworker.IdleWorkerTarget{Generation: obs.Generation, Sequence: obs.Sequence, Name: "a", Instance: "prior", Address: worker.LocalAddr()}}
			require.NoError(t, store.SwapWorkerIdle(ctx, guard, obs, "a", nil, target.Bytes()))
			key := mediaworker.NewCreateKey()
			if path == "cold" {
				res, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
				require.NoError(t, err)
				in.Wake = &res
			}
			create := func() (string, error) {
				if path == "keyed" {
					reply, err := plane.CreateWithKey(ctx, key, in)
					return reply.ID, err
				}
				reply, err := plane.publicCreate(ctx, key, in)
				return reply.ID, err
			}
			_, err = create()
			require.ErrorIs(t, err, mediaworker.ErrCreatePending)
			require.Zero(t, worker.calls)
			reopened, err := store.ObserveIdle(ctx, guard)
			require.NoError(t, err)
			require.False(t, reopened.Proposed)
			require.NoError(t, store.SwapWorkerIdle(ctx, guard, reopened, "a", target.Bytes(), nil))
			_, err = create()
			require.ErrorIs(t, err, mediaworker.ErrCreatePending, "worker accepted but its reply was lost")
			id, err := create()
			require.NoError(t, err)
			require.Equal(t, worker.reply.ID, id)
			again, err := create()
			require.NoError(t, err)
			require.Equal(t, id, again)
			require.Equal(t, 1, worker.calls)
		})
	}
}

func TestReadinessDuringOtherParticipantRetirement(t *testing.T) {
	ctx := t.Context()
	s := sessionstore.NewMemory()
	w, _ := newWakeCreateWorker(t, s)
	p := controlForWakeTest(t, s, w)
	p.config.IdleQuietInterval = time.Minute
	p.SetRelayReady(true)
	check := func(ready bool) {
		t.Helper()
		require.Equal(t, ready, p.AdmissionReady())
		status, err := p.Status(ctx)
		require.NoError(t, err)
		require.Equal(t, ready, status.Ready)
		h := p.ProcessHandler()
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, httptest.NewRequest(http.MethodHead, "/private/admission", nil))
		require.Equal(t, ready, rw.Code == http.StatusNoContent)
		rw = httptest.NewRecorder()
		h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/private/health", nil))
		var health Health
		require.NoError(t, json.Unmarshal(rw.Body.Bytes(), &health))
		require.Equal(t, ready, health.State == Serving)
	}
	check(true)
	guard := p.restart.guard.Load().lease
	obs, err := s.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	ok, err := s.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
	require.NoError(t, err)
	require.True(t, ok)
	obs.Proposed = true
	row := json.RawMessage(`{"confirmed":true}`)
	require.NoError(t, s.SwapWorkerIdle(ctx, guard, obs, "other-worker", nil, row))
	check(false)
	slot := sessionstore.RelayIdleRoster{RelayIdleProposal: sessionstore.RelayIdleProposal{Generation: obs.Generation, Sequence: obs.Sequence, Slot: "stopped"}, Forwarder: "f", Epoch: 1, Members: []string{"f"}}
	require.NoError(t, s.FreezeRelayIdle(ctx, guard, slot))
	require.NoError(t, s.PrepareRelayIdleStop(ctx, guard, sessionstore.RelayIdleReceipt{RelayIdleProposal: slot.RelayIdleProposal, Instance: "f", Epoch: 1}))
	_, err = s.ReserveWake(ctx, sessionstore.WakeRequest{ID: "racing"}, time.Second)
	require.NoError(t, err)
	gate, err := s.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	require.NoError(t, s.SwapWorkerIdle(ctx, guard, gate, "other-worker", row, nil))
	check(false)
}
