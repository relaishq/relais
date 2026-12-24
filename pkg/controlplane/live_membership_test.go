package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"

	"github.com/stretchr/testify/require"
)

// A one-shot admission clears its dispatch record. A worker-side release
// still needs exact route cleanup even if its session ID is reused.
func TestManagedAdmissionAndTerminalJournalCharacterization(t *testing.T) {
	p, a, _, r := setup(t)
	relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}
	p.SetRelay(relay)
	authorizeTestControl(t, p)
	ctx := t.Context()
	id, _, err := p.Create(ctx, "old", "a")
	require.NoError(t, err)
	old, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	guard := p.restart.guard.Load().lease
	rows, err := p.restart.store.ControlRecords(ctx, guard)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, p.store.Release(ctx, old))
	p.reconcileOwnership(ctx)
	a.next = 0
	next, _, err := p.Create(ctx, "new", "a")
	require.NoError(t, err)
	require.Equal(t, id, next)
	debts, err := p.restart.cleanupJournal.CleanupRecords(ctx, guard)
	require.NoError(t, err)
	require.Contains(t, debts, (observedCleanup{Lease: old}).key())
	current, err := p.store.Get(ctx, next)
	require.NoError(t, err)
	require.Greater(t, current.Epoch, old.Epoch)
}

// Lose the one-shot reply after the real worker has stored its receipt.
// Rebuild may look up that receipt, but must never replay the worker command.
func TestKeyedOneShotRetainsExactCleanupAfterLostReply(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "ended", true: "reused"}[reuse], func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				worker, in := newWakeCreateWorker(t, store)
				addr := worker.LocalAddr()
				handler := worker.PrivateHandler()
				var retired atomic.Pointer[sessionstore.Lease]
				var dispatches, lookups atomic.Int32
				var original mediaworker.CreateReply
				server := fixtureServer("a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/create-result" {
						lookups.Add(1)
						reply := httptest.NewRecorder()
						handler.ServeHTTP(reply, r)
						var found mediaworker.CreateReply
						if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &found) != nil || found != original {
							t.Errorf("receipt lookup did not return the exact admitted tenure")
						}
						w.WriteHeader(reply.Code)
						_, _ = w.Write(reply.Body.Bytes())
						return
					}
					if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
						dispatches.Add(1)
						old := retired.Load()
						if old == nil {
							// Drop the acknowledgement after the actual worker installed
							// the session. Control never receives the ID or tenure.
							response := httptest.NewRecorder()
							handler.ServeHTTP(response, r)
							if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &original) != nil {
								t.Errorf("worker create returned status %d", response.Code)
								w.WriteHeader(http.StatusInternalServerError)
								return
							}
							privateapi.Error(w, privateapi.Uncertain(errors.New("lost create reply")), nil)
							return
						}
						// Force the next worker claim to reuse the ID deterministically.
						id := old.SessionID
						var req mediaworker.CreateRequest
						if !privateapi.Read(w, r, &req) {
							return
						}
						lease, err := store.Claim(sessionstore.WithCreateReservation(r.Context(), req.Reservation), id, worker.OwnerID(), time.Minute)
						if err != nil {
							t.Errorf("worker claim: %v", err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						privateapi.Write(w, mediaworker.CreateReply{ID: id, Lease: lease, Answer: "answer"})
						return
					}
					leases, err := store.ListByWorker(r.Context(), worker.OwnerID())
					if err != nil {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					status := mediaworker.WorkerStatus{Address: addr, Instance: worker.StatusSnapshot().Instance, InventoryKnown: true}
					for _, lease := range leases {
						status.Inventory = append(status.Inventory, mediaworker.InstalledSession{ID: lease.SessionID, Owner: worker.OwnerID(), Epoch: lease.Epoch})
					}
					privateapi.Write(w, status)
				}))
				defer server.Close()
				relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: &fakeRelay{}}, blocked: true}
				first := New(relay, store)
				first.ConfigureWorkerRegistration(fixtureCredential, false)
				require.NoError(t, first.Register("a", addr, &RemoteWorker{URL: server.URL}))
				authorizeTestControl(t, first)
				_, _, err := first.Create(ctx, in.Offer, "a")
				require.ErrorIs(t, err, privateapi.ErrUncertain)
				claims, err := store.ListByWorker(ctx, worker.OwnerID())
				require.NoError(t, err)
				require.Len(t, claims, 1)
				old := claims[0]
				key := old.CreateReservation
				require.NotEmpty(t, key)
				rows, err := first.restart.store.ControlRecords(ctx, first.restart.guard.Load().lease)
				require.NoError(t, err)
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(rows[key], &fields))
				require.True(t, mediaworker.IsScopedCreateKey(key))
				require.Contains(t, fields, "binding")
				require.Contains(t, fields, "instance")
				require.True(t, sameTenure(original.Lease, old))

				// Worker-side end, followed by a second managed admission before
				// control's next inventory observation. Reuse replaces the end marker.
				require.NoError(t, worker.EndSession(old.SessionID))
				var next sessionstore.Lease
				if reuse {
					retired.Store(&old)
					nextID, _, err := first.Create(ctx, in.Offer, "a")
					require.NoError(t, err)
					next, err = store.Get(ctx, nextID)
					require.NoError(t, err)
					require.Equal(t, old.SessionID, nextID)
					require.Greater(t, next.Epoch, old.Epoch)
				}
				rows, err = first.restart.store.ControlRecords(ctx, first.restart.guard.Load().lease)
				require.NoError(t, err)
				require.Contains(t, rows, key)
				// Abandon the controller without running reconciliation or releasing
				// its lease. Expiry permits a new controller to claim authority.
				oldGuard := first.restart.guard.Load().lease
				_, err = first.restart.store.RenewControl(ctx, oldGuard, time.Millisecond)
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					_, err := first.restart.store.ControlRecords(ctx, oldGuard)
					return errors.Is(err, sessionstore.ErrLeaseLost)
				}, time.Second, time.Millisecond)

				fresh := New(relay, store)
				fresh.ConfigureWorkerRegistration(fixtureCredential, false)
				authorizeTestControl(t, fresh)
				fresh.SetRelayReady(true)
				require.NoError(t, fresh.rebuild(ctx, []FixedWorker{{Name: "a", URL: server.URL}}))
				c, err := fresh.lookup(old.SessionID)
				if reuse {
					require.NoError(t, err)
					require.True(t, sameTenure(next, c.lease))
					require.EqualValues(t, 2, dispatches.Load())
				} else {
					require.ErrorIs(t, err, ErrUnknownCall)
					require.EqualValues(t, 1, dispatches.Load())
				}
				require.EqualValues(t, 1, lookups.Load())
				guard := fresh.restart.guard.Load().lease
				rows, err = fresh.restart.store.ControlRecords(ctx, guard)
				require.NoError(t, err)
				require.NotContains(t, rows, key)
				debts, err := fresh.restart.cleanupJournal.CleanupRecords(ctx, guard)
				require.NoError(t, err)
				require.Len(t, debts, 1)
				var debt observedCleanup
				require.NoError(t, json.Unmarshal(debts[(observedCleanup{Lease: old}).key()], &debt))
				require.True(t, sameTenure(old, debt.Lease))
				live, err := store.(sessionstore.MembershipJournal).LiveTenures(ctx, guard)
				require.NoError(t, err)
				if reuse {
					require.Len(t, live, 1)
					require.True(t, sameTenure(next, live[0]))
				} else {
					require.Empty(t, live)
				}
			})
		})
	}
}

// A committed transfer changes the current worker and epoch. Its source
// can still be released safely when the transfer acknowledgement was lost.
func TestManagedTransferLeavesSuccessorAfterOldRelease(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, b, _ := setup(t)
		p.store, a.store, b.store = store, store, store
		authorizeTestControl(t, p)
		ctx := t.Context()
		id, _, err := p.Create(ctx, "offer", "a")
		require.NoError(t, err)
		source, err := store.Get(ctx, id)
		require.NoError(t, err)
		c, err := p.lookup(id)
		require.NoError(t, err)
		require.NoError(t, p.beginIntent(ctx, c, "move", source))
		next, err := store.Transfer(sessionstore.WithTransitionIntent(ctx, id, c.intent.Token), source, b.OwnerID(), time.Minute)
		require.NoError(t, err)
		require.NoError(t, store.Release(ctx, source))
		current, err := store.Get(ctx, id)
		require.NoError(t, err)
		require.True(t, sameTenure(current, next))
		require.Greater(t, current.Epoch, source.Epoch)
	})
}

// Lose control on either side of publishing a confirmed session-slot transfer.
func TestRebuildPublishesCommittedTransferMembership(t *testing.T) {
	for _, kind := range []string{"move", "takeover", "rollback"} {
		for _, published := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/published=%t", kind, published), func(t *testing.T) {
				forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
					ctx := t.Context()
					first, a, b, debt, old := createWithBlockedDebt(t, store)
					id := old.SessionID
					c, err := first.lookup(id)
					require.NoError(t, err)
					intentKind := kind
					if kind == "rollback" {
						intentKind = "move"
					}
					require.NoError(t, first.beginIntent(ctx, c, intentKind, old))
					target, name := b.addr, "b"
					if kind == "rollback" {
						old, err = first.recovery.transfer(ctx, old, b.OwnerID())
						require.NoError(t, err)
						target, name = a.addr, "a"
					}
					if !published {
						first.store = unacknowledgedMembership{Store: store, MembershipJournal: store.(sessionstore.MembershipJournal)}
					}
					next, transferErr := first.recovery.transfer(ctx, old, testowner.ID(name))
					if !published {
						var uncertain *sessionstore.TransientError
						require.ErrorAs(t, transferErr, &uncertain)
						require.NotNil(t, uncertain.Candidate)
						next = *uncertain.Candidate
					} else {
						require.NoError(t, transferErr)
					}
					require.NoError(t, first.ReleaseControl(ctx))
					server := fixtureServer(name, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						if req.Method != http.MethodGet || req.URL.Path != "/status" {
							t.Errorf("unexpected worker effect %s %s", req.Method, req.URL.Path)
							http.Error(w, "unexpected effect", 500)
							return
						}
						privateapi.Write(w, mediaworker.WorkerStatus{Instance: testowner.ID(name).Instance, Address: target, InventoryKnown: true, Inventory: []mediaworker.InstalledSession{{ID: id, Epoch: next.Epoch, Owner: testowner.ID(name)}}})
					}))
					defer server.Close()
					fresh := New(first.relay, store)
					fresh.ConfigureWorkerRegistration(fixtureCredential, false)
					authorizeTestControl(t, fresh)
					fresh.SetRelayReady(true)
					require.NoError(t, fresh.rebuild(ctx, []FixedWorker{{Name: name, URL: server.URL}}))
					requireRestartMembership(t, fresh, next, debt)
					require.NoError(t, fresh.publishTransferred(ctx, old, next))
					current, err := store.Get(ctx, id)
					require.NoError(t, err)
					require.True(t, sameTenure(next, current))
				})
			})
		}
	}
}

type unacknowledgedMembership struct {
	sessionstore.Store
	sessionstore.MembershipJournal
}

func (unacknowledgedMembership) ReplaceLiveTenure(context.Context, sessionstore.ControlLease, sessionstore.Lease, sessionstore.Lease) error {
	return sessionstore.ErrTransient
}

func TestRebuildRetiresOnlyEndedMemberAcrossCleanupWrite(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, written := range []bool{false, true} {
			t.Run(fmt.Sprintf("end-intent=%t/written=%t", explicit, written), func(t *testing.T) {
				forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
					ctx := t.Context()
					first, a, b, r := setup(t)
					first.store, a.store, b.store = store, store, store
					relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}
					first.SetRelay(relay)
					authorizeTestControl(t, first)
					id, _, err := first.Create(ctx, "old", "a")
					require.NoError(t, err)
					old, err := store.Get(ctx, id)
					require.NoError(t, err)
					if explicit {
						c, err := first.lookup(id)
						require.NoError(t, err)
						require.NoError(t, first.beginIntent(ctx, c, "end", old))
					}
					require.NoError(t, store.Release(ctx, old))
					if written {
						if explicit {
							require.NoError(t, first.retireMember(ctx, old, nil))
						} else {
							first.reconcileOwnership(ctx)
						}
					}
					a.next = 0
					newID, _, err := first.Create(ctx, "new", "a")
					require.NoError(t, err)
					require.Equal(t, id, newID)
					next, err := store.Get(ctx, id)
					require.NoError(t, err)
					require.NoError(t, first.ReleaseControl(ctx))
					fresh := New(relay, store)
					authorizeTestControl(t, fresh)
					fresh.SetRelayReady(true)
					require.NoError(t, fresh.rebuild(ctx, nil))
					guard := fresh.restart.guard.Load().lease
					members, err := store.(sessionstore.MembershipJournal).LiveTenures(ctx, guard)
					require.NoError(t, err)
					require.Len(t, members, 1)
					require.True(t, sameTenure(next, members[0]))
					fresh.reconcileOwnership(ctx)
					debts, err := fresh.restart.cleanupJournal.CleanupRecords(ctx, guard)
					require.NoError(t, err)
					require.Len(t, debts, 1)
					require.Contains(t, debts, (observedCleanup{Lease: old}).key())
					current, err := store.Get(ctx, id)
					require.NoError(t, err)
					require.True(t, sameTenure(current, next))
				})
			})
		}
	}
}

// Once the worker prunes a keyed receipt, the absence of an indexed claim
// cannot distinguish an undispatched request from a released, reused ID.
func TestExpiredOneShotReceiptKeepsUnmatchedReservation(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		p, a, b, _ := setup(t)
		p.store, a.store, b.store = store, store, store
		authorizeTestControl(t, p)
		w := p.workers["a"]
		intent := p.scopedIntent(w, CreateInput{Offer: "offer", Worker: "a"}.binding(), "", false)
		intent.Instance = "original"
		issued := time.Now().Add(-2 * mediaworker.CreateRetryWindow)
		intent.Started = issued.Add(time.Second)
		key := fmt.Sprintf("create:k1.%x-%s", issued.UnixMilli(), randomToken())
		guard := p.restart.guard.Load().lease
		body, err := json.Marshal(intent)
		require.NoError(t, err)
		require.NoError(t, p.restart.store.PutControlRecord(sessionstore.WithMembershipReservation(ctx), guard, key, body))
		server := fixtureServer("a", http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/create-result" {
				t.Errorf("unexpected worker command %s", r.URL.Path)
			}
			privateapi.Error(rw, mediaworker.ErrCreateAbsent, mediaworker.RemoteErrors)
		}))
		defer server.Close()
		w.worker = &RemoteWorker{URL: server.URL, Client: server.Client()}
		_, err = p.observeScopedCreate(ctx, key, intent, w)
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
		journal := store.(sessionstore.MembershipJournal)
		pending, err := journal.HasPendingCreate(ctx, guard, key)
		require.NoError(t, err)
		require.True(t, pending)
		rows, err := p.restart.store.ControlRecords(ctx, guard)
		require.NoError(t, err)
		require.Contains(t, rows, key)
		live, err := journal.LiveTenures(ctx, guard)
		require.NoError(t, err)
		require.Empty(t, live)
	})
}

func TestExpiredCreateKeyCannotDispatch(t *testing.T) {
	for _, phase := range []string{"entry", "placement"} {
		t.Run(phase, func(t *testing.T) {
			store := sessionstore.NewMemory()
			w, in := newWakeCreateWorker(t, store)
			p := controlForWakeTest(t, store, w)
			key := fmt.Sprintf("create:k1.%x-%s", time.Now().Add(-2*mediaworker.CreateRetryWindow).UnixMilli(), randomToken())
			guard := p.restart.guard.Load().lease
			var err error
			if phase == "entry" {
				_, err = p.CreateWithKey(t.Context(), key, in)
			} else {
				// The key passed the request check before waiting for placement.
				_, err = p.create(t.Context(), in, key, guard)
			}
			require.ErrorIs(t, err, mediaworker.ErrCreateExpired)
			require.Zero(t, w.calls)
			pending, err := store.HasPendingCreate(t.Context(), guard, key)
			require.NoError(t, err)
			require.False(t, pending)
		})
	}
}

func TestInterruptedPublicEndWithoutStoredLeasePreservesReclaimedID(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		w, in := newWakeCreateWorker(t, store)
		p := controlForWakeTest(t, store, w)
		key := mediaworker.NewCreateKey()
		_, err := p.publicCreate(ctx, key, in)
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
		guard := p.restart.guard.Load().lease
		rows, err := p.restart.store.ControlRecords(ctx, guard)
		require.NoError(t, err)
		var dispatch createIntent
		require.NoError(t, json.Unmarshal(rows[key], &dispatch))
		ending := dispatch
		failed := *dispatch.Public
		failed.ID = w.reply.ID
		failed.Failure = "create_failed"
		ending.Public = &failed
		ending.Disposition = "ending"
		require.NoError(t, p.advancePublic(ctx, dispatch, ending, false, ""))
		require.NoError(t, w.EndSession(w.reply.ID))
		next, err := store.Claim(ctx, w.reply.ID, w.OwnerID(), time.Minute)
		require.NoError(t, err)
		_, err = p.finishPublicEnd(ctx, ending)
		require.ErrorIs(t, err, mediaworker.ErrCreateFailed)
		current, err := store.Get(ctx, next.SessionID)
		require.NoError(t, err)
		require.True(t, sameTenure(next, current))
		debts, err := p.restart.cleanupJournal.CleanupRecords(ctx, guard)
		require.NoError(t, err)
		require.Contains(t, debts, (observedCleanup{Lease: w.reply.Lease}).key())
	})
}

type delayedDispatchRecord struct {
	*sessionstore.Memory
	key     string
	deliver func() error
}

func (s *delayedDispatchRecord) PutControlRecord(ctx context.Context, guard sessionstore.ControlLease, key string, data json.RawMessage) error {
	if s.deliver == nil && mediaworker.IsScopedCreateKey(key) {
		s.key = key
		s.deliver = func() error { return s.Memory.PutControlRecord(context.WithoutCancel(ctx), guard, key, data) }
		return sessionstore.ErrTransient
	}
	return s.Memory.PutControlRecord(ctx, guard, key, data)
}

func TestLateReservationCannotPublishAfterUndispatchedOneShot(t *testing.T) {
	p, a, _, _ := setup(t)
	store := &delayedDispatchRecord{Memory: p.store.(*sessionstore.Memory)}
	p.store = store
	authorizeTestControl(t, p)
	ctx := t.Context()
	_, _, err := p.Create(ctx, "offer", "a")
	require.ErrorIs(t, err, sessionstore.ErrTransient)
	require.Zero(t, a.next)
	require.ErrorIs(t, store.deliver(), sessionstore.ErrWakeConflict)
	guard := p.restart.guard.Load().lease
	pending, err := store.HasPendingCreate(ctx, guard, store.key)
	require.NoError(t, err)
	require.False(t, pending)
	live, err := store.LiveTenures(ctx, guard)
	require.NoError(t, err)
	require.Empty(t, live)
}

// At a blocked handoff a successor must still have exact evidence of the
// source. A terminal outcome cannot become observable before its decision.
func TestTerminalLossPublishesRetirementBeforeCounting(t *testing.T) {
	for _, kind := range []string{"takeover", "relay"} {
		t.Run(kind, func(t *testing.T) {
			p, _, _, base := setup(t)
			s := &observedJournalFault{Memory: p.store.(*sessionstore.Memory), entered: make(chan struct{}), proceed: make(chan struct{})}
			p.store = s
			p.SetRelay(&terminalTenureRelay{fakeRelay: base})
			authorizeLongControl(t, p)
			ctx := t.Context()
			id, _, err := p.Create(ctx, "offer", "a")
			require.NoError(t, err)
			lease, err := s.Get(ctx, id)
			require.NoError(t, err)
			c, err := p.lookup(id)
			require.NoError(t, err)
			require.NoError(t, p.beginIntent(ctx, c, "takeover", lease))
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				c.mu.Lock()
				defer c.mu.Unlock()
				if kind == "relay" {
					p.endRelayFailure(c, lease, "relay_lost")
					p.cleanupExpired(ctx, c)
				} else {
					p.recovery.complete(p.workers["a"], c, lease, &MoveResult{ID: id, Kind: "takeover"}, true, sessionstore.ErrNotFound, p.controlEpoch())
				}
			}()
			<-s.entered
			p.mu.Lock()
			count := p.lostCount
			p.mu.Unlock()
			close(s.proceed)
			<-finished
			require.Zero(t, count, "terminal accounting preceded its deployment decision")
			rows, err := s.CleanupRecords(ctx, p.restart.guard.Load().lease)
			require.NoError(t, err)
			require.Contains(t, rows, (observedCleanup{Lease: lease}).key())
			p.mu.Lock()
			count = p.lostCount
			p.mu.Unlock()
			require.EqualValues(t, 1, count)
		})
	}
}

func TestLostRetirementWriteRemainsRecoverable(t *testing.T) {
	for _, rebuild := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebuild=%t", rebuild), func(t *testing.T) {
			first, a, _, r := setup(t)
			store := &observedJournalFault{Memory: first.store.(*sessionstore.Memory)}
			first.store = store
			relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}
			first.SetRelay(relay)
			authorizeLongControl(t, first)
			ctx := t.Context()
			id, _, err := first.Create(ctx, "old", "a")
			require.NoError(t, err)
			old, err := store.Get(ctx, id)
			require.NoError(t, err)
			c, err := first.lookup(id)
			require.NoError(t, err)
			require.NoError(t, first.beginIntent(ctx, c, "takeover", old))
			store.failWrite = true
			c.mu.Lock()
			done := first.recovery.complete(first.workers["a"], c, old, &MoveResult{ID: id, Kind: "takeover"}, true, sessionstore.ErrNotFound, first.controlEpoch())
			c.mu.Unlock()
			require.False(t, done)
			require.Zero(t, first.lostCount)
			member, err := store.HasLiveTenure(ctx, first.restart.guard.Load().lease, old)
			require.NoError(t, err)
			require.True(t, member)
			a.next = 0
			nextID, _, err := first.Create(ctx, "new", "a")
			require.NoError(t, err)
			require.Equal(t, id, nextID)
			next, err := store.Get(ctx, id)
			require.NoError(t, err)
			store.failWrite = false
			guard := first.restart.guard.Load().lease
			if rebuild {
				require.NoError(t, first.ReleaseControl(ctx))
				fresh := New(relay, store)
				authorizeLongControl(t, fresh)
				fresh.SetRelayReady(true)
				require.NoError(t, fresh.rebuild(ctx, nil))
				guard = fresh.restart.guard.Load().lease
			} else {
				first.reconcileOwnership(ctx)
				require.EqualValues(t, 1, first.lostCount)
			}
			live, err := store.LiveTenures(ctx, guard)
			require.NoError(t, err)
			require.Len(t, live, 1)
			require.True(t, sameTenure(next, live[0]))
			debts, err := store.CleanupRecords(ctx, guard)
			require.NoError(t, err)
			require.Len(t, debts, 1)
			require.Contains(t, debts, (observedCleanup{Lease: old}).key())
		})
	}
}

// A loss that control decided but could not commit before its lease ended sends
// nothing after that. The next renewal of the same tenure lets it finish.
func TestDeferredLossReleaseWaitsForControlLease(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, _, _ := setup(t)
		releases := &releaseFault{}
		p.store, a.store = releases.wrap(store), store
		authorizeLongControl(t, p)
		lost, err := store.Claim(t.Context(), "call", a.OwnerID(), time.Minute)
		require.NoError(t, err)
		c := p.rebuildCall(lost)
		c.retiringMembership = true // an earlier attempt proved the membership
		renewed := p.restart.guard.Load()
		lapsed := *renewed
		lapsed.deadline = time.Now()
		p.restart.guard.Store(&lapsed)
		_, err = p.commitTerminalLoss(t.Context(), c, lost, lost, p.controlEpoch())
		require.Error(t, err)
		_, err = store.Get(t.Context(), lost.SessionID)
		require.NoError(t, err, "a control without its lease must not end the call")
		p.restart.guard.Store(renewed)
		_, err = p.commitTerminalLoss(t.Context(), c, lost, lost, p.controlEpoch())
		require.NoError(t, err)
		require.Equal(t, renewed.deadline, releases.deadline, "the store must stop retrying the release when the lease ends")
		_, err = store.Get(t.Context(), lost.SessionID)
		require.ErrorIs(t, err, sessionstore.ErrEnded)
	})
}
