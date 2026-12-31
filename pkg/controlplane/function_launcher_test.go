package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// The signal frontend retries no-target with the same undispatched reservation.
func TestFunctionLauncherFailureWaitsForHost(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) { testFunctionLauncherFailure(t, store, false) })
}

// After an idle stop the same request waits for the host behind its markers.
func TestFunctionLauncherFailureAfterIdleStop(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) { testFunctionLauncherFailure(t, store, true) })
}

func testFunctionLauncherFailure(t *testing.T, store carrierTestStore, stopped bool) {
	p := New(&fakeRelay{}, store)
	authorizeLongControl(t, p)
	rejoined := func() {}
	if stopped {
		rejoined = leaveRetirementMarkers(t, p)
	}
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
	require.NoError(t, p.register("a", host.LocalAddr(), &RemoteWorker{URL: server.URL, Client: server.Client()}, host.OwnerID().Instance, "", true))
	// The arriving host can be full. Keep this wake while waiting for a slot.
	p.config.WorkerCallCap = 1
	busy, err := p.pickCapacity(t.Context(), "a", nil, false, "")
	require.NoError(t, err)
	_, err = p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, ErrNoTarget)
	p.unreserve(busy)
	if stopped {
		_, err = p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, sessionstore.ErrDispatchFenced, "the host's create keeps the ordinary fence")
		require.Zero(t, host.SessionCount())
	}
	rejoined()
	answer, err := p.publicCreate(t.Context(), key, in)
	require.NoError(t, err)
	require.NotEmpty(t, answer.ID)
	require.False(t, sessionstore.IsCarrierCall(answer.ID))
	require.Equal(t, 1, host.SessionCount())
	require.Equal(t, 1, calls)
	require.Zero(t, allocations.count.Load())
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

func (functionWakeIngress) WakeState(context.Context) (string, bool, error) {
	return "", false, errors.New("unexpected health probe during host boot")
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
		_, err = p.launcher.EnsureWorker(wait, other)
		require.ErrorIs(t, err, ErrNoTarget)
		require.Len(t, invocations, 3)
		require.NotEqual(t, rec.Owner.Name, invocations[2].Name)
		require.EqualValues(t, 1, allocations.count.Load())
	})
}

func TestFunctionInvokeSharesAttemptDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := New(nil, sessionstore.NewMemory())
		p.ConfigureWorkerRegistration(fixtureCredential, false)
		p.config.CarrierCredentials, p.config.CarrierWorker = StaticCarrierCredentials{}, "function"
		calls := 0
		require.NoError(t, p.ConfigureFunctionLauncher(fakeFunctionInvoker(func(ctx context.Context, in FunctionInvocation) error {
			calls++
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, in.StartedAt.Add(carrierFirstCallBudget), deadline)
			if calls == 1 {
				time.Sleep(time.Second)
				return ErrFunctionInvokeUnknown
			}
			<-ctx.Done()
			return ctx.Err()
		})))
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		_, err := p.launcher.EnsureWorker(ctx, sessionstore.WakeReservation{RequestID: "request", Attempt: "attempt", Generation: "wake"})
		require.ErrorIs(t, err, ErrNoTarget)
		require.Equal(t, 2, calls)
		require.Equal(t, carrierFirstCallBudget, time.Since(start))
		require.NoError(t, ctx.Err())
	})
}

func newFunctionRig(t *testing.T, store carrierTestStore, creds StaticCarrierCredentials, invoker FunctionInvoker) *admissionRig {
	t.Helper()
	rig := newAdmissionRig(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }), store)
	p := rig.p
	p.config.CarrierCredentials, p.config.CarrierWorker = creds, "function"
	require.NoError(t, p.ConfigureFunctionLauncher(invoker))
	require.NoError(t, p.ConfigureRelaySet(t.Context(), []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: rig.links.relay}}))
	authorizeLongControl(t, p)
	_, err := p.EnableStoreProfile(t.Context()) // a carrier deployment runs with it
	require.NoError(t, err)
	return rig
}

// A dial-out worker has one relay leg, so it cannot serve two relays.
func TestDialOutWorkerCannotJoinRelaySet(t *testing.T) {
	rig := newAdmissionRig(t, nil)
	require.NoError(t, rig.p.ConfigureRelaySet(t.Context(), relayTestSlots()))
	_, err := rig.open(t, "A", 1, 0, rig.addr)
	require.Error(t, err)
	require.Empty(t, rig.p.workers)
}

// The media host is off during a cold call. A relay address that accepts and
// never answers must not use up the function's handshake.
func TestFunctionJoinsBeforeSilentRelay(t *testing.T) {
	store := sessionstore.NewMemory()
	rig := newAdmissionRig(t, nil, store)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	p := rig.p
	rig.links.relay.URL = "http://" + listener.Addr().String()
	p.config.CarrierCredentials, p.config.CarrierWorker = StaticCarrierCredentials{}, "a"
	require.NoError(t, p.ConfigureRelaySet(t.Context(), []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: rig.links.relay}}))
	authorizeLongControl(t, p)
	addr := netip.MustParseAddrPort("127.0.0.1:1")
	worker, err := mediaworker.New(mediaworker.Config{Name: "a", ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: addr, PublicAddr: addr, DialOut: true, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = worker.Close() })
	ctx, stop := context.WithCancel(t.Context())
	d := &DialOut{Credential: fixtureCredential, Name: "a", URL: rig.server.URL, Worker: worker, Ready: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })
	select {
	case <-d.Ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the function spent its handshake on the powered-off host")
	}
}

func TestUnexpectedFunctionCannotRegister(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		creds, _, allocations := localColdTURN(t)
		rig := newFunctionRig(t, store, creds, fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
			t.Fatal("unsolicited hello started an invocation")
			return nil
		}))
		name := "function-0123456789abcdef0123456789abcdef"
		status := mediaworker.WorkerStatus{Instance: sessionstore.DialOutInstancePrefix + "unexpected", InventoryKnown: true, StoreProfile: true, CarrierCapable: true, CarrierWorkerAge: time.Second}
		_, err := rig.openWorkerWithStatus(t, name, 1, 0, netip.AddrPort{}, status)
		require.ErrorIs(t, err, errFunctionGone)
		rig.p.mu.Lock()
		registered := rig.p.workers[name] != nil
		rig.p.mu.Unlock()
		require.False(t, registered)
		saved, err := rig.p.linkRecord(t.Context(), name)
		require.NoError(t, err)
		require.Empty(t, saved.Instance)
		require.Zero(t, allocations.count.Load())
	})
}

// The wake reservation ends with its request, before the budget of a launch that
// began late in it. A function that links between the two gets function_gone and
// takes no place, because no call can use it. One that links in time stays.
func TestFunctionLinksOnlyDuringItsRequest(t *testing.T) {
	launched := make(chan string, 1)
	rig := newFunctionRig(t, sessionstore.NewMemory(), StaticCarrierCredentials{}, fakeFunctionInvoker(func(_ context.Context, in FunctionInvocation) error {
		launched <- in.Name
		return nil
	}))
	rig.p.config.CarrierMaxCalls = 1
	status := mediaworker.WorkerStatus{Instance: sessionstore.DialOutInstancePrefix + "function", InventoryKnown: true, StoreProfile: true, CarrierCapable: true, CarrierWorkerAge: time.Millisecond}
	other := rig.p.launcher.name(sessionstore.WakeReservation{RequestID: "other"})

	request, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	late := sessionstore.WakeReservation{RequestID: "late", Attempt: "a", Generation: "g"}
	_, err := rig.p.launcher.EnsureWorker(request, late)
	require.ErrorIs(t, err, ErrNoTarget)
	require.False(t, rig.p.launcher.available(rig.p.launcher.name(late)), "a launch that ended would mint again")
	_, err = rig.openWorkerWithStatus(t, <-launched, 1, 0, netip.AddrPort{}, status)
	require.ErrorIs(t, err, errFunctionGone)
	require.True(t, rig.p.launcher.available(other), "a function that may not link keeps its place")

	request, cancel = context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ensured := make(chan error, 1)
	go func() {
		_, err := rig.p.launcher.EnsureWorker(request, sessionstore.WakeReservation{RequestID: "in time", Attempt: "a", Generation: "g"})
		ensured <- err
	}()
	_, err = rig.openWorkerWithStatus(t, <-launched, 1, 0, netip.AddrPort{}, status)
	require.NoError(t, err)
	require.NoError(t, <-ensured)
	require.False(t, rig.p.launcher.available(other))
}

type pausedCarrierMint chan struct{}

func (m pausedCarrierMint) Mint(context.Context, sessionstore.WakeReservation) (mediaworker.CarrierConfig, error) {
	<-m
	return mediaworker.CarrierConfig{}, nil
}

type placementIdentityStore struct {
	*sessionstore.Memory
	onList func()
}

func (s *placementIdentityStore) ListByWorker(ctx context.Context, owner sessionstore.OwnerID) ([]sessionstore.Lease, error) {
	s.onList()
	return s.Memory.ListByWorker(ctx, owner)
}

func TestColdPlacementRejectsChangedFunctionInstance(t *testing.T) {
	for _, change := range []string{"before load", "during load"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &placementIdentityStore{Memory: sessionstore.NewMemory()}
				p := New(nil, store)
				authorizeLongControl(t, p)
				p.ConfigureWorkerRegistration(fixtureCredential, false)
				mint := make(pausedCarrierMint)
				p.config.CarrierCredentials, p.config.CarrierWorker = mint, "function"
				w := &registration{carrierCapable: true, carrierAdmitUntil: time.Now().Add(time.Minute), linkSequence: 1, linkInstance: sessionstore.DialOutInstancePrefix + "winner"}
				w.observation.linkSeen = true
				require.NoError(t, p.ConfigureFunctionLauncher(fakeFunctionInvoker(func(_ context.Context, in FunctionInvocation) error {
					p.mu.Lock()
					defer p.mu.Unlock()
					w.name = in.Name
					p.workers[in.Name] = w
					return nil
				})))
				replace := func() {
					p.mu.Lock()
					defer p.mu.Unlock()
					w.linkInstance = sessionstore.DialOutInstancePrefix + "replacement"
				}
				listed := false
				store.onList = func() {
					listed = true
					replace()
				}
				in := eligibleColdInput(t)
				in.Wake = &sessionstore.WakeReservation{RequestID: "request", Attempt: "attempt", Generation: "wake"}
				var placed *registration
				var err error
				done := make(chan struct{})
				go func() {
					placed, _, err = p.coldPlacement(t.Context(), in)
					close(done)
				}()
				synctest.Wait() // the launcher returned the winner; placement awaits credentials
				if change == "before load" {
					replace()
				}
				close(mint)
				<-done
				require.ErrorIs(t, err, ErrNoTarget)
				require.Nil(t, placed)
				require.Zero(t, w.reserved)
				require.Equal(t, change == "during load", listed, "read load only for the expected instance")
			})
		})
	}
}
