package sessionstore

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// idleCommitFixture prepares one proposal whose worker and relay slot have
// stopped with their receipts recorded, as control and the runtime leave it.
type idleCommitFixture struct {
	s      Store
	guard  ControlLease
	obs    IdleObservation
	roster RelayIdleRoster
	commit IdleCommit
}

func newIdleCommitFixture(t *testing.T, s Store) *idleCommitFixture {
	t.Helper()
	ctx := t.Context()
	control, gate := s.(ControlStore), s.(IdleStore)
	guard, err := control.ClaimControl(ctx, "retiring", 5*time.Second)
	require.NoError(t, err)
	require.NoError(t, control.PutControlRecord(ctx, guard, "worker:w", json.RawMessage(`{"name":"w"}`)))
	obs, err := gate.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	ok, err := gate.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	obs, err = gate.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	require.True(t, obs.Proposed)
	require.Equal(t, guard.Epoch, obs.Proposer)
	f := &idleCommitFixture{s: s, guard: guard, obs: obs}
	pending, confirmed := f.workerRecord(false), f.workerRecord(true)
	workers := s.(WorkerIdleStore)
	require.NoError(t, workers.SwapWorkerIdle(ctx, guard, obs, "w", nil, pending))
	require.NoError(t, workers.SwapWorkerIdle(ctx, guard, obs, "w", pending, confirmed))
	f.roster = RelayIdleRoster{
		RelayIdleProposal: RelayIdleProposal{Slot: "default", Generation: obs.Generation, Sequence: obs.Sequence},
		Members:           []string{"standby", "active"}, Forwarder: "active", Epoch: 7,
	}
	coordinator := s.(RelayIdleStore)
	require.NoError(t, coordinator.FreezeRelayIdle(ctx, guard, f.roster))
	for _, member := range f.roster.Members {
		r := RelayIdleReceipt{RelayIdleProposal: f.roster.RelayIdleProposal, Instance: member}
		if member == f.roster.Forwarder {
			r.Epoch = f.roster.Epoch
		}
		require.NoError(t, coordinator.PrepareRelayIdleStop(ctx, guard, r))
		require.NoError(t, s.(RelayIdleMember).RecordRelayIdleReceipt(ctx, r))
	}
	require.NoError(t, coordinator.CompleteRelayIdle(ctx, guard, f.roster))
	f.commit = IdleCommit{Generation: obs.Generation, Sequence: obs.Sequence, Cutoff: obs.StoreTime.Add(4 * time.Second), Forwarders: []string{"active"}}
	return f
}

func (f *idleCommitFixture) workerRecord(confirmed bool) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"target":{"generation":%q,"sequence":%d,"name":"w","instance":"wi","address":"127.0.0.1:9","death_cycle":0},"confirmed":%t}`,
		f.obs.Generation, f.obs.Sequence, confirmed))
}

func (f *idleCommitFixture) try(t *testing.T) bool {
	t.Helper()
	ok, err := f.s.(IdleCommitStore).CommitIdle(t.Context(), f.guard, f.commit)
	require.NoError(t, err)
	return ok
}

func desiredGeneration(t *testing.T, s Store) string {
	t.Helper()
	var reader interface {
		DesiredGeneration(context.Context) (string, error)
	}
	if r, ok := s.(*Redis); ok {
		reader = &RedisWakeIngress{store: r}
	} else {
		reader = s.(*Memory)
	}
	generation, err := reader.DesiredGeneration(t.Context())
	require.NoError(t, err)
	return generation
}

// A commit retires the generation and releases exactly the committing tenure.
// Its evidence survives, and the next reservation starts a new generation.
func TestIdleCommitRetiresGenerationAndReleasesTenure(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		f := newIdleCommitFixture(t, s)
		commits := s.(IdleCommitStore)
		committed, err := commits.IdleCommitted(ctx, f.obs.Generation)
		require.NoError(t, err)
		require.False(t, committed)
		require.True(t, f.try(t))
		require.Empty(t, desiredGeneration(t, s))
		// A lost reply is settled from the primary, never by repeating the commit.
		committed, err = commits.IdleCommitted(ctx, f.obs.Generation)
		require.NoError(t, err)
		require.True(t, committed)
		_, err = commits.CommitIdle(ctx, f.guard, f.commit)
		require.ErrorIs(t, err, ErrLeaseLost)
		_, err = s.(IdleStore).ObserveIdle(ctx, f.guard)
		require.ErrorIs(t, err, ErrLeaseLost)
		// A restarted controller finds no desired generation and stops.
		control := s.(ControlStore)
		restarted, err := control.ClaimControl(ctx, "restarted", time.Second)
		require.NoError(t, err)
		require.Equal(t, f.guard.Epoch+1, restarted.Epoch, "epoch history survives release")
		_, err = s.(IdleStore).ObserveIdle(ctx, restarted)
		require.ErrorIs(t, err, ErrIdleCommitted)
		require.NoError(t, control.ReleaseControl(ctx, restarted))
		require.Empty(t, desiredGeneration(t, s))
		state, err := commits.RelayIdleState(ctx)
		require.NoError(t, err)
		require.True(t, state.Slots["default"].Released)
		require.Equal(t, "active", state.Slots["default"].Forwarder())
		fences, err := s.(RelayRetirementStore).RelayRetirements(ctx)
		require.NoError(t, err)
		require.Len(t, fences, 1, "stop fences remain for the next generation's relaunch")
		fenced, err := s.(RetirementReadiness).DispatchFenced(ctx)
		require.NoError(t, err)
		require.True(t, fenced)

		res, err := s.(WakeStore).ReserveWake(ctx, WakeRequest{ID: "create:next"}, 10*time.Second)
		require.NoError(t, err)
		require.NotEqual(t, f.obs.Generation, res.Generation)
		require.Equal(t, res.Generation, desiredGeneration(t, s))
		next, err := control.ClaimControl(ctx, "successor", time.Second)
		require.NoError(t, err)
		obs, err := s.(IdleStore).ObserveIdle(ctx, next)
		require.NoError(t, err)
		require.Equal(t, res.Generation, obs.Generation)
		require.False(t, obs.Proposed)
		require.Greater(t, obs.Sequence, f.obs.Sequence)
		records, err := control.ControlRecords(ctx, next)
		require.NoError(t, err)
		require.JSONEq(t, string(f.workerRecord(true)), string(records["idle-worker:w"]))

		// T2: a clear from the retired generation cannot consume the fences.
		stale := f.obs
		stale.Proposed = false
		require.ErrorIs(t, s.(WorkerIdleStore).SwapWorkerIdle(ctx, next, stale, "w", f.workerRecord(true), nil), ErrWakeConflict)
		require.ErrorIs(t, s.(RelayRejoin).RecordRelayRejoin(ctx, "default", f.obs.Generation, "active", "fresh-active"), ErrWakeConflict)
		fences, err = s.(RelayRetirementStore).RelayRetirements(ctx)
		require.NoError(t, err)
		require.Empty(t, fences[0].Rejoined, "a start under the retired generation records no evidence")
		for _, id := range []string{"active", "standby"} {
			require.NoError(t, s.(RelayRejoin).RecordRelayRejoin(ctx, "default", res.Generation, id, "fresh-"+id))
		}
		fences, err = s.(RelayRetirementStore).RelayRetirements(ctx)
		require.NoError(t, err)
		require.True(t, fences[0].Relaunched())
		require.ErrorIs(t, s.(RelayRetirementStore).ClearRelayRetirement(ctx, next, stale, fences[0]), ErrWakeConflict)
		require.NoError(t, s.(WorkerIdleStore).SwapWorkerIdle(ctx, next, obs, "w", f.workerRecord(true), nil))
		require.NoError(t, s.(RelayRetirementStore).ClearRelayRetirement(ctx, next, obs, fences[0]))
		fenced, err = s.(RetirementReadiness).DispatchFenced(ctx)
		require.NoError(t, err)
		require.False(t, fenced)
	})
}

// The commit retires only the generation and the tenure. Ended markers, epoch
// history, usage facts and export progress stay byte-identical.
func TestIdleCommitKeepsHistory(t *testing.T) {
	r := testRedis(t)
	ctx := t.Context()
	const id = "finished"
	kept := append(r.keys(id), r.usageKey(), r.createRecordsKey())
	for _, key := range kept {
		require.NoError(t, r.client.HSet(ctx, key, "kept", key).Err())
	}
	f := newIdleCommitFixture(t, r)
	before := make([]string, len(kept))
	for i, key := range kept {
		var err error
		before[i], err = r.client.Dump(ctx, key).Result()
		require.NoError(t, err)
	}
	ingress := &RedisWakeIngress{store: r}
	generation, idle, err := ingress.WakeState(ctx)
	require.NoError(t, err)
	require.Equal(t, f.obs.Generation, generation)
	require.False(t, idle, "a proposal is not a stop")
	require.True(t, f.try(t))
	generation, idle, err = ingress.WakeState(ctx)
	require.NoError(t, err)
	require.Empty(t, generation)
	require.True(t, idle)
	require.NoError(t, r.client.HSet(ctx, r.controlKey()+":wake", "proposed", "1").Err())
	_, idle, err = ingress.WakeState(ctx)
	require.NoError(t, err)
	require.False(t, idle, "an interrupted commit is not a stop")
	for i, key := range kept {
		after, err := r.client.Dump(ctx, key).Result()
		require.NoError(t, err)
		require.Equal(t, before[i], after, key)
	}
}

// Each missing piece of evidence refuses the commit without effect, and the
// same proposal commits once the evidence is restored.
func TestIdleCommitRequiresEveryCondition(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(*testing.T, *idleCommitFixture) func()
	}{
		{"stale-generation", func(t *testing.T, f *idleCommitFixture) func() {
			good := f.commit
			f.commit.Generation += "x"
			return func() { f.commit = good }
		}},
		{"stale-sequence", func(t *testing.T, f *idleCommitFixture) func() {
			good := f.commit
			f.commit.Sequence++
			return func() { f.commit = good }
		}},
		{"cutoff-passed", func(t *testing.T, f *idleCommitFixture) func() {
			good := f.commit
			f.commit.Cutoff = f.obs.StoreTime
			return func() { f.commit = good }
		}},
		{"unconfirmed-worker", func(t *testing.T, f *idleCommitFixture) func() {
			swap := func(from, to json.RawMessage) {
				require.NoError(t, f.s.(WorkerIdleStore).SwapWorkerIdle(t.Context(), f.guard, f.obs, "w", from, to))
			}
			swap(f.workerRecord(true), f.workerRecord(false))
			return func() { swap(f.workerRecord(false), f.workerRecord(true)) }
		}},
		{"fenced-unregistered-worker", func(t *testing.T, f *idleCommitFixture) func() {
			// The stop target outlives its registration; the fence alone
			// still requires the confirmed stop.
			swap := func(from, to json.RawMessage) {
				require.NoError(t, f.s.(WorkerIdleStore).SwapWorkerIdle(t.Context(), f.guard, f.obs, "w", from, to))
			}
			swap(f.workerRecord(true), f.workerRecord(false))
			require.NoError(t, f.s.(ControlStore).PutControlRecord(t.Context(), f.guard, "worker:w", nil))
			return func() { swap(f.workerRecord(false), f.workerRecord(true)) }
		}},
		{"relay-relaunch-evidence", func(t *testing.T, f *idleCommitFixture) func() {
			// Rejoin evidence means a stopped member runs again. The store
			// records it only while no proposal is open, so place it directly.
			setRelayRejoin(t, f.s, true)
			return func() { setRelayRejoin(t, f.s, false) }
		}},
		{"unretired-worker", func(t *testing.T, f *idleCommitFixture) func() {
			control := f.s.(ControlStore)
			require.NoError(t, control.PutControlRecord(t.Context(), f.guard, "worker:late", json.RawMessage(`{"name":"late"}`)))
			return func() { require.NoError(t, control.PutControlRecord(t.Context(), f.guard, "worker:late", nil)) }
		}},
		{"unknown-forwarder", func(t *testing.T, f *idleCommitFixture) func() {
			good := f.commit
			f.commit.Forwarders = []string{"active", "elsewhere"}
			return func() { f.commit = good }
		}},
		{"observer-as-forwarder", func(t *testing.T, f *idleCommitFixture) func() {
			good := f.commit
			f.commit.Forwarders = []string{"standby"}
			return func() { f.commit = good }
		}},
		{"unreleased-slot", func(t *testing.T, f *idleCommitFixture) func() {
			roster := f.roster
			roster.Slot, roster.Members, roster.Forwarder = "second", []string{"second-active"}, "second-active"
			require.NoError(t, f.s.(RelayIdleStore).FreezeRelayIdle(t.Context(), f.guard, roster))
			return func() {
				r := RelayIdleReceipt{RelayIdleProposal: roster.RelayIdleProposal, Instance: "second-active", Epoch: roster.Epoch}
				require.NoError(t, f.s.(RelayIdleMember).RecordRelayIdleReceipt(t.Context(), r))
				require.NoError(t, f.s.(RelayIdleStore).CompleteRelayIdle(t.Context(), f.guard, roster))
			}
		}},
		{"live-membership", func(t *testing.T, f *idleCommitFixture) func() {
			// Dispatch is fenced, so place a lingering member directly.
			setLiveMember(t, f.s, "lingering", true)
			return func() { setLiveMember(t, f.s, "lingering", false) }
		}},
		{"unfinished-cleanup", func(t *testing.T, f *idleCommitFixture) func() {
			journal := f.s.(CleanupJournal)
			require.NoError(t, journal.PutCleanupRecord(t.Context(), f.guard, "cleanup:observed:2:ended", json.RawMessage(`{}`)))
			return func() {
				require.NoError(t, journal.PutCleanupRecord(t.Context(), f.guard, "cleanup:observed:2:ended", nil))
			}
		}},
		{"pending-wake", func(t *testing.T, f *idleCommitFixture) func() {
			_, err := f.s.(WakeStore).ReserveWake(t.Context(), WakeRequest{ID: "create:racing"}, 10*time.Second)
			require.NoError(t, err)
			return nil
		}},
		{"settled-reservation", func(t *testing.T, f *idleCommitFixture) func() {
			// The request is gone again, but the mutation sequence moved.
			wakes := f.s.(WakeStore)
			res, err := wakes.ReserveWake(t.Context(), WakeRequest{ID: "create:racing"}, 10*time.Second)
			require.NoError(t, err)
			require.NoError(t, wakes.SettleWake(t.Context(), f.guard, res))
			return nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forComponentStores(t, func(t *testing.T, s Store) {
				f := newIdleCommitFixture(t, s)
				restore := tc.break_(t, f)
				require.False(t, f.try(t))
				require.Equal(t, f.obs.Generation, desiredGeneration(t, s))
				committed, err := s.(IdleCommitStore).IdleCommitted(t.Context(), f.obs.Generation)
				require.NoError(t, err)
				require.False(t, committed)
				// The tenure still holds control after a refusal.
				_, err = s.(IdleStore).ObserveIdle(t.Context(), f.guard)
				require.NoError(t, err)
				if restore != nil {
					restore()
					require.True(t, f.try(t))
				}
			})
		})
	}
}

// Only the tenure that proposed, or adopted, the proposal can commit it. A
// successor that disabled idle never adopts, so the old proposal cannot stop it.
func TestIdleCommitRequiresProposingTenure(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		f := newIdleCommitFixture(t, s)
		control := s.(ControlStore)
		stale := f.guard
		stale.Epoch++
		_, err := s.(IdleCommitStore).CommitIdle(ctx, stale, f.commit)
		require.ErrorIs(t, err, ErrLeaseLost)
		require.NoError(t, control.ReleaseControl(ctx, f.guard))
		_, err = s.(IdleCommitStore).CommitIdle(ctx, f.guard, f.commit)
		require.ErrorIs(t, err, ErrLeaseLost)
		successor, err := control.ClaimControl(ctx, "successor", 5*time.Second)
		require.NoError(t, err)
		f.guard = successor
		inherited, err := s.(IdleStore).ObserveIdle(ctx, successor)
		require.NoError(t, err)
		require.True(t, inherited.Proposed)
		require.Equal(t, successor.Epoch-1, inherited.Proposer)
		require.False(t, f.try(t), "an inherited proposal needs adoption")
		ok, err := s.(IdleStore).ProposeIdle(ctx, successor, inherited, inherited.StoreTime.Add(time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		adopted, err := s.(IdleStore).ObserveIdle(ctx, successor)
		require.NoError(t, err)
		require.Equal(t, successor.Epoch, adopted.Proposer)
		require.Equal(t, inherited.Sequence, adopted.Sequence)
		f.commit.Cutoff = adopted.StoreTime.Add(4 * time.Second)
		require.True(t, f.try(t))
	})
}

func setLiveMember(t *testing.T, s Store, id string, present bool) {
	t.Helper()
	switch store := s.(type) {
	case *Memory:
		store.mu.Lock()
		defer store.mu.Unlock()
		if !present {
			delete(store.liveMembers, id)
			return
		}
		if store.liveMembers == nil {
			store.liveMembers = make(map[string]string)
		}
		store.liveMembers[id] = "w"
	case *Redis:
		if present {
			require.NoError(t, store.client.HSet(t.Context(), store.liveKey(), id, "w").Err())
		} else {
			require.NoError(t, store.client.HDel(t.Context(), store.liveKey(), id).Err())
		}
	default:
		t.Fatalf("no live membership fixture for %T", s)
	}
}

func setRelayRejoin(t *testing.T, s Store, present bool) {
	t.Helper()
	switch store := s.(type) {
	case *Memory:
		store.mu.Lock()
		defer store.mu.Unlock()
		store.relayRejoins = nil
		if present {
			store.relayRejoins = map[string]map[string]string{"default": {"active": "fresh-active"}}
		}
	case *Redis:
		if present {
			require.NoError(t, store.client.HSet(t.Context(), store.retirementKey(), "relay-rejoin:default", `{"active":"fresh-active"}`).Err())
		} else {
			require.NoError(t, store.client.HDel(t.Context(), store.retirementKey(), "relay-rejoin:default").Err())
		}
	default:
		t.Fatalf("no relay rejoin fixture for %T", s)
	}
}
