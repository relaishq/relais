package mediaworker

// ADR 0021 slice 2b-i at the worker: an exported model-bridge tenure never
// opens again on the worker that exported it, except through the control
// plane's same-epoch rollback, which resends the exact export.

import (
	"context"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	legacy "github.com/relaishq/relais/pkg/agent"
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
	require.Nil(t, w.session(rig.source.id))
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
	require.Nil(t, w.session(rig.source.id))
	noOpen(t, rig.adapters[0], 2500*time.Millisecond, "the stale rollback")

	require.NoError(t, rig.rollback(0, newer))
	next := liveModel(t, rig.adapters[0], w.session(rig.source.id))
	require.Equal(t, uint64(3), next.req.Scope.Generation)
}
