package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Plant the journal cut before any worker acknowledgement. The historic key
// lets a new controller observe both sides of the retention bound without
// sleeping through the production grace period.
func oldDispatch(t *testing.T, p *Plane, instance string, age time.Duration) string {
	t.Helper()
	issued := time.Now().Add(-age)
	key := fmt.Sprintf("create:k1.%x-%s", issued.UnixMilli(), randomToken())
	intent := p.scopedIntent(p.workers["a"], CreateInput{Caller: "control", Offer: "offer"}.binding(), "", false)
	intent.Instance, intent.Started = instance, issued.Add(time.Millisecond)
	data, err := json.Marshal(intent)
	require.NoError(t, err)
	require.NoError(t, p.restart.store.PutControlRecord(sessionstore.WithMembershipReservation(t.Context()), p.restart.guard.Load().lease, key, data))
	return key
}

func TestUnmatchedCreateRecovery(t *testing.T) {
	for _, scenario := range []string{"absent", "replacement", "reported_dead", "before_bound", "surviving_claim", "candidate"} {
		t.Run(scenario, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				worker, _ := newWakeCreateWorker(t, store)
				dead := scenario == "reported_dead" || scenario == "surviving_claim"
				worker.silent = dead // a heartbeat would make the worker live again
				p := controlForWakeTest(t, store, worker)
				instance := worker.StatusSnapshot().Instance
				if scenario == "replacement" {
					instance = "original-before-crash"
				}
				age := 10 * time.Minute
				if scenario == "before_bound" {
					age = mediaworker.CreateRetryWindow + time.Second
				}
				key := oldDispatch(t, p, instance, age)
				var claim sessionstore.Lease
				if scenario == "surviving_claim" || scenario == "candidate" {
					var err error
					claim, err = store.Claim(sessionstore.WithCreateReservation(ctx, key), "call", worker.OwnerID(), time.Minute)
					require.NoError(t, err)
					if scenario == "candidate" {
						require.NoError(t, p.restart.store.PutControlIntent(ctx, sessionstore.ControlIntent{ID: "call", Token: "move", Kind: "move", Lease: sessionstore.Lease{SessionID: claim.SessionID, Worker: testowner.ID("worker-2"), Epoch: claim.Epoch + 1}, Candidate: &claim, Started: time.Now()}))
						require.NoError(t, store.Release(ctx, claim))
					}
				}
				if dead {
					expireObservedWorker(t, p.workers["a"])
					p.workers["a"].observation.recoveryFinished(true)
				}
				require.NoError(t, p.reconcileCreates(ctx))
				rows, err := p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
				require.NoError(t, err)
				settled := scenario == "absent" || scenario == "replacement" || scenario == "reported_dead"
				if settled {
					require.NotContains(t, rows, key)
				} else {
					require.Contains(t, rows, key)
				}
				pending, err := store.(sessionstore.MembershipJournal).HasPendingCreate(ctx, p.restart.guard.Load().lease, key)
				require.NoError(t, err)
				require.Equal(t, !settled, pending)
				require.Zero(t, worker.calls)
				status := p.RebuildStatus()
				if settled {
					require.Zero(t, status.PendingReservations)
					require.Zero(t, status.UnmatchedReservations)
					require.EqualValues(t, 1, status.SettledReservations)
					require.Contains(t, status.Outcomes, RestartOutcome{Operation: "create", ID: key, Outcome: "not_admitted", Code: "reservation_expired"})
				} else {
					require.Equal(t, 1, status.PendingReservations)
					require.Zero(t, status.SettledReservations)
					if scenario == "surviving_claim" {
						require.Zero(t, status.UnmatchedReservations)
					} else {
						require.Equal(t, 1, status.UnmatchedReservations)
					}
				}
				if scenario == "candidate" {
					require.NoError(t, p.restart.store.DeleteControlIntent(ctx, "call", "move"))
					require.NoError(t, p.reconcileCreates(ctx))
					require.Zero(t, p.RebuildStatus().PendingReservations)
					require.EqualValues(t, 1, p.RebuildStatus().SettledReservations)
				}
			})
		})
	}
}

func TestUnclearLiveMemberAtRebuild(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, b, _ := setup(t)
		p.store, a.store, b.store = store, store, store
		authorizeTestControl(t, p)
		ctx := t.Context()
		id, _, err := p.Create(ctx, "offer", "a")
		require.NoError(t, err)
		old, err := store.Get(ctx, id)
		require.NoError(t, err)
		_, err = store.Transfer(ctx, old, b.OwnerID(), time.Minute)
		require.NoError(t, err)
		// A second, independent member can still be rebuilt and retired.
		other, _, err := p.Create(ctx, "second offer", "b")
		require.NoError(t, err)
		ended, err := store.Get(ctx, other)
		require.NoError(t, err)
		require.NoError(t, store.Release(ctx, ended))
		p.SetRelayReady(true)
		require.NoError(t, p.rebuild(ctx, nil))
		debts, err := p.restart.cleanupJournal.CleanupRecords(ctx, p.restart.guard.Load().lease)
		require.NoError(t, err)
		require.Contains(t, debts, (observedCleanup{Lease: ended}).key())
		live, err := store.(sessionstore.MembershipJournal).LiveTenures(ctx, p.restart.guard.Load().lease)
		require.NoError(t, err)
		require.Len(t, live, 1)
		require.True(t, sameTenure(old, live[0]))
		require.Equal(t, 1, p.RebuildStatus().UnmatchedLiveMembers)
	})
}

type unkeyedRegistration struct{ Worker }

func TestUnkeyedWorkerRequiresUnmanagedAdmission(t *testing.T) {
	p, a, _, _ := setup(t)
	p.workers["a"].worker = unkeyedRegistration{a}
	authorizeTestControl(t, p)
	_, _, err := p.Create(t.Context(), "managed offer", "a")
	require.ErrorIs(t, err, ErrNoTarget)
	require.Zero(t, a.next)
	p, a, _, _ = setup(t)
	p.workers["a"].worker = unkeyedRegistration{a}
	_, _, err = p.Create(t.Context(), "unmanaged offer", "a")
	require.NoError(t, err)
	require.Equal(t, 1, a.next)
}

// The worker performs the actual keyed create and its signaling-side End.
// Only the create acknowledgment is lost. Cross the retry window during
// control downtime and let a fresh control lease reconcile the same worker.
func TestWorkerEndDuringControlOutagePastCreateWindow(t *testing.T) {
	t.Parallel()
	store := sessionstore.NewMemory()
	worker, in := newWakeCreateWorker(t, store)
	ctx := t.Context()
	first := controlForWakeTest(t, store, worker)
	_, _, err := first.Create(ctx, in.Offer, "a")
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	old := worker.reply.Lease
	require.NotZero(t, old.Epoch)
	first.BeginShutdown()
	require.NoError(t, worker.EndSession(old.SessionID))
	time.Sleep(mediaworker.CreateRetryWindow + time.Second)
	relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: &fakeRelay{}}, blocked: true}
	next := New(relay, store)
	next.ConfigureWorkerRegistration(fixtureCredential, false)
	authorizeLongControl(t, next)
	next.SetRelayReady(true)
	server := fixtureServer("a", worker.PrivateHandler())
	defer server.Close()
	require.NoError(t, next.rebuild(ctx, []FixedWorker{{Name: "a", URL: server.URL}}))
	guard := next.restart.guard.Load().lease
	rows, err := store.ControlRecords(ctx, guard)
	require.NoError(t, err)
	for key := range rows {
		require.NotContains(t, key, "create:")
	}
	debts, err := store.CleanupRecords(ctx, guard)
	require.NoError(t, err)
	require.Contains(t, debts, (observedCleanup{Lease: old}).key())
	live, err := store.LiveTenures(ctx, guard)
	require.NoError(t, err)
	require.Empty(t, live)
	require.Zero(t, next.RebuildStatus().PendingReservations)
	require.Equal(t, 1, worker.calls)
}

type crashBeforeClaim struct {
	*fakeWorker
	instance string
	commands int
}

func (w *crashBeforeClaim) CreateKeyed(context.Context, mediaworker.CreateRequest) (mediaworker.CreateReply, error) {
	w.commands++
	return mediaworker.CreateReply{}, context.DeadlineExceeded
}
func (w *crashBeforeClaim) Status(context.Context) (mediaworker.WorkerStatus, error) {
	return mediaworker.WorkerStatus{Address: w.addr, Instance: w.instance, InventoryKnown: true}, nil
}
func TestCreateLostBeforeClaimSettlesAfterInstanceRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := sessionstore.NewMemory()
		ctx := t.Context()
		addr := netip.MustParseAddrPort("127.0.0.1:9")
		old := &crashBeforeClaim{fakeWorker: &fakeWorker{name: "a", addr: addr, store: store}, instance: "old"}
		replacement := &crashBeforeClaim{fakeWorker: &fakeWorker{name: "a", addr: addr, store: store}, instance: "new"}
		control := func(worker *crashBeforeClaim) *Plane {
			p := New(&fakeRelay{}, store)
			require.NoError(t, p.register("a", addr, worker, worker.instance, "", true))
			authorizeLongControl(t, p)
			return p
		}
		first := control(old)
		_, _, err := first.Create(ctx, "offer", "a")
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
		require.Equal(t, 1, old.commands)
		first.BeginShutdown()
		time.Sleep(mediaworker.CreateRetryWindow + time.Second)
		second := control(replacement)
		require.NoError(t, second.reconcileCreates(ctx))
		require.Equal(t, 1, second.RebuildStatus().UnmatchedReservations)
		second.BeginShutdown()
		time.Sleep(second.ttl + sessionstore.DefaultIndexGrace)
		// An in-flight lookup on the original instance still proves no outcome.
		uncertain := control(old)
		require.NoError(t, uncertain.reconcileCreates(ctx))
		require.Equal(t, 1, uncertain.RebuildStatus().PendingReservations)
		require.Zero(t, uncertain.RebuildStatus().SettledReservations)
		uncertain.BeginShutdown()
		time.Sleep(31 * time.Second)
		third := control(replacement)
		require.NoError(t, third.reconcileCreates(ctx))
		require.EqualValues(t, 1, third.RebuildStatus().SettledReservations)
		require.Zero(t, third.RebuildStatus().PendingReservations)
		require.Zero(t, replacement.commands)
	})
}

func TestUnmatchedPublicDispatchReleasesWakeAndReplayCapacity(t *testing.T) {
	for _, cold := range []bool{false, true} {
		t.Run(fmt.Sprintf("cold=%t", cold), func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				worker, in := newWakeCreateWorker(t, store)
				p := controlForWakeTest(t, store, worker)
				issued := time.Now().Add(-10 * time.Minute)
				key := fmt.Sprintf("create:k1.%x-%s", issued.UnixMilli(), randomToken())
				guard := p.restart.guard.Load().lease
				wakes := store.(sessionstore.PublicCreateStore)
				res := sessionstore.WakeReservation{RequestID: key}
				if cold {
					var err error
					res, err = wakes.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
					require.NoError(t, err)
				}
				intent := p.scopedIntent(p.workers["a"], in.binding(), "", true)
				res.Dispatched = true
				intent.Started, intent.Public, intent.Wake = issued.Add(time.Second), &publicCreateState{}, &res
				require.NoError(t, p.putCreateIntent(ctx, guard, key, intent))
				require.NoError(t, p.reconcileCreates(ctx))
				rows, err := p.restart.store.ControlRecords(ctx, guard)
				require.NoError(t, err)
				require.NotContains(t, rows, key)
				pending, err := wakes.PendingWakes(ctx, guard)
				require.NoError(t, err)
				require.Empty(t, pending)
				held, err := store.(sessionstore.MembershipJournal).HasPendingCreate(ctx, guard, key)
				require.NoError(t, err)
				require.False(t, held)
				require.EqualValues(t, 1, p.RebuildStatus().SettledReservations)
			})
		})
	}
}

// The durable move belongs to another create on this worker. That move can
// remain blocked after its source disappears without pinning all admissions.
func TestUnrelatedOperationDoesNotPinExpiredReservation(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		worker, _ := newWakeCreateWorker(t, store)
		p := controlForWakeTest(t, store, worker)
		key := oldDispatch(t, p, worker.StatusSnapshot().Instance, 10*time.Minute)
		_, err := store.Claim(sessionstore.WithCreateReservation(ctx, mediaworker.NewCreateKey()), "other", worker.OwnerID(), time.Minute)
		require.NoError(t, err)
		prior, err := store.Get(ctx, "other")
		require.NoError(t, err)
		require.NotEmpty(t, prior.CreateReservation)
		require.NoError(t, p.restart.store.PutControlIntent(ctx, sessionstore.ControlIntent{ID: "other", Token: "move", Kind: "move", Lease: prior, Started: time.Now()}))
		require.NoError(t, store.Release(ctx, prior))
		require.NoError(t, p.reconcileCreates(ctx))
		rows, err := p.restart.store.ControlRecords(ctx, p.restart.guard.Load().lease)
		require.NoError(t, err)
		require.NotContains(t, rows, key)
		intents, err := p.restart.store.ControlIntents(ctx)
		require.NoError(t, err)
		require.Len(t, intents, 1)
	})
}
