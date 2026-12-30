package controlplane

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// unregisteredRig is a control restarted after a dynamic dial-out worker with
// no leg address, such as a cold carrier worker, received a wake create and
// never relinked. Its saved registration remains, but rebuild registers no
// worker for it.
type unregisteredRig struct {
	p     *Plane
	links *WorkerLinks
	name  string
	owner sessionstore.OwnerID
}

func newUnregisteredRig(t *testing.T, store sessionstore.Store, name string) *unregisteredRig {
	t.Helper()
	p := NewWithConfig(&flakyIdleRelay{}, store, Config{IdleQuietInterval: time.Hour, DeadAfter: time.Millisecond, RetirementGrace: time.Millisecond})
	p.ConfigureWorkerRegistration(fixtureCredential, true)
	remote := &RemoteRelay{URL: "http://relay", Client: &http.Client{Transport: handlerTransport{admissionRelayStatus(noContentHandler())}}}
	links := p.ConfigureDialOut(nil, remote)
	t.Cleanup(links.Close)
	authorizeLongControl(t, p)
	_, err := p.EnableStoreProfile(t.Context())
	require.NoError(t, err)
	p.SetRelayReady(true)
	r := &unregisteredRig{p: p, links: links, name: name, owner: sessionstore.OwnerID{Name: name, Instance: sessionstore.DialOutInstancePrefix + "old"}}
	// The record Register saves for this worker. Only retirement deletes it.
	saved := FixedWorker{Name: name, URL: "dial-out", Instance: r.owner.Instance, StoreProfile: true, Dynamic: true}
	require.NoError(t, p.putControlRecord(t.Context(), r.lease(), "worker:"+name, saved))
	return r
}

func (r *unregisteredRig) lease() sessionstore.ControlLease { return r.p.restart.guard.Load().lease }

// row journals a dispatched wake create to the worker, with a key issued at
// the given time.
func (r *unregisteredRig) row(t *testing.T, issued time.Time) (string, sessionstore.WakeReservation) {
	t.Helper()
	ctx := t.Context()
	key := fmt.Sprintf("create:k1.%x-%s", issued.UnixMilli(), randomToken())
	in := CreateInput{Caller: "caller", Offer: "offer", Worker: r.name}
	res, err := r.p.store.(sessionstore.WakeStore).ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	res.Dispatched = true
	intent := createIntent{Worker: r.name, Instance: r.owner.Instance, Address: netip.MustParseAddrPort("127.0.0.1:9"), Started: issued, Binding: in.binding(), Retain: true, Wake: &res}
	require.NoError(t, r.p.putCreateIntent(ctx, r.lease(), key, intent))
	return key, res
}

func (r *unregisteredRig) rebuild(t *testing.T) {
	t.Helper()
	require.NoError(t, r.p.rebuild(t.Context(), nil))
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	require.Nil(t, r.p.workers[r.name], "rebuild registers no worker without a leg address")
}

func (r *unregisteredRig) pending(t *testing.T) []sessionstore.WakeReservation {
	t.Helper()
	for range 2 {
		require.NoError(t, r.p.reconcileCreates(t.Context()))
	}
	pending, err := r.p.store.(sessionstore.WakeStore).PendingWakes(t.Context(), r.lease())
	require.NoError(t, err)
	return pending
}

func (r *unregisteredRig) savedRecord(t *testing.T) bool {
	t.Helper()
	records, err := r.p.restart.store.ControlRecords(t.Context(), r.lease())
	require.NoError(t, err)
	_, ok := records["worker:"+r.name]
	return ok
}

// retire runs the unlinked-record rule across its grace.
func (r *unregisteredRig) retire(t *testing.T) {
	t.Helper()
	r.p.retireUnlinkedWorkers(t.Context())
	time.Sleep(5 * time.Millisecond)
	r.p.retireUnlinkedWorkers(t.Context())
}

// settleByHand clears a row the test cannot age, so it blocks nothing later.
func (r *unregisteredRig) settleByHand(t *testing.T, key string) {
	t.Helper()
	intent, err := r.p.loadCreateIntent(t.Context(), r.lease(), key)
	require.NoError(t, err)
	intent.Disposition = createNotAdmitted
	require.NoError(t, r.p.settleObservedCreate(key, *intent))
	require.NoError(t, r.p.controlRecord(t.Context(), key, nil))
}

func requireIdleBlocked(t *testing.T, p *Plane) {
	t.Helper()
	var quiet idleWindow
	require.NoError(t, p.checkIdle(t.Context(), nil, &quiet))
	require.True(t, quiet.start.IsZero(), "control stays awake")
}

func settleableIssue(p *Plane) time.Time {
	grace := p.store.(sessionstore.MembershipJournal).IndexGrace()
	return time.Now().Add(-mediaworker.CreateRetryWindow - p.ttl - grace - time.Second)
}

// A woken first call's row for a worker with no registration holds a wake
// slot. Before key expiry plus the worker lease TTL and index grace, or while
// the worker's index holds the key's claim, it stays pending and keeps control
// awake, and so does the worker's saved record. After that window, with no
// claim, the row settles not_admitted and releases the slot. The record then
// retires after the ordinary grace, control reaches its idle proof and
// requests the commit, and a later link joins as a new worker.
func TestUnregisteredWakeCreateSettlesAfterAbsenceWindow(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()

		t.Run("within-window", func(t *testing.T) {
			r := newUnregisteredRig(t, store, "gone-young")
			defer func() { require.NoError(t, r.p.ReleaseControl(ctx)) }()
			key, res := r.row(t, time.Now())
			r.rebuild(t)
			require.Equal(t, []sessionstore.WakeReservation{res}, r.pending(t))
			require.Contains(t, r.p.restart.creates, key)
			r.retire(t)
			require.True(t, r.savedRecord(t), "an unfinished row keeps the worker record")
			requireIdleBlocked(t, r.p)
			r.settleByHand(t, key)
		})

		t.Run("claim-in-index", func(t *testing.T) {
			r := newUnregisteredRig(t, store, "gone-claimed")
			defer func() { require.NoError(t, r.p.ReleaseControl(ctx)) }()
			key, res := r.row(t, settleableIssue(r.p))
			claim, err := store.Claim(sessionstore.WithCreateReservation(ctx, key), "unregistered-claim", r.owner, time.Minute)
			require.NoError(t, err)
			r.rebuild(t)
			require.Equal(t, []sessionstore.WakeReservation{res}, r.pending(t), "an indexed claim keeps the reservation")
			requireIdleBlocked(t, r.p)
			require.NoError(t, store.Release(ctx, claim))
			r.settleByHand(t, key)
		})

		t.Run("after-window", func(t *testing.T) {
			r := newUnregisteredRig(t, store, "gone")
			defer func() { require.NoError(t, r.p.ReleaseControl(ctx)) }()
			key, _ := r.row(t, settleableIssue(r.p))
			r.rebuild(t)
			require.Empty(t, r.pending(t), "settlement releases the wake slot")
			require.NotContains(t, r.p.restart.creates, key)
			records, err := r.p.restart.store.ControlRecords(ctx, r.lease())
			require.NoError(t, err)
			require.NotContains(t, records, key)
			pending, err := store.(sessionstore.MembershipJournal).HasPendingCreate(ctx, r.lease(), key)
			require.NoError(t, err)
			require.False(t, pending)
			_, err = r.p.CreateWithKey(ctx, key, CreateInput{Caller: "caller", Offer: "offer", Worker: r.name})
			require.ErrorIs(t, err, mediaworker.ErrCreateExpired)

			// The saved record alone still blocks the proof until it retires.
			requireIdleBlocked(t, r.p)
			r.retire(t)
			require.False(t, r.savedRecord(t))

			gate := store.(sessionstore.IdleStore)
			var quiet idleWindow
			require.NoError(t, r.p.checkIdle(ctx, nil, &quiet))
			quiet.start = quiet.start.Add(-r.p.config.IdleQuietInterval)
			require.NoError(t, r.p.checkIdle(ctx, nil, &quiet))
			obs, err := gate.ObserveIdle(ctx, r.lease())
			require.NoError(t, err)
			require.True(t, obs.Proposed)
			playRelayStop(t, store, r.lease(), obs, func() { r.p.relay.(*flakyIdleRelay).down.Store(true) })
			require.NoError(t, r.p.checkIdle(ctx, nil, &quiet))
			select {
			case <-r.p.restart.retire:
			default:
				t.Fatal("settled wake create did not let control request the idle commit")
			}
		})
	})
}

// A saved worker record retired by the unlinked rule does not lock out its
// worker: a later link joins as a new, empty worker.
func TestUnlinkedWorkerRecordRetiresAndRelinks(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		r := newUnregisteredRig(t, store, "gone-relinks")
		defer func() { require.NoError(t, r.p.ReleaseControl(ctx)) }()
		r.row(t, settleableIssue(r.p))
		r.rebuild(t)
		require.Empty(t, r.pending(t))
		r.retire(t)
		require.False(t, r.savedRecord(t))
		// The worker can still link later; it joins as a new, empty worker.
		rig := &admissionRig{p: r.p, links: r.links, server: &httptest.Server{URL: "http://control"}, client: &http.Client{Transport: handlerTransport{r.links.Handler(r.p.ProcessHandler())}}}
		stream, err := rig.openWorkerWithStatus(t, r.name, 2, 0, netip.MustParseAddrPort("127.0.0.1:17002"), mediaworker.WorkerStatus{Instance: r.owner.Instance, InventoryKnown: true, StoreProfile: true})
		require.NoError(t, err)
		stream.run(statusHandler())
		r.p.mu.Lock()
		defer r.p.mu.Unlock()
		require.NotNil(t, r.p.workers[r.name])
	})
}

// On Redis a claim first publishes an index entry. While that entry is young
// it may still commit, so the absence read refuses and the row stays pending.
func TestUnregisteredWakeCreateWaitsForYoungIndexEntry(t *testing.T) {
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	ctx := t.Context()
	prefix := "unregistered-young:" + randomToken() + ":"
	store, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	r := newUnregisteredRig(t, store, "gone")
	defer func() { require.NoError(t, r.p.ReleaseControl(ctx)) }()
	key, res := r.row(t, settleableIssue(r.p))
	// The entry a claim publishes before its commit, at the current time.
	member, err := json.Marshal(struct {
		ID    string
		Epoch uint64
	}{base64.RawURLEncoding.EncodeToString([]byte("uncommitted")), 1 << 40})
	require.NoError(t, err)
	require.NoError(t, client.ZAdd(ctx, prefix+"owner:"+r.owner.String(), redis.Z{Score: float64(time.Now().UnixMilli()), Member: string(member)}).Err())
	r.rebuild(t)
	require.Equal(t, []sessionstore.WakeReservation{res}, r.pending(t))
	require.Contains(t, r.p.restart.creates, key)
}

// A worker that relinks after key expiry, but inside the absence window, is
// observed through its original receipt: the call it created is adopted,
// never created again, and the wake slot is released.
func TestUnregisteredWakeWorkerRelinksAfterKeyExpiry(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	// Issue the key near the end of its window so it expires during the test.
	key := fmt.Sprintf("create:k1.%x-%s", time.Now().Add(-mediaworker.CreateRetryWindow+2*time.Second).UnixMilli(), randomToken())
	expiry, err := mediaworker.CreateKeyExpiry(key)
	require.NoError(t, err)
	res, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	first := controlForWakeTest(t, store, w)
	_, err = first.CreateWithKey(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	require.Equal(t, 1, w.SessionCount())
	first.BeginShutdown()
	require.NoError(t, store.ReleaseControl(ctx, first.restart.guard.Load().lease))

	// Hide the registration until the worker relinks. A managed plane
	// registers only observed workers, so this keeps the same registration.
	next := controlForWakeTest(t, store, w)
	lease := next.restart.guard.Load().lease
	next.mu.Lock()
	registration := next.workers["a"]
	delete(next.workers, "a")
	next.mu.Unlock()
	time.Sleep(time.Until(expiry) + 10*time.Millisecond)
	require.NoError(t, next.reconcileCreates(ctx))
	pending, err := store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Len(t, pending, 1, "an expired key inside the absence window stays pending")

	next.mu.Lock()
	next.workers["a"] = registration
	next.mu.Unlock()
	require.NoError(t, next.reconcileCreates(ctx))
	pending, err = store.PendingWakes(ctx, lease)
	require.NoError(t, err)
	require.Empty(t, pending)
	records, err := store.ControlRecords(ctx, lease)
	require.NoError(t, err)
	var intent createIntent
	require.NoError(t, json.Unmarshal(records[key], &intent))
	require.Equal(t, "expired", intent.Disposition, "the tenure is adopted; the signaling answer has expired")
	require.Equal(t, 1, w.calls)
	require.Equal(t, 1, w.SessionCount())
	next.mu.Lock()
	defer next.mu.Unlock()
	require.Contains(t, next.calls, w.reply.ID, "control adopts the created call")
}

// Any store evidence that the unlinked worker may still own a call keeps its
// record: a live lease, or a control intent naming it. Once the evidence is
// gone, the record retires.
func TestUnlinkedWorkerRecordKeptWhileStoreNamesWorker(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		t.Run("live-lease", func(t *testing.T) {
			r := newUnregisteredRig(t, store, "leased")
			defer func() { require.NoError(t, r.p.ReleaseControl(ctx)) }()
			r.rebuild(t)
			lease, err := store.Claim(ctx, "unlinked-live", r.owner, time.Minute)
			require.NoError(t, err)
			r.retire(t)
			require.True(t, r.savedRecord(t), "a live lease keeps the record")
			require.NoError(t, store.Release(ctx, lease))
			r.retire(t)
			require.False(t, r.savedRecord(t))
		})
		for _, field := range []string{"lease", "transfer-source", "candidate"} {
			t.Run("intent-"+field, func(t *testing.T) {
				r := newUnregisteredRig(t, store, "intent-"+field)
				defer func() { require.NoError(t, r.p.ReleaseControl(ctx)) }()
				r.rebuild(t)
				other := sessionstore.OwnerID{Name: "other", Instance: sessionstore.DialOutInstancePrefix + "other"}
				named := sessionstore.Lease{SessionID: "intent-" + field, Worker: r.owner, Epoch: 2}
				op := sessionstore.ControlIntent{ID: named.SessionID, Token: "move", Kind: "move", Started: time.Now(), Lease: sessionstore.Lease{SessionID: named.SessionID, Worker: other, Epoch: 1}}
				switch field {
				case "lease":
					op.Lease = named
				case "transfer-source":
					op.Lease.Epoch = 3
					op.TransferSource = &named
				case "candidate":
					op.Candidate = &named
				}
				intents := r.p.restart.store
				require.NoError(t, intents.PutControlIntent(ctx, op))
				r.retire(t)
				require.True(t, r.savedRecord(t), "an intent naming the worker keeps the record")
				require.NoError(t, intents.DeleteControlIntent(ctx, op.ID, op.Token))
				r.retire(t)
				require.False(t, r.savedRecord(t))
			})
		}
	})
}

// unlinkedRace holds the worker's link admission, as an in-flight link or
// retirement would, so the test can order a link against retirement. Waiting
// senders on the admission channel proceed in arrival order.
func unlinkedRace(t *testing.T, r *unregisteredRig, linkFirst bool) error {
	t.Helper()
	ctx := t.Context()
	rig := &admissionRig{p: r.p, links: r.links, server: &httptest.Server{URL: "http://control"}, client: &http.Client{Transport: handlerTransport{r.links.Handler(r.p.ProcessHandler())}}}
	r.p.retireUnlinkedWorkers(ctx) // record when this tenure first saw the record
	time.Sleep(5 * time.Millisecond)
	entry := r.links.ensureEntry(r.name)
	entry.admission <- struct{}{}
	linked, retired := make(chan error, 1), make(chan struct{})
	link := func() {
		_, err := rig.openWorkerWithStatus(t, r.name, 2, 0, netip.MustParseAddrPort("127.0.0.1:17003"), mediaworker.WorkerStatus{Instance: r.owner.Instance, InventoryKnown: true, StoreProfile: true})
		linked <- err
	}
	retire := func() { r.p.retireUnlinkedWorkers(ctx); close(retired) }
	first, second := retire, link
	if linkFirst {
		first, second = link, retire
	}
	go first()
	time.Sleep(200 * time.Millisecond)
	go second()
	time.Sleep(200 * time.Millisecond)
	<-entry.admission
	<-retired
	return <-linked
}

// A link that holds admission first registers the worker; the waiting
// retirement then finds it registered and keeps the record.
func TestUnlinkedRetirementYieldsToConcurrentLink(t *testing.T) {
	r := newUnregisteredRig(t, sessionstore.NewMemory(), "racer")
	defer func() { require.NoError(t, r.p.ReleaseControl(t.Context())) }()
	r.rebuild(t)
	require.NoError(t, unlinkedRace(t, r, true))
	require.True(t, r.savedRecord(t))
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	require.NotNil(t, r.p.workers[r.name])
}

// A retirement that holds admission first deletes the record and replaces the
// link entry. The waiting link is refused as a changed registration; the
// worker's next link joins as a new, empty worker.
func TestUnlinkedRetirementBeatsConcurrentLink(t *testing.T) {
	r := newUnregisteredRig(t, sessionstore.NewMemory(), "racer")
	defer func() { require.NoError(t, r.p.ReleaseControl(t.Context())) }()
	r.rebuild(t)
	err := unlinkedRace(t, r, false)
	require.ErrorContains(t, err, "admission status 409")
	require.False(t, r.savedRecord(t))
	rig := &admissionRig{p: r.p, links: r.links, server: &httptest.Server{URL: "http://control"}, client: &http.Client{Transport: handlerTransport{r.links.Handler(r.p.ProcessHandler())}}}
	_, err = rig.openWorkerWithStatus(t, r.name, 3, 0, netip.MustParseAddrPort("127.0.0.1:17003"), mediaworker.WorkerStatus{Instance: r.owner.Instance, InventoryKnown: true, StoreProfile: true})
	require.NoError(t, err)
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	require.NotNil(t, r.p.workers[r.name])
}

// After its saved record retires, a function worker with no pending launch on
// this control is told that its function is gone.
func TestUnlinkedFunctionWorkerIsToldGone(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		ctx := t.Context()
		creds, _, _ := localColdTURN(t)
		rig := newFunctionRig(t, store, creds, fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
			t.Fatal("retirement started an invocation")
			return nil
		}))
		p := rig.p
		p.config.DeadAfter, p.config.RetirementGrace = time.Millisecond, time.Millisecond
		name := "function-0123456789abcdef0123456789abcdef"
		instance := sessionstore.DialOutInstancePrefix + "function"
		require.NoError(t, p.putControlRecord(ctx, p.restart.guard.Load().lease, "worker:"+name, FixedWorker{Name: name, URL: "dial-out", Instance: instance, Dynamic: true}))
		p.retireUnlinkedWorkers(ctx)
		time.Sleep(5 * time.Millisecond)
		p.retireUnlinkedWorkers(ctx)
		saved, err := p.linkRecord(ctx, name)
		require.NoError(t, err)
		require.Empty(t, saved.Instance, "the record retired")
		status := mediaworker.WorkerStatus{Instance: instance, InventoryKnown: true, StoreProfile: true, CarrierCapable: true, CarrierWorkerAge: time.Second}
		_, err = rig.openWorkerWithStatus(t, name, 2, 0, netip.AddrPort{}, status)
		require.ErrorIs(t, err, errFunctionGone)
		p.mu.Lock()
		defer p.mu.Unlock()
		require.Nil(t, p.workers[name])
	})
}
