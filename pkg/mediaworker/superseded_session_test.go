package mediaworker

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// supersededCall is a call whose lease moved from w to another worker and back
// while w was cut off: w still runs the session of the first lease.
type supersededCall struct {
	store    *agentCheckpointStore
	w, other *Worker
	old      *session
	send     func(uint16)
	oldLease sessionstore.Lease
	state    []byte
}

// testWait only bounds a failure: no test needs to wait this long.
const testWait = 10 * time.Second

func awaitTest[T any](t *testing.T, from <-chan T, message string) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(testWait):
		t.Fatal(message)
		panic("unreachable")
	}
}

func newSupersededCall(t *testing.T, factory agent.Factory) *supersededCall {
	t.Helper()
	c := &supersededCall{store: &agentCheckpointStore{Store: sessionstore.NewMemory()}}
	r, err := relay.New(relay.Config{Owners: c.store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	for _, w := range []**Worker{&c.w, &c.other} {
		// No renewal or periodic snapshot: the worker cannot notice by itself.
		*w, err = New(Config{Name: "worker", Agent: AgentConfig{Factory: factory, CallbackTimeout: testWait}, SnapshotInterval: time.Hour, Relay: &RelayConfig{
			Owners: c.store, Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), LeaseRenewInterval: time.Hour}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, (*w).Close()) })
		require.NoError(t, r.RegisterOwner((*w).OwnerID(), (*w).LocalAddr()))
	}
	c.old, c.send = establishedCaller(t, c.w)
	require.Eventually(t, func() bool {
		var err error
		c.state, err = c.store.GetState(t.Context(), c.old.id)
		return err == nil
	}, 5*time.Second, time.Millisecond)
	c.oldLease, err = c.store.Get(t.Context(), c.old.id)
	require.NoError(t, err)
	return c
}

func (c *supersededCall) moveAwayAndBack(t *testing.T) sessionstore.Lease {
	t.Helper()
	lease, err := c.store.Transfer(t.Context(), c.oldLease, c.other.OwnerID(), time.Minute)
	require.NoError(t, err)
	lease, err = c.store.Transfer(t.Context(), lease, c.w.OwnerID(), time.Minute)
	require.NoError(t, err)
	return lease
}

func (c *supersededCall) resume(ctx context.Context, lease sessionstore.Lease) error {
	_, err := c.w.ResumeSession(c.state, ResumeOptions{Kind: agent.Takeover, Context: ctx, Lease: lease, SequenceMargin: 8192, SRTCPIndexMargin: 128})
	return err
}

func (c *supersededCall) requireOldRuns(t *testing.T) {
	t.Helper()
	require.Same(t, c.old, c.w.session(c.old.id))
	require.False(t, c.old.fenced.Load())
	require.NoError(t, c.old.ctx.Err())
}

// requireReplaced checks that only the new session is left, that it owns the
// caller's route, and that the old one cannot write at the new lease.
func (c *supersededCall) requireReplaced(t *testing.T, lease sessionstore.Lease) *session {
	t.Helper()
	current := c.w.session(c.old.id)
	require.NotNil(t, current)
	require.NotSame(t, c.old, current)
	require.Equal(t, 1, c.w.SessionCount())
	require.Equal(t, lease.Epoch, current.unit.lease.Epoch)
	require.True(t, c.old.fenced.Load())
	require.Error(t, c.old.ctx.Err())
	c.w.mu.Lock()
	for _, owner := range c.w.byAddr {
		require.Same(t, current, owner)
	}
	require.NotEmpty(t, c.w.byAddr)
	c.w.mu.Unlock()

	before, err := c.store.GetState(t.Context(), c.old.id)
	require.NoError(t, err)
	require.Error(t, c.old.unit.checkpoint.persist(t.Context(), checkpointRequired))
	require.ErrorIs(t, c.store.PutState(t.Context(), c.oldLease, []byte("late")), sessionstore.ErrLeaseLost)
	_, err = c.store.Renew(t.Context(), c.oldLease, time.Minute)
	require.ErrorIs(t, err, sessionstore.ErrLeaseLost)
	after, err := c.store.GetState(t.Context(), c.old.id)
	require.NoError(t, err)
	require.Equal(t, before, after)
	c.w.renewLease(current)
	require.False(t, current.fenced.Load())
	return current
}

// holdReads holds each resume at its store read: there it has found the old
// session, and has not dropped it. The function lets the held reads continue.
func (c *supersededCall) holdReads(t *testing.T) (found chan struct{}, proceed func()) {
	t.Helper()
	found, gate := make(chan struct{}, 2), make(chan struct{})
	c.store.mu.Lock()
	c.store.beforeGet = func(context.Context) error {
		found <- struct{}{}
		<-gate
		return nil
	}
	c.store.mu.Unlock()
	proceed = sync.OnceFunc(func() {
		c.store.mu.Lock()
		c.store.beforeGet = nil
		c.store.mu.Unlock()
		close(gate)
	})
	t.Cleanup(proceed)
	return found, proceed
}

func echoAgent(string) agent.Agent { return &agent.Echo{} }

// Issue #840: a worker that was cut off can still run a session whose lease
// moved on. A resume at a newer lease must replace it, not be refused.
func TestResumeReplacesSupersededSession(t *testing.T) {
	c := newSupersededCall(t, echoAgent)
	lease := c.moveAwayAndBack(t)
	require.NoError(t, c.resume(t.Context(), lease))
	current := c.requireReplaced(t, lease)

	require.NoError(t, c.resume(t.Context(), lease), "a repeated request is acknowledged")
	require.ErrorIs(t, c.resume(t.Context(), c.oldLease), errSessionExists)
	require.Same(t, current, c.w.session(c.old.id))
	current.fenced.Store(true)
	require.ErrorIs(t, c.resume(t.Context(), lease), errSessionExists, "an equal lease never replaces a session")
	require.NoError(t, current.ctx.Err())
}

func TestResumeKeepsSessionWithoutProof(t *testing.T) {
	c := newSupersededCall(t, echoAgent)
	claimed := c.oldLease
	claimed.Epoch += 2
	require.ErrorIs(t, c.resume(t.Context(), claimed), errSessionExists)
	c.requireOldRuns(t)

	other := claimed
	other.Worker = c.other.OwnerID()
	require.ErrorIs(t, c.resume(t.Context(), other), errSessionExists)
	c.requireOldRuns(t)

	lease := c.moveAwayAndBack(t)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.resume(ended, lease), context.Canceled)
	c.requireOldRuns(t)
	require.False(t, c.w.dropSuperseded(ended, c.old, claimed))
	c.requireOldRuns(t)
}

// Two requests at the same lease both find the old session, and both wait for
// its close. The second hook holds both before they install, so neither can see
// the other's session earlier.
func TestConcurrentResumesInstallOneSession(t *testing.T) {
	c := newSupersededCall(t, echoAgent)
	lease := c.moveAwayAndBack(t)
	arrived, install := make(chan struct{}, 2), make(chan struct{})
	release := sync.OnceFunc(func() { close(install) })
	t.Cleanup(release)
	c.store.mu.Lock()
	c.store.beforePut = func(l sessionstore.Lease) {
		if l.Epoch == lease.Epoch {
			arrived <- struct{}{}
			<-install
		}
	}
	c.store.mu.Unlock()
	found, proceed := c.holdReads(t)
	c.old.unit.moveMu.Lock() // close needs it
	unlock := sync.OnceFunc(c.old.unit.moveMu.Unlock)
	t.Cleanup(unlock)
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- c.resume(context.Background(), lease) }()
	}
	bothReach := func(point <-chan struct{}, name string) {
		t.Helper()
		for range 2 {
			select {
			case <-point:
			case err := <-results:
				t.Fatalf("a resume ended before %s: %v", name, err)
			case <-time.After(testWait):
				t.Fatalf("a resume did not reach %s", name)
			}
		}
	}
	bothReach(found, "it found the old session")
	proceed()
	awaitTest(t, c.old.ctx.Done(), "the close did not start")
	unlock()
	bothReach(arrived, "its installation")
	c.store.mu.Lock()
	c.store.beforePut = nil
	c.store.mu.Unlock()
	release()
	first, second := awaitTest(t, results, "no first result"), awaitTest(t, results, "no second result")
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, errSessionExists)
	c.requireReplaced(t, lease)
}

// A callback that ignores its context outlives the drop. It must not delay the
// resume, and its result must not reach the call.
func TestResumeDoesNotWaitForAgentCallback(t *testing.T) {
	entered, finish, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(release)
	var created atomic.Int32
	c := newSupersededCall(t, func(string) agent.Agent {
		if created.Add(1) > 1 {
			return &countingAgent{}
		}
		return &countingAgent{process: func(context.Context, agent.Input) error {
			close(entered)
			<-finish
			close(returned)
			return nil
		}}
	})
	c.send(1)
	awaitTest(t, entered, "the callback did not start")
	lease := c.moveAwayAndBack(t)
	require.NoError(t, c.resume(t.Context(), lease))
	current := c.requireReplaced(t, lease)
	release()
	awaitTest(t, returned, "the callback did not end")
	require.NoError(t, c.w.Close()) // the agent loops have ended
	require.Zero(t, c.old.unit.agentState.Progress.Consumed)
	require.Zero(t, current.unit.agentState.Progress.Consumed)
}

// A close or a store read that is too slow gets the plain refusal, never an
// answer that control must treat as a possible adoption. The close goes on: a
// later resume waits for the rest of it, then installs.
func TestResumeRefusesSlowDrop(t *testing.T) {
	require.LessOrEqual(t, supersededDropTimeout, privateapi.Timeout/4, "control needs the answer in time")
	c := newSupersededCall(t, echoAgent)
	lease := c.moveAwayAndBack(t)
	var writes atomic.Int32
	requireRefused := func() {
		t.Helper()
		err := c.resume(t.Context(), lease)
		require.Equal(t, errSessionExists, err)
		require.Zero(t, writes.Load(), "a refused resume must not write at the new lease")
		require.Same(t, c.old, c.w.session(c.old.id), "nothing may install before the old session is gone")
	}
	c.store.mu.Lock()
	c.store.beforePut = func(l sessionstore.Lease) {
		if l.Epoch == lease.Epoch {
			writes.Add(1)
		}
	}
	c.store.beforeGet = func(ctx context.Context) error {
		<-ctx.Done()
		return &sessionstore.TransientError{Op: "get", Err: ctx.Err()}
	}
	c.store.mu.Unlock()
	requireRefused()
	c.requireOldRuns(t)
	c.store.mu.Lock()
	c.store.beforeGet = nil
	c.store.mu.Unlock()

	c.old.unit.moveMu.Lock() // close needs it
	unlock := sync.OnceFunc(c.old.unit.moveMu.Unlock)
	t.Cleanup(unlock)
	requireRefused()
	require.True(t, c.old.fenced.Load())
	requireRefused() // this one finds a session that is already closing

	found, proceed := c.holdReads(t)
	result := make(chan error, 1)
	go func() { result <- c.resume(context.Background(), lease) }()
	awaitTest(t, found, "the retry did not find the closing session")
	unlock()
	proceed()
	require.NoError(t, awaitTest(t, result, "the retry did not end"))
	c.requireReplaced(t, lease)
}

// The same for a call with a model bridge: the old model session ends and the
// call continues on a new one.
func TestResumeReplacesSupersededModelCall(t *testing.T) {
	rig := startModelMoveRig(t, ModelBridgeConfig{})
	old := liveModel(t, rig.adapters[0], rig.source)
	settled(t, rig.source)
	frozenClock(rig.source) // its permit does not end the old model session
	rig.workers[0].paused.Store(true)
	rig.source.unit.checkpoint.wait()

	// openNext passes the wait for the predecessor's permit.
	openNext := func(worker int, s *session) scriptOpen {
		t.Helper()
		clock := frozenClock(s)
		_, _, _, replaceAfter := takeoverView(s)
		clock.set(replaceAfter)
		return liveModel(t, rig.adapters[worker], s)
	}
	other, _ := rig.takeover(t, 1)
	between := openNext(1, other)
	require.Greater(t, between.req.Scope.Generation, old.req.Scope.Generation)
	require.Eventually(t, func() bool {
		other.mu.Lock()
		defer other.mu.Unlock()
		d := other.unit.checkpoint.durableAgent.V2
		return d != nil && d.Model != nil && d.Model.Generation == between.req.Scope.Generation && d.Model.NotBefore.IsZero()
	}, testWait, 5*time.Millisecond)
	require.Same(t, rig.source, rig.workers[0].session(rig.source.id))
	select {
	case <-old.session.Done():
		t.Fatal("precondition: the old model session is still live")
	default:
	}

	current, _ := rig.takeover(t, 0)
	require.NotSame(t, rig.source, current)
	require.Equal(t, 1, rig.workers[0].SessionCount())
	awaitTest(t, old.session.Done(), "the old model session did not end")
	rig.workers[0].paused.Store(false)
	next := openNext(0, current)
	require.Greater(t, next.req.Scope.Generation, between.req.Scope.Generation)
	require.Greater(t, next.req.Scope.Epoch, between.req.Scope.Epoch)
	select {
	case <-next.session.Done():
		t.Fatal("the new model session ended")
	default:
	}
	require.False(t, current.fenced.Load())
}
