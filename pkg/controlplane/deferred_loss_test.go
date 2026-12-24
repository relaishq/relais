package controlplane

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

var errLostReply = &sessionstore.TransientError{Op: "release", Err: errors.New("reply lost")}

// releaseFault records the deadline of each release. When armed, it fails the
// next one, before or after it committed.
type releaseFault struct {
	armed, committed bool
	deadline         time.Time
}

func (f *releaseFault) release(ctx context.Context, run func() error) error {
	f.deadline, _ = ctx.Deadline()
	if !f.armed {
		return run()
	}
	f.armed = false
	if f.committed {
		if err := run(); err != nil {
			return err
		}
	}
	return errLostReply
}

type memoryReleaseFault struct {
	*sessionstore.Memory
	*releaseFault
}

func (s memoryReleaseFault) Release(ctx context.Context, lease sessionstore.Lease) error {
	return s.release(ctx, func() error { return s.Memory.Release(ctx, lease) })
}

type redisReleaseFault struct {
	*sessionstore.Redis
	*releaseFault
}

func (s redisReleaseFault) Release(ctx context.Context, lease sessionstore.Lease) error {
	return s.release(ctx, func() error { return s.Redis.Release(ctx, lease) })
}

func (f *releaseFault) wrap(store sessionstore.Store) sessionstore.Store {
	if s, ok := store.(*sessionstore.Redis); ok {
		return redisReleaseFault{s, f}
	}
	return memoryReleaseFault{store.(*sessionstore.Memory), f}
}

// deferLoss fails a move and its rollback, and the reply to the release that
// ends the call. Control keeps the loss to retry it, with no pending transfer.
func deferLoss(t *testing.T, store sessionstore.Store, committed bool) (*Plane, string) {
	t.Helper()
	p, a, b, _ := setup(t)
	fault := &releaseFault{armed: true, committed: committed}
	p.store, a.store, b.store = fault.wrap(store), store, store
	authorizeLongControl(t, p)
	id, _, err := p.Create(t.Context(), "offer", "a")
	require.NoError(t, err)
	a.resumeError, b.resumeError = true, true
	_, err = p.Move(t.Context(), id, "b")
	require.ErrorIs(t, err, sessionstore.ErrTransient)
	require.False(t, fault.armed, "the loss must have tried its release")
	c, err := p.lookup(id)
	require.NoError(t, err)
	require.NotNil(t, c.deferredLoss)
	require.Zero(t, p.lostCount)
	return p, id
}

// requireSettled reconciles without the retry delay. More rounds than the
// cleanup needs show that it settles, and that the loss is counted once.
func requireSettled(t *testing.T, p *Plane, id string, losses uint64) {
	t.Helper()
	ctx := t.Context()
	p.mu.Lock()
	c := p.calls[id]
	p.mu.Unlock()
	for range 5 {
		if c != nil {
			c.cleanupAfter = time.Time{}
		}
		p.reconcileOwnership(ctx)
	}
	require.EqualValues(t, losses, p.lostCount)
	_, err := p.lookup(id)
	require.ErrorIs(t, err, ErrUnknownCall, "the call must leave the registry")
	intents, err := p.restart.store.ControlIntents(ctx)
	require.NoError(t, err)
	require.Empty(t, intents, "the operation intent must be cleared")
	guard := p.restart.guard.Load().lease
	members, err := p.store.(sessionstore.MembershipJournal).LiveTenures(ctx, guard)
	require.NoError(t, err)
	require.Empty(t, members, "the live membership must be retired")
	require.Empty(t, p.restart.cleanups, "the tenure cleanup must finish")
}

// The release committed but its reply was lost. A status read sees the ended
// session before the loss is retried. The loss must still finish, once.
func TestStatusKeepsDeferredLoss(t *testing.T) {
	for _, status := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry first", true: "status first"}[status], func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, id := deferLoss(t, store, true)
				if status {
					got, err := p.Status(t.Context())
					require.NoError(t, err)
					require.Empty(t, got.Calls)
				}
				requireSettled(t, p, id, 1)
			})
		})
	}
}

// The relay is lost while the first loss still waits for its retry. The relay
// loss ends the call and is the one that counts.
func TestRelayLossReplacesDeferredLoss(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, id := deferLoss(t, store, false)
		c, err := p.lookup(id)
		require.NoError(t, err)
		c.mu.Lock()
		ended := p.endRelayFailure(c, c.lossLease, "relay_lost")
		c.mu.Unlock()
		require.True(t, ended)
		requireSettled(t, p, id, 1)
		require.EqualValues(t, 1, p.lossesByCause["relay_lost"])
	})
}

// pendRelayLoss fails the reply to the release that ends a call whose relay is
// lost. No other loss is deferred.
func pendRelayLoss(t *testing.T, store sessionstore.Store, committed bool) (*Plane, string) {
	t.Helper()
	p, a, _, _ := setup(t)
	fault := &releaseFault{armed: true, committed: committed}
	p.store, a.store = fault.wrap(store), store
	authorizeLongControl(t, p)
	id, _, err := p.Create(t.Context(), "offer", "a")
	require.NoError(t, err)
	c, err := p.lookup(id)
	require.NoError(t, err)
	p.workers["a"].worker = &failedEndWorker{fakeWorker: a, err: mediaworker.ErrUnknownSession}
	c.stateMu.Lock()
	lease := c.lease
	c.stateMu.Unlock()
	c.mu.Lock()
	ended := p.endRelayFailure(c, lease, "relay_lost")
	c.mu.Unlock()
	require.False(t, ended, "the lost reply must leave the relay loss pending")
	require.Zero(t, p.lostCount)
	return p, id
}

// The release committed but its reply was lost, and a status read sees the
// ended session first.
func TestStatusKeepsPendingRelayLoss(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, id := pendRelayLoss(t, store, true)
		_, err := p.Status(t.Context())
		require.NoError(t, err)
		requireSettled(t, p, id, 1)
		require.EqualValues(t, 1, p.lossesByCause["relay_lost"])
	})
}

// The release did not commit and the caller hangs up before the retry. The
// hangup ended the call, so there is no loss to count.
func TestHangupReplacesDeferredLoss(t *testing.T) {
	for _, tc := range []struct {
		name    string
		end     error // the worker's answer
		backoff bool  // an earlier retry failed, so the cleanup must wait
	}{
		{"worker ends the session", nil, false},
		{"no worker runs the session", mediaworker.ErrUnknownSession, false},
		{"cleanup waits for its retry", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, id := deferLoss(t, store, false)
				c, err := p.lookup(id)
				require.NoError(t, err)
				if tc.backoff {
					c.cleanupAfter = time.Now().Add(time.Minute)
				}
				p.workers["a"].worker = &failedEndWorker{fakeWorker: p.workers["a"].worker.(*fakeWorker), err: tc.end}
				require.ErrorIs(t, p.End(t.Context(), id), tc.end)
				require.True(t, c.hungUp.Load())
				if tc.backoff {
					require.NoError(t, p.End(t.Context(), id), "the call has already ended")
				} else {
					require.ErrorIs(t, p.End(t.Context(), id), ErrUnknownCall, "nothing is left to retry")
				}
				requireSettled(t, p, id, 0)
			})
		})
	}
}

// The same, while recovery still holds a transfer whose older tenure can own a
// relay route. The hangup must not drop that cleanup.
func TestHangupReplacesDeferredTakeoverLoss(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, id := deferLoss(t, store, false)
		relay := &terminalTenureRelay{fakeRelay: p.relay.(*fakeRelay)}
		p.SetRelay(relay)
		c, err := p.lookup(id)
		require.NoError(t, err)
		source := p.workers["a"]
		older := c.lossLease
		older.Epoch--
		require.NotZero(t, older.Epoch)
		p.mu.Lock()
		p.recovery.pending[source] = map[string]*moveTransfer{id: {call: c, lease: c.lossLease, routed: source.addr, routedLease: older, envelope: true}}
		p.mu.Unlock()
		source.worker = &failedEndWorker{fakeWorker: source.worker.(*fakeWorker)}
		require.NoError(t, p.End(t.Context(), id))
		p.recovery.recover(t.Context(), source, c.lossLease, time.Now())
		requireSettled(t, p, id, 0)
		status, err := p.Status(t.Context())
		require.NoError(t, err)
		require.Len(t, status.Takeovers, 1)
		require.Empty(t, status.Takeovers[0].CheckpointPolicy, "nothing resumed from the checkpoint")
		epochs := map[uint64]bool{}
		for _, lease := range relay.forgottenTenures {
			epochs[lease.Epoch] = true
		}
		require.Equal(t, map[uint64]bool{older.Epoch: true, c.lossLease.Epoch: true}, epochs)
	})
}

// Only the relay is lost, and its release fails. The hangup then ends the call.
func TestHangupReplacesPendingRelayLoss(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, id := pendRelayLoss(t, store, false)
		require.ErrorIs(t, p.End(t.Context(), id), mediaworker.ErrUnknownSession)
		requireSettled(t, p, id, 0)
	})
}

// The worker lost the session of a healthy call. The hangup ends the call.
func TestHangupWithoutSessionClearsIntent(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, _, _ := setup(t)
		p.store, a.store = store, store
		authorizeLongControl(t, p)
		id, _, err := p.Create(t.Context(), "offer", "a")
		require.NoError(t, err)
		delete(a.running, id)
		require.ErrorIs(t, p.End(t.Context(), id), mediaworker.ErrUnknownSession)
		requireSettled(t, p, id, 0)
	})
}

// The loss ended the call before the caller hangs up, so it stays one loss,
// also when control has not seen the reply to its release.
func TestHangupAfterLossKeepsLoss(t *testing.T) {
	for _, retried := range []bool{false, true} {
		t.Run(map[bool]string{false: "reply lost", true: "loss counted"}[retried], func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, id := deferLoss(t, store, true)
				if retried {
					p.reconcileOwnership(t.Context())
					require.EqualValues(t, 1, p.lostCount)
					require.ErrorIs(t, p.End(t.Context(), id), sessionstore.ErrNotFound)
				} else {
					require.NoError(t, p.End(t.Context(), id))
				}
				requireSettled(t, p, id, 1)
			})
		})
	}
}

// intentDeleteFault fails each delete of an operation intent while it is armed.
type intentDeleteFault struct {
	sessionstore.ControlStore
	armed bool
}

func (f *intentDeleteFault) DeleteControlIntent(ctx context.Context, id, token string) error {
	if f.armed {
		return sessionstore.ErrTransient
	}
	return f.ControlStore.DeleteControlIntent(ctx, id, token)
}

// The hangup ended the call, but the store did not delete its intent. Control
// retries the delete. The call itself has left while it waits.
func TestHangupRetriesIntentDelete(t *testing.T) {
	for _, tc := range []struct {
		name    string
		end     error // the worker's answer
		pending string
	}{
		{name: "worker ends the session"},
		{name: "no worker runs the session", end: mediaworker.ErrUnknownSession},
		{name: "recovery holds a transfer", pending: "recovered"},
		{name: "recovery drops its transfer", pending: "preserved"},
		{name: "an older cleanup is attached", pending: "attached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, a, b, _ := setup(t)
				p.store, a.store, b.store = store, store, store
				authorizeLongControl(t, p)
				id, _, err := p.Create(t.Context(), "offer", "a")
				require.NoError(t, err)
				c, err := p.lookup(id)
				require.NoError(t, err)
				source := p.workers["a"]
				switch tc.pending {
				case "attached":
					// As when the list of detached cleanups is full.
					p.SetRelay(&terminalTenureRelay{fakeRelay: p.relay.(*fakeRelay)})
					older := c.lease
					older.Epoch--
					c.observedCleanup = &observedCleanup{Lease: older, Slots: []string{""}}
					c.lossLease, c.cleanupPending, c.cleanupWithoutJournal = older, true, true
				case "recovered", "preserved":
					p.mu.Lock()
					p.recovery.pending[source] = map[string]*moveTransfer{id: {call: c, lease: c.lease, routed: source.addr, routedLease: c.lease}}
					p.mu.Unlock()
				}
				fault := &intentDeleteFault{ControlStore: p.restart.store, armed: true}
				p.restart.store = fault
				source.worker = &failedEndWorker{fakeWorker: a, err: tc.end}
				require.ErrorIs(t, p.End(t.Context(), id), tc.end)
				switch tc.pending {
				case "recovered":
					p.recovery.recover(t.Context(), source, c.lease, time.Now())
				case "preserved":
					// As preserveSource does when the worker returns.
					p.recovery.finishPending(source, id)
					source.preservedIntents = []*call{c}
					p.recovery.finishPreservedIntents(t.Context(), source)
				}
				intents, err := fault.ControlIntents(t.Context())
				require.NoError(t, err)
				require.Len(t, intents, 1)

				status, err := p.Status(t.Context())
				require.NoError(t, err)
				require.Empty(t, status.Calls)
				require.Contains(t, planeMetricsBody(p), "relais_control_active_calls 0\n")
				moves, err := p.Drain(t.Context(), "a")
				require.NoError(t, err)
				require.Empty(t, moves)
				require.ErrorIs(t, p.End(t.Context(), id), ErrUnknownCall, "the call has already ended")
				p.reconcileOwnership(t.Context())
				require.Len(t, p.restart.staleIntents, 1, "a failed retry is kept")
				fault.armed = false
				p.reconcileOwnership(t.Context())
				require.Empty(t, p.restart.staleIntents)
				requireSettled(t, p, id, 0)
			})
		})
	}
}

type endedExportWorker struct {
	*fakeWorker
	ended func(id string)
}

func (w *endedExportWorker) ExportSession(id string) ([]byte, error) {
	w.ended(id)
	return nil, mediaworker.ErrUnknownSession
}

// The caller hangs up on the worker while a move starts, and the intent of the
// move stays in the store. Control retries that delete too.
func TestMoveOfEndedCallRetriesIntentDelete(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(map[bool]string{false: "delete fails", true: "control lease lapses"}[paused], func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, a, _, _ := setup(t)
				p.store, a.store = store, store
				authorizeLongControl(t, p)
				id, _, err := p.Create(t.Context(), "offer", "a")
				require.NoError(t, err)
				c, err := p.lookup(id)
				require.NoError(t, err)
				fault := &intentDeleteFault{ControlStore: p.restart.store, armed: !paused}
				p.restart.store = fault
				guard := p.restart.guard.Load()
				p.workers["a"].worker = &endedExportWorker{a, func(string) {
					require.NoError(t, store.Release(t.Context(), c.lease))
					if paused {
						p.restart.guard.Store(&controlGuard{lease: guard.lease})
					}
				}}
				_, err = p.Move(t.Context(), id, "b")
				require.ErrorIs(t, err, mediaworker.ErrUnknownSession)
				p.restart.guard.Store(guard)
				intents, err := fault.ControlIntents(t.Context())
				require.NoError(t, err)
				require.Len(t, intents, 1)
				require.Contains(t, planeMetricsBody(p), "relais_control_active_calls 0\n")
				fault.armed = false
				p.reconcileOwnership(t.Context())
				intents, err = fault.ControlIntents(t.Context())
				require.NoError(t, err)
				require.Empty(t, intents)
				require.Zero(t, p.lostCount)
			})
		})
	}
}

// Another worker owns the session when the move finds that its source has lost
// it. The retry must touch only the old intent, never the successor.
func TestIntentRetryKeepsSuccessor(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, _, _ := setup(t)
		p.store, a.store = store, store
		authorizeLongControl(t, p)
		id, _, err := p.Create(t.Context(), "offer", "a")
		require.NoError(t, err)
		c, err := p.lookup(id)
		require.NoError(t, err)
		fault := &intentDeleteFault{ControlStore: p.restart.store, armed: true}
		p.restart.store = fault
		var successor sessionstore.Lease
		p.workers["a"].worker = &endedExportWorker{a, func(string) {
			successor, err = store.Transfer(t.Context(), c.lease, p.ownerID(p.workers["b"]), time.Minute)
			require.NoError(t, err)
			c.rememberLease(successor) // as a status read does
		}}
		_, err = p.Move(t.Context(), id, "b")
		require.ErrorIs(t, err, mediaworker.ErrUnknownSession)
		require.Len(t, p.restart.staleIntents, 1)

		// The successor comes back to the registry and starts an operation of
		// its own before the retry.
		p.adoptCreatedCall(successor, "")
		live, err := p.lookup(id)
		require.NoError(t, err)
		require.False(t, live.hungUp.Load())
		fault.armed = false
		p.reconcileOwnership(t.Context())
		require.Empty(t, p.restart.staleIntents)
		live.mu.Lock()
		err = p.beginIntent(t.Context(), live, "move", successor)
		live.mu.Unlock()
		require.NoError(t, err, "the old intent no longer blocks the successor")
		p.mu.Lock()
		p.restart.staleIntents["replaced"] = id
		p.mu.Unlock()
		p.reconcileOwnership(t.Context())
		require.Empty(t, p.restart.staleIntents, "a replaced token is settled")
		intents, err := fault.ControlIntents(t.Context())
		require.NoError(t, err)
		require.Len(t, intents, 1, "the successor keeps its own intent")
		current, err := store.Get(t.Context(), id)
		require.NoError(t, err)
		require.True(t, sameTenure(current, successor), "the successor keeps its lease")
	})
}

// A rebuild restores calls with the token of their stored intent, and a later
// operation of the call can keep that token. An old retry must not delete it.
func TestRebuildDropsIntentRetries(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, _, _ := setup(t)
		p.store, a.store = store, store
		authorizeLongControl(t, p)
		p.SetRelayReady(true)
		p.restart.staleIntents = map[string]string{"token": "session"}
		require.NoError(t, p.rebuild(t.Context(), nil))
		require.Empty(t, p.restart.staleIntents)
	})
}
