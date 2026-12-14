package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// The signal frontend retries no-target with the same undispatched reservation.
func TestFunctionLauncherFailureWaitsForHost(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		p := New(&fakeRelay{}, store)
		authorizeLongControl(t, p)
		credentials, _, allocations := localColdTURN(t)
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		p.config.CarrierCredentials, p.config.CarrierWorker = credentials, "function"
		calls := 0
		require.NoError(t, p.ConfigureFunctionLauncher(fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
			calls++
			return errors.New("failed to start process")
		})))
		in := eligibleColdInput(t)
		key := mediaworker.NewCreateKey()
		res, err := store.ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
		require.NoError(t, err)
		in.Wake = &res
		_, err = p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, ErrNoTarget)
		pending, err := store.PendingWakes(t.Context(), p.restart.guard.Load().lease)
		require.NoError(t, err)
		require.Equal(t, []sessionstore.WakeReservation{res}, pending)
		_, err = p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, ErrNoTarget)
		host, _ := newWakeCreateWorker(t, store)
		server := httptest.NewServer(host.PrivateHandler())
		t.Cleanup(server.Close)
		require.NoError(t, p.register("a", host.LocalAddr(), &RemoteWorker{URL: server.URL, Client: server.Client()}, host.OwnerID().Instance, true))
		// The arriving host can be full. Keep this wake while waiting for a slot.
		p.config.WorkerCallCap = 1
		busy, err := p.pickCapacity(t.Context(), "a", nil, false, "")
		require.NoError(t, err)
		_, err = p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, ErrNoTarget)
		p.unreserve(busy)
		answer, err := p.publicCreate(t.Context(), key, in)
		require.NoError(t, err)
		require.NotEmpty(t, answer.ID)
		require.False(t, sessionstore.IsCarrierCall(answer.ID))
		require.Equal(t, 1, host.SessionCount())
		require.Equal(t, 1, calls)
		require.Zero(t, allocations.count.Load())
	})
}

type fakeFunctionInvoker func(context.Context, FunctionInvocation) error

func (f fakeFunctionInvoker) Invoke(ctx context.Context, in FunctionInvocation) error {
	return f(ctx, in)
}

// Exercise the same reservation and nonblocking generation start as signaling.
// The fixture handles only initial wakes. Its status probe would be a test error.
type functionWakeIngress struct {
	sessionstore.WakeStore
}

func (functionWakeIngress) CreateRecorded(context.Context, string) (bool, error) {
	return false, errors.New("unexpected status probe during initial wake")
}
func (functionWakeIngress) AbandonWake(context.Context, sessionstore.WakeReservation) error {
	return errors.New("unexpected abandonment during host boot")
}

type bootingHost chan string

func (h bootingHost) EnsureRunning(_ context.Context, generation string) error {
	h <- generation // accept startup while the media host is still offline
	return nil
}

// Lose an accepted invoke reply, then run both deliveries using separate real
// workers. Keep the media host offline throughout the signed links and create.
func TestFunctionLauncherAmbiguousInvoke(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		ctx := t.Context()
		creds, _, allocations := localColdTURN(t)
		rig := newAdmissionRig(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }), store)
		p := rig.p
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		p.config.CarrierCredentials, p.config.CarrierWorker = creds, "function"
		require.NoError(t, p.ConfigureRelaySet(ctx, []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: rig.links.relay}}))
		authorizeLongControl(t, p)

		alive, cancel := context.WithCancel(ctx)
		var workers sync.WaitGroup
		t.Cleanup(func() { cancel(); workers.Wait() })
		exited := make(chan sessionstore.OwnerID, 2)
		var invocations []FunctionInvocation
		host := make(bootingHost, 1)
		require.NoError(t, p.ConfigureFunctionLauncher(fakeFunctionInvoker(func(_ context.Context, in FunctionInvocation) error {
			invocations = append(invocations, in)
			if len(invocations) > 2 {
				// A concurrent reservation is still booting. Its receipt cannot
				// claim the first reservation's authenticated registration.
				return nil
			}
			ep := netip.MustParseAddrPort("127.0.0.1:1")
			w, err := mediaworker.New(mediaworker.Config{Name: in.Name, FunctionStartedAt: in.StartedAt, ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: ep, PublicAddr: ep, DialOut: true, Owners: store}})
			require.NoError(t, err)
			d := &DialOut{Credential: fixtureCredential, Name: in.Name, URL: rig.server.URL, Worker: w}
			workers.Go(func() {
				err := d.Run(alive)
				_ = w.Close()
				if err != nil {
					t.Errorf("function link: %v", err)
				}
				exited <- w.OwnerID()
			})
			if len(invocations) == 1 {
				return ErrFunctionInvokeUnknown
			}
			return nil
		})))
		in := eligibleColdInput(t)
		key := mediaworker.NewCreateKey()
		body, err := json.Marshal(activation.Request{Request: in.WakeRequest(key), Deadline: time.Now().Add(10 * time.Second)})
		require.NoError(t, err)
		out := httptest.NewRecorder()
		activation.Handler(functionWakeIngress{store}, host).ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/private/wake", bytes.NewReader(body)))
		require.Equal(t, http.StatusOK, out.Code)
		var res sessionstore.WakeReservation
		require.NoError(t, json.Unmarshal(out.Body.Bytes(), &res))
		require.Len(t, host, 1)
		require.Equal(t, res.Generation, <-host)
		// A previous attempt for this same request cannot invoke any process.
		stale := res
		stale.Attempt = "previous"
		in.Wake = &stale
		_, err = p.publicCreate(ctx, key, in)
		require.ErrorIs(t, err, sessionstore.ErrWakeConflict)
		require.Empty(t, invocations)
		in.Wake = &res
		other, err := store.ReserveWake(ctx, in.WakeRequest(mediaworker.NewCreateKey()), 10*time.Second)
		require.NoError(t, err)
		require.Equal(t, res.Generation, other.Generation)
		answer, err := p.publicCreate(ctx, key, in)
		require.NoError(t, err)
		require.True(t, sessionstore.IsCarrierCall(answer.ID))
		require.Contains(t, answer.Answer, "typ relay")
		rec, _, err := store.Carrier(ctx, answer.ID)
		require.NoError(t, err)
		require.Len(t, invocations, 2)
		require.Equal(t, invocations[0], invocations[1])
		require.Equal(t, invocations[0].Name, rec.Owner.Name)
		select {
		case loser := <-exited:
			require.Equal(t, rec.Owner.Name, loser.Name)
			require.NotEqual(t, rec.Owner.Instance, loser.Instance)
			leases, err := store.ListByWorker(ctx, loser)
			require.NoError(t, err)
			require.Empty(t, leases)
		case <-time.After(3 * time.Second):
			t.Fatal("duplicate invocation kept running")
		}
		again, err := p.publicCreate(ctx, key, in)
		require.NoError(t, err)
		require.Equal(t, answer, again)
		leases, err := store.ListByWorker(ctx, rec.Owner)
		require.NoError(t, err)
		require.Len(t, leases, 1)
		require.Equal(t, answer.ID, leases[0].SessionID)
		require.EqualValues(t, 1, allocations.count.Load())
		wait, stop := context.WithTimeout(ctx, 250*time.Millisecond)
		defer stop()
		_, err = p.config.CarrierLauncher.EnsureWorker(wait, other)
		require.ErrorIs(t, err, ErrNoTarget)
		require.Len(t, invocations, 3)
		require.NotEqual(t, rec.Owner.Name, invocations[2].Name)
		require.EqualValues(t, 1, allocations.count.Load())
	})
}
