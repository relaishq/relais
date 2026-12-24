package controlplane

import (
	"context"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// regainControl ends the plane's control tenure and claims the next one. If
// others, another control held the lease in between. Work stays paused until
// the rebuild.
func regainControl(t *testing.T, p *Plane, others bool) {
	t.Helper()
	ctx := t.Context()
	last := p.controlEpoch()
	require.NoError(t, p.ReleaseControl(ctx))
	if others {
		other, err := p.restart.store.ClaimControl(ctx, "other", 30*time.Second)
		require.NoError(t, err)
		require.NoError(t, p.restart.store.ReleaseControl(ctx, other))
	}
	lease, err := p.restart.store.ClaimControl(ctx, "again", 30*time.Second)
	require.NoError(t, err)
	repeated, err := p.restart.store.ClaimControl(ctx, "again", 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, lease.Epoch, repeated.Epoch, "a claim whose reply was lost must not look like another control")
	p.restart.claimed(last, lease.Epoch)
	require.Equal(t, others, p.restart.superseded.Load() != 0)
	p.restart.guard.Store(&controlGuard{lease: lease, deadline: time.Now().Add(25 * time.Second)})
}

func rebuildControl(t *testing.T, p *Plane) {
	t.Helper()
	p.SetRelayReady(true)
	require.NoError(t, p.rebuild(t.Context(), nil))
	p.restart.ready.Store(true)
}

// earlierDecisions lists each kind of state that a control can carry into its
// next tenure, alone.
var earlierDecisions = []struct {
	name   string
	decide func(*testing.T, *Plane, *call, *registration, sessionstore.Lease)
}{
	{"stale heartbeat", func(_ *testing.T, p *Plane, _ *call, w *registration, _ sessionstore.Lease) {
		w.observation.lastHeartbeat = time.Now().Add(-time.Hour)
	}},
	{"worker dead", func(t *testing.T, _ *Plane, _ *call, w *registration, _ sessionstore.Lease) {
		expireObservedWorker(t, w)
	}},
	{"worker dead and recovered", func(t *testing.T, _ *Plane, _ *call, w *registration, _ sessionstore.Lease) {
		expireObservedWorker(t, w)
		w.observation.recoveryFinished(true)
	}},
	{"expired recovery", func(t *testing.T, p *Plane, c *call, w *registration, lease sessionstore.Lease) {
		expireObservedWorker(t, w)
		past := time.Now().Add(-time.Hour)
		p.recovery.pending[w] = map[string]*moveTransfer{c.id: {call: c, lease: lease, routed: w.addr, routedLease: lease,
			unrequested: true, deathCycle: w.observation.deathCycle, attemptLimit: maxResumeAttempts, firstDetection: past, targetDeadline: past}}
	}},
	{"uncommitted loss", func(t *testing.T, p *Plane, c *call, w *registration, lease sessionstore.Lease) {
		c.retiringMembership = true
		p.lose(c, lease, false)
		c.deferredLoss = &deferredLoss{source: w, report: MoveResult{Kind: "takeover", ID: c.id}, cause: ErrNoTarget}
	}},
}

// The worker still runs the call that another control confirmed, and reports
// again after the new tenure is ready.
func TestNewTenureDropsEarlierDecisions(t *testing.T) {
	for _, test := range earlierDecisions {
		t.Run(test.name, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				p, a, b, _ := setup(t)
				p.store, a.store, b.store = store, store, store
				authorizeLongControl(t, p)
				rebuildControl(t, p)
				b.resumeError = true
				id, _, err := p.Create(ctx, "offer", "a")
				require.NoError(t, err)
				lease, err := store.Get(ctx, id)
				require.NoError(t, err)
				c, err := p.lookup(id)
				require.NoError(t, err)
				w := p.workers["a"]
				require.NoError(t, p.beginIntent(ctx, c, "takeover", lease))
				test.decide(t, p, c, w, lease)

				// The other control confirmed the call and cleared the intent.
				require.NoError(t, p.restart.store.DeleteControlIntent(ctx, id, c.intent.Token))
				regained := time.Now()
				regainControl(t, p, true)
				if w.observation.dead {
					require.NotErrorIs(t, p.Heartbeat(a.addr), mediaworker.ErrRejoinRequired, "a control must not ask a worker to drop sessions that another control placed")
					reply, _ := p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: a.addr})
					require.Empty(t, reply.Token, "nor over HTTP")
				}
				rebuildControl(t, p)

				require.False(t, w.observation.dead)
				require.False(t, w.observation.lastHeartbeat.Before(regained), "the worker's silence must be measured again")
				require.NoError(t, p.Heartbeat(a.addr), "the worker must not have to drop its sessions")
				p.retryPlannedMoves(ctx, w, time.Now())
				c.cleanupAfter = time.Time{}
				p.reconcileOwnership(ctx)
				current, err := store.Get(ctx, id)
				require.NoError(t, err, "a decision from the earlier tenure ended the call")
				require.True(t, sameTenure(lease, current))
				require.Zero(t, p.lostCount)
				require.Empty(t, p.recovery.pending)
				require.False(t, c.cleanupPending)
				require.Nil(t, c.deferredLoss, "the next death of the worker would commit the old loss")
				require.False(t, c.retiringMembership)

				// The next operation must journal a new intent.
				require.NoError(t, p.beginIntent(ctx, c, "move", current))
				intents, err := p.restart.store.ControlIntents(ctx)
				require.NoError(t, err)
				require.Len(t, intents, 1)
			})
		})
	}
}

// An operation that started under the earlier tenure can still hold its call.
// The rebuild must not wait for it. (It does wait, as before, for a call whose
// intent is still stored.)
func TestNewTenureDoesNotWaitForRunningOperation(t *testing.T) {
	p, _, _, _ := setup(t)
	authorizeLongControl(t, p)
	rebuildControl(t, p)
	id, _, err := p.Create(t.Context(), "offer", "a")
	require.NoError(t, err)
	c, err := p.lookup(id)
	require.NoError(t, err)
	regainControl(t, p, true)
	c.mu.Lock()
	defer c.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- p.rebuild(t.Context(), nil) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the rebuild waits for a running operation")
	}
}

// If nobody else held the lease, a new tenure keeps everything. A worker that
// died during a store outage must be recovered at once: its snapshot ages.
func TestOwnNewTenureKeepsEarlierDecisions(t *testing.T) {
	for _, test := range earlierDecisions {
		t.Run(test.name, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				p, a, b, _ := setup(t)
				p.store, a.store, b.store = store, store, store
				authorizeLongControl(t, p)
				rebuildControl(t, p)
				id, _, err := p.Create(ctx, "offer", "a")
				require.NoError(t, err)
				lease, err := store.Get(ctx, id)
				require.NoError(t, err)
				c, err := p.lookup(id)
				require.NoError(t, err)
				w := p.workers["a"]
				test.decide(t, p, c, w, lease)
				observed, loss, transfer := w.observation, c.deferredLoss, p.recovery.pending[w][id]

				regainControl(t, p, false)
				rebuildControl(t, p)
				require.Equal(t, observed, w.observation)
				require.Same(t, loss, c.deferredLoss)
				require.Same(t, transfer, p.recovery.pending[w][id])
				switch test.name {
				case "stale heartbeat":
					require.True(t, w.observation.detect(time.Now(), p.config.DeadAfter).newDeath)
				case "worker dead and recovered":
					require.ErrorIs(t, p.Heartbeat(a.addr), mediaworker.ErrRejoinRequired)
				}
			})
		})
	}
}

// The same decision through the real lease keeper: the store fails until the
// lease ended, and another control holds it meanwhile or not.
func TestLeaseKeeperNoticesOtherControl(t *testing.T) {
	for _, others := range []bool{false, true} {
		t.Run(map[bool]string{false: "alone", true: "another control"}[others], func(t *testing.T) {
			store := &interruptedControlRenewal{Memory: sessionstore.NewMemory(), failures: make(chan struct{}, 1)}
			p, _, _ := managedLeasePlane(t, store)
			death := func() (uint64, bool) {
				p.mu.Lock()
				defer p.mu.Unlock()
				o := p.workers["a"].observation
				return o.deathCycle, o.dead && o.recovered
			}
			settled := func() bool { _, done := death(); return done }
			require.Eventually(t, settled, 5*time.Second, 5*time.Millisecond, "the worker never reports")
			epoch := p.controlEpoch()
			store.fail.Store(true)
			var other sessionstore.ControlLease
			require.Eventually(t, func() bool {
				var err error
				if !others {
					_, err = store.ControlRecords(t.Context(), sessionstore.ControlLease{Holder: p.restart.guard.Load().lease.Holder, Epoch: epoch})
					return err != nil
				}
				other, err = store.ClaimControl(t.Context(), "other", 30*time.Second)
				return err == nil
			}, 5*time.Second, 5*time.Millisecond, "the lease must end")
			store.fail.Store(false)
			if others {
				require.Eventually(t, func() bool { return p.restart.superseded.Load() == leaseHeldElsewhere }, 5*time.Second, 5*time.Millisecond)
				require.ErrorIs(t, p.Heartbeat(p.workers["a"].addr), ErrNotReady)
				require.NoError(t, store.ReleaseControl(t.Context(), other))
			}
			require.Eventually(t, func() bool { return p.controlEpoch() > epoch && p.mutationReady() }, 5*time.Second, 5*time.Millisecond)
			if !others {
				require.Equal(t, epoch+1, p.controlEpoch())
				cycle, done := death()
				require.True(t, done)
				require.EqualValues(t, 1, cycle, "the death must stay decided")
				return
			}
			require.Eventually(t, func() bool { cycle, _ := death(); return cycle == 2 }, 5*time.Second, 5*time.Millisecond, "the death must be decided again")
		})
	}
}

// A release that committed before the lease was lost stays a loss, also if a
// takeover is pending and the worker is alive again. The new tenure counts it
// once and finishes its cleanup.
func TestNewTenureKeepsCommittedLoss(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "move", true: "pending takeover"}[pending], func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, id := deferLoss(t, store, true)
				c, err := p.lookup(id)
				require.NoError(t, err)
				w := p.workers["a"]
				if pending {
					expireObservedWorker(t, w)
					p.recovery.pending[w] = map[string]*moveTransfer{id: {call: c, lease: c.lossLease, routed: w.addr, routedLease: c.lossLease, unrequested: true, deathCycle: w.observation.deathCycle}}
				}
				regainControl(t, p, true)
				rebuildControl(t, p)
				require.NoError(t, p.Heartbeat(w.addr))
				requireSettled(t, p, id, 1)
				require.Empty(t, p.recovery.pending)
			})
		})
	}
}

// A control that starts waits for the lease of its predecessor. It has decided
// nothing yet, so its first tenure has nothing to drop.
func TestFirstTenureIsNotSuperseded(t *testing.T) {
	var s restartState
	s.superseded.Store(leaseHeldElsewhere)
	s.claimed(0, 7)
	require.Zero(t, s.superseded.Load())
}

type memoryMemberHook struct {
	*sessionstore.Memory
	after func()
}

func (s *memoryMemberHook) HasLiveTenure(ctx context.Context, guard sessionstore.ControlLease, lease sessionstore.Lease) (bool, error) {
	member, err := s.Memory.HasLiveTenure(ctx, guard, lease)
	s.after()
	return member, err
}

type redisMemberHook struct {
	*sessionstore.Redis
	after func()
}

func (s *redisMemberHook) HasLiveTenure(ctx context.Context, guard sessionstore.ControlLease, lease sessionstore.Lease) (bool, error) {
	member, err := s.Redis.HasLiveTenure(ctx, guard, lease)
	s.after()
	return member, err
}

// A recovery that started under an earlier tenure can still run when the next
// one is claimed. It must not release the call under the new lease, whether or
// not another control is known to have acted.
func TestLossIsBoundToItsTenure(t *testing.T) {
	for _, point := range []string{"before the transfer", "during the member check"} {
		t.Run(point, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				p, a, b, _ := setup(t)
				reached := false
				at := func(name string) func() {
					return func() {
						if name == point && !reached {
							reached = true
							regainControl(t, p, false)
						}
					}
				}
				p.recovery.beforeTransfer = at("before the transfer")
				switch s := store.(type) {
				case *sessionstore.Memory:
					p.store = &memoryMemberHook{s, at("during the member check")}
				case *sessionstore.Redis:
					p.store = &redisMemberHook{s, at("during the member check")}
				}
				a.store, b.store = store, store
				authorizeLongControl(t, p)
				id, _, err := p.Create(ctx, "offer", "a")
				require.NoError(t, err)
				lease, err := store.Get(ctx, id)
				require.NoError(t, err)
				expireObservedWorker(t, p.workers["a"])
				// The call has no snapshot, so the takeover decides that it is lost.
				require.Nil(t, p.recovery.recover(ctx, p.workers["a"], lease, time.Now()))
				require.True(t, reached)
				_, err = store.Get(ctx, id)
				require.NoError(t, err, "an earlier tenure released the call under the new lease")
				require.Zero(t, p.lostCount)
				c, err := p.lookup(id)
				require.NoError(t, err)
				require.NotNil(t, c.deferredLoss, "the recovery must have decided the loss")
			})
		})
	}
}

// The detector of the earlier tenure still runs for a moment after the next
// claim. Until the rebuild, it must not release what another control kept.
func TestDeferredLossWaitsForRebuildAfterOtherControl(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, id := deferLoss(t, store, false)
		c, err := p.lookup(id)
		require.NoError(t, err)
		regainControl(t, p, true)
		c.cleanupAfter = time.Time{}
		p.reconcileOwnership(t.Context())
		_, err = store.Get(t.Context(), id)
		require.NoError(t, err, "a loss from before the other control's tenure released the call")
		require.Zero(t, p.lostCount)
	})
}

// A worker that is really gone is detected again after the usual silence, and
// a second rebuild in the same tenure keeps that decision.
func TestNewTenureDetectsGoneWorker(t *testing.T) {
	p, a, _, _ := setup(t)
	authorizeLongControl(t, p)
	rebuildControl(t, p)
	w := p.workers["a"]
	expireObservedWorker(t, w)
	regainControl(t, p, true)
	rebuildControl(t, p)
	require.False(t, w.observation.knowledge().eligible, "a worker that was not heard yet gets no calls")
	started := w.observation.lastHeartbeat
	require.False(t, w.observation.detect(started.Add(p.config.DeadAfter-time.Millisecond), p.config.DeadAfter).recover)
	require.True(t, w.observation.detect(started.Add(p.config.DeadAfter), p.config.DeadAfter).newDeath)
	w.observation.recoveryFinished(true)
	rebuildControl(t, p)
	require.ErrorIs(t, p.Heartbeat(a.addr), mediaworker.ErrRejoinRequired)
}
