package controlplane

import (
	"net/http"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// A lost create reply leaves only the dispatch reservation. Retire the source
// after the intent is removed, the cut at which the negative proof used to
// report not_admitted even though the target still owned the call.
func TestTransferredPendingCreateStaysVisible(t *testing.T) {
	for _, cut := range []string{"takeover", "move", "drain", "restart_after_transfer", "target_ended_before_rebuild"} {
		t.Run(cut, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				p, a, b, r := setup(t)
				p.store, a.store, b.store = store, store, store
				authorizeLongControl(t, p)
				key := oldDispatch(t, p, a.StatusSnapshot().Instance, 10*time.Minute)
				id, _, err := a.CreateSession(sessionstore.WithCreateReservation(ctx, key), "offer")
				require.NoError(t, err)
				source, err := store.Get(ctx, id)
				require.NoError(t, err)
				p.rebuildCall(source)
				switch cut {
				case "move":
					_, err = p.Move(ctx, id, "b")
					require.NoError(t, err)
				case "drain":
					results, err := p.Drain(ctx, "a")
					require.NoError(t, err)
					require.Len(t, results, 1)
				case "takeover":
					c, err := p.lookup(id)
					require.NoError(t, err)
					require.NoError(t, p.beginIntent(ctx, c, "takeover", source))
					_, err = p.recovery.transfer(ctx, source, b.OwnerID())
					require.NoError(t, err)
					p.finishIntent(c) // crash before the old post-takeover callback
				default:
					// Persist the exact cut in the reviewer's probe. The session
					// commit and candidate survived, but publication did not.
					intent := sessionstore.ControlIntent{ID: id, Token: "takeover", Kind: "takeover", Lease: source, Started: time.Now()}
					require.NoError(t, p.restart.store.PutControlIntent(ctx, intent))
					_, err = store.Transfer(sessionstore.WithTransitionIntent(ctx, id, intent.Token), source, b.OwnerID(), time.Hour)
					require.NoError(t, err)
				}
				target, err := store.Get(ctx, id)
				require.NoError(t, err)
				require.Equal(t, b.OwnerID(), target.Worker)
				require.Greater(t, target.Epoch, source.Epoch)
				if cut == "target_ended_before_rebuild" {
					require.NoError(t, store.Release(ctx, target))
				}
				require.NoError(t, p.ReleaseControl(ctx))
				next := New(&unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}, store)
				next.ConfigureWorkerRegistration(fixtureCredential, false)
				authorizeLongControl(t, next)
				_, err = next.EnableStoreProfile(ctx)
				require.NoError(t, err)
				next.SetRelayReady(true)
				intents, err := next.restart.store.ControlIntents(ctx)
				require.NoError(t, err)
				if cut == "restart_after_transfer" || cut == "target_ended_before_rebuild" {
					require.Len(t, intents, 1)
				} else {
					require.Empty(t, intents)
				}
				var fixed []FixedWorker
				for name, worker := range map[string]*fakeWorker{"a": a, "b": b} {
					server := fixtureServer(name, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						if req.URL.Path != "/status" {
							http.Error(w, "worker unavailable", http.StatusServiceUnavailable)
							return
						}
						status := worker.StatusSnapshot()
						status.InventoryKnown, status.StoreProfile = true, true
						if worker == b && cut != "target_ended_before_rebuild" {
							status.Inventory = []mediaworker.InstalledSession{{ID: id, Owner: target.Worker, Epoch: target.Epoch}}
						}
						privateapi.Write(w, status)
					}))
					t.Cleanup(server.Close)
					fixed = append(fixed, FixedWorker{Name: name, URL: server.URL})
				}
				require.NoError(t, next.rebuild(ctx, fixed))
				intents, err = next.restart.store.ControlIntents(ctx)
				require.NoError(t, err)
				require.Empty(t, intents)
				expireObservedWorker(t, next.workers["a"])
				next.workers["a"].observation.recoveryFinished(true)
				require.NoError(t, next.reconcileCreates(ctx))
				guard := next.restart.guard.Load().lease
				journal := store.(sessionstore.MembershipJournal)
				live, err := journal.LiveTenures(ctx, guard)
				require.NoError(t, err)
				if cut != "target_ended_before_rebuild" {
					require.Len(t, live, 1)
					require.True(t, sameTenure(live[0], target))
					require.NoError(t, store.Release(ctx, target))
					require.NoError(t, next.reconcileLiveTenures(ctx, guard))
				}
				debts, err := next.restart.cleanupJournal.CleanupRecords(ctx, guard)
				require.NoError(t, err)
				require.Contains(t, debts, (observedCleanup{Lease: target}).key())
				live, err = journal.LiveTenures(ctx, guard)
				require.NoError(t, err)
				require.Empty(t, live)
				pending, err := journal.HasPendingCreate(ctx, guard, key)
				require.NoError(t, err)
				require.False(t, pending)
				rows, err := next.restart.store.ControlRecords(ctx, guard)
				require.NoError(t, err)
				require.NotContains(t, rows, key)
				require.Zero(t, next.RebuildStatus().SettledReservations)
			})
		})
	}
}
