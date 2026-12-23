package mediaworker

// ADR 0021 slice 2b-i at the worker: an exported model-bridge tenure never
// opens again on the worker that exported it, except through the control
// plane's same-epoch rollback, which resends the exact export.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// A delayed duplicate adoption after an export is refused (Codex round-1
// P0). A exports X and B adopts it at E2 and opens generation 2. B exports
// Y for C, which confirms the revocation of (E2, 2), and still holds its
// lease. A delayed ResumeSession(X, E2) then reaches B: it is refused, B
// opens nothing, and C, given Y, opens generation 3 on Y's confirmed
// revocation with B holding no tenure at all.
func TestModelBridgeDelayedAdoptionAfterExportRefused(t *testing.T) {
	rig := startMoveRig(t, moveRigOptions{workers: 3})
	liveModel(t, rig.adapters[0], rig.source)
	var x []byte
	b := rig.moveBetween(t, 0, 1, func(state []byte) []byte { x = state; return state })
	liveModel(t, rig.adapters[1], b)
	y, err := rig.workers[1].ExportSession(b.id)
	require.NoError(t, err)
	lease, err := rig.store.Get(context.Background(), b.id)
	require.NoError(t, err)
	require.Equal(t, rig.workers[1].OwnerID(), lease.Worker, "precondition: B still holds its lease")

	_, err = rig.workers[1].ResumeSession(x, ResumeOptions{Kind: legacy.PlannedMove, Lease: lease})
	require.ErrorIs(t, err, ErrStaleTenure)
	require.Nil(t, rig.workers[1].session(b.id), "B holds no tenure")
	noOpen(t, rig.adapters[1], 2500*time.Millisecond, "the refused adoption") // two renewal intervals

	c, err := rig.resumeOn(2, y)
	require.NoError(t, err)
	next := liveModel(t, rig.adapters[2], c)
	require.Equal(t, uint64(3), next.req.Scope.Generation)
	noOpen(t, rig.adapters[1], 500*time.Millisecond, "B after C's activation")
}

// The control plane's rollback after a failed transfer resumes the exact
// export on the source at the same epoch (TestMoveAndRollback/transfer).
// It is accepted. The export already ended the source's scope and permit,
// so the old generation can no longer act; the restored tenure opens the
// next generation at once, in the same epoch: the host's own scope
// invalidation is the revocation (ADR 0021 "Same-tenure deduplication").
func TestModelBridgeSameEpochRollback(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	old := rig.source
	open := liveModel(t, rig.adapters[0], old)
	y, err := rig.workers[0].ExportSession(old.id)
	require.NoError(t, err)
	readModel(old, func(m *modelHost) {
		require.Equal(t, realtime.Scope{}, m.current, "the export ended the old scope")
		require.Nil(t, m.live)
		require.Equal(t, modelPermit{}, m.permit, "and its permit")
	})
	require.NoError(t, rig.rollback(0, y))
	back := rig.workers[0].session(old.id)
	require.NotNil(t, back)
	frozenClock(back) // no permit-expiry wait can pass
	next := rig.adapters[0].next(t)
	t.Cleanup(next.session.Close)
	select {
	case <-open.session.Done():
	default:
		t.Fatal("the old generation's model session was still open at the new create")
	}
	require.Equal(t, uint64(2), next.req.Scope.Generation)
	lease, err := rig.store.Get(context.Background(), old.id)
	require.NoError(t, err)
	require.Equal(t, lease.Epoch, next.req.Scope.Epoch, "the same tenure")
	status, err := rig.workers[0].ModelBridgeStatus(old.id)
	require.NoError(t, err)
	require.Equal(t, uint64(2), status.Creates, "the spend counters count both creates")
}

// The control plane retries a rollback that the source's move budget
// refused, still at the same epoch with the exact export. The refused
// attempt leaves nothing behind; the retry is accepted and delivers the
// queued audio once.
func TestModelBridgeBudgetRollbackRetry(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{Backoff: []time.Duration{time.Hour}})
	open := liveModel(t, rig.adapters[0], rig.source)
	open.session.drop(realtime.NewFailure(realtime.ReasonConnectionLost, "test_drop"))
	require.Eventually(t, func() bool {
		var live bool
		readModel(rig.source, func(m *modelHost) { live = m.live != nil })
		return !live
	}, 5*time.Second, 5*time.Millisecond)
	handAudio(rig.source, 42, 1)
	handAudio(rig.source, 42, 2)
	w := rig.workers[0]
	y, err := w.ExportSession(rig.source.id)
	require.NoError(t, err)
	full := w.cfg.SnapshotLimits.MoveBytesTotal
	w.moveBytes.Add(full)
	require.ErrorIs(t, rig.rollback(0, y), ErrMoveBudget)
	require.True(t, w.session(rig.source.id) == nil)
	w.moveBytes.Add(-full)
	require.NoError(t, rig.rollback(0, y))
	next := liveModel(t, rig.adapters[0], w.session(rig.source.id))
	require.Equal(t, uint64(2), next.req.Scope.Generation)
	heard(t, next, []uint64{1, 2})
}

// A delayed duplicate of an old rollback payload is refused once the
// restored tenure exported again: only the newest export may come back.
func TestModelBridgeStaleRollbackAfterNewerExport(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	w := rig.workers[0]
	liveModel(t, rig.adapters[0], rig.source)
	y, err := w.ExportSession(rig.source.id)
	require.NoError(t, err)
	require.NoError(t, rig.rollback(0, y))
	liveModel(t, rig.adapters[0], w.session(rig.source.id))
	newer, err := w.ExportSession(rig.source.id)
	require.NoError(t, err)

	err = rig.rollback(0, y)
	require.ErrorIs(t, err, ErrStaleTenure)
	require.True(t, w.session(rig.source.id) == nil)
	noOpen(t, rig.adapters[0], 2500*time.Millisecond, "the stale rollback")

	require.NoError(t, rig.rollback(0, newer))
	next := liveModel(t, rig.adapters[0], w.session(rig.source.id))
	require.Equal(t, uint64(3), next.req.Scope.Generation)
}

// commitCountStore counts component commits per lease owner.
type commitCountStore struct {
	*hostRecordingStore
	mu      sync.Mutex
	commits map[sessionstore.OwnerID]int
}

func (c *commitCountStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, commit sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	tuple, err := c.hostRecordingStore.CommitComponents(ctx, lease, commit)
	if err == nil {
		c.mu.Lock()
		if c.commits == nil {
			c.commits = make(map[sessionstore.OwnerID]int)
		}
		c.commits[lease.Worker]++
		c.mu.Unlock()
	}
	return tuple, err
}

func (c *commitCountStore) count(owner sessionstore.OwnerID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.commits[owner]
}

// finishes reports whether f returns within d, and its error.
func finishes(f func() error) chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	return done
}

func result(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("never finished")
		return nil
	}
}

// A model-bridge adoption is serialized with the call's export (Codex
// round-2 P0). B adopted X at E2 and runs generation 2.
//
// A duplicate ResumeSession(X, E2) is suspended after the exported-tenure
// check, and B exports. The duplicate holds the call, so the export waits;
// released, the duplicate finds B's live tenure and only acknowledges it,
// and the export goes on. Without the lock the export would finish first
// and the duplicate would reopen E2 on B. In the other order the export
// holds the call, and a duplicate that waits for it is refused by the new
// record. Neither duplicate publishes a checkpoint or opens a model
// session, and B holds no tenure afterwards.
func TestModelBridgeAdoptionSerializedWithExport(t *testing.T) {
	for _, first := range []string{"adoption", "export"} {
		t.Run(first+"-first", func(t *testing.T) {
			var store *commitCountStore
			rig := startMoveRig(t, moveRigOptions{wrap: func(h *hostRecordingStore) sessionstore.Store {
				store = &commitCountStore{hostRecordingStore: h}
				return store
			}})
			liveModel(t, rig.adapters[0], rig.source)
			var x []byte
			b := rig.moveBetween(t, 0, 1, func(state []byte) []byte { x = state; return state })
			liveModel(t, rig.adapters[1], b)
			// The checkpoint that clears the open deadline is written: an
			// export does not wait for a write already in flight.
			settled(t, b)
			w := rig.workers[1]
			lease, err := rig.store.Get(context.Background(), b.id)
			require.NoError(t, err)
			duplicate := func() error {
				_, err := w.ResumeSession(x, ResumeOptions{Kind: legacy.PlannedMove, Lease: lease})
				return err
			}
			export := func() error { _, err := w.ExportSession(b.id); return err }
			entered, release := make(chan struct{}), make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			t.Cleanup(releaseOnce)
			hook := func(string) {
				close(entered)
				<-release
			}
			var held, waiting chan error
			if first == "adoption" {
				w.afterTenureCheck = hook
				held = finishes(duplicate)
				<-entered
				waiting = finishes(export)
			} else {
				w.afterExportCapture = hook
				held = finishes(export)
				<-entered
				waiting = finishes(duplicate)
			}
			select {
			case err := <-waiting: // not serialized: the checks below fail
				waiting <- err
			case <-time.After(200 * time.Millisecond):
			}
			releaseOnce()
			if first == "adoption" {
				heldErr, waitingErr := result(t, held), result(t, waiting)
				require.NoError(t, waitingErr, "the export")
				require.NoError(t, heldErr, "the live tenure is acknowledged")
			} else {
				require.NoError(t, result(t, held), "the export")
				require.ErrorIs(t, result(t, waiting), ErrStaleTenure)
			}
			// A write that began before the export can still be finishing.
			b.unit.checkpoint.wait()
			commits := store.count(w.OwnerID())
			require.True(t, w.session(b.id) == nil, "B holds no tenure")
			noOpen(t, rig.adapters[1], 2500*time.Millisecond, "the duplicate") // two renewal intervals
			require.Equal(t, commits, store.count(w.OwnerID()), "no checkpoint after the export")
		})
	}
}

// Only a higher epoch supersedes a record (Codex round-2 P0). B exported Y
// at E2, C took E3 and gave the call back to B at E4, and B exported W. A
// delayed store reply that still names C at E3 keeps the E4 record; a
// higher epoch, or a missing lease, ends it.
func TestModelBridgeTenureObservation(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	w := rig.workers[0]
	w.mu.Lock()
	w.sweeping = true // no sweep: the store has no lease for this call
	w.mu.Unlock()
	const id = "call"
	w.rememberExport(id, 2, []byte("Y"))
	w.rememberExport(id, 4, []byte("W"))
	w.observeOwner(id, 3) // C at E3, delivered late
	require.ErrorIs(t, w.admitExportedTenure(id, 4, []byte("Z")), ErrStaleTenure, "a duplicate Z at E4")
	w.observeOwnerErr(id, 4, errors.New("store unavailable"))
	require.ErrorIs(t, w.admitExportedTenure(id, 4, []byte("Z")), ErrStaleTenure, "a failed read is no evidence")
	w.observeOwner(id, 4)
	require.ErrorIs(t, w.admitExportedTenure(id, 4, []byte("Z")), ErrStaleTenure, "the same epoch is no evidence")
	w.observeOwnerErr(id, 4, sessionstore.ErrNotFound)
	require.NoError(t, w.admitExportedTenure(id, 4, []byte("Z")), "no lease")
	w.rememberExport(id, 4, []byte("W"))
	w.observeOwner(id, 5)
	require.NoError(t, w.admitExportedTenure(id, 4, []byte("Z")), "a higher epoch")
}

// A record stays while the store still shows its tenure, however long
// (Codex round-2 P0). Exact rollbacks that renew the lease and then fail
// before registration keep it alive; sweeps triggered by later exports read
// the store and keep the record, so an older same-epoch adoption is still
// refused.
func TestModelBridgeTenureKeptWhileLeaseRenewed(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	w := rig.workers[0]
	liveModel(t, rig.adapters[0], rig.source)
	y, err := w.ExportSession(rig.source.id)
	require.NoError(t, err)
	stale := rewriteExport(t, y, func(s *snapshot) { s.AgentMoveOnly.Model.Revoked = nil })
	rig.store.setRefuse(func(v2Envelope) bool { return true }) // persistence fails after the renewal
	for range 3 {
		before, err := rig.store.Get(context.Background(), rig.source.id)
		require.NoError(t, err)
		require.Error(t, rig.rollback(0, y))
		after, err := rig.store.Get(context.Background(), rig.source.id)
		require.NoError(t, err)
		require.True(t, after.ExpiresAt.After(before.ExpiresAt), "precondition: the rollback renewed the lease")
		require.True(t, w.session(rig.source.id) == nil)
	}
	rig.store.setRefuse(nil)
	w.mu.Lock()
	w.sweeping = true
	w.running.Add(1)
	w.mu.Unlock()
	func() { defer w.running.Done(); w.sweepExported() }()
	require.ErrorIs(t, rig.rollback(0, stale), ErrStaleTenure)
	noOpen(t, rig.adapters[0], 500*time.Millisecond, "the stale adoption")
	require.NoError(t, rig.rollback(0, y), "the exact rollback")
}
