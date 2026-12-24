package controlplane

import (
	"context"
	"errors"
	"testing"
	"time"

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

// Only the relay is lost, so no other loss is deferred. Its release committed
// but the reply was lost, and a status read sees the ended session first.
func TestStatusKeepsPendingRelayLoss(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, _, _ := setup(t)
		fault := &releaseFault{armed: true, committed: true}
		p.store, a.store = fault.wrap(store), store
		authorizeLongControl(t, p)
		id, _, err := p.Create(t.Context(), "offer", "a")
		require.NoError(t, err)
		c, err := p.lookup(id)
		require.NoError(t, err)
		c.stateMu.Lock()
		lease := c.lease
		c.stateMu.Unlock()
		c.mu.Lock()
		ended := p.endRelayFailure(c, lease, "relay_lost")
		c.mu.Unlock()
		require.False(t, ended, "the lost reply must leave the relay loss pending")
		require.Zero(t, p.lostCount)
		_, err = p.Status(t.Context())
		require.NoError(t, err)
		requireSettled(t, p, id, 1)
		require.EqualValues(t, 1, p.lossesByCause["relay_lost"])
	})
}
