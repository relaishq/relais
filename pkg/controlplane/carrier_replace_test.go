package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// failedCarrier is a request whose carrier create failed, with the host that is
// ready to take it.
type failedCarrier struct {
	p         *Plane
	store     carrierTestStore
	host      *droppedCreateReply
	loseReply atomic.Bool // the host's next create reply gets lost
	mint      *countedMint
	in        CreateInput // with the wake of the carrier attempt
	key       string
	began     createIntent // the stored row before the failure
	failed    createIntent // and after it
}

func newFailedCarrier(t *testing.T, store carrierTestStore, left time.Duration) *failedCarrier {
	t.Helper()
	f := &failedCarrier{p: New(&fakeRelay{}, store), store: store, mint: failingTURN(t, false), in: eligibleColdInput(t)}
	p := f.p
	authorizeLongControl(t, p)
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	p.config.CarrierCredentials, p.config.CarrierWorker = f.mint, "function"
	require.NoError(t, p.ConfigureFunctionLauncher(fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
		t.Error("a second function")
		return nil
	})))
	f.key = fmt.Sprintf("create:k1.%x-%s", time.Now().Add(left-mediaworker.CreateRetryWindow).UnixMilli(), randomToken())
	res, err := store.ReserveWake(t.Context(), f.in.WakeRequest(f.key), 10*time.Second)
	require.NoError(t, err)
	f.in.Wake = &res
	dispatched := res
	dispatched.Dispatched = true
	f.began = createIntent{Carrier: true, Retain: true, Binding: f.in.binding(), Worker: p.launcher.name(res), Instance: "one", Wake: &dispatched,
		Public: &publicCreateState{RelayChange: true, MediaProgress: true}, Started: time.Now()}
	require.NoError(t, p.putCreateIntent(sessionstore.WithMembershipReservation(t.Context()), p.restart.guard.Load().lease, f.key, f.began))
	f.failed = f.began
	f.failed.Disposition = createDisposition(mediaworker.ErrCarrierUnavailable)
	require.NoError(t, p.saveCreateDisposition(f.key, f.failed))

	f.host, _ = newWakeCreateWorker(t, store)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sessions" && f.loseReply.Swap(false) {
			f.host.PrivateHandler().ServeHTTP(httptest.NewRecorder(), r)
			http.Error(w, "reply lost", http.StatusBadGateway)
			return
		}
		f.host.PrivateHandler().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	require.NoError(t, p.register("a", f.host.LocalAddr(), &RemoteWorker{URL: server.URL, Client: server.Client()}, f.host.OwnerID().Instance, "", true))
	return f
}

// startHost leaves the host attempt with an unknown result.
func (f *failedCarrier) startHost(t *testing.T) {
	t.Helper()
	f.loseReply.Store(true)
	_, err := again(t, f.p, f.key, f.in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	f.requireHostRow(t)
}

func (f *failedCarrier) requireHostRow(t *testing.T) {
	t.Helper()
	row, wake := createRow(t, f.p, f.key)
	require.Equal(t, "a", row.Worker)
	require.Empty(t, row.Disposition)
	require.NotNil(t, wake)
	require.True(t, wake.Dispatched)
	pending, err := f.store.(sessionstore.MembershipJournal).HasPendingCreate(t.Context(), f.p.restart.guard.Load().lease, f.key)
	require.NoError(t, err)
	require.True(t, pending)
}

// lateDeletes loses the reply of each create row deletion, which takes effect
// only when late runs.
type lateDeletes struct {
	sessionstore.ControlStore
	late []func() error
}

func (s *lateDeletes) PutControlRecord(ctx context.Context, lease sessionstore.ControlLease, key string, data json.RawMessage) error {
	if len(data) == 0 && strings.HasPrefix(key, "create:") && len(s.late) == 0 {
		s.late = append(s.late, func() error {
			return s.ControlStore.PutControlRecord(context.WithoutCancel(ctx), lease, key, nil)
		})
		return sessionstore.ErrTransient
	}
	return s.ControlStore.PutControlRecord(ctx, lease, key, data)
}

// No write on the way from the carrier to the host can end the host's answer.
func TestHostAnswerOutlivesDelayedCarrierWrites(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		f := newFailedCarrier(t, store, mediaworker.CreateRetryWindow)
		late := &lateDeletes{ControlStore: f.p.restart.store}
		f.p.restart.store = late
		var answer ReservedAnswer
		require.Eventually(t, func() bool {
			var err error
			answer, err = again(t, f.p, f.key, f.in)
			return err == nil
		}, 5*time.Second, 10*time.Millisecond)
		for _, write := range late.late {
			require.NoError(t, write())
		}
		// Without its row the request could get a second session on another host.
		row, _ := createRow(t, f.p, f.key)
		require.Equal(t, "answered", row.Disposition)
		same, err := again(t, f.p, f.key, f.in)
		require.NoError(t, err)
		require.Equal(t, answer, same)
		require.Equal(t, 1, f.host.SessionCount())
	})
}

// A host attempt that cannot begin leaves the failed row, which keeps the next
// try from the carrier.
func TestFencedHostAttemptKeepsCarrierFailure(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		f := newFailedCarrier(t, store, mediaworker.CreateRetryWindow)
		rejoined := leaveRetirementMarkers(t, f.p)
		for range 2 {
			_, err := again(t, f.p, f.key, f.in)
			require.ErrorIs(t, err, sessionstore.ErrDispatchFenced)
			row, _ := createRow(t, f.p, f.key)
			require.True(t, row.carrierFailed(), "%+v", row)
		}
		require.Zero(t, f.mint.count.Load())
		rejoined()
		_, err := again(t, f.p, f.key, f.in)
		require.NoError(t, err)
		require.Equal(t, 1, f.host.SessionCount())
	})
}

// A scan can hold the failed row while the host attempt replaces it. The key's
// expiry then settles the host attempt, not the row of the scan.
func TestStaleScanKeepsHostAttemptAtExpiry(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		f := newFailedCarrier(t, store, 3*time.Second)
		f.startHost(t)
		expiry, err := mediaworker.CreateKeyExpiry(f.key)
		require.NoError(t, err)
		time.Sleep(time.Until(expiry) + 10*time.Millisecond)
		reconcile := func() {
			require.NoError(t, f.p.reconcileScopedCreate(t.Context(), f.key, f.failed, nil, true, createAbsenceScan{}))
			f.requireHostRow(t)
		}
		reconcile()
		delete(f.p.restart.creates, f.key) // as in the next control
		reconcile()
	})
}

// The failed row itself still goes at the key's expiry.
func TestFailedCarrierRowExpires(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		f := newFailedCarrier(t, store, time.Second)
		expiry, err := mediaworker.CreateKeyExpiry(f.key)
		require.NoError(t, err)
		require.NoError(t, f.p.reconcileCreates(t.Context()))
		row, _ := createRow(t, f.p, f.key)
		require.True(t, row.carrierFailed())
		time.Sleep(time.Until(expiry) + 10*time.Millisecond)
		require.NoError(t, f.p.reconcileCreates(t.Context()))
		row, _ = createRow(t, f.p, f.key)
		require.Empty(t, row)
	})
}

// A scan can hold the unfinished carrier row while the host attempt starts. The
// carrier worker's late refusal does not touch the host attempt's local record.
func TestStaleScanKeepsHostRecoveryRecord(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		f := newFailedCarrier(t, store, mediaworker.CreateRetryWindow)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			privateapi.Error(w, mediaworker.ErrCarrierUnavailable, mediaworker.RemoteErrors)
		}))
		t.Cleanup(server.Close)
		require.NoError(t, f.p.register(f.began.Worker, netip.MustParseAddrPort("127.0.0.1:9"), &RemoteWorker{URL: server.URL}, f.began.Instance, "", true))
		function := f.p.workers[f.began.Worker]
		f.startHost(t)

		require.NoError(t, f.p.reconcileScopedCreate(t.Context(), f.key, f.began, function, true, createAbsenceScan{}))
		local := f.p.restart.creates[f.key]
		require.NotNil(t, local)
		require.False(t, local.settled)
		require.Equal(t, "a", local.intent.Worker)
		f.requireHostRow(t)

		delete(f.p.restart.creates, f.key) // as in the next control
		require.NoError(t, f.p.reconcileScopedCreate(t.Context(), f.key, f.began, function, true, createAbsenceScan{}))
		require.Zero(t, function.reserved)
		f.requireHostRow(t)

		require.NoError(t, f.p.reconcileCreates(t.Context()))
		answer, err := again(t, f.p, f.key, f.in)
		require.NoError(t, err)
		require.NotEmpty(t, answer.Answer)
		require.Equal(t, 1, f.host.SessionCount())
	})
}

// The first try can arrive again after the host attempt began.
func TestDelayedCarrierRequestJoinsHostAttempt(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		f := newFailedCarrier(t, store, mediaworker.CreateRetryWindow)
		_, err := f.p.publicCreate(t.Context(), f.key, f.in)
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
		f.startHost(t)
		answer, err := f.p.publicCreate(t.Context(), f.key, f.in)
		require.NoError(t, err)
		same, err := again(t, f.p, f.key, f.in)
		require.NoError(t, err)
		require.Equal(t, answer, same)
		require.Equal(t, 1, f.host.SessionCount())
	})
}

// The carrier's final write can land without its reply. The worker reservation
// that waits for it ends when the host attempt takes over.
func TestHostAttemptReleasesCarrierReservation(t *testing.T) {
	f := newFailedCarrier(t, sessionstore.NewMemory(), mediaworker.CreateRetryWindow)
	require.NoError(t, f.p.register(f.failed.Worker, netip.MustParseAddrPort("127.0.0.1:9"), &RemoteWorker{URL: "http://127.0.0.1:9"}, f.failed.Instance, "", true))
	function := f.p.workers[f.failed.Worker]
	function.reserved, function.createKeys = 1, map[string]bool{f.key: true}
	f.p.restart.creates = map[string]*pendingCreate{f.key: {worker: function, reserved: true, settled: true, intent: f.failed}}
	_, err := again(t, f.p, f.key, f.in)
	require.NoError(t, err)
	require.Zero(t, function.reserved)
	require.Empty(t, function.createKeys)
}

// The host's row replaces the failed one, perhaps before control retires the
// function. The function does not wait for the key's expiry.
func TestFailedFunctionRetiresAfterHostAnswer(t *testing.T) {
	f := newFailedCarrier(t, sessionstore.NewMemory(), mediaworker.CreateRetryWindow)
	p := f.p
	p.config.CarrierMaxLifetime = 2 * CarrierLifetimeFloor
	require.NoError(t, p.register(f.failed.Worker, netip.MustParseAddrPort("127.0.0.1:9"), &RemoteWorker{URL: "http://127.0.0.1:9"}, f.failed.Instance, "", true))
	function := p.workers[f.failed.Worker]
	function.carrierAdmitUntil = time.Now().Add(p.config.CarrierMaxLifetime - CarrierLifetimeFloor)
	_, err := again(t, p, f.key, f.in)
	require.NoError(t, err)
	require.Empty(t, p.functionsDone(t.Context(), []*registration{function}))
	p.launcher.attempts[function.name] = &functionLaunch{started: time.Now()}
	p.launcher.fail(function.name)
	require.Equal(t, []*registration{function}, p.functionsDone(t.Context(), []*registration{function}))
}

// lateReplace loses the first host begin, which lands just before the second.
type lateReplace struct {
	*sessionstore.Memory
	late func() error
}

func (s *lateReplace) ReplaceWakeCreate(ctx context.Context, lease sessionstore.ControlLease, res sessionstore.WakeReservation, binding string, prior, data json.RawMessage) error {
	if s.late == nil {
		s.late = func() error {
			return s.Memory.ReplaceWakeCreate(context.WithoutCancel(ctx), lease, res, binding, prior, data)
		}
		return sessionstore.ErrTransient
	}
	if err := s.late(); err != nil {
		return err
	}
	return s.Memory.ReplaceWakeCreate(ctx, lease, res, binding, prior, data)
}

// A begin that finds another attempt's row is no conflict for the caller.
func TestLateHostBeginStaysPending(t *testing.T) {
	f := newFailedCarrier(t, &lateReplace{Memory: sessionstore.NewMemory()}, mediaworker.CreateRetryWindow)
	for range 3 {
		_, err := again(t, f.p, f.key, f.in)
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	}
	f.requireHostRow(t)
	require.Zero(t, f.host.SessionCount())
}

// Control can lose its lease with a local record of the carrier attempt, while
// another control starts the host attempt. The record then does not hide the row.
func TestRegainedControlRecoversHostAttempt(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(map[bool]string{false: "unknown", true: "settled"}[settled], func(t *testing.T) {
			forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
				f := newFailedCarrier(t, store, mediaworker.CreateRetryWindow)
				require.NoError(t, f.p.register(f.failed.Worker, netip.MustParseAddrPort("127.0.0.1:9"), &RemoteWorker{URL: "http://127.0.0.1:9"}, f.failed.Instance, "", true))
				function, host := f.p.workers[f.failed.Worker], f.p.workers["a"]
				f.startHost(t)
				// The other control reserved the host, not this one.
				f.p.unreserveCreate(host, f.key)
				function.reserved, function.createKeys = 1, map[string]bool{f.key: true}
				f.p.restart.creates[f.key] = &pendingCreate{worker: function, reserved: true, settled: settled, intent: map[bool]createIntent{false: f.began, true: f.failed}[settled]}
				for range 3 {
					require.NoError(t, f.p.reconcileCreates(t.Context()))
				}
				require.Empty(t, f.p.restart.creates)
				require.Zero(t, function.reserved)
				require.Empty(t, function.createKeys)
				require.Zero(t, host.reserved)
				answer, err := again(t, f.p, f.key, f.in)
				require.NoError(t, err)
				require.NotEmpty(t, answer.Answer)
				require.Equal(t, 1, f.host.SessionCount())
			})
		})
	}
}
