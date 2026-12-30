package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/internal/workerlink"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// retireRig launches real function workers. No test here waits for the end of
// a function's lifetime, which is 15 min.
type retireRig struct {
	*admissionRig
	turn   *turn.Server
	age    time.Duration // of a function at its launch
	wrap   func(http.Handler) http.Handler
	worker *mediaworker.Worker // of the last launch
	exited chan struct{}       // one value for each function that ended
	stop   context.CancelFunc  // ends every function process
}

func newRetireRig(t *testing.T, store carrierTestStore) *retireRig {
	t.Helper()
	creds, server, _ := localColdTURN(t)
	r := &retireRig{turn: server, exited: make(chan struct{}, 4)}
	ctx, stop := context.WithCancel(t.Context())
	r.stop = stop
	r.admissionRig = newFunctionRig(t, store, creds, fakeFunctionInvoker(func(_ context.Context, in FunctionInvocation) error {
		addr := netip.MustParseAddrPort("127.0.0.1:1")
		w, err := mediaworker.New(mediaworker.Config{Name: in.Name, StoreProfile: true, FunctionStartedAt: in.StartedAt.Add(-r.age), ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: addr, PublicAddr: addr, DialOut: true, Owners: store}})
		if err != nil {
			return err
		}
		r.worker = w
		handler := w.PrivateHandler()
		if r.wrap != nil {
			handler = r.wrap(handler)
		}
		d := &DialOut{Credential: fixtureCredential, Name: in.Name, URL: r.server.URL, Worker: w, Handler: handler}
		go func() { _ = d.Run(ctx); _ = w.Close(); r.exited <- struct{}{} }()
		return nil
	}))
	t.Cleanup(stop)
	return r
}

func (r *retireRig) reserve(t *testing.T) (CreateInput, string) {
	t.Helper()
	in, key := eligibleColdInput(t), mediaworker.NewCreateKey()
	res, err := r.p.store.(sessionstore.WakeStore).ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	return in, key
}

// launch starts the function of a reservation that has no create.
func (r *retireRig) launch(t *testing.T, in CreateInput) *registration {
	t.Helper()
	owner, err := r.p.launcher.EnsureWorker(t.Context(), *in.Wake)
	require.NoError(t, err)
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	return r.p.workers[owner.Name]
}

// endLaunches makes the 10 s launch budget of every function end now.
func (r *retireRig) endLaunches() {
	r.p.launcher.mu.Lock()
	defer r.p.launcher.mu.Unlock()
	for _, a := range r.p.launcher.attempts {
		a.started = a.started.Add(-carrierFirstCallBudget)
	}
}

func (r *retireRig) function() *registration {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	for _, w := range r.p.workers {
		return w
	}
	return nil
}

func (r *retireRig) requireKept(t *testing.T, why string) {
	t.Helper()
	for range 3 {
		r.p.retireDynamicWorkers(t.Context())
	}
	w := r.function()
	require.NotNil(t, w, why)
	require.False(t, w.retiring, why)
	require.Empty(t, r.exited, why)
}

func (r *retireRig) requireRetired(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { r.p.retireDynamicWorkers(t.Context()); return r.function() == nil }, 5*time.Second, 10*time.Millisecond, "control kept the function")
	select {
	case <-r.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the function process did not exit")
	}
	tenure, err := r.p.controlLease()
	require.NoError(t, err)
	records, err := r.p.restart.store.ControlRecords(t.Context(), tenure)
	require.NoError(t, err)
	for key := range records {
		require.NotContains(t, key, "worker:", "a saved worker holds up the idle stop")
	}
}

func TestFunctionRetiresAfterItsCall(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		r := newRetireRig(t, store)
		in, key := r.reserve(t)
		answer, err := r.p.publicCreate(t.Context(), key, in)
		require.NoError(t, err)
		r.endLaunches()
		r.requireKept(t, "its call is live")
		require.NoError(t, r.p.End(t.Context(), answer.ID))
		r.requireRetired(t)
		require.Zero(t, r.turn.AllocationCount())
	})
}

func TestFunctionRetiresWithoutCall(t *testing.T) {
	t.Run("host won", func(t *testing.T) {
		r := newRetireRig(t, sessionstore.NewMemory())
		in, key := r.reserve(t)
		r.launch(t, in)
		r.requireKept(t, "its launch budget runs")
		r.endLaunches()
		r.requireKept(t, "its request can still use it")
		tenure, err := r.p.controlLease()
		require.NoError(t, err)
		require.NoError(t, r.p.putControlRecord(t.Context(), tenure, key, createIntent{Worker: "host", Wake: in.Wake, Disposition: "answered"}))
		r.requireRetired(t)
	})
	t.Run("request expired", func(t *testing.T) {
		r := newRetireRig(t, sessionstore.NewMemory())
		r.age = mediaworker.CreateRetryWindow
		in, _ := r.reserve(t)
		r.launch(t, in)
		r.endLaunches()
		r.requireRetired(t)
	})
}

// Placement and retirement each claim the worker under one lock. The first one
// wins, and the other gives way.
func TestFunctionRetirementRacesCreate(t *testing.T) {
	t.Run("create first", func(t *testing.T) {
		r := newRetireRig(t, sessionstore.NewMemory())
		r.age = mediaworker.CreateRetryWindow
		entered, release := make(chan struct{}, 1), make(chan struct{})
		r.wrap = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodPost && req.URL.Path == "/sessions" {
					entered <- struct{}{}
					<-release
				}
				next.ServeHTTP(w, req)
			})
		}
		in, key := r.reserve(t)
		done := make(chan error, 1)
		go func() { _, err := r.p.publicCreate(t.Context(), key, in); done <- err }()
		<-entered
		r.endLaunches()
		r.requireKept(t, "a create is in progress")
		w := r.function()
		r.p.retireFunction(t.Context(), w) // the records were read before the create
		require.False(t, w.retiring)
		close(release)
		require.NoError(t, <-done)
		r.p.retireFunction(t.Context(), w)
		r.requireKept(t, "its call is live")
	})
	t.Run("retirement first", func(t *testing.T) {
		store := &placementIdentityStore{Memory: sessionstore.NewMemory(), onList: func() {}}
		r := newRetireRig(t, store)
		r.age = mediaworker.CreateRetryWindow
		in, _ := r.reserve(t)
		w := r.launch(t, in)
		r.endLaunches()
		refused := false
		store.onList = func() {
			r.p.mu.Lock()
			fenced := w.retiring
			r.p.mu.Unlock()
			if fenced && !refused {
				refused = true
				// The launcher may not start another function for this check.
				p, launcher := r.p, r.p.launcher
				p.launcher, p.config.CarrierWorker = nil, w.name
				_, _, err := p.coldPlacement(t.Context(), in)
				p.launcher, p.config.CarrierWorker = launcher, "function"
				require.ErrorIs(t, err, ErrNoTarget)
				require.Zero(t, w.reserved)
			}
		}
		r.requireRetired(t)
		require.True(t, refused)
	})
}

// unresolvedStore reports a create receipt or a control intent of the function.
type unresolvedStore struct {
	*sessionstore.Memory
	claims  []sessionstore.Lease
	intents []sessionstore.ControlIntent
}

func (s *unresolvedStore) CreateRecoveryClaims(ctx context.Context, owner sessionstore.OwnerID) ([]sessionstore.Lease, error) {
	if s.claims != nil {
		return s.claims, nil
	}
	return s.Memory.CreateRecoveryClaims(ctx, owner)
}

func (s *unresolvedStore) ControlIntents(ctx context.Context) ([]sessionstore.ControlIntent, error) {
	if s.intents != nil {
		return s.intents, nil
	}
	return s.Memory.ControlIntents(ctx)
}

func TestFunctionRetirementWaitsForUnresolvedWork(t *testing.T) {
	store := &unresolvedStore{Memory: sessionstore.NewMemory()}
	r := newRetireRig(t, store)
	r.age = mediaworker.CreateRetryWindow
	var unread atomic.Bool
	r.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if unread.Load() && req.URL.Path == "/status" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, req)
		})
	}
	in, key := r.reserve(t)
	w := r.launch(t, in)
	r.endLaunches()
	owner := r.p.ownerID(w)
	tenure, err := r.p.controlLease()
	require.NoError(t, err)
	require.NoError(t, r.p.putControlRecord(t.Context(), tenure, key, createIntent{Worker: w.name, Wake: in.Wake, Disposition: "pending"}))
	r.requireKept(t, "its create row is unfinished")
	require.NoError(t, r.p.putControlRecord(t.Context(), tenure, key, createIntent{Worker: w.name, Wake: in.Wake, Disposition: "failed"}))
	store.claims = []sessionstore.Lease{{SessionID: "s", Worker: owner}}
	r.requireKept(t, "a create receipt is unresolved")
	r.p.retireFunction(t.Context(), w) // the receipt came after the first read
	r.requireKept(t, "a create receipt is unresolved")
	store.claims, store.intents = nil, []sessionstore.ControlIntent{{Candidate: &sessionstore.Lease{SessionID: "s", Worker: owner}}}
	r.requireKept(t, "a move names it")
	store.intents = nil
	unread.Store(true)
	r.requireKept(t, "its own report is missing")
	unread.Store(false)
	r.p.mu.Lock()
	admit := w.carrierAdmitUntil
	w.carrierAdmitUntil = time.Time{}
	r.p.mu.Unlock()
	r.requireKept(t, "its age is unknown")
	r.p.mu.Lock()
	w.carrierAdmitUntil = admit
	r.p.mu.Unlock()
	r.requireRetired(t)
}

// failingWorkerDelete loses the first deletes of a worker record.
type failingWorkerDelete struct {
	*sessionstore.Memory
	failures int
	lost     func() // runs after a lost reply
}

func (s *failingWorkerDelete) DeleteWorkerRegistration(ctx context.Context, lease sessionstore.ControlLease, name string) error {
	if s.failures > 0 {
		s.failures--
		if s.lost != nil {
			s.lost()
		}
		return errors.Join(errors.New("reply lost"), s.Memory.DeleteWorkerRegistration(ctx, lease, name))
	}
	return s.Memory.DeleteWorkerRegistration(ctx, lease, name)
}

// The real detector runs here. Its 400 ms death limit is shorter than the 1.5 s
// between two retirement passes, and the ordinary grace is 2 min.
func TestFunctionRetirementSurvivesLostReply(t *testing.T) {
	for _, stops := range []bool{false, true} {
		t.Run(map[bool]string{false: "worker lives", true: "worker stops"}[stops], func(t *testing.T) {
			store := &failingWorkerDelete{Memory: sessionstore.NewMemory(), failures: 1}
			r := newRetireRig(t, store)
			r.age = mediaworker.CreateRetryWindow
			in, _ := r.reserve(t)
			r.launch(t, in)
			r.endLaunches()
			if stops {
				store.lost = r.stop
			}
			ctx, cancel := context.WithCancel(t.Context())
			detector := make(chan error, 1)
			go func() { detector <- r.p.Run(ctx) }()
			require.Eventually(t, func() bool { return r.function() == nil }, 8*time.Second, 10*time.Millisecond, "control kept the function")
			select {
			case <-r.exited:
			case <-time.After(5 * time.Second):
				t.Fatal("the function process did not exit")
			}
			cancel()
			require.NoError(t, <-detector)
			require.Zero(t, store.failures)
			deaths := map[bool]uint64{true: 1}[stops]
			require.Equal(t, deaths, r.p.metrics.detections.Load(), "only a stopped worker is dead")
			r.p.mu.Lock()
			defer r.p.mu.Unlock()
			require.Empty(t, r.p.recentTakeovers(), "the death had nothing to recover")
		})
	}
}

// countingStore counts the complete reads of the control records.
type countingStore struct {
	*sessionstore.Memory
	records atomic.Int32
}

func (s *countingStore) ControlRecords(ctx context.Context, lease sessionstore.ControlLease) (map[string]json.RawMessage, error) {
	s.records.Add(1)
	return s.Memory.ControlRecords(ctx, lease)
}

func TestFunctionRetirementSharesReads(t *testing.T) {
	store := &countingStore{Memory: sessionstore.NewMemory()}
	r := newRetireRig(t, store)
	r.age = mediaworker.CreateRetryWindow
	for range 3 {
		in, _ := r.reserve(t)
		r.launch(t, in)
	}
	r.endLaunches()
	store.records.Store(0)
	r.p.retireFunctions(t.Context())
	require.Nil(t, r.function())
	require.EqualValues(t, 2, store.records.Load(), "one read before the fences and one after them")
}

// Relay admission and a worker's wake can find the command link just before
// retirement removes it.
func TestLinkRemovalDuringAdmission(t *testing.T) {
	r := newRetireRig(t, sessionstore.NewMemory())
	in, _ := r.reserve(t)
	w := r.launch(t, in)
	entry := r.links.entry(w.name)
	r.p.mu.Lock()
	delete(r.p.workers, w.name)
	r.p.mu.Unlock()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			r.links.removeEntry(w.name, entry)
			r.links.entriesMu.Lock()
			r.links.entries[w.name] = entry
			r.links.entriesMu.Unlock()
		}
	}()
	defer func() { close(stop); <-done }()
	status := &relay.RelayStatus{Instance: "relay"}
	for range 20000 {
		err := r.p.enrollLeg(t.Context(), w, r.links.relay, status)
		require.ErrorIs(t, err, ErrNotReady)
		require.ErrorIs(t, err, errRelayAdmissionWaiting, "a retired worker is no relay fault")
		_, err = r.p.wakeHeartbeat(t.Context(), w, HeartbeatRequest{})
		require.Error(t, err)
	}
}

// A linked worker process that still has a session ignores function_gone. Its
// lifetime remains its limit.
func TestFunctionWithSessionIgnoresGone(t *testing.T) {
	r := newRetireRig(t, sessionstore.NewMemory())
	in, key := r.reserve(t)
	answer, err := r.p.publicCreate(t.Context(), key, in)
	require.NoError(t, err)
	links := make(chan struct{}, 100)
	gone := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = workerlink.WriteValue(w, "welcome", LinkWelcome{FunctionGone: true})
		links <- struct{}{}
	}))
	gone.Config.Protocols = r.server.Config.Protocols
	gone.Start()
	defer gone.Close()
	d := &DialOut{Credential: fixtureCredential, Name: r.worker.OwnerID().Name, URL: gone.URL, Worker: r.worker, started: true}
	done := make(chan error, 1)
	go func() { done <- d.Run(t.Context()) }()
	<-links
	select {
	case <-links: // it links again after the first answer
	case <-done:
		t.Fatal("the worker left its session")
	}
	require.NoError(t, r.p.End(t.Context(), answer.ID))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the empty worker did not obey function_gone")
	}
}

// An operator runs a fixed carrier worker all the time.
func TestFixedCarrierWorkerIsNotRetired(t *testing.T) {
	provider, _, _ := localColdTURN(t)
	rig, relay := newRunningRelayRig(t, provider, "a")
	rig.joinDialOut(t, relay, nil)
	answer, err := coldCreate(t, rig.p)()
	require.NoError(t, err)
	require.NoError(t, rig.p.End(t.Context(), answer.ID))
	rig.p.mu.Lock()
	w := rig.p.workers["a"]
	w.carrierAdmitUntil = w.carrierAdmitUntil.Add(-mediaworker.CreateRetryWindow)
	rig.p.mu.Unlock()
	rig.p.retireDynamicWorkers(t.Context())
	rig.p.retireFunction(t.Context(), w)
	rig.p.mu.Lock()
	defer rig.p.mu.Unlock()
	require.Same(t, w, rig.p.workers["a"])
	require.False(t, w.retiring)
}
