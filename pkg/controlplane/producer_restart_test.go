package controlplane

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func createWithBlockedDebt(t *testing.T, store sessionstore.Store) (*Plane, *fakeWorker, *fakeWorker, sessionstore.Lease, sessionstore.Lease) {
	t.Helper()
	first, a, b, r := setup(t)
	first.store, a.store, b.store = store, store, store
	first.SetRelay(&unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true})
	authorizeLongControl(t, first)
	ctx := t.Context()
	oldID, _, err := first.Create(ctx, "old", "a")
	require.NoError(t, err)
	old, err := store.Get(ctx, oldID)
	require.NoError(t, err)
	require.NoError(t, a.EndSession(oldID))
	first.reconcileOwnership(ctx)
	id, _, err := first.Create(ctx, "new", "a")
	require.NoError(t, err)
	live, err := store.Get(ctx, id)
	require.NoError(t, err)
	return first, a, b, old, live
}

func requireRestartMembership(t *testing.T, p *Plane, live, debt sessionstore.Lease) {
	t.Helper()
	ctx := t.Context()
	guard := p.restart.guard.Load().lease
	members, err := p.store.(sessionstore.MembershipJournal).LiveTenures(ctx, guard)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.True(t, sameTenure(live, members[0]), "members %v, want %v", members, live)
	debts, err := p.restart.cleanupJournal.CleanupRecords(ctx, guard)
	require.NoError(t, err)
	require.Len(t, debts, 1)
	require.Contains(t, debts, (observedCleanup{Lease: debt}).key())
}

func TestControlRestartAcrossWorkerExport(t *testing.T) {
	for _, exported := range []bool{false, true} {
		t.Run(fmt.Sprintf("exported=%t", exported), func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				first, a, b, debt, source := createWithBlockedDebt(t, store)
				id := source.SessionID
				c, err := first.lookup(id)
				require.NoError(t, err)
				require.NoError(t, store.PutState(ctx, source, takeoverSnapshot(t, id, 0)))
				require.NoError(t, first.beginIntent(ctx, c, "move", source))
				if exported {
					_, err = a.ExportSession(id)
					require.NoError(t, err)
				}
				requireRestartMembership(t, first, source, debt)
				require.NoError(t, first.ReleaseControl(ctx))
				server := fixtureServer("a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet || r.URL.Path != "/status" {
						t.Errorf("replayed source effect %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusConflict)
						return
					}
					status := mediaworker.WorkerStatus{Instance: a.OwnerID().Instance, Address: a.addr, InventoryKnown: true}
					if a.runs(id) {
						status.Inventory = []mediaworker.InstalledSession{{ID: id, Owner: a.OwnerID(), Epoch: source.Epoch}}
					}
					privateapi.Write(w, status)
				}))
				defer server.Close()
				fresh := New(first.relay, store)
				fresh.ConfigureWorkerRegistration(fixtureCredential, false)
				events := &moveSequence{}
				require.NoError(t, fresh.Register("b", b.addr, &sequenceWorker{identifiedTestWorker: &observedResumeWorker{fakeWorker: b}, sequence: events, role: "b"}))
				authorizeLongControl(t, fresh)
				fresh.SetRelayReady(true)
				require.NoError(t, fresh.rebuild(ctx, []FixedWorker{{Name: "a", URL: server.URL}}))
				current, err := store.Get(ctx, id)
				require.NoError(t, err)
				if exported {
					require.Equal(t, []string{"b-resume"}, events.events)
					require.Equal(t, b.OwnerID(), current.Worker)
					require.Greater(t, current.Epoch, source.Epoch)
				} else {
					require.Empty(t, events.events)
					require.True(t, sameTenure(source, current))
				}
				requireRestartMembership(t, fresh, current, debt)
			})
		})
	}
}

func TestControlRestartAcrossRelayConfirmation(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirmed=%t", confirmed), func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				first, a, _, debt, live := createWithBlockedDebt(t, store)
				assignments := store.(sessionstore.RelayAssignments)
				require.NoError(t, assignments.CASRelay(ctx, live, sessionstore.RelayAssignment{}, sessionstore.RelayAssignment{Slot: "r1"}))
				bound := time.Now().Add(5 * time.Second)
				_, pending := seedAttempt(t, first, store, live.SessionID, "r2", sessionstore.RelayConfirmDecode, sessionstore.RelayAttempt{Required: []string{"0"}, Decoded: []string{"0"}, Kind: "planned", From: "r1", Tried: []string{"r2"}, PlannedDeadline: bound, StoreDeadline: bound})
				committed := sessionstore.RelayAssignment{Slot: "r2", Generation: 1}
				require.NoError(t, assignments.CommitRelay(ctx, live, pending, committed))
				if confirmed {
					_, prior, err := confirmations(store).RelayConfirmation(ctx, live.SessionID)
					require.NoError(t, err)
					next := prior
					attempt := *prior.Attempt
					attempt.Phase = sessionstore.RelayPhaseConfirmed
					next.Attempt = &attempt
					require.NoError(t, confirmations(store).CASRelayConfirmation(ctx, live.SessionID, committed, prior, next, time.Time{}, time.Time{}))
				}
				require.NoError(t, first.ReleaseControl(ctx))
				fresh := New(first.relay, store)
				require.NoError(t, fresh.Register("a", a.addr, &relayProtocolWorker{fakeWorker: a}))
				configureRelayFixture(t, fresh, relayTestSlots())
				stopRelayRecoveries(t, fresh)
				authorizeLongControl(t, fresh)
				require.NoError(t, fresh.rebuild(ctx, nil))
				require.Eventually(t, func() bool {
					_, rec, err := confirmations(store).RelayConfirmation(ctx, live.SessionID)
					return err == nil && rec.Attempt != nil && rec.Attempt.Generation == 1 && rec.Attempt.Phase == sessionstore.RelayPhaseConfirmed
				}, 3*time.Second, 5*time.Millisecond)
				_, assignment, err := assignments.RelayOwner(ctx, live.SessionID)
				require.NoError(t, err)
				require.Equal(t, committed, assignment)
				requireRestartMembership(t, fresh, live, debt)
			})
		})
	}
}
