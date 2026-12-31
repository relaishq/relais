package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// countedMint counts the credentials that control asked for.
type countedMint struct {
	StaticCarrierCredentials
	count atomic.Int32
}

func (m *countedMint) Mint(ctx context.Context, r sessionstore.WakeReservation) (mediaworker.CarrierConfig, error) {
	m.count.Add(1)
	return m.StaticCarrierCredentials.Mint(ctx, r)
}

// failingTURN is a TURN server that refuses the credential, or never answers.
func failingTURN(t *testing.T, silent bool) *countedMint {
	t.Helper()
	creds, _, _ := localColdTURN(t)
	creds.Secret = []byte("another secret")
	if silent {
		socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = socket.Close() })
		creds.Server = socket.LocalAddr().(*net.UDPAddr).AddrPort()
	}
	return &countedMint{StaticCarrierCredentials: creds}
}

// createRow reads the stored create and its live reservation.
func createRow(t *testing.T, p *Plane, key string) (row createIntent, wake *sessionstore.WakeReservation) {
	t.Helper()
	data, wake, err := p.store.(sessionstore.PublicCreateStore).CreateRecord(t.Context(), p.restart.guard.Load().lease, key, "", false)
	require.NoError(t, err)
	if len(data) != 0 {
		require.NoError(t, json.Unmarshal(data, &row))
	}
	return row, wake
}

// again repeats a create as signaling does, with a new reservation for its key.
func again(t *testing.T, p *Plane, key string, in CreateInput) (ReservedAnswer, error) {
	t.Helper()
	res, err := p.store.(sessionstore.WakeStore).ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	return p.publicCreate(t.Context(), key, in)
}

// The function worker gets no allocation, so no session exists. The request
// waits for the media host with its own key, also in the next control, and never
// asks for a second credential or function.
func TestCarrierFailureWaitsForHost(t *testing.T) {
	for _, silent := range []bool{false, true} {
		t.Run(map[bool]string{false: "refused", true: "silent"}[silent], func(t *testing.T) {
			forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
				mint := failingTURN(t, silent)
				r := &retireRig{exited: make(chan struct{}, 16)}
				r.admissionRig = newFunctionRig(t, store, mint.StaticCarrierCredentials, r.invoker(t, store))
				logged := captureLog(t)
				reports := &syncBuffer{}
				r.p.config.Failures = failurereport.New(failurereport.Config{Log: log.New(reports, "", 0)})
				go r.p.config.Failures.Run(t.Context())
				r.p.config.CarrierCredentials = mint
				in, key := r.reserve(t)
				var err error
				// The worker and control give up at the same time on a silent server.
				// Control may have to ask for the result once more.
				require.Eventually(t, func() bool {
					_, err = r.p.publicCreate(t.Context(), key, in)
					require.ErrorIs(t, err, mediaworker.ErrCreatePending)
					row, _ := createRow(t, r.p, key)
					return row.Disposition != ""
				}, 5*time.Second, 10*time.Millisecond)
				row, wake := createRow(t, r.p, key)
				require.True(t, row.carrierFailed(), "%+v", row)
				require.Nil(t, wake)
				pending, err := store.(sessionstore.MembershipJournal).HasPendingCreate(t.Context(), r.p.restart.guard.Load().lease, key)
				require.NoError(t, err)
				require.False(t, pending)
				function := r.function()
				leases, err := store.ListByWorker(t.Context(), r.p.ownerID(function))
				require.NoError(t, err)
				require.Empty(t, leases)
				require.Contains(t, logged.String(), "cold call has no carrier and waits for the media host worker=")
				require.NotContains(t, logged.String(), mint.Server.String())
				require.NotContains(t, logged.String(), "call setup failed")

				for range 3 {
					_, err = again(t, r.p, key, in)
					require.ErrorIs(t, err, ErrNoTarget)
				}
				// A call without a reservation is refused, and is the only report.
				_, err = r.p.create(t.Context(), CreateInput{Caller: "control", Offer: in.Offer, Worker: "no-such-worker"}, "", sessionstore.ControlLease{})
				require.ErrorIs(t, err, ErrNoTarget)
				require.Contains(t, planeMetricsBody(r.p), `relais_control_refusals_total{reason="no_target"} 1`)
				require.EqualValues(t, 2, r.p.metrics.callErrors.Load(), "the worker's failure and the refusal")
				r.p.config.Failures.Report(failurereport.DrainFailed) // the last one: all others are logged before it
				require.Eventually(t, func() bool { return strings.Contains(reports.String(), "drain_failed") }, 5*time.Second, 10*time.Millisecond)
				require.Equal(t, 1, strings.Count(reports.String(), "call_refused_no_target"), "%s", reports.String())
				_, wake = createRow(t, r.p, key)
				require.NotNil(t, wake, "the reservation starts the media host")
				r.requireRetired(t) // within its launch budget

				r.p.BeginShutdown()
				require.NoError(t, store.ReleaseControl(t.Context(), r.p.restart.guard.Load().lease))
				next := newFunctionRig(t, store, StaticCarrierCredentials{}, fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
					t.Error("the next control started a function")
					return nil
				}))
				next.p.config.CarrierCredentials = mint
				require.NoError(t, next.p.rebuild(t.Context(), nil))
				_, err = again(t, next.p, key, in)
				require.ErrorIs(t, err, ErrNoTarget)
				require.EqualValues(t, 1, mint.count.Load())
			})
		})
	}
}

// After the wait the media host answers with one session. A full host does not
// send the call to the carrier again.
func TestCarrierFailureThenHostAnswers(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		p := New(&fakeRelay{}, store)
		authorizeLongControl(t, p)
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		mint := failingTURN(t, false)
		p.config.CarrierCredentials, p.config.CarrierWorker = mint, "function"
		require.NoError(t, p.ConfigureFunctionLauncher(fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
			t.Error("a second function")
			return nil
		})))
		in, key := eligibleColdInput(t), mediaworker.NewCreateKey()
		res, err := store.ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
		require.NoError(t, err)
		res.Dispatched = true
		lease := p.restart.guard.Load().lease
		row := createIntent{Carrier: true, Retain: true, Binding: in.binding(), Worker: p.launcher.name(res), Instance: "one", Wake: &res,
			Public: &publicCreateState{RelayChange: true, MediaProgress: true}, Started: time.Now()}
		require.NoError(t, p.putCreateIntent(sessionstore.WithMembershipReservation(t.Context()), lease, key, row))
		row.Disposition = createDisposition(mediaworker.ErrCarrierUnavailable)
		require.NoError(t, p.saveCreateDisposition(key, row))

		host, _ := newWakeCreateWorker(t, store)
		server := httptest.NewServer(host.PrivateHandler())
		t.Cleanup(server.Close)
		require.NoError(t, p.register("a", host.LocalAddr(), &RemoteWorker{URL: server.URL, Client: server.Client()}, host.OwnerID().Instance, "", true))
		p.config.WorkerCallCap = 1
		busy, err := p.pickCapacity(t.Context(), "a", nil, false, "")
		require.NoError(t, err)
		_, err = again(t, p, key, in)
		require.ErrorIs(t, err, ErrNoTarget)
		p.unreserve(busy)
		answer, err := again(t, p, key, in)
		require.NoError(t, err)
		require.False(t, sessionstore.IsCarrierCall(answer.ID))
		same, err := again(t, p, key, in)
		require.NoError(t, err)
		require.Equal(t, answer, same)
		require.Equal(t, 1, host.SessionCount())
		require.Zero(t, mint.count.Load())
	})
}

// The worker's refusal gets lost and control dies. Only the worker knows that
// it has no allocation, so the request does not go to a host before it says so.
func TestCarrierFailureLostWithControl(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		mint := failingTURN(t, false)
		var worker *mediaworker.Worker
		var name string
		connect := func(rig *admissionRig, sequence uint64, handler http.Handler) {
			stream, err := rig.openWorkerWithStatus(t, name, sequence, 0, netip.AddrPort{}, worker.StatusSnapshot())
			require.NoError(t, err)
			stream.run(worker.LinkHandler(handler))
			worker.MarkLinkReady()
		}
		var first *admissionRig
		first = newFunctionRig(t, store, mint.StaticCarrierCredentials, fakeFunctionInvoker(func(_ context.Context, in FunctionInvocation) error {
			addr := netip.MustParseAddrPort("127.0.0.1:1")
			var err error
			name = in.Name
			worker, err = mediaworker.New(mediaworker.Config{Name: name, StoreProfile: true, FunctionStartedAt: in.StartedAt, ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: addr, PublicAddr: addr, DialOut: true, Owners: store}})
			require.NoError(t, err)
			t.Cleanup(func() { _ = worker.Close() })
			connect(first, 1, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/sessions" {
					worker.PrivateHandler().ServeHTTP(w, r)
					return
				}
				worker.PrivateHandler().ServeHTTP(httptest.NewRecorder(), r)
				http.Error(w, "reply lost", http.StatusBadGateway)
			}))
			return nil
		}))
		in, key := eligibleColdInput(t), mediaworker.NewCreateKey()
		_, err := again(t, first.p, key, in)
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
		row, wake := createRow(t, first.p, key)
		require.Empty(t, row.Disposition)
		require.True(t, wake.Dispatched)

		first.p.BeginShutdown()
		require.NoError(t, store.ReleaseControl(t.Context(), first.p.restart.guard.Load().lease))
		next := newFunctionRig(t, store, mint.StaticCarrierCredentials, fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
			t.Error("the next control started a function")
			return nil
		}))
		require.NoError(t, next.p.rebuild(t.Context(), nil))
		_, err = next.p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
		row, _ = createRow(t, next.p, key)
		require.Empty(t, row.Disposition, "nothing proves the failure yet")

		connect(next, 2, worker.PrivateHandler())
		require.Eventually(t, func() bool {
			_, err = next.p.publicCreate(t.Context(), key, in)
			require.ErrorIs(t, err, mediaworker.ErrCreatePending)
			row, _ = createRow(t, next.p, key)
			return row.carrierFailed()
		}, 5*time.Second, 10*time.Millisecond)
		_, err = again(t, next.p, key, in)
		require.ErrorIs(t, err, ErrNoTarget)
	})
}

// Calls over the limit wait for the media host without a credential. The limit
// counts the function workers that an earlier control started.
func TestCarrierMaxCalls(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		r := newRetireRig(t, store)
		mint := &countedMint{StaticCarrierCredentials: r.p.config.CarrierCredentials.(StaticCarrierCredentials)}
		r.p.config.CarrierCredentials, r.p.config.CarrierMaxCalls = mint, 1
		in, key := r.reserve(t)
		answer, err := r.p.publicCreate(t.Context(), key, in)
		require.NoError(t, err)
		over, overKey := r.reserve(t)
		for range 2 {
			_, err = r.p.publicCreate(t.Context(), overKey, over)
			require.ErrorIs(t, err, ErrNoTarget)
		}
		r.endLaunches() // the call outlives its launch
		_, err = r.p.publicCreate(t.Context(), overKey, over)
		require.ErrorIs(t, err, ErrNoTarget)
		require.EqualValues(t, 1, mint.count.Load())

		r.p.BeginShutdown()
		require.NoError(t, store.ReleaseControl(t.Context(), r.p.restart.guard.Load().lease))
		launches := 0
		next := newFunctionRig(t, store, StaticCarrierCredentials{}, fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
			launches++
			return http.ErrServerClosed
		}))
		next.p.config.CarrierCredentials, next.p.config.CarrierMaxCalls = mint, 1
		require.NoError(t, next.p.rebuild(t.Context(), nil))
		_, err = next.p.publicCreate(t.Context(), overKey, over)
		require.ErrorIs(t, err, ErrNoTarget)
		require.Zero(t, launches, "the first call's function still runs")
		next.p.config.CarrierMaxCalls = 2
		_, err = next.p.publicCreate(t.Context(), overKey, over)
		require.ErrorIs(t, err, ErrNoTarget)
		require.Equal(t, 1, launches)
		require.NotEmpty(t, answer.ID)
	})
}

// A launch can link and use up its budget while another call reads the limit.
func TestCarrierLimitCountsLaunchThatLinks(t *testing.T) {
	r := newRetireRig(t, sessionstore.NewMemory())
	r.p.config.CarrierMaxCalls = 1
	l := r.p.launcher
	first, second := l.name(sessionstore.WakeReservation{RequestID: "first"}), l.name(sessionstore.WakeReservation{RequestID: "second"})
	launch, _ := l.attempt(t.Context(), first)
	l.mu.Lock()
	available := make(chan bool)
	go func() { available <- l.available(second) }()
	time.Sleep(50 * time.Millisecond) // until it waits for the lock
	r.links.ensureEntry(first)
	launch.started = launch.started.Add(-carrierFirstCallBudget)
	l.mu.Unlock()
	require.False(t, <-available)
}

// refusingMint refuses a number of credentials.
type refusingMint struct {
	countedMint
	refusals int32
}

func (m *refusingMint) Mint(ctx context.Context, r sessionstore.WakeReservation) (mediaworker.CarrierConfig, error) {
	c, err := m.countedMint.Mint(ctx, r)
	if m.count.Load() <= m.refusals {
		return c, errors.New("refused")
	}
	return c, err
}

// Signaling repeats a waiting call every 100 ms. A refused mint pauses.
func TestCarrierRefusedMintPauses(t *testing.T) {
	r := newRetireRig(t, sessionstore.NewMemory())
	mint := &refusingMint{refusals: 1}
	mint.StaticCarrierCredentials = r.p.config.CarrierCredentials.(StaticCarrierCredentials)
	r.p.config.CarrierCredentials = mint
	in, key := r.reserve(t)
	for range 3 {
		_, err := r.p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, ErrNoTarget)
	}
	require.EqualValues(t, 1, mint.count.Load())
	r.p.launcher.attempts[r.function().name].mintAfter = time.Now()
	_, err := r.p.publicCreate(t.Context(), key, in)
	require.NoError(t, err)
	require.EqualValues(t, 2, mint.count.Load())
}

// lostRegistrationDelete deletes a registration, but loses the first reply.
type lostRegistrationDelete struct {
	sessionstore.ControlStore
	lost bool
}

func (s *lostRegistrationDelete) DeleteWorkerRegistration(ctx context.Context, lease sessionstore.ControlLease, name string) error {
	err := s.ControlStore.DeleteWorkerRegistration(ctx, lease, name)
	if err == nil && !s.lost {
		s.lost = true
		return sessionstore.ErrTransient
	}
	return err
}

// Control can die during the first link of a function, or never see the function
// again. Its registration then ends, and with it the slot that it uses.
func TestGoneFunctionFreesItsSlot(t *testing.T) {
	for _, joined := range []bool{false, true} {
		t.Run(map[bool]string{false: "first link not finished", true: "delete reply lost"}[joined], func(t *testing.T) {
			forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
				p := newFunctionRig(t, store, StaticCarrierCredentials{}, fakeFunctionInvoker(nil)).p
				p.config.CarrierMaxCalls = 1
				name := p.launcher.name(sessionstore.WakeReservation{RequestID: "gone"})
				saved := FixedWorker{Dynamic: true, StoreProfile: true, Name: name, URL: "dial-out"}
				if joined {
					saved.Instance = sessionstore.DialOutInstancePrefix + "gone"
					p.config.DeadAfter, p.config.RetirementGrace = 0, 0
					p.restart.store = &lostRegistrationDelete{ControlStore: p.restart.store}
				}
				require.NoError(t, p.controlRecord(t.Context(), "worker:"+name, saved))
				require.NoError(t, p.rebuild(t.Context(), nil))
				next := p.launcher.name(sessionstore.WakeReservation{RequestID: "next"})
				require.False(t, p.launcher.available(next))
				for range 2 {
					p.retireUnlinkedWorkers(t.Context())
				}
				records, err := p.linkRecords(t.Context())
				require.NoError(t, err)
				require.NotContains(t, records, "worker:"+name)
				require.True(t, p.launcher.available(next))
			})
		})
	}
}
