package mediaworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/relaishq/relais/internal/privateapi"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestRepeatedWorkerCreateHasOneEffect(t *testing.T) {
	w := newTestWorker(t)
	req := CreateRequest{Instance: w.instance, Offer: testOffer(testOfferAttrs{}), Target: w.LocalAddr(), Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
	type outcome struct {
		reply CreateReply
		err   error
	}
	outcomes := make(chan outcome, 8)
	var wg sync.WaitGroup
	for range cap(outcomes) {
		wg.Go(func() {
			reply, err := w.CreateKeyed(t.Context(), req)
			outcomes <- outcome{reply, err}
		})
	}
	wg.Wait()
	close(outcomes)
	q := CreateLookup{Instance: req.Instance, Reservation: req.Reservation, Binding: req.Binding}
	want, err := w.LookupCreate(t.Context(), q)
	require.NoError(t, err)
	require.NotEmpty(t, want.ID)
	require.NotEmpty(t, want.Answer)
	for out := range outcomes {
		if errors.Is(out.err, ErrCreatePending) {
			require.Empty(t, out.reply)
			continue
		}
		require.NoError(t, out.err)
		require.Equal(t, want, out.reply)
	}
	other := newTestWorker(t)
	wrongWorker, err := other.CreateKeyed(t.Context(), req)
	require.ErrorIs(t, err, ErrCreateConflict)
	require.Empty(t, wrongWorker)
	require.Zero(t, other.SessionCount())
	for _, change := range []func(*CreateRequest){
		func(r *CreateRequest) { r.Offer += " " }, func(r *CreateRequest) { r.RelaySlot = "another" }, func(r *CreateRequest) { r.Binding = strings.Repeat("b", 64) },
	} {
		changed := req
		change(&changed)
		reply, err := w.CreateKeyed(t.Context(), changed)
		require.ErrorIs(t, err, ErrCreateConflict)
		require.Empty(t, reply)
	}
	q.Binding = strings.Repeat("b", 64)
	reply, err := w.LookupCreate(t.Context(), q)
	require.ErrorIs(t, err, ErrCreateConflict)
	require.Empty(t, reply)
	require.Equal(t, 1, w.SessionCount())
	require.NoError(t, w.EndSession(want.ID))
	reply, err = w.CreateKeyed(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, want, reply, "ending a call cannot evict its result early")
}

func TestExpiredWorkerCreateCannotPublishOrReveal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Worker
		q := CreateLookup{Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
		w.creates.entries = map[string]*workerCreate{q.Reservation: {lookup: q, done: true, reply: CreateReply{ID: "secret", Answer: "private"}}}
		reply, err := w.LookupCreate(t.Context(), q)
		require.NoError(t, err)
		require.Equal(t, "secret", reply.ID)
		time.Sleep(CreateRetryWindow)
		reply, err = w.LookupCreate(t.Context(), q)
		require.ErrorIs(t, err, ErrCreateExpired)
		require.Empty(t, reply)
		delete(w.creates.entries, q.Reservation)
		reply, err = w.CreateKeyed(t.Context(), CreateRequest{Reservation: q.Reservation, Binding: q.Binding, Offer: testOffer(testOfferAttrs{})})
		require.ErrorIs(t, err, ErrCreateExpired)
		require.Empty(t, reply)
		require.Empty(t, w.creates.entries)
	})
}

func TestExpiredLookupDistinguishesInflightAbsentAndOtherInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := Worker{instance: "original"}
		q := CreateLookup{Instance: w.instance, Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
		w.creates.entries = map[string]*workerCreate{q.Reservation: {lookup: q}}
		time.Sleep(CreateRetryWindow)
		_, err := w.LookupCreate(t.Context(), q)
		require.ErrorIs(t, err, ErrCreatePending)
		delete(w.creates.entries, q.Reservation)
		_, err = w.LookupCreate(t.Context(), q)
		require.ErrorIs(t, err, ErrCreateAbsent)
		_, err = w.CreateKeyed(t.Context(), CreateRequest{Instance: q.Instance, Reservation: q.Reservation, Binding: q.Binding})
		require.ErrorIs(t, err, ErrCreateExpired)
		// Simulate the wall clock stepping back below a refusal already issued.
		fresh := CreateLookup{Instance: w.instance, Reservation: NewCreateKey(), Binding: q.Binding}
		w.creates.latest = time.Now().Add(2 * CreateRetryWindow)
		_, err = w.LookupCreate(t.Context(), fresh)
		require.ErrorIs(t, err, ErrCreateAbsent)
		_, err = w.CreateKeyed(t.Context(), CreateRequest{Instance: fresh.Instance, Reservation: fresh.Reservation, Binding: fresh.Binding})
		require.ErrorIs(t, err, ErrCreateExpired)
		w.instance = "replacement"
		_, err = w.LookupCreate(t.Context(), q)
		require.ErrorIs(t, err, ErrCreatePending)
	})
}

func TestCreatePrunesOnlyCompletedExpiredResults(t *testing.T) {
	w := newTestWorker(t)
	req := CreateRequest{Instance: w.instance, Target: w.LocalAddr(), Offer: testOffer(testOfferAttrs{}), Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
	w.creates.entries = map[string]*workerCreate{"finished": {done: true, expires: time.Now().Add(-time.Second)}, "running": {expires: time.Now().Add(-time.Second)}}
	_, err := w.CreateKeyed(t.Context(), req)
	require.NoError(t, err)
	require.NotContains(t, w.creates.entries, "finished")
	require.Contains(t, w.creates.entries, "running")
	for i := len(w.creates.entries); i < maxCreateResults; i++ {
		w.creates.entries[strconv.Itoa(i)] = &workerCreate{done: true, expires: time.Now().Add(time.Minute)}
	}
	req.Reservation = NewCreateKey()
	_, err = w.CreateKeyed(t.Context(), req)
	require.ErrorIs(t, err, ErrCreateCapacity)
	require.Len(t, w.creates.entries, maxCreateResults)
	server := httptest.NewServer(w.PrivateHandler())
	t.Cleanup(server.Close)
	err = privateapi.Do(t.Context(), server.Client(), server.URL, http.MethodPost, "/sessions", req, &CreateReply{}, RemoteErrors)
	require.ErrorIs(t, err, ErrCreateCapacity)
	var failure *privateapi.HTTPError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusServiceUnavailable, failure.StatusCode)
}

func TestStoredCreateFailureReturnsDefiniteResult(t *testing.T) {
	w := newTestWorker(t)
	req := CreateRequest{Instance: w.instance, Target: w.LocalAddr(), Offer: testOffer(testOfferAttrs{}), RelaySlot: "unconfigured", Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
	_, err := w.CreateKeyed(t.Context(), req)
	require.ErrorIs(t, err, ErrCreateFailed)
	reply, err := w.LookupCreate(t.Context(), CreateLookup{Instance: w.instance, Reservation: req.Reservation, Binding: req.Binding})
	require.ErrorIs(t, err, ErrCreateFailed)
	require.Empty(t, reply)
	require.Zero(t, w.SessionCount())
}

// Expose only Store, so a successful claim reaches the missing RelayAssignments check.
type createClaimRecorder struct {
	sessionstore.Store
	claimed sessionstore.Lease
}

func (s *createClaimRecorder) Claim(ctx context.Context, id string, owner sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	lease, err := s.Store.Claim(ctx, id, owner, ttl)
	s.claimed = lease
	return lease, err
}

func TestKeyedCreateRetainsRelayRefusal(t *testing.T) {
	var v2 AgentConfig
	v2UnitRegistration(&v2UnitAgent{state: agent.State{Version: 1}}, agent.Limits{}, nil)(&v2)
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"v2 agent", Config{Agent: v2}},
		{"component mode", Config{SplitCheckpoints: true}},
		{"legacy", Config{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := &createClaimRecorder{Store: sessionstore.NewMemory()}
			first := netip.MustParseAddrPort("127.0.0.1:1")
			second := netip.MustParseAddrPort("127.0.0.1:2")
			tc.cfg.Name = "worker"
			tc.cfg.Relay = &RelayConfig{Owners: store, Addr: first, PublicAddr: first}
			w, err := New(tc.cfg)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, w.Close()) })
			require.NoError(t, w.ConfigureRelays(ctx, relayEnrollment([]RelaySlot{
				{ID: "r1", Leg: first, Public: first}, {ID: "r2", Leg: second, Public: second},
			}, 1)))

			server := httptest.NewServer(w.PrivateHandler())
			t.Cleanup(server.Close)
			req := CreateRequest{Instance: w.instance, Target: w.LocalAddr(), Offer: testOffer(testOfferAttrs{}), RelaySlot: "r1", Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
			var reply CreateReply
			err = privateapi.Do(ctx, server.Client(), server.URL, http.MethodPost, "/sessions", req, &reply, RemoteErrors)
			require.ErrorIs(t, err, ErrCreateFailed)
			require.ErrorContains(t, err, ErrRelayUnsupported.Error())
			require.Empty(t, reply)
			reply, err = w.LookupCreate(ctx, CreateLookup{Instance: req.Instance, Reservation: req.Reservation, Binding: req.Binding})
			require.ErrorIs(t, err, ErrCreateFailed)
			require.Empty(t, reply)
			require.Zero(t, w.SessionCount())
			require.Equal(t, req.Reservation, store.claimed.CreateReservation)
			ended, err := store.Get(ctx, store.claimed.SessionID)
			require.ErrorIs(t, err, sessionstore.ErrEnded)
			require.Equal(t, store.claimed.Epoch, ended.Epoch)
		})
	}
}

func TestUnkeyedWorkerCreateDoesNotRetainAnswer(t *testing.T) {
	w := newTestWorker(t)
	server := httptest.NewServer(w.PrivateHandler())
	t.Cleanup(server.Close)
	var reply CreateReply
	err := privateapi.Do(t.Context(), server.Client(), server.URL, http.MethodPost, "/sessions", CreateRequest{Offer: testOffer(testOfferAttrs{}), Reservation: "create:ordinary"}, &reply, RemoteErrors)
	require.NoError(t, err)
	require.NotEmpty(t, reply.Answer)
	require.Empty(t, w.creates.entries)
}

func TestExpiredReceiptCanRecoverExactTenureWithoutAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w Worker
		q := CreateLookup{Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
		lease := sessionstore.Lease{SessionID: "ended", Worker: testowner.ID("worker-9"), Epoch: 7}
		w.creates.entries = map[string]*workerCreate{q.Reservation: {lookup: q, done: true, reply: CreateReply{ID: "ended", Lease: lease, Answer: "private answer"}}}
		time.Sleep(CreateRetryWindow)
		reply, err := w.LookupCreate(t.Context(), q)
		require.ErrorIs(t, err, ErrCreateExpired)
		require.Empty(t, reply)
		q.RecoverTenure = true
		reply, err = w.LookupCreate(t.Context(), q)
		require.NoError(t, err)
		require.Equal(t, CreateReply{ID: "ended", Lease: lease}, reply)
	})
}

type refusedClaimStore struct {
	sessionstore.Store
	err error
}

func (s refusedClaimStore) Claim(context.Context, string, sessionstore.OwnerID, time.Duration) (sessionstore.Lease, error) {
	return sessionstore.Lease{}, s.err
}

// Control learns only create_failed: the worker's own line names the step
// with a fixed word. A replay of the stored result adds no line, and the
// refusals that control names itself add none here.
func TestFailedCreateLogsItsReason(t *testing.T) {
	var out bytes.Buffer
	var mu sync.Mutex
	saved, flags := log.Writer(), log.Flags()
	log.SetOutput(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return out.Write(p) }))
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(saved); log.SetFlags(flags) })
	relayed := func(err error) Config {
		addr := netip.MustParseAddrPort("127.0.0.1:1")
		return Config{Name: "worker", Relay: &RelayConfig{Addr: addr, PublicAddr: addr, Owners: refusedClaimStore{sessionstore.NewMemory(), err}}}
	}
	badAgent := Config{Name: "worker"}
	v2UnitRegistration(&v2UnitAgent{state: agent.State{Version: 1, Bytes: make([]byte, 1<<20)}}, agent.Limits{}, nil)(&badAgent.Agent)
	for name, tc := range map[string]struct {
		cfg   Config
		slot  string
		offer string
		drain bool
		want  string
	}{
		"store timeout": {cfg: relayed(&sessionstore.TransientError{Op: "claim", Err: context.DeadlineExceeded}), want: "warning: session create failed reason=store\n"},
		"store refusal": {cfg: relayed(errors.New("NOPERM claim turn at 10.0.0.9")), want: "warning: session create failed reason=store\n"},
		"relay slot":    {cfg: Config{Name: "worker"}, slot: "unconfigured", want: "warning: session create failed reason=relay_unsupported\n"},
		"agent start":   {cfg: badAgent, want: "warning: session create failed reason=agent\n"},
		"bad offer":     {cfg: Config{Name: "worker"}, offer: "v=0\r\n"},
		"draining":      {cfg: Config{Name: "worker"}, drain: true},
	} {
		t.Run(name, func(t *testing.T) {
			w, err := New(tc.cfg)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, w.Close()) })
			if tc.drain {
				w.mu.Lock()
				w.draining = true
				w.mu.Unlock()
			}
			if tc.offer == "" {
				tc.offer = testOffer(testOfferAttrs{})
			}
			mu.Lock()
			out.Reset()
			mu.Unlock()
			req := CreateRequest{Instance: w.instance, Target: w.LocalAddr(), Offer: tc.offer, RelaySlot: tc.slot, Reservation: NewCreateKey(), Binding: strings.Repeat("a", 64)}
			for range 2 {
				_, err = w.CreateKeyed(t.Context(), req)
				require.Error(t, err)
			}
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tc.want, out.String())
		})
	}
	for err, want := range map[error]string{
		ErrClosed: "closed", ErrNotEstablished: "not_ready", ErrNoCarrierCandidate: "no_carrier_candidate",
		ErrTooManyCarrierPeers: "too_many_carrier_peers",
		errors.Join(carrierUnavailable(errors.New("allocate at 10.0.0.9"))): "carrier", errors.New("session abc"): "internal",
		carrierUnavailable(fmt.Errorf("allocate at 10.0.0.9: %w", context.DeadlineExceeded)): "carrier_timeout",
	} {
		require.Equal(t, want, createFailureReason(err))
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
