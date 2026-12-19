package mediaworker

// ADR 0021 slice 2b-ii at the worker: the model bridge across a crash
// takeover. The new owner has no confirmed revocation, so it opens the next
// generation only once the predecessor's permit has expired and any
// ambiguous create's open deadline has passed.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// takeover runs the control plane's crash takeover by hand: read the
// store's recovery checkpoint, transfer the lease to worker to and resume
// there with crash margins. The previous owner gets no export. It returns
// the new owner's session and the transfer's store time.
func (r *modelMoveRig) takeover(t *testing.T, to int) (*session, time.Time) {
	t.Helper()
	id := r.source.id
	state, _, err := ReadRecoverySnapshot(context.Background(), r.store, id)
	require.NoError(t, err)
	lease, err := r.store.Get(context.Background(), id)
	require.NoError(t, err)
	lease, err = r.store.Transfer(context.Background(), lease, r.workers[to].OwnerID(), time.Minute)
	require.NoError(t, err)
	_, err = r.workers[to].ResumeSession(state, ResumeOptions{Kind: legacy.Takeover, Lease: lease, SequenceMargin: 8192})
	require.NoError(t, err)
	return r.workers[to].session(id), lease.ExpiresAt.Add(-time.Minute)
}

// settled waits until a checkpoint records that the create's outcome is
// known: no open deadline is left for a later owner to wait out.
func settled(t *testing.T, s *session) {
	t.Helper()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		d := s.unit.checkpoint.durableAgent.V2
		return d != nil && d.Model != nil && d.Model.Generation > 0 && d.Model.NotBefore.IsZero()
	}, 5*time.Second, 5*time.Millisecond)
}

// takeoverView is the new owner's activation state.
func takeoverView(s *session) (generation uint64, permit, started bool, replaceAfter time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.unit.agent.v2.model
	return m.state.Generation, s.modelPermitLocked(m.state.Generation, time.Now()), s.modelStartedDurableLocked(), m.replaceAfter
}

// A crash takeover's new owner opens the next generation in its own epoch,
// with the restored history and spend counters, only once the transfer's
// store time plus the permit cap has passed on its clock. Before slice
// 2b-ii this test pinned the opposite: a takeover restore was inert and
// never opened a model session.
func TestModelBridgeTakeoverExpiryWait(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	open := liveModel(t, rig.adapters[0], rig.source)
	say(open, realtime.SpeakerUser, "hello", 0, 400)
	say(open, realtime.SpeakerAssistant, "hi there", 450, 900)
	require.Eventually(t, func() bool { return len(durableModelHistory(t, rig.source)) == 2 }, 5*time.Second, 10*time.Millisecond)
	settled(t, rig.source)
	var sourceEpoch uint64
	readModel(rig.source, func(m *modelHost) { sourceEpoch = m.state.Epoch })

	target, transferAt := rig.takeover(t, 1)
	clock := frozenClock(target)
	_, _, _, replaceAfter := takeoverView(target)
	require.False(t, replaceAfter.Before(transferAt.Add(BridgePermitCap)), "no activation before the transfer's store time plus the permit cap")
	clock.set(replaceAfter.Add(-time.Millisecond))
	noOpen(t, rig.adapters[1], 2500*time.Millisecond, "the predecessor's permit may still be live") // two renewal intervals
	generation, permit, started, _ := takeoverView(target)
	require.True(t, permit && started, "precondition: only the predecessor gate is missing")
	require.Equal(t, uint64(1), generation, "no generation intent while the predecessor may hold a permit")

	clock.set(replaceAfter)
	next := rig.adapters[1].next(t)
	t.Cleanup(next.session.Close)
	require.Equal(t, uint64(2), next.req.Scope.Generation)
	require.Greater(t, next.req.Scope.Epoch, sourceEpoch)
	require.Equal(t, []realtime.HistoryItem{
		{Speaker: realtime.SpeakerUser, Text: "hello", Generation: 1},
		{Speaker: realtime.SpeakerAssistant, Text: "hi there", Generation: 1, StartMS: 450},
	}, next.req.History, "the restored history")
	status, err := rig.workers[1].ModelBridgeStatus(target.id)
	require.NoError(t, err)
	require.Equal(t, uint64(2), status.Creates)
	require.Equal(t, uint64(2), status.DurableGeneration, "the generation was durable before the create")
}

// An ambiguous create across tenures: the old owner crashed after its
// generation intent and while its create was in flight. The checkpoint
// counts the create in the lifetime spend and carries its open deadline as
// store time; the new owner opens nothing before max(permit expiry, that
// deadline).
func TestModelBridgeTakeoverAmbiguousCreateWaits(t *testing.T) {
	hold := make(chan struct{})
	rig := startMoveRig(t, moveRigOptions{budget: ModelBridgeConfig{OpenTimeout: 3 * time.Second}, prepare: func(i int, a *scriptAdapter) {
		if i == 0 {
			a.hold = hold // the create is sent and its outcome never arrives
		}
	}})
	t.Cleanup(sync.OnceFunc(func() { close(hold) }))
	sent := rig.adapters[0].next(t)
	t.Cleanup(sent.session.Close)
	var openBy time.Time
	readModel(rig.source, func(m *modelHost) { openBy = m.openBy })
	require.Eventually(t, func() bool {
		rig.source.mu.Lock()
		defer rig.source.mu.Unlock()
		d := rig.source.unit.checkpoint.durableAgent.V2
		return d != nil && d.Model != nil && d.Model.Generation == 1 && !d.Model.NotBefore.IsZero()
	}, 5*time.Second, 5*time.Millisecond, "precondition: the intent checkpoint holds the open deadline")

	target, _ := rig.takeover(t, 1)
	var restored modelBridgeState
	var notBefore time.Time
	readModel(target, func(m *modelHost) { restored, notBefore = m.state, m.notBefore })
	require.Equal(t, uint64(1), restored.Creates, "the create in flight counts as possibly billed")
	require.False(t, notBefore.Before(openBy.Add(-50*time.Millisecond)), "the old create's deadline, on this worker's clock")
	clock := frozenClock(target)
	_, _, _, replaceAfter := takeoverView(target)
	clock.set(replaceAfter) // the permit expiry has passed; only the open deadline is left
	require.Greater(t, time.Until(notBefore), time.Second, "precondition: the deadline is still ahead")
	noOpen(t, rig.adapters[1], time.Until(notBefore)-100*time.Millisecond, "the old create may still be open")
	next := rig.adapters[1].next(t)
	opened := time.Now()
	t.Cleanup(next.session.Close)
	require.False(t, opened.Before(notBefore), "opened %s before the old create's deadline", notBefore.Sub(opened))
	require.Equal(t, uint64(2), next.req.Scope.Generation)
	status, err := rig.workers[1].ModelBridgeStatus(target.id)
	require.NoError(t, err)
	require.Equal(t, uint64(2), status.Creates)
}

// The control plane recovers a planned move whose export reply was lost as
// a takeover from the store checkpoint. The source's export succeeded, so
// it ended its tenure; the recovering owner has no confirmed revocation and
// activates after the permit expiry.
func TestModelBridgeLostExportReplyRecoveredAsTakeover(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	liveModel(t, rig.adapters[0], rig.source)
	settled(t, rig.source)
	_, err := rig.workers[0].ExportSession(rig.source.id) // the reply is lost
	require.NoError(t, err)
	require.Nil(t, rig.workers[0].session(rig.source.id), "the export ended the source's tenure")

	target, _ := rig.takeover(t, 1)
	clock := frozenClock(target)
	_, _, _, replaceAfter := takeoverView(target)
	clock.set(replaceAfter.Add(-time.Millisecond))
	noOpen(t, rig.adapters[1], 2500*time.Millisecond, "no confirmed revocation without the export reply")
	clock.set(replaceAfter)
	next := rig.adapters[1].next(t)
	t.Cleanup(next.session.Close)
	require.Equal(t, uint64(2), next.req.Scope.Generation)
}

// partitionStore cuts one owner off the store: its renewals and checkpoint
// commits fail as a network partition fails them, so it never learns that
// its lease is gone.
type partitionStore struct {
	*hostRecordingStore
	cut atomic.Pointer[sessionstore.OwnerID]
}

var errPartitioned = errors.New("partitioned")

func (p *partitionStore) isCut(owner sessionstore.OwnerID) bool {
	cut := p.cut.Load()
	return cut != nil && *cut == owner
}

func (p *partitionStore) Renew(ctx context.Context, lease sessionstore.Lease, ttl time.Duration) (sessionstore.Lease, error) {
	if p.isCut(lease.Worker) {
		return sessionstore.Lease{}, errPartitioned
	}
	return p.hostRecordingStore.Renew(ctx, lease, ttl)
}

func (p *partitionStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, c sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	if p.isCut(lease.Worker) {
		return sessionstore.ComponentTuple{}, errPartitioned
	}
	return p.hostRecordingStore.CommitComponents(ctx, lease, c)
}

// A stale owner that is partitioned, not dead, starts nothing after the
// takeover: its model session drops, and without a renewal-derived permit
// or a durable generation it opens no new one, while the new owner opens
// the next generation after the permit expiry.
func TestModelBridgeTakeoverStaleOwnerStartsNothing(t *testing.T) {
	var partition *partitionStore
	rig := startMoveRig(t, moveRigOptions{budget: ModelBridgeConfig{Backoff: []time.Duration{100 * time.Millisecond}}, wrap: func(h *hostRecordingStore) sessionstore.Store {
		partition = &partitionStore{hostRecordingStore: h}
		return partition
	}})
	open := liveModel(t, rig.adapters[0], rig.source)
	settled(t, rig.source)
	stale := rig.workers[0].OwnerID()
	partition.cut.Store(&stale)

	target, _ := rig.takeover(t, 1)
	open.session.drop(realtime.NewFailure(realtime.ReasonConnectionLost, "dropped"))
	require.Eventually(t, func() bool {
		var live bool
		readModel(rig.source, func(m *modelHost) { live = m.live != nil })
		return !live
	}, 5*time.Second, 5*time.Millisecond, "the stale owner saw its model session drop")
	clock := frozenClock(target)
	_, _, _, replaceAfter := takeoverView(target)
	clock.set(replaceAfter)
	next := rig.adapters[1].next(t)
	t.Cleanup(next.session.Close)
	require.Equal(t, uint64(2), next.req.Scope.Generation)
	noOpen(t, rig.adapters[0], 3*time.Second, "the partitioned stale owner") // retries every 100 ms, renewals every second
	require.NotNil(t, rig.workers[0].session(rig.source.id), "precondition: the stale owner is alive and never learned of the takeover")
}
