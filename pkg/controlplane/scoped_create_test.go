package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

func TestScopedCreateRecoversEachWorkerAnswer(t *testing.T) {
	for _, mode := range []string{"inbound", "dial-out"} {
		for _, kind := range []string{"memory", "redis"} {
			for _, recoverFirst := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/recover-before-restart=%t", mode, kind, recoverFirst), func(t *testing.T) {
					var store sessionstore.Store = sessionstore.NewMemory()
					if kind == "redis" {
						addr := redistestenv.Address(t)
						if addr == "" {
							if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
								t.Fatal("dedicated Redis required")
							}
							t.Skip("dedicated Redis not configured")
						}
						db, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: addr, Prefix: "scoped-create:" + randomToken() + ":"}, make([]byte, 32))
						require.NoError(t, err)
						t.Cleanup(func() { require.NoError(t, db.Close()) })
						store = db
					}
					testScopedWorkerAnswers(t, mode, store, recoverFirst)
				})
			}
		}
	}
}

func testScopedWorkerAnswers(t *testing.T, mode string, store sessionstore.Store, recoverFirst bool) {
	ctx := t.Context()
	addr := netip.MustParseAddrPort("127.0.0.1:1")
	worker, err := mediaworker.New(mediaworker.Config{Name: "a", ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{DialOut: mode == "dial-out", Addr: addr, PublicAddr: addr, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	sdp, err := os.ReadFile("../callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	inputs := []CreateInput{
		{Caller: "alice", Worker: "a", Offer: string(sdp), RelayChange: true},
		{Caller: "bob", Worker: "a", Offer: strings.ReplaceAll(string(sdp), "Kq3v", "Bk48")},
	}
	keys := []string{mediaworker.NewCreateKey(), mediaworker.NewCreateKey()}
	type result struct {
		key   string
		reply mediaworker.CreateReply
		err   error
	}
	effects := make(chan result, 2)
	release := make(chan struct{})
	var creates atomic.Int32
	private := worker.PrivateHandler()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sessions" {
			private.ServeHTTP(w, r)
			return
		}
		creates.Add(1)
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req mediaworker.CreateRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("worker create request: %v", err)
		}
		for i, key := range keys {
			if req.Reservation == key && (req.Offer != inputs[i].Offer || req.Binding != inputs[i].binding()) {
				t.Error("worker received another offer or binding for this key")
			}
		}
		rw := httptest.NewRecorder()
		private.ServeHTTP(rw, r)
		var reply mediaworker.CreateReply
		err := json.Unmarshal(rw.Body.Bytes(), &reply)
		effects <- result{req.Reservation, reply, err}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		if req.Reservation == keys[0] {
			// The worker finished. Its caller receives an unreadable reply.
			_, _ = io.WriteString(w, "{")
			return
		}
		w.WriteHeader(rw.Code)
		_, _ = w.Write(rw.Body.Bytes())
	})
	var fixed FixedWorker
	if mode == "inbound" {
		srv := fixtureServer("a", handler)
		t.Cleanup(srv.Close)
		fixed = FixedWorker{Name: "a", URL: srv.URL}
	} else {
		fixed = FixedWorker{Name: "a", URL: "dial-out"}
	}
	start := func(sequence uint64) *Plane {
		var p *Plane
		if mode == "dial-out" {
			rig := newPipeAdmissionRig(t, noContentHandler(), store)
			p = rig.p
			authorizeLongControl(t, p)
			stream, err := rig.openWorkerWithStatus(t, "a", sequence, 0, worker.LocalAddr(), worker.StatusSnapshot())
			require.NoError(t, err)
			worker.MarkLinkReady()
			stream.run(handler)
			require.NoError(t, p.waitWorkerLink(ctx, worker.LocalAddr()))
		} else {
			p = New(&fakeRelay{}, store)
			p.ConfigureWorkerRegistration(fixtureCredential, false)
			authorizeLongControl(t, p)
		}
		p.SetRelayReady(true)
		require.NoError(t, p.rebuild(ctx, []FixedWorker{fixed}))
		return p
	}
	p := start(1)
	results := make(chan result, 8)
	create := func(p *Plane, i int) {
		reply, err := p.CreateWithKey(ctx, keys[i], inputs[i])
		results <- result{keys[i], reply, err}
	}
	for i := range inputs {
		go create(p, i)
	}
	want := map[string]mediaworker.CreateReply{}
	for range inputs {
		select {
		case r := <-effects:
			require.NoError(t, r.err)
			require.NotEmpty(t, r.reply.Answer)
			want[r.key] = r.reply
		case r := <-results:
			t.Fatalf("create returned before worker effect: %v", r.err)
		case <-time.After(5 * time.Second):
			t.Fatal("worker effect did not complete")
		}
	}
	require.NotEqual(t, want[keys[0]].ID, want[keys[1]].ID)
	require.NotEqual(t, want[keys[0]].Answer, want[keys[1]].Answer)
	for i := range inputs {
		go create(p, i)
	}
	for range inputs {
		r := <-results
		require.ErrorIs(t, r.err, mediaworker.ErrCreatePending)
		require.Empty(t, r.reply.ID)
	}
	close(release)
	for range inputs {
		r := <-results
		if r.key == keys[0] {
			require.ErrorIs(t, r.err, mediaworker.ErrCreatePending)
		} else {
			require.NoError(t, r.err)
			require.Equal(t, want[r.key], r.reply)
		}
	}
	if recoverFirst {
		for i := range inputs {
			go create(p, i)
		}
		for range inputs {
			r := <-results
			require.NoError(t, r.err)
			require.Equal(t, want[r.key], r.reply)
		}
	}
	// Also exercise a restart before any caller tried to recover the lost
	// answer. The successor has only its journal and the same worker.
	p.BeginShutdown()
	require.NoError(t, p.restart.store.ReleaseControl(ctx, p.restart.guard.Load().lease))
	next := start(2)
	for i := range inputs {
		go create(next, i)
	}
	for range inputs {
		r := <-results
		require.NoError(t, r.err)
		require.Equal(t, want[r.key], r.reply)
	}
	for _, change := range []func(*CreateInput){
		func(in *CreateInput) { in.Caller = "bob" }, func(in *CreateInput) { in.Worker = "" },
		func(in *CreateInput) { in.Offer += " " }, func(in *CreateInput) { in.RelayChange = false }, func(in *CreateInput) { in.MediaProgress = true },
	} {
		in := inputs[0]
		change(&in)
		reply, err := next.CreateWithKey(ctx, keys[0], in)
		require.ErrorIs(t, err, mediaworker.ErrCreateConflict)
		require.Empty(t, reply)
	}
	require.EqualValues(t, 2, creates.Load())
	require.Equal(t, 2, worker.SessionCount())
	require.Zero(t, next.workers["a"].reserved)
}

func TestScopedCreateExpiryRequiresWorkerProof(t *testing.T) {
	ctx := t.Context()
	addr := netip.MustParseAddrPort("127.0.0.1:23461")
	var inventory atomic.Pointer[mediaworker.InstalledSession]
	var refusal atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/create-result" {
			var q mediaworker.CreateLookup
			if !privateapi.Read(rw, r, &q) {
				return
			}
			if q.Instance != "worker-instance" {
				t.Error("lookup missing original instance")
			}
			if refusal.Load() {
				privateapi.Error(rw, mediaworker.ErrCreateAbsent, mediaworker.RemoteErrors)
			} else {
				privateapi.Error(rw, mediaworker.ErrCreatePending, mediaworker.RemoteErrors)
			}
			return
		}
		status := mediaworker.WorkerStatus{Instance: "worker-instance", Address: addr, InventoryKnown: true}
		if entry := inventory.Load(); entry != nil {
			status.Inventory = []mediaworker.InstalledSession{*entry}
		}
		_ = json.NewEncoder(rw).Encode(status)
	}))
	t.Cleanup(server.Close)
	p := New(&fakeRelay{}, sessionstore.NewMemory())
	require.NoError(t, p.Register("a", addr, &RemoteWorker{URL: server.URL}))
	authorizeLongControl(t, p)
	in := CreateInput{Caller: "alice", Worker: "a", Offer: "offer"}
	w := p.workers["a"]
	w.instance = "worker-instance"
	key := fmt.Sprintf("create:k1.%x-%s", time.Now().Add(-2*mediaworker.CreateRetryWindow).UnixMilli(), randomToken())
	require.NoError(t, p.controlRecord(ctx, key, p.scopedIntent(w, in.binding(), "", true)))
	_, err := p.store.Claim(ctx, "unrelated", p.ownerID(w), time.Minute)
	require.NoError(t, err)
	require.NoError(t, p.reconcileCreates(ctx))
	reply, err := p.CreateWithKey(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreateExpired)
	require.Empty(t, reply)
	require.Equal(t, 1, w.reserved)
	records, err := p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Contains(t, records, key)
	// A delayed claim can become visible before its session is installed.
	lease, err := p.store.Claim(sessionstore.WithCreateReservation(ctx, key), "late", p.ownerID(w), time.Minute)
	require.NoError(t, err)
	require.NoError(t, p.reconcileCreates(ctx))
	require.Equal(t, 1, w.reserved)
	inventory.Store(&mediaworker.InstalledSession{ID: lease.SessionID, Owner: p.ownerID(w), Epoch: lease.Epoch})
	require.NoError(t, p.reconcileCreates(ctx))
	require.Zero(t, w.reserved)
	_, err = p.lookup(lease.SessionID)
	require.NoError(t, err)
	require.NoError(t, p.reconcileCreates(ctx))
	records, err = p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.NotContains(t, records, key, "only a settled expired locator can be pruned")
	// The same empty inventory is now backed by the original process refusing
	// a late create. It settles an unknown key even with an unrelated lease.
	absent := fmt.Sprintf("create:k1.%x-%s", time.Now().Add(-2*mediaworker.CreateRetryWindow).UnixMilli(), randomToken())
	require.NoError(t, p.controlRecord(ctx, absent, p.scopedIntent(w, in.binding(), "", true)))
	require.NoError(t, p.reconcileCreates(ctx))
	require.Equal(t, 1, w.reserved)
	refusal.Store(true)
	require.NoError(t, p.reconcileCreates(ctx))
	require.Zero(t, w.reserved)
	require.NoError(t, p.reconcileCreates(ctx))
	records, err = p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.NotContains(t, records, absent)
	_, err = p.store.Get(ctx, "unrelated")
	require.NoError(t, err)
}

type failedCreateReceiptAck struct {
	*failingControlJournal
	dropIntent atomic.Bool
	dropped    atomic.Bool
}

func (s *failedCreateReceiptAck) PutControlRecord(ctx context.Context, lease sessionstore.ControlLease, key string, data json.RawMessage) error {
	if err := s.failingControlJournal.PutControlRecord(ctx, lease, key, data); err != nil {
		return err
	}
	var intent createIntent
	if json.Unmarshal(data, &intent) == nil && intent.Binding != "" && intent.Disposition == "" && s.dropIntent.CompareAndSwap(true, false) {
		return sessionstore.ErrTransient
	}
	if intent.Disposition == "created" && s.dropped.CompareAndSwap(false, true) {
		return sessionstore.ErrTransient
	}
	return nil
}

func TestScopedCreateIntentFailureAndLostSettlementAck(t *testing.T) {
	ctx := t.Context()
	store := &failedCreateReceiptAck{failingControlJournal: &failingControlJournal{Memory: sessionstore.NewMemory()}}
	addr := netip.MustParseAddrPort("127.0.0.1:1")
	w, err := mediaworker.New(mediaworker.Config{Name: "a", ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: addr, PublicAddr: addr, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	p := New(&fakeRelay{}, store)
	require.NoError(t, p.Register("a", w.LocalAddr(), w))
	authorizeLongControl(t, p)
	sdp, err := os.ReadFile("../callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	in := CreateInput{Offer: string(sdp), Caller: "caller", Worker: "a"}
	key := mediaworker.NewCreateKey()
	store.fail.Store(true)
	reply, err := p.CreateWithKey(ctx, key, in)
	require.ErrorIs(t, err, sessionstore.ErrTransient)
	require.Empty(t, reply)
	require.Zero(t, w.SessionCount())
	require.Zero(t, p.workers["a"].reserved)
	require.Empty(t, p.restart.creates)
	store.fail.Store(false)
	// Independently lose the acknowledgement after the intent did land.
	// The resulting row must not strand admission or permit dispatch.
	store.dropIntent.Store(true)
	unsent := mediaworker.NewCreateKey()
	_, err = p.CreateWithKey(ctx, unsent, in)
	require.ErrorIs(t, err, sessionstore.ErrTransient)
	_, err = p.CreateWithKey(ctx, unsent, in)
	require.ErrorIs(t, err, ErrCreateNotSent)
	require.Zero(t, w.SessionCount())
	require.NoError(t, p.reconcileCreates(ctx))
	require.Zero(t, p.workers["a"].reserved)
	reply, err = p.CreateWithKey(ctx, key, in)
	require.NoError(t, err)
	require.NotEmpty(t, reply.ID)
	require.True(t, store.dropped.Load())
	require.Zero(t, p.workers["a"].reserved)
	require.NoError(t, p.reconcileCreates(ctx))
	require.Empty(t, p.restart.creates)
	again, err := p.CreateWithKey(ctx, key, in)
	require.NoError(t, err)
	require.Equal(t, reply, again)
	require.Equal(t, 1, w.SessionCount())
}

func TestScopedCreateNotSentStaysDefinite(t *testing.T) {
	for _, instance := range []string{"", "unreachable-instance"} {
		t.Run("known-instance="+fmt.Sprint(instance != ""), func(t *testing.T) {
			store := sessionstore.NewMemory()
			rig := newPipeAdmissionRig(t, noContentHandler(), store)
			p := New(&fakeRelay{}, store) // placement succeeds, then the command transport refuses dispatch
			require.NoError(t, p.register("a", rig.addr, rig.links.entry("a").remote, instance, "", true))
			authorizeLongControl(t, p)
			key := mediaworker.NewCreateKey()
			in := CreateInput{Offer: "offer", Caller: "caller", Worker: "a"}
			for range 2 {
				reply, err := p.CreateWithKey(t.Context(), key, in)
				require.ErrorIs(t, err, ErrCreateNotSent)
				require.NotErrorIs(t, err, mediaworker.ErrCreatePending)
				require.Empty(t, reply)
				require.Zero(t, p.workers["a"].reserved)
			}
			in.Caller = "other"
			reply, err := p.CreateWithKey(t.Context(), key, in)
			require.ErrorIs(t, err, mediaworker.ErrCreateConflict)
			require.Empty(t, reply)
		})
	}
}

func TestTakeoverTransfersClaimFromUncertainScopedCreate(t *testing.T) {
	ctx := t.Context()
	p, a, b, _ := setup(t)
	p.workers["b"].worker = &takeoverWorker{fakeWorker: b}
	authorizeLongControl(t, p)
	w := p.workers["a"]
	key := mediaworker.NewCreateKey()
	intent := p.scopedIntent(w, CreateInput{Caller: "caller", Offer: "offer", Worker: "a"}.binding(), "", true)
	w.reserved++
	_, err := p.startCreateIntent(ctx, w, key, intent, p.restart.guard.Load().lease)
	require.NoError(t, err)
	id, _, err := a.CreateSession(sessionstore.WithCreateReservation(ctx, key), "offer")
	require.NoError(t, err)
	lease, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, key, lease.CreateReservation)
	require.NoError(t, p.store.PutState(ctx, lease, takeoverSnapshot(t, id, 0)))
	require.ErrorIs(t, p.finishCreate(ctx, key, w, "", context.DeadlineExceeded), mediaworker.ErrCreatePending)
	expireObservedWorker(t, w)
	require.True(t, p.recoverWorker(ctx, w, time.Now()))
	current, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, b.OwnerID(), current.Worker)
	require.Greater(t, current.Epoch, lease.Epoch)
	require.Empty(t, current.CreateReservation)
	require.Zero(t, w.reserved, "takeover persists its outcome before the next journal tick")
	records, err := p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	var completed createIntent
	require.NoError(t, json.Unmarshal(records[key], &completed))
	require.Equal(t, "recovered", completed.Disposition)
	p.BeginShutdown()
	require.NoError(t, p.restart.store.ReleaseControl(ctx, p.restart.guard.Load().lease))
	next := New(&fakeRelay{}, p.store)
	authorizeLongControl(t, next)
	require.NoError(t, next.reconcileCreates(ctx))
	reply, err := next.CreateWithKey(ctx, key, CreateInput{Caller: "caller", Offer: "offer", Worker: "a"})
	require.ErrorIs(t, err, mediaworker.ErrCreateRecovered)
	require.Empty(t, reply)
	require.Empty(t, next.restart.creates)
}

// The process answering at the original address has restarted. Its empty
// inventory cannot certify a command sent to its predecessor.
func TestScopedCreateAfterWorkerRestartWaitsForTakeover(t *testing.T) {
	ctx := t.Context()
	addr := netip.MustParseAddrPort("127.0.0.1:1")
	worker, err := mediaworker.New(mediaworker.Config{Name: "a", ListenAddr: "127.0.0.1:0"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	server := httptest.NewServer(worker.PrivateHandler())
	t.Cleanup(server.Close)
	p := New(&fakeRelay{}, sessionstore.NewMemory())
	authorizeLongControl(t, p)
	require.NoError(t, p.Register("a", addr, &RemoteWorker{URL: server.URL}))
	w := p.workers["a"]
	w.instance = "previous-instance"
	key := fmt.Sprintf("create:k1.%x-%s", time.Now().Add(-2*mediaworker.CreateRetryWindow).UnixMilli(), randomToken())
	intent := p.scopedIntent(w, CreateInput{Caller: "caller", Offer: "offer"}.binding(), "", true)
	require.NoError(t, p.controlRecord(ctx, key, intent))
	require.NoError(t, p.reconcileCreates(ctx))
	require.Equal(t, 1, w.reserved)
	// The registration can learn another identity before takeover completes.
	p.mu.Lock()
	w.instance = worker.StatusSnapshot().Instance
	p.mu.Unlock()
	require.NoError(t, p.reconcileCreates(ctx))
	require.Equal(t, 1, w.reserved, "an instance change cannot settle a pending create")
	expireObservedWorker(t, w)
	require.NoError(t, p.reconcileCreates(ctx))
	require.Equal(t, 1, w.reserved)
	old, err := p.store.Claim(sessionstore.WithCreateReservation(ctx, key), "old", intent.ownerID(), time.Minute)
	require.NoError(t, err)
	w.observation.recoveryFinished(true)
	require.NoError(t, p.reconcileCreates(ctx))
	require.Equal(t, 1, w.reserved, "a surviving claim still belongs to takeover")
	require.NoError(t, p.store.Release(ctx, old))
	require.NoError(t, p.reconcileCreates(ctx))
	require.Zero(t, w.reserved)
	require.True(t, w.observation.canReplace(w.reserved))
	require.NoError(t, p.reconcileCreates(ctx))
	records, err := p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.NotContains(t, records, key)
}

func TestScopedCreateAfterReaddressUsesOriginalInstance(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	leg := netip.MustParseAddrPort("127.0.0.1:1")
	worker, err := mediaworker.New(mediaworker.Config{Name: "a", ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{DialOut: true, Addr: leg, PublicAddr: leg, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	rig := newPipeAdmissionRig(t, noContentHandler(), store)
	p := rig.p
	authorizeLongControl(t, p)
	original := rig.addr
	status := worker.StatusSnapshot()
	status.Address = original
	stream, err := rig.openWorkerWithStatus(t, "a", 1, 0, original, status)
	require.NoError(t, err)
	stream.run(worker.PrivateHandler())
	require.NoError(t, p.waitWorkerLink(ctx, original))
	w := p.workers["a"]
	key := fmt.Sprintf("create:k1.%x-%s", time.Now().Add(-2*mediaworker.CreateRetryWindow).UnixMilli(), randomToken())
	intent := p.scopedIntent(w, CreateInput{Caller: "caller", Offer: "offer"}.binding(), "", true)
	require.Equal(t, worker.OwnerID(), p.ownerID(w))
	require.Equal(t, status.Instance, intent.Instance)
	require.NoError(t, p.controlRecord(ctx, key, intent))
	// The journal outlives this registration. Exercise the same readdress
	// operation used after dial-out rebind has drained the original leg.
	p.mu.Lock()
	w.observation.markDraining()
	p.mu.Unlock()
	require.NoError(t, p.readdress(ctx, "a", w, worker.LocalAddr()))
	w = p.workers["a"]
	require.Equal(t, worker.OwnerID(), p.ownerID(w), "readdress preserves the signed owner")
	require.NoError(t, p.reconcileCreates(ctx))
	require.Equal(t, 1, w.reserved, "lookup on an unavailable link cannot settle the original create")
	status.Address = worker.LocalAddr()
	reconnected, err := rig.openWorkerWithStatus(t, "a", 2, 0, status.Address, status)
	require.NoError(t, err)
	reconnected.run(worker.PrivateHandler())
	require.NoError(t, p.waitWorkerLink(ctx, status.Address))
	// An unavailable registration in the same scan must not block this proof.
	orphan := mediaworker.NewCreateKey()
	missing := intent
	missing.Worker = "offline"
	require.NoError(t, p.controlRecord(ctx, orphan, missing))
	require.NoError(t, p.reconcileCreates(ctx))
	require.Zero(t, w.reserved)
	require.NoError(t, p.reconcileCreates(ctx))
	records, err := p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.NotContains(t, records, key)
	require.Contains(t, records, orphan)
}

func TestScopedWorkerRefusalsSettleWithoutRedispatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"failed", mediaworker.ErrCreateFailed}, {"conflict", mediaworker.ErrCreateConflict},
		{"expired", mediaworker.ErrCreateExpired}, {"capacity", mediaworker.ErrCreateCapacity},
		{"relay_unsupported", mediaworker.ErrRelayUnsupported},
	} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lost-reply=%t", tc.name, lost), func(t *testing.T) {
				var dispatched atomic.Int32
				var reachable atomic.Bool
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/sessions":
						dispatched.Add(1)
						if lost {
							privateapi.Error(w, privateapi.Uncertain(context.DeadlineExceeded), nil)
							return
						}
					case "/create-result":
						if !reachable.Load() {
							http.Error(w, "lookup failed", http.StatusBadGateway)
							return
						}
					default:
						t.Errorf("unexpected path %q", r.URL.Path)
					}
					privateapi.Error(w, tc.cause, mediaworker.RemoteErrors)
				}))
				t.Cleanup(server.Close)
				p := New(&fakeRelay{}, sessionstore.NewMemory())
				addr := netip.MustParseAddrPort("127.0.0.1:1")
				require.NoError(t, p.register("a", addr, &RemoteWorker{URL: server.URL}, "original", "", true))
				authorizeLongControl(t, p)
				key := mediaworker.NewCreateKey()
				input := CreateInput{Caller: "caller", Offer: "offer", Worker: "a"}
				reply, err := p.CreateWithKey(t.Context(), key, input)
				if lost {
					require.ErrorIs(t, err, mediaworker.ErrCreatePending)
					require.NoError(t, p.reconcileCreates(t.Context()))
					require.Equal(t, 1, p.workers["a"].reserved, "a lookup transport error cannot settle the worker result")
					reachable.Store(true)
					reply, err = p.CreateWithKey(t.Context(), key, input)
				}
				require.ErrorIs(t, err, tc.cause)
				require.Empty(t, reply)
				require.Zero(t, p.workers["a"].reserved)
				reachable.Store(false)
				reply, err = p.CreateWithKey(t.Context(), key, input)
				require.ErrorIs(t, err, tc.cause)
				require.Empty(t, reply)
				require.EqualValues(t, 1, dispatched.Load())
			})
		}
	}
}

func TestRecoveredCreateWaitsForDurableSettlement(t *testing.T) {
	ctx := t.Context()
	p, _, _, _ := setup(t)
	authorizeLongControl(t, p)
	journal := &failingControlJournal{Memory: p.store.(*sessionstore.Memory)}
	p.restart.store = journal
	w := p.workers["a"]
	key := mediaworker.NewCreateKey()
	intent := p.scopedIntent(w, CreateInput{Caller: "caller", Offer: "offer"}.binding(), "", true)
	w.reserved++
	_, err := p.startCreateIntent(ctx, w, key, intent, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.ErrorIs(t, p.finishCreate(ctx, key, w, "", context.DeadlineExceeded), mediaworker.ErrCreatePending)
	claim, err := p.store.Claim(sessionstore.WithCreateReservation(ctx, key), "call", p.ownerID(w), time.Minute)
	require.NoError(t, err)
	c := p.rebuildCall(claim)
	require.NoError(t, p.beginIntent(ctx, c, "takeover", claim))
	journal.fail.Store(true)
	_, err = p.recovery.transfer(ctx, claim, p.ownerID(p.workers["b"]))
	require.ErrorIs(t, err, sessionstore.ErrTransient)
	current, err := p.store.Get(ctx, claim.SessionID)
	require.NoError(t, err)
	require.True(t, sameTenure(claim, current))
	pending, err := p.pendingMembership(ctx, key)
	require.NoError(t, err)
	require.True(t, pending)
	require.Equal(t, 1, w.reserved, "replacement must wait until the takeover outcome is durable")
	journal.fail.Store(false)
	require.NoError(t, p.reconcileCreates(ctx))
	require.Zero(t, w.reserved)
	records, err := journal.ControlRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	var saved createIntent
	require.NoError(t, json.Unmarshal(records[key], &saved))
	require.Equal(t, "recovered", saved.Disposition)
	moved, err := p.recovery.transfer(ctx, claim, p.ownerID(p.workers["b"]))
	require.NoError(t, err)
	live, err := journal.LiveTenures(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Len(t, live, 1)
	require.True(t, sameTenure(moved, live[0]))
}

// CreateWithKey exposes the worker receipt before public capability settlement.
func (p *Plane) CreateWithKey(ctx context.Context, key string, in CreateInput) (mediaworker.CreateReply, error) {
	if err := p.lockCreateRequest(key, in); err != nil {
		return mediaworker.CreateReply{}, err
	}
	defer p.unlockCreateKey(key)
	lease, prior, err := p.readCreateRequest(ctx, key, &in)
	if err != nil {
		return mediaworker.CreateReply{}, err
	}
	if prior != nil {
		return p.observeCreateReceipt(ctx, key, *prior)
	}
	return p.create(ctx, in, key, lease)
}
