package controlplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// newRunningRelayRig has a control with a cold carrier and one real, leased
// relay that serves its only named slot r1.
func newRunningRelayRig(t *testing.T, creds CarrierCredentials, carrierWorker string) (*admissionRig, *relay.Relay) {
	t.Helper()
	store := sessionstore.NewMemory()
	process := sessionstore.RelayProcess{Owner: "relay-r1", PID: 1, Start: "test", Host: "test", Namespace: "test", Executable: "test"}
	lease, err := store.ClaimRelay(t.Context(), "r1", process, time.Hour)
	require.NoError(t, err)
	r, err := relay.New(relay.Config{SlotID: "r1", InstanceID: process.Owner, Owners: store, Continuity: &relay.ContinuityStatus{Epoch: lease.Epoch}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	server := httptest.NewServer(r.PrivateHandler())
	t.Cleanup(server.Close)
	rig := newAdmissionRig(t, nil, store)
	p := rig.p
	rig.links.relay.URL = server.URL
	p.config.CarrierCredentials, p.config.CarrierWorker = creds, carrierWorker
	require.NoError(t, p.ConfigureRelaySet(t.Context(), []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: rig.links.relay}}))
	authorizeLongControl(t, p)
	p.mu.Lock()
	p.relayControlEpoch = p.restart.guard.Load().lease.Epoch
	p.mu.Unlock()
	return rig, r
}

// joinDialOut runs worker "a" with its real command link until it is stopped.
func (r *admissionRig) joinDialOut(t *testing.T, relay *relay.Relay, wrap func(http.Handler) http.Handler) (stop func()) {
	t.Helper()
	owners := r.p.store.(*sessionstore.Memory)
	worker, err := mediaworker.New(mediaworker.Config{Name: "a", ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: relay.WorkerAddr(), PublicAddr: relay.PublicAddr(), DialOut: true, Owners: owners}})
	require.NoError(t, err)
	handler := worker.PrivateHandler()
	if wrap != nil {
		handler = wrap(handler)
	}
	ctx, cancel := context.WithCancel(t.Context())
	d := &DialOut{Credential: fixtureCredential, Name: "a", URL: r.server.URL, Worker: worker, Handler: handler, Ready: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	stop = sync.OnceFunc(func() { cancel(); <-done; _ = worker.Close() })
	t.Cleanup(stop)
	select {
	case <-d.Ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not join")
	}
	// The worker is ready before control marks its link as up.
	require.Eventually(t, func() bool {
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		w := r.p.workers["a"]
		return w != nil && !w.observation.linkDown
	}, 5*time.Second, 10*time.Millisecond)
	return stop
}

func (r *admissionRig) joined() bool {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	return r.p.relaySet["r1"].pairs[r.p.workers["a"]].epoch != 0
}

type slowCarrierMint struct {
	StaticCarrierCredentials
	entered, release chan struct{}
}

func (m *slowCarrierMint) Mint(ctx context.Context, r sessionstore.WakeReservation) (mediaworker.CarrierConfig, error) {
	select {
	case m.entered <- struct{}{}:
	default:
	}
	<-m.release
	return m.StaticCarrierCredentials.Mint(ctx, r)
}

func coldCreate(t *testing.T, p *Plane) func() (ReservedAnswer, error) {
	t.Helper()
	in, key := eligibleColdInput(t), mediaworker.NewCreateKey()
	res, err := p.store.(sessionstore.WakeStore).ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	return func() (ReservedAnswer, error) { return p.publicCreate(t.Context(), key, in) }
}

// The relay can run while no ordinary worker does. It then joins the carrier
// worker while the credentials are still being made.
func TestCarrierWorkerJoinsRelayDuringMint(t *testing.T) {
	provider, _, _ := localColdTURN(t)
	mint := &slowCarrierMint{StaticCarrierCredentials: provider, entered: make(chan struct{}, 1), release: make(chan struct{})}
	rig, relay := newRunningRelayRig(t, mint, "a")
	rig.joinDialOut(t, relay, nil)
	create := coldCreate(t, rig.p)
	type result struct {
		answer ReservedAnswer
		err    error
	}
	done := make(chan result, 1)
	go func() { answer, err := create(); done <- result{answer, err} }()
	select {
	case <-mint.entered:
	case got := <-done:
		t.Fatalf("the create made no credentials: %v", got.err)
	}
	registry := RelayWorkerRegistry{Slot: "r1"}
	require.Eventually(t, func() bool { _ = registry.Sync(t.Context(), rig.p, rig.links.relay); return rig.joined() }, 5*time.Second, 10*time.Millisecond)
	close(mint.release)
	got := <-done
	require.NoError(t, got.err)
	require.True(t, sessionstore.IsCarrierCall(got.answer.ID))
}

// A first leg replaces the registration that counts a create in progress, so it
// waits for that create.
func TestFirstLegWaitsForCarrierCreate(t *testing.T) {
	provider, server, _ := localColdTURN(t)
	rig, relay := newRunningRelayRig(t, provider, "a")
	entered, release := make(chan struct{}, 2), make(chan struct{})
	rig.joinDialOut(t, relay, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
				entered <- struct{}{}
				<-release
			}
			next.ServeHTTP(w, r)
		})
	})
	first := coldCreate(t, rig.p)
	done := make(chan error, 1)
	go func() { _, err := first(); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("the create did not reach the worker: %v", err)
	}
	rig.p.mu.Lock()
	w := rig.p.workers["a"]
	rig.p.mu.Unlock()
	require.ErrorIs(t, rig.p.enrollLeg(t.Context(), w, rig.links.relay, nil), errRelayAdmissionWaiting)
	_, err := coldCreate(t, rig.p)()
	require.ErrorIs(t, err, ErrNoTarget, "the carrier worker already has a call")
	close(release)
	require.NoError(t, <-done)
	require.Equal(t, 1, server.AllocationCount())
	registry := RelayWorkerRegistry{Slot: "r1"}
	require.Eventually(t, func() bool { return registry.Sync(t.Context(), rig.p, rig.links.relay) == nil && rig.joined() }, 5*time.Second, 10*time.Millisecond)
}

// ADR 0018 lists dial-out host workers beside one relay slot. Such a host, and
// its replacement after a crash, must join and take calls.
func TestDialOutHostJoinsOneRelaySlot(t *testing.T) {
	rig, relay := newRunningRelayRig(t, StaticCarrierCredentials{}, "function")
	registry := RelayWorkerRegistry{Slot: "r1"}
	awaitJoin := func() {
		require.Eventually(t, func() bool { return registry.Sync(t.Context(), rig.p, rig.links.relay) == nil && rig.joined() }, 5*time.Second, 10*time.Millisecond)
	}
	stop := rig.joinDialOut(t, relay, nil)
	awaitJoin()
	stop()
	rig.declareDead()
	rig.joinDialOut(t, relay, nil)
	awaitJoin()
	reply, err := rig.p.publicCreate(t.Context(), mediaworker.NewCreateKey(), eligibleColdInput(t))
	require.NoError(t, err)
	require.False(t, sessionstore.IsCarrierCall(reply.ID))
}

// A carrier worker can crash while the media host is off, before it has a relay
// leg. Its replacement has no leg either.
func TestCarrierWorkerReplacedBeforeFirstLeg(t *testing.T) {
	provider, _, _ := localColdTURN(t)
	rig, relay := newRunningRelayRig(t, provider, "a")
	rig.joinDialOut(t, relay, nil)()
	rig.declareDead()
	rig.joinDialOut(t, relay, nil)
	answer, err := coldCreate(t, rig.p)()
	require.NoError(t, err)
	require.True(t, sessionstore.IsCarrierCall(answer.ID))
}

// A worker that must wait does not hide the relay fault of another worker.
func TestRelayFaultShowsBesideWaitingWorker(t *testing.T) {
	provider, _, _ := localColdTURN(t)
	rig, relay := newRunningRelayRig(t, provider, "a")
	rig.joinDialOut(t, relay, nil)
	rig.p.mu.Lock()
	rig.p.workers["a"].reserved++ // a create counts on it
	rig.p.workers["broken"] = &registration{name: "broken", worker: &RemoteWorker{}}
	rig.p.mu.Unlock()
	registry := &RelayWorkerRegistry{Slot: "r1"}
	require.ErrorIs(t, registry.Sync(t.Context(), rig.p, rig.links.relay), ErrNotReady, "the relay loop polls fast for the waiting worker")
	fault := func() string {
		rig.p.mu.Lock()
		defer rig.p.mu.Unlock()
		return rig.p.relaySet["r1"].admissionError
	}
	require.NotEmpty(t, fault())
	rig.p.mu.Lock()
	delete(rig.p.workers, "broken")
	rig.p.mu.Unlock()
	require.ErrorIs(t, registry.Sync(t.Context(), rig.p, rig.links.relay), errRelayAdmissionWaiting)
	require.Empty(t, fault())
}
