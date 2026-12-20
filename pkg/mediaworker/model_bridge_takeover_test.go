package mediaworker

// ADR 0021 slice 2b-ii at the worker: the model bridge across a crash
// takeover. The new owner has no confirmed revocation, so it opens the next
// generation only once the predecessor's permit has expired and any
// ambiguous create's open deadline has passed.

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// takeover runs the control plane's crash takeover by hand: read the
// store's recovery checkpoint, transfer the lease to worker to and resume
// there with crash margins. The previous owner gets no export. It returns
// the new owner's session and the transfer's store time.
func (r *modelMoveRig) takeover(t *testing.T, to int) (*session, time.Time) {
	t.Helper()
	at, err := r.takeoverEdited(t, to, nil)
	require.NoError(t, err)
	return r.workers[to].session(r.source.id), at
}

// takeoverEdited is takeover with the recovery checkpoint rewritten by
// edit, when set; it returns the resume's error. The transfer comes first:
// a previous owner still alive can then write no newer checkpoint.
func (r *modelMoveRig) takeoverEdited(t *testing.T, to int, edit func(*snapshot)) (time.Time, error) {
	t.Helper()
	id := r.source.id
	lease, err := r.store.Get(context.Background(), id)
	require.NoError(t, err)
	lease, err = r.store.Transfer(context.Background(), lease, r.workers[to].OwnerID(), time.Minute)
	require.NoError(t, err)
	state, _, err := ReadRecoverySnapshot(context.Background(), r.store, id)
	require.NoError(t, err)
	if edit != nil {
		state = rewriteExport(t, state, edit)
	}
	_, err = r.workers[to].ResumeSession(state, ResumeOptions{Kind: legacy.Takeover, Lease: lease, SequenceMargin: 8192})
	return lease.ExpiresAt.Add(-time.Minute), err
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
// deadline). Every other gate is satisfied well before the deadline, and
// the adapter records when the create was authorized.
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
	// The in-memory store's clock is this host's wall clock; the worker
	// clock is monotonic. The two differ by microseconds.
	require.False(t, notBefore.Before(openBy.Add(-time.Millisecond)), "the old create's deadline, on this worker's clock, %s early", openBy.Sub(notBefore))
	clock := frozenClock(target)
	_, _, _, replaceAfter := takeoverView(target)
	clock.set(replaceAfter) // the permit expiry has passed; only the open deadline is left
	require.Eventually(t, func() bool {
		target.mu.Lock()
		defer target.mu.Unlock()
		m := target.unit.agent.v2.model
		return m.pending == 0 && target.modelPermitLocked(m.state.Generation, time.Now()) && target.modelStartedDurableLocked() && target.modelPredecessorGoneLocked()
	}, 5*time.Second, 5*time.Millisecond, "precondition: every other gate is satisfied")
	require.Greater(t, time.Until(notBefore), time.Second, "precondition: the deadline is still ahead")
	noOpen(t, rig.adapters[1], time.Until(notBefore)-100*time.Millisecond, "the old create may still be open")
	var generation uint64
	readModel(target, func(m *modelHost) { generation = m.state.Generation })
	require.Equal(t, uint64(1), generation, "no generation intent before the deadline")
	next := rig.adapters[1].next(t)
	t.Cleanup(next.session.Close)
	require.False(t, next.authorized.Before(notBefore), "authorized %s before the old create's deadline", notBefore.Sub(next.authorized))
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
// commits fail as a network partition fails them (a renewal gets no reply
// before its timeout), so it never learns that its lease is gone.
type partitionStore struct {
	*hostRecordingStore
	cut atomic.Pointer[sessionstore.OwnerID]
	all atomic.Bool // every owner's commits fail
}

var errPartitioned = errors.New("partitioned")

func (p *partitionStore) isCut(owner sessionstore.OwnerID) bool {
	cut := p.cut.Load()
	return cut != nil && *cut == owner
}

func (p *partitionStore) Renew(ctx context.Context, lease sessionstore.Lease, ttl time.Duration) (sessionstore.Lease, error) {
	if p.isCut(lease.Worker) {
		<-ctx.Done()
		return sessionstore.Lease{}, errPartitioned
	}
	return p.hostRecordingStore.Renew(ctx, lease, ttl)
}

func (p *partitionStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, c sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	if p.all.Load() || p.isCut(lease.Worker) {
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

// delayedClockStore delays each store-clock reply by delay, after the store
// read its clock.
type delayedClockStore struct {
	*hostRecordingStore
	delay atomic.Int64
}

func (d *delayedClockStore) Clock(ctx context.Context, id string) (time.Time, error) {
	now, err := d.hostRecordingStore.Clock(ctx, id)
	time.Sleep(time.Duration(d.delay.Load()))
	return now, err
}

// Every store-clock reply reaches the source 1.5 s after the store read its
// clock. The open deadline it publishes is an upper bound on the store's
// time, so the new owner still waits until the source's real deadline. The
// in-memory store's clock is the workers' own, so that deadline is the
// source's local open deadline.
func TestModelBridgeTakeoverDelayedClockReply(t *testing.T) {
	hold := make(chan struct{})
	var store *delayedClockStore
	rig := startMoveRig(t, moveRigOptions{budget: ModelBridgeConfig{OpenTimeout: 3 * time.Second},
		wrap: func(h *hostRecordingStore) sessionstore.Store {
			store = &delayedClockStore{hostRecordingStore: h}
			store.delay.Store(int64(1500 * time.Millisecond))
			return store
		},
		prepare: func(i int, a *scriptAdapter) {
			if i == 0 {
				a.hold = hold // the create is sent and its outcome never arrives
			}
		}})
	t.Cleanup(sync.OnceFunc(func() { close(hold) }))
	sent := rig.adapters[0].next(t)
	t.Cleanup(sent.session.Close)
	var openBy time.Time
	var attempt uint64
	readModel(rig.source, func(m *modelHost) { openBy, attempt = m.openBy, m.state.Attempt })
	require.Eventually(t, func() bool {
		rig.source.mu.Lock()
		defer rig.source.mu.Unlock()
		d := rig.source.unit.checkpoint.durableAgent.V2
		return d != nil && d.Model != nil && d.Model.Attempt == attempt && !d.Model.NotBefore.IsZero()
	}, 10*time.Second, 5*time.Millisecond, "precondition: a checkpoint holds the sent attempt's open deadline")
	store.delay.Store(0)

	target, _ := rig.takeover(t, 1)
	var notBefore time.Time
	readModel(target, func(m *modelHost) { notBefore = m.notBefore })
	require.False(t, notBefore.Before(openBy.Add(-time.Millisecond)), "the deadline falls %s before the source's open ends", openBy.Sub(notBefore))
	clock := frozenClock(target)
	_, _, _, replaceAfter := takeoverView(target)
	clock.set(replaceAfter)
	noOpen(t, rig.adapters[1], time.Until(openBy)-100*time.Millisecond, "the source's create may still be open")
	next := rig.adapters[1].next(t)
	t.Cleanup(next.session.Close)
	require.False(t, next.authorized.Before(openBy), "authorized %s before the source's open ended", openBy.Sub(next.authorized))
}

// stepStore offsets the store clock the workers read and, once armed, holds
// the reply of the next component commit after the commit landed, within
// the commit's timeout.
type stepStore struct {
	*clockStore
	holdNext atomic.Bool
}

func (s *stepStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, c sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	tuple, err := s.clockStore.CommitComponents(ctx, lease, c)
	if s.holdNext.CompareAndSwap(true, false) {
		time.Sleep(1900 * time.Millisecond)
	}
	return tuple, err
}

// The review's counterexample: an open fails before anything is sent, the
// store clock steps back, and the checkpoint that clears the open deadline
// lands while its reply is late. The retry's attempt has an earlier
// deadline than the last acknowledged checkpoint holds, and the store holds
// none. The retry sends nothing until a checkpoint holds its own attempt.
func TestModelBridgeRetryWaitsForItsOwnAttempt(t *testing.T) {
	var store *stepStore
	var failed atomic.Bool
	// The backoff lets the clearing checkpoint read the stepped clock first.
	rig := startMoveRig(t, moveRigOptions{budget: ModelBridgeConfig{Backoff: []time.Duration{300 * time.Millisecond}},
		wrap: func(h *hostRecordingStore) sessionstore.Store {
			store = &stepStore{clockStore: &clockStore{hostRecordingStore: h}}
			return store
		},
		prepare: func(i int, a *scriptAdapter) {
			if i != 0 {
				return
			}
			a.unsent = func() *realtime.Failure {
				if !failed.CompareAndSwap(false, true) {
					return nil
				}
				store.offset.Store(int64(-time.Minute)) // the store clock steps back
				store.holdNext.Store(true)              // the clearing commit lands; its reply is late
				return realtime.NewFailure(realtime.ReasonNetwork, "connect")
			}
		}})
	var retry modelBridgeState
	var acked *modelBridgeState
	require.Eventually(t, func() bool {
		rig.source.mu.Lock()
		defer rig.source.mu.Unlock()
		retry = rig.source.unit.agent.v2.model.state
		if d := rig.source.unit.checkpoint.durableAgent.V2; d != nil {
			acked = d.Model
		}
		return failed.Load() && retry.Attempt >= 2 && !retry.NotBefore.IsZero()
	}, 10*time.Second, time.Millisecond, "the retry is armed")
	require.NotNil(t, acked)
	require.Less(t, acked.Attempt, retry.Attempt, "precondition: the acknowledged checkpoint holds the earlier attempt")
	require.True(t, retry.NotBefore.Before(acked.NotBefore), "precondition: the retry's deadline is earlier")
	require.Eventually(t, func() bool {
		hosts := rig.store.committed()
		last := hosts[len(hosts)-1].Model
		return last != nil && last.Attempt == acked.Attempt && last.NotBefore.IsZero()
	}, time.Second, time.Millisecond, "precondition: the store holds no open deadline")
	noOpen(t, rig.adapters[0], 1200*time.Millisecond, "the retry's attempt is not durable") // renewals come each second

	next := liveModel(t, rig.adapters[0], rig.source)
	require.Equal(t, uint64(1), next.req.Scope.Generation)
	var held bool
	for _, host := range rig.store.committed() {
		held = held || (host.Model != nil && host.Model.Attempt >= retry.Attempt && !host.Model.NotBefore.IsZero())
	}
	require.True(t, held, "the store held the sent attempt's deadline")
}

// slowCommitStore makes every component commit take 150 ms.
type slowCommitStore struct{ *hostRecordingStore }

func (s slowCommitStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, c sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	time.Sleep(150 * time.Millisecond)
	return s.hostRecordingStore.CommitComponents(ctx, lease, c)
}

// Checkpoints slower than OpenTimeout: an attempt not authorized within its
// allowance is armed again with a longer one, before anything is sent, and
// the bridge activates. Arming again spends no create.
func TestModelBridgeActivatesWithSlowCheckpoints(t *testing.T) {
	rig := startMoveRig(t, moveRigOptions{workers: 1, budget: ModelBridgeConfig{OpenTimeout: 100 * time.Millisecond},
		wrap: func(h *hostRecordingStore) sessionstore.Store { return slowCommitStore{h} }})
	open := liveModel(t, rig.adapters[0], rig.source)
	require.Equal(t, uint64(1), open.req.Scope.Generation)
	var state modelBridgeState
	readModel(rig.source, func(m *modelHost) { state = m.state })
	require.Equal(t, uint64(1), state.Creates)
	require.Greater(t, state.Attempt, uint64(1), "precondition: the first attempt ran out of allowance")
}

// The rolling spend window survives a crash: three creates inside the
// window, then a takeover. The new owner counts them, so it opens no fourth
// generation inside that minute; as after a same-tenure drop past the
// budget, the bridge is unavailable.
func TestModelBridgeTakeoverKeepsSpendWindow(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{Backoff: []time.Duration{50 * time.Millisecond}})
	first := time.Now()
	open := liveModel(t, rig.adapters[0], rig.source)
	for range 2 {
		open.session.drop(realtime.NewFailure(realtime.ReasonConnectionLost, "test_drop"))
		open = liveModel(t, rig.adapters[0], rig.source)
	}
	require.Equal(t, uint64(3), open.req.Scope.Generation)
	require.Less(t, time.Since(first), 10*time.Second, "precondition: three creates in 10 s")
	require.Eventually(t, func() bool {
		rig.source.mu.Lock()
		defer rig.source.mu.Unlock()
		d := rig.source.unit.checkpoint.durableAgent.V2
		return d != nil && d.Model != nil && len(d.Model.Recent) == 3 && d.Model.NotBefore.IsZero()
	}, 5*time.Second, 5*time.Millisecond, "precondition: a checkpoint holds the three creates")

	target, _ := rig.takeover(t, 1)
	clock := frozenClock(target)
	_, _, _, replaceAfter := takeoverView(target)
	clock.set(replaceAfter)
	require.Eventually(t, func() bool {
		status, err := rig.workers[1].ModelBridgeStatus(target.id)
		return err == nil && status.Unavailable == "spend_budget"
	}, 10*time.Second, 10*time.Millisecond)
	noOpen(t, rig.adapters[1], 500*time.Millisecond, "a full window")
}

// A create in flight at a crash counts in the spend window of every later
// owner, not only the next. A's create is sent and never answered, and no
// checkpoint after it lands. B counts it at its open deadline, opens
// generation 2 and crashes too. With two creates per window, C finds the
// window full.
func TestModelBridgeChainedTakeoverKeepsAmbiguousCreate(t *testing.T) {
	hold := make(chan struct{})
	var partition *partitionStore
	rig := startMoveRig(t, moveRigOptions{workers: 3, budget: ModelBridgeConfig{CreatesPerWindow: 2, OpenTimeout: time.Second},
		wrap: func(h *hostRecordingStore) sessionstore.Store {
			partition = &partitionStore{hostRecordingStore: h}
			return partition
		},
		prepare: func(i int, a *scriptAdapter) {
			if i != 0 {
				return
			}
			a.hold = hold // the create is sent and its outcome never arrives
			a.unsent = func() *realtime.Failure {
				partition.all.Store(true) // no checkpoint after the intent lands
				return nil
			}
		}})
	t.Cleanup(sync.OnceFunc(func() { close(hold) }))
	sent := rig.adapters[0].next(t)
	t.Cleanup(sent.session.Close)
	stale := rig.workers[0].OwnerID()
	partition.cut.Store(&stale)
	partition.all.Store(false)

	b, _ := rig.takeover(t, 1)
	clock := frozenClock(b)
	_, _, _, replaceAfter := takeoverView(b)
	clock.set(replaceAfter)
	next := liveModel(t, rig.adapters[1], b)
	require.Equal(t, uint64(2), next.req.Scope.Generation)
	settled(t, b)

	c, _ := rig.takeover(t, 2)
	clock = frozenClock(c)
	_, _, _, replaceAfter = takeoverView(c)
	clock.set(replaceAfter)
	require.Eventually(t, func() bool {
		status, err := rig.workers[2].ModelBridgeStatus(c.id)
		return err == nil && status.Unavailable == "spend_budget"
	}, 10*time.Second, 10*time.Millisecond, "A's create in flight and B's fill the window")
	noOpen(t, rig.adapters[2], 500*time.Millisecond, "a full window")
}

// The review's counterexample: the source speaks, falls silent for 4 s, a
// checkpoint is taken near the end of the silence, then the source speaks
// once more (its timestamp moves on by the silence) and crashes with no
// later checkpoint. The new owner goes on from the checkpoint's caller
// timestamp clock, so its first packet is still later than the source's
// last. In "wrap" the 32-bit timestamp wraps between the two.
func TestModelBridgeTakeoverContinuesCallerTimestamps(t *testing.T) {
	const silence = 4 * time.Second
	for name, wrap := range map[string]bool{"silence": false, "wrap": true} {
		t.Run(name, func(t *testing.T) {
			var partition *partitionStore
			rig := startModelMoveRig(t, ModelBridgeConfig{}, func(h *hostRecordingStore) sessionstore.Store {
				partition = &partitionStore{hostRecordingStore: h}
				return partition
			})
			open := liveModel(t, rig.adapters[0], rig.source)
			if wrap {
				// The source's last packet falls about 300 ms below 2^32.
				start := uint32(math.MaxUint32) - rtpClockTicks(silence+300*time.Millisecond)
				readModel(rig.source, func(m *modelHost) { m.playout.ContinueClock(start, time.Now()) })
			}
			speak := func(o scriptOpen, s *session) uint32 {
				t.Helper()
				before, _, _ := sentAudio(s)
				o.sink.Audio(o.req.Scope, realtime.Packet{Payload: realtimetest.FixtureM(1, realtimetest.TOC20ms)[0]})
				require.Eventually(t, func() bool { n, _, _ := sentAudio(s); return n > before }, 5*time.Second, time.Millisecond)
				_, ts, _ := sentAudio(s)
				return ts
			}
			first := speak(open, rig.source)
			spoke := time.Now()
			time.Sleep(silence - 400*time.Millisecond)
			mark := time.Now()
			rig.source.unit.checkpoint.request()
			require.Eventually(t, func() bool {
				rig.source.mu.Lock()
				defer rig.source.mu.Unlock()
				return rig.source.unit.checkpoint.lastCheckpoint.After(mark)
			}, 5*time.Second, time.Millisecond, "a checkpoint near the end of the silence")
			stale := rig.workers[0].OwnerID()
			partition.cut.Store(&stale) // none after it
			time.Sleep(time.Until(spoke.Add(silence)))
			last := speak(open, rig.source)
			require.Greater(t, int32(last-first), int32(rtpClockTicks(silence-200*time.Millisecond)), "precondition: the last packet moved on by the silence") //nolint:gosec // wraps on purpose

			target, _ := rig.takeover(t, 1)
			clock := frozenClock(target)
			_, _, _, replaceAfter := takeoverView(target)
			clock.set(replaceAfter)
			got := speak(liveModel(t, rig.adapters[1], target), target)
			t.Logf("first=%d last=%d new owner=%d", first, last, got)
			require.Positive(t, int32(got-last), "the new owner's first timestamp follows the source's last") //nolint:gosec // wraps on purpose
			if wrap {
				require.Less(t, got, last, "precondition: the timestamp wrapped between them")
			}
		})
	}
}

// Bridge state of the earlier, unversioned format is refused on a takeover,
// before any model work.
func TestModelBridgeTakeoverRefusesOldBridgeState(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	liveModel(t, rig.adapters[0], rig.source)
	settled(t, rig.source)
	_, err := rig.takeoverEdited(t, 1, func(s *snapshot) { s.State.Agent.V2.Model.Version = 0 })
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
	noOpen(t, rig.adapters[1], 100*time.Millisecond, "a refused restore")
}

// heldRenewStore is a partitionStore that, once armed for an owner, lets
// the store commit that owner's next renewal and holds its reply until
// release is closed.
type heldRenewStore struct {
	*partitionStore
	owner   atomic.Pointer[sessionstore.OwnerID]
	entered chan time.Time
	release chan struct{}
}

func (h *heldRenewStore) Renew(ctx context.Context, lease sessionstore.Lease, ttl time.Duration) (sessionstore.Lease, error) {
	start := time.Now()
	renewed, err := h.partitionStore.Renew(ctx, lease, ttl)
	if o := h.owner.Load(); err == nil && o != nil && *o == lease.Worker && h.owner.CompareAndSwap(o, nil) {
		h.entered <- start
		<-h.release
	}
	return renewed, err
}

// A stale owner's renewal commits, and its reply arrives after the
// takeover, with the old model session still live. The permit it grants
// counts from the renewal's request start, so it ends before the new owner
// may replace the generation; counted from the reply it would not.
func TestModelBridgeTakeoverDelayedRenewalReply(t *testing.T) {
	var store *heldRenewStore
	rig := startMoveRig(t, moveRigOptions{wrap: func(h *hostRecordingStore) sessionstore.Store {
		store = &heldRenewStore{partitionStore: &partitionStore{hostRecordingStore: h}, entered: make(chan time.Time, 1), release: make(chan struct{})}
		return store
	}})
	release := sync.OnceFunc(func() { close(store.release) })
	t.Cleanup(release)
	open := liveModel(t, rig.adapters[0], rig.source)
	settled(t, rig.source)
	stale := rig.workers[0].OwnerID()
	store.owner.Store(&stale)
	var start time.Time
	select {
	case start = <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no renewal")
	}
	store.cut.Store(&stale) // the renewal committed; the owner is cut off from the store
	var before time.Time
	readModel(rig.source, func(m *modelHost) { before = m.permit.deadline })
	target, _ := rig.takeover(t, 1)
	_, _, _, replaceAfter := takeoverView(target)
	time.Sleep(time.Until(start.Add(1500 * time.Millisecond))) // inside the renewal's timeout
	release()
	var deadline time.Time
	require.Eventually(t, func() bool {
		readModel(rig.source, func(m *modelHost) { deadline = m.permit.deadline })
		return deadline.After(before)
	}, 5*time.Second, time.Millisecond, "the late reply granted a permit")
	require.False(t, deadline.After(start.Add(BridgePermitCap)), "the permit counts from the renewal's request start")
	rig.source.mu.Lock()
	permitted := rig.source.modelPermitLocked(1, replaceAfter)
	rig.source.mu.Unlock()
	require.False(t, permitted, "no permit of the stale owner is valid once the new owner may replace the generation")
	select {
	case <-open.session.Done():
		t.Fatal("precondition: the old model session is still live")
	default:
	}
	require.NotNil(t, rig.workers[0].session(rig.source.id), "precondition: the stale owner is alive")
}
