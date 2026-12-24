package controlplane

import (
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// regainControl ends the plane's control tenure and claims the next one, as
// another control may have held the lease in between. Work stays paused until
// the rebuild.
func regainControl(t *testing.T, p *Plane) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, p.ReleaseControl(ctx))
	lease, err := p.restart.store.ClaimControl(ctx, randomToken(), 30*time.Second)
	require.NoError(t, err)
	p.restart.guard.Store(&controlGuard{lease: lease, deadline: time.Now().Add(25 * time.Second)})
}

func rebuildControl(t *testing.T, p *Plane) {
	t.Helper()
	p.SetRelayReady(true)
	require.NoError(t, p.rebuild(t.Context(), nil))
	p.restart.ready.Store(true)
}

// Each kind of decision from an earlier tenure, alone. The worker still runs
// the call and reports again after the new tenure is ready.
func TestNewTenureDropsEarlierDecisions(t *testing.T) {
	for _, test := range []struct {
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
	} {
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
				regainControl(t, p)
				if w.observation.dead {
					require.NotErrorIs(t, p.Heartbeat(a.addr), mediaworker.ErrRejoinRequired, "a control that is not ready must not ask a worker to drop its sessions")
					reply, _ := p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: a.addr})
					require.Empty(t, reply.Token, "nor over HTTP")
				}
				rebuildControl(t, p)

				require.False(t, w.observation.detect(time.Now(), p.config.DeadAfter).recover, "the worker's silence must be measured again")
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
// The rebuild must not wait for it.
func TestNewTenureDoesNotWaitForRunningOperation(t *testing.T) {
	p, _, _, _ := setup(t)
	authorizeLongControl(t, p)
	rebuildControl(t, p)
	id, _, err := p.Create(t.Context(), "offer", "a")
	require.NoError(t, err)
	c, err := p.lookup(id)
	require.NoError(t, err)
	regainControl(t, p)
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

// A release that committed before the lease was lost stays a loss: the new
// tenure counts it once and finishes its cleanup.
func TestNewTenureKeepsCommittedLoss(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, id := deferLoss(t, store, true)
		p.restart.tenure = p.restart.guard.Load().lease.Epoch
		regainControl(t, p)
		rebuildControl(t, p)
		requireSettled(t, p, id, 1)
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
	regainControl(t, p)
	rebuildControl(t, p)
	require.False(t, w.observation.knowledge().eligible, "a worker that was not heard yet gets no calls")
	started := w.observation.lastHeartbeat
	require.False(t, w.observation.detect(started.Add(p.config.DeadAfter-time.Millisecond), p.config.DeadAfter).recover)
	require.True(t, w.observation.detect(started.Add(p.config.DeadAfter), p.config.DeadAfter).newDeath)
	w.observation.recoveryFinished(true)
	rebuildControl(t, p)
	require.ErrorIs(t, p.Heartbeat(a.addr), mediaworker.ErrRejoinRequired)
}
