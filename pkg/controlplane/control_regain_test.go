package controlplane

import (
	"context"
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// loseControl ends the lease of p, which keeps its local records.
func loseControl(t *testing.T, p *Plane) {
	t.Helper()
	if guard := p.restart.guard.Swap(nil); guard != nil {
		require.NoError(t, p.restart.store.ReleaseControl(t.Context(), guard.lease))
	}
}

func regainControl(t *testing.T, p *Plane) {
	t.Helper()
	lease, err := p.restart.store.ClaimControl(t.Context(), randomToken(), 30*time.Second)
	require.NoError(t, err)
	p.restart.guard.Store(&controlGuard{lease: lease, deadline: time.Now().Add(25 * time.Second)})
}

// regainRig is a control process with one dispatched create on an unreachable
// worker.
type regainRig struct {
	p      *Plane
	w      *registration
	key    string
	intent createIntent
}

func newRegainRig(t *testing.T, store carrierTestStore, expired, retain bool) *regainRig {
	t.Helper()
	r := &regainRig{p: New(&fakeRelay{}, store)}
	require.NoError(t, r.p.register("a", netip.MustParseAddrPort("127.0.0.1:9"), &RemoteWorker{URL: "http://127.0.0.1:9"}, "one", "", true))
	authorizeLongControl(t, r.p)
	r.w = r.p.workers["a"]
	issued := time.Now()
	if expired {
		issued = issued.Add(-mediaworker.CreateRetryWindow - time.Second)
	}
	r.key = fmt.Sprintf("create:k1.%x-%s", issued.UnixMilli(), randomToken())
	in := CreateInput{Caller: "caller", Offer: "offer"}
	r.intent = r.p.scopedIntent(r.w, in.binding(), "", retain)
	if retain {
		res, err := store.ReserveWake(t.Context(), in.WakeRequest(r.key), 10*time.Second)
		require.NoError(t, err)
		res.Dispatched = true
		r.intent.Wake, r.intent.Public = &res, &publicCreateState{}
	}
	r.w.reserved = 1 // by placement
	_, err := r.p.startCreateIntent(t.Context(), r.w, r.key, r.intent, sessionstore.ControlLease{})
	require.NoError(t, err)
	return r
}

// loseReply ends the dispatch as create does: with an unknown result, or with a
// refusal that this control can no longer store.
func (r *regainRig) loseReply(t *testing.T, refused bool) {
	t.Helper()
	if !refused {
		require.Error(t, r.p.finishDispatchedCreate(r.key, r.w, sessionstore.Lease{}, privateapi.Uncertain(context.DeadlineExceeded)))
		return
	}
	loseControl(t, r.p)
	require.NoError(t, r.p.finishDispatchedCreate(r.key, r.w, sessionstore.Lease{}, mediaworker.ErrDraining))
	r.p.unreserveCreate(r.w, r.key)
	require.True(t, r.p.restart.creates[r.key].settled)
}

// otherControl runs work in another control process, between two leases of r.p.
func (r *regainRig) otherControl(t *testing.T, store carrierTestStore, work func(*Plane)) {
	t.Helper()
	loseControl(t, r.p)
	other := New(&fakeRelay{}, store)
	authorizeLongControl(t, other)
	work(other)
	loseControl(t, other)
	regainControl(t, r.p)
}

// finish settles the create with a final outcome.
func (r *regainRig) finish(t *testing.T, other *Plane) {
	t.Helper()
	final := r.intent
	final.Disposition = "failed"
	require.NoError(t, other.settleObservedCreate(r.key, final))
}

func (r *regainRig) reconcile(t *testing.T) {
	t.Helper()
	for range 3 {
		require.NoError(t, r.p.reconcileCreates(t.Context()))
	}
}

// Another control process can finish a create, and delete its row at the end of
// the key, while this one has no lease. The local record then ends as well.
func TestRegainedControlDropsFinishedCreate(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		for _, refused := range []bool{false, true} {
			for _, registered := range []bool{false, true} {
				t.Run(fmt.Sprintf("deleted=%t/refused=%t/registered=%t", deleted, refused, registered), func(t *testing.T) {
					forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
						r := newRegainRig(t, store, deleted, true)
						r.loseReply(t, refused)
						r.otherControl(t, store, func(other *Plane) {
							r.finish(t, other)
							if deleted {
								require.NoError(t, other.reconcileCreates(t.Context()))
							}
							row, _ := createRow(t, other, r.key)
							require.Equal(t, map[bool]string{false: "failed"}[deleted], row.Disposition)
						})
						if !registered {
							delete(r.p.workers, "a")
						}
						r.reconcile(t)
						require.Empty(t, r.p.restart.creates, "the record blocks the idle stop")
						require.Zero(t, r.w.reserved)
						require.Empty(t, r.w.createKeys)
					})
				})
			}
		}
	}
}

type coldAnswerWorker struct {
	*RemoteWorker
	commits []string
}

func (w *coldAnswerWorker) CommitColdAnswer(_ context.Context, id string) error {
	w.commits = append(w.commits, id)
	return nil
}

// The other control can store the answer of a carrier call and stop before it
// arms nomination. The scan that drops the local record does that: the worker
// ends the call if it waits for a later scan.
func TestRegainedControlCommitsColdAnswer(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		r := newRegainRig(t, store, false, true)
		worker := &coldAnswerWorker{RemoteWorker: r.w.worker.(*RemoteWorker)}
		r.w.worker = worker
		r.loseReply(t, false)
		const id = "turnabcdefghijklmnop"
		r.otherControl(t, store, func(other *Plane) {
			_, err := store.ClaimCarrier(t.Context(), other.restart.guard.Load().lease, id, r.w.ownerIDLocked(), time.Minute, sessionstore.CarrierAllocation{Nonce: "allocation", SlotEpoch: 1, Public: r.w.addr, Private: r.w.addr})
			require.NoError(t, err)
			final := r.intent
			final.Carrier, final.Public, final.Disposition = true, &publicCreateState{ID: id}, "answered"
			require.NoError(t, other.controlRecord(t.Context(), r.key, final))
		})
		require.NoError(t, r.p.reconcileCreates(t.Context()))
		require.Empty(t, r.p.restart.creates)
		require.Equal(t, []string{id}, worker.commits)
	})
}

// A regained lease does not end a create that can still run.
func TestRegainedControlKeepsOpenCreate(t *testing.T) {
	requireKept := func(t *testing.T, r *regainRig) {
		r.reconcile(t)
		require.Contains(t, r.p.restart.creates, r.key)
		require.Equal(t, 1, r.w.reserved)
	}
	t.Run("unfinished row", func(t *testing.T) {
		forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
			r := newRegainRig(t, store, true, true)
			r.loseReply(t, false)
			r.otherControl(t, store, func(*Plane) {})
			requireKept(t, r)
		})
	})
	t.Run("no row before the key expires", func(t *testing.T) {
		forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
			r := newRegainRig(t, store, false, false)
			r.loseReply(t, false)
			r.otherControl(t, store, func(other *Plane) {
				r.finish(t, other)
				row, _ := createRow(t, other, r.key)
				require.Empty(t, row)
			})
			// The scan read the row of a later attempt before that row ended too.
			later := r.intent
			later.Instance = "later"
			require.False(t, r.intent.sameAttempt(later))
			require.NoError(t, r.p.reconcileScopedCreate(t.Context(), r.key, later, r.w, false, createAbsenceScan{}))
			requireKept(t, r)
		})
	})
	t.Run("dispatch in progress", func(t *testing.T) {
		forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
			r := newRegainRig(t, store, true, true)
			r.otherControl(t, store, func(other *Plane) { r.finish(t, other) })
			delete(r.p.workers, "a") // no worker lock holds the scan back
			require.NoError(t, r.p.reconcileCreates(t.Context()))
			requireKept(t, r)
			r.loseReply(t, false)
			r.reconcile(t)
			require.Empty(t, r.p.restart.creates)
			require.Zero(t, r.w.reserved)
		})
	})
}

// The rebuild makes a link entry for a saved function worker. Another control
// can retire that worker while this one has no lease.
func TestRegainedControlDropsRetiredFunctionLink(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		rig := func() *Plane {
			p := newFunctionRig(t, store, StaticCarrierCredentials{}, fakeFunctionInvoker(nil)).p
			p.config.CarrierMaxCalls = 1
			return p
		}
		p := rig()
		name := p.launcher.name(sessionstore.WakeReservation{RequestID: "gone"})
		next := p.launcher.name(sessionstore.WakeReservation{RequestID: "next"})
		require.NoError(t, p.controlRecord(t.Context(), "worker:"+name, FixedWorker{Dynamic: true, StoreProfile: true, Name: name, URL: "dial-out"}))
		require.NoError(t, p.rebuild(t.Context(), nil))
		require.False(t, p.launcher.available(next))
		loseControl(t, p)
		other := rig()
		require.NoError(t, other.rebuild(t.Context(), nil))
		other.retireUnlinkedWorkers(t.Context())
		records, err := other.linkRecords(t.Context())
		require.NoError(t, err)
		require.NotContains(t, records, "worker:"+name)
		loseControl(t, other)
		regainControl(t, p)

		// A link in progress holds the admission. It ends its own entry if it fails.
		entry := p.links.entry(name)
		entry.admission <- struct{}{}
		require.NoError(t, p.rebuild(t.Context(), nil))
		require.Same(t, entry, p.links.entry(name))
		<-entry.admission
		require.NoError(t, p.rebuild(t.Context(), nil))
		require.Nil(t, p.links.entry(name))
		require.True(t, p.launcher.available(next), "the entry uses the only cold call slot")
	})
}

// A function that is linked keeps its entry, even without a saved record.
func TestRebuildKeepsLinkedFunction(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		r := newRetireRig(t, store)
		in, _ := r.reserve(t)
		w := r.launch(t, in)
		entry := r.links.entry(w.name)
		require.NoError(t, r.p.restart.store.DeleteWorkerRegistration(t.Context(), r.p.restart.guard.Load().lease, w.name))
		require.NoError(t, r.p.rebuild(t.Context(), nil))
		require.Same(t, entry, r.links.entry(w.name))
		require.Same(t, w, r.function())
	})
}
