package controlplane

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// renewalLog records the lifetime requested by each control renewal.
type renewalLog struct {
	*sessionstore.Memory
	mu   sync.Mutex
	ttls []time.Duration
}

func (s *renewalLog) RenewControl(ctx context.Context, lease sessionstore.ControlLease, ttl time.Duration) (sessionstore.ControlLease, error) {
	s.mu.Lock()
	s.ttls = append(s.ttls, ttl)
	s.mu.Unlock()
	return s.Memory.RenewControl(ctx, lease, ttl)
}

func (s *renewalLog) renewals() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.ttls)
}

type flakyIdleRelay struct {
	idleTestRelay
	down atomic.Bool
}

func (r *flakyIdleRelay) Status(ctx context.Context) (relay.RelayStatus, error) {
	if r.down.Load() {
		return relay.RelayStatus{}, errors.New("relay listener closed")
	}
	return r.idleTestRelay.Status(ctx)
}

// A relay that fails its status read without a frozen stop for this proposal
// is unknown, not retired. Control withdraws the proposal.
func TestIdleWithdrawsWhenUnfrozenRelayFails(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		r := &flakyIdleRelay{}
		p := NewWithConfig(r, store, Config{IdleQuietInterval: time.Hour})
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		p.SetRelayReady(true)
		guard := p.restart.guard.Load().lease
		var quiet idleWindow
		require.NoError(t, p.checkIdle(ctx, nil, &quiet))
		quiet.start = quiet.start.Add(-p.config.IdleQuietInterval)
		require.NoError(t, p.checkIdle(ctx, nil, &quiet))
		gate := store.(sessionstore.IdleStore)
		obs, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.True(t, obs.Proposed)
		r.down.Store(true)
		require.Error(t, p.checkIdle(ctx, nil, &quiet))
		after, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.False(t, after.Proposed)
		require.Equal(t, obs.Generation, after.Generation)
	})
}

// playRelayStop stands in for the same-host runtime: it freezes the slot,
// stops both members with their receipts and releases the forwarder's tenure.
func playRelayStop(t *testing.T, store sessionstore.Store, guard sessionstore.ControlLease, obs sessionstore.IdleObservation, stop func()) {
	t.Helper()
	ctx := t.Context()
	roster := sessionstore.RelayIdleRoster{
		RelayIdleProposal: sessionstore.RelayIdleProposal{Slot: "default", Generation: obs.Generation, Sequence: obs.Sequence},
		Members:           []string{"standby", "relay"}, Forwarder: "relay", Epoch: 3,
	}
	coordinator := store.(sessionstore.RelayIdleStore)
	require.NoError(t, coordinator.FreezeRelayIdle(ctx, guard, roster))
	for _, member := range roster.Members {
		r := sessionstore.RelayIdleReceipt{RelayIdleProposal: roster.RelayIdleProposal, Instance: member}
		if member == roster.Forwarder {
			r.Epoch = roster.Epoch
			stop()
		}
		require.NoError(t, coordinator.PrepareRelayIdleStop(ctx, guard, r))
		require.NoError(t, store.(sessionstore.RelayIdleMember).RecordRelayIdleReceipt(ctx, r))
	}
	require.NoError(t, coordinator.CompleteRelayIdle(ctx, guard, roster))
}

// With production lease values, control renews under the retirement lease
// only for the commit, which retires the generation and ends RunManaged.
// A relay that stops inside a frozen slot does not withdraw the proposal.
func TestIdleCommitEndsManagedControl(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		if m, ok := store.(*sessionstore.Memory); ok {
			store = &renewalLog{Memory: m}
		}
		r := &flakyIdleRelay{}
		p := NewWithConfig(r, store, Config{IdleQuietInterval: 20 * time.Millisecond})
		p.SetRelayReady(true)
		require.NoError(t, p.EnableRestart())
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		run, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- p.RunManaged(run, nil) }()
		gate := store.(sessionstore.IdleStore)
		var obs sessionstore.IdleObservation
		require.Eventually(t, func() bool {
			guard := p.restart.guard.Load()
			if guard == nil {
				return false
			}
			obs, err = gate.ObserveIdle(ctx, guard.lease)
			return err == nil && obs.Proposed
		}, 10*time.Second, 10*time.Millisecond)
		guard := p.restart.guard.Load()
		require.Equal(t, ControlLeaseTTL, guard.ttl, "ordinary operation keeps the one-second lease")
		require.Equal(t, guard.lease.Epoch, obs.Proposer)
		playRelayStop(t, store, guard.lease, obs, func() { r.down.Store(true) })
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrIdleCommitted)
		case <-time.After(10 * time.Second):
			t.Fatal("control did not commit idle")
		}
		if log, ok := store.(*renewalLog); ok {
			ttls := log.renewals()
			first := slices.Index(ttls, RetirementLeaseTTL)
			require.NotEqual(t, -1, first, "the commit followed a renewal under the retirement lease")
			for _, ttl := range ttls[:first] {
				require.Equal(t, ControlLeaseTTL, ttl)
			}
		}
		require.Nil(t, p.restart.guard.Load())
		generation, err := store.(interface {
			IdleCommitted(context.Context, string) (bool, error)
		}).IdleCommitted(ctx, obs.Generation)
		require.NoError(t, err)
		require.True(t, generation)
		// The exact tenure was released: a successor claims at once.
		next, err := p.restart.store.ClaimControl(ctx, "successor", ControlLeaseTTL)
		require.NoError(t, err)
		require.Equal(t, guard.lease.Epoch+1, next.Epoch)
		_, err = gate.ObserveIdle(ctx, next)
		require.ErrorIs(t, err, sessionstore.ErrIdleCommitted)
		require.NoError(t, p.restart.store.ReleaseControl(ctx, next))

		// A control restarted for the retired generation stops after its claim.
		restarted := NewWithConfig(&flakyIdleRelay{}, store, Config{IdleQuietInterval: 20 * time.Millisecond})
		restarted.SetRelayReady(true)
		require.NoError(t, restarted.EnableRestart())
		_, err = restarted.EnableStoreProfile(ctx)
		require.NoError(t, err)
		require.ErrorIs(t, restarted.RunManaged(ctx, nil), ErrIdleCommitted)
		require.NoError(t, restarted.ReleaseControl(ctx))
	})
}

// readyIdleRetirement drives one tenure through its proposal and a released
// relay slot until the idle check requests the commit.
func readyIdleRetirement(t *testing.T, store sessionstore.Store) (*Plane, idleRetirement, *controlGuard) {
	t.Helper()
	ctx := t.Context()
	r := &flakyIdleRelay{}
	p := NewWithConfig(r, store, Config{IdleQuietInterval: time.Hour})
	authorizeLongControl(t, p)
	_, err := p.EnableStoreProfile(ctx)
	require.NoError(t, err)
	p.SetRelayReady(true)
	long := p.restart.guard.Load()
	var quiet idleWindow
	require.NoError(t, p.checkIdle(ctx, nil, &quiet))
	quiet.start = quiet.start.Add(-p.config.IdleQuietInterval)
	require.NoError(t, p.checkIdle(ctx, nil, &quiet))
	obs, err := store.(sessionstore.IdleStore).ObserveIdle(ctx, long.lease)
	require.NoError(t, err)
	require.True(t, obs.Proposed)
	playRelayStop(t, store, long.lease, obs, func() { r.down.Store(true) })
	require.NoError(t, p.checkIdle(ctx, nil, &quiet))
	var retirement idleRetirement
	select {
	case retirement = <-p.restart.retire:
	default:
		t.Fatal("released relay and no workers did not request the commit")
	}
	require.Equal(t, []string{"relay"}, retirement.forwarders)
	return p, retirement, long
}

// The clock-step margin is withheld from control authority. When it would
// consume the rest, control declines without sending the commit.
func TestIdleCommitDeclinesWhenMarginEatsAuthority(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		p, retirement, long := readyIdleRetirement(t, store)
		obs := retirement.obs
		p.restart.retiring.Store(true)
		require.False(t, p.mutationReady(), "retirement refuses mutations")
		p.restart.retiring.Store(false)
		// An ordinary one-second lease leaves nothing after the one-second margin.
		p.restart.guard.Store(&controlGuard{lease: long.lease, deadline: time.Now().Add(ControlLeaseTTL), ttl: RetirementLeaseTTL})
		committed, err := p.commitIdle(ctx, retirement)
		require.ErrorIs(t, err, errIdleMargin)
		require.False(t, committed)
		still, err := store.(sessionstore.IdleStore).ObserveIdle(ctx, long.lease)
		require.NoError(t, err)
		require.Equal(t, obs.Generation, still.Generation, "a declined commit leaves the generation")
		require.True(t, still.Proposed)
		// A declined retirement returns to the ordinary lease: a delayed
		// one-second renewal may have shortened the store lease meanwhile.
		started := time.Now()
		p.restart.guard.Store(&controlGuard{lease: long.lease, deadline: started.Add(RetirementLeaseTTL), ttl: RetirementLeaseTTL})
		p.config.IdleClockMargin = RetirementLeaseTTL // eats the whole retirement lease
		committed, err = p.retireIdle(ctx, retirement, func() {})
		require.ErrorIs(t, err, errIdleMargin)
		require.False(t, committed)
		require.False(t, p.restart.retiring.Load())
		clamped := p.restart.guard.Load()
		require.Equal(t, ControlLeaseTTL, clamped.ttl)
		require.Equal(t, started.Add(ControlLeaseTTL), clamped.deadline)
		p.config.IdleClockMargin = 0
		// The retirement lease leaves about four seconds for the commit.
		p.restart.guard.Store(&controlGuard{lease: long.lease, deadline: time.Now().Add(RetirementLeaseTTL), ttl: RetirementLeaseTTL})
		committed, err = p.commitIdle(ctx, retirement)
		require.NoError(t, err)
		require.True(t, committed)
	})
}

// A request can wait in the channel while a call arrives. Control rechecks
// after joining its work and takes no retirement lease for a stale proposal.
func TestIdleRetirementRechecksBeforeRetirementLease(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		p, retirement, long := readyIdleRetirement(t, store)
		_, err := store.(sessionstore.WakeStore).ReserveWake(ctx, sessionstore.WakeRequest{ID: "create:late"}, 10*time.Second)
		require.NoError(t, err)
		joined := false
		committed, err := p.retireIdle(ctx, retirement, func() { joined = true })
		require.NoError(t, err, "a stale request is refused at once")
		require.False(t, committed)
		require.True(t, joined, "the recheck follows the join")
		require.False(t, p.restart.retiring.Load())
		require.Same(t, long, p.restart.guard.Load(), "no retirement renewal was awaited")
		require.Equal(t, max(time.Hour, RetirementLeaseTTL), p.idleCommitBackoff())
	})
}

// delayedCommit loses the commit reply while the script itself still runs
// later, as a delayed command on the primary would.
type delayedCommit struct {
	*sessionstore.Memory
	delay time.Duration
	ran   chan bool
}

func (s *delayedCommit) CommitIdle(_ context.Context, lease sessionstore.ControlLease, c sessionstore.IdleCommit) (bool, error) {
	go func() {
		time.Sleep(s.delay)
		ok, err := s.Memory.CommitIdle(context.Background(), lease, c)
		s.ran <- ok && err == nil
	}()
	return false, context.DeadlineExceeded
}

// After a lost reply, a "not committed" reread is final only once the cutoff
// has passed. Control waits out its local deadline for the attempt first.
func TestIdleCommitSettlesLostReplyAfterCutoff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		delay   time.Duration
		applied bool
	}{
		{"applied-before-cutoff", 200 * time.Millisecond, true},
		{"refused-after-cutoff", 1800 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &delayedCommit{Memory: sessionstore.NewMemory(), delay: tc.delay, ran: make(chan bool, 1)}
			p, retirement, long := readyIdleRetirement(t, store)
			// 2.5 s of authority less the 1 s margin puts the cutoff 1.5 s out.
			deadline := time.Now().Add(2500 * time.Millisecond)
			p.restart.guard.Store(&controlGuard{lease: long.lease, deadline: deadline, ttl: RetirementLeaseTTL})
			committed, err := p.commitIdle(t.Context(), retirement)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.False(t, time.Now().Before(deadline), "the reread waits out the attempt")
			require.Equal(t, tc.applied, <-store.ran)
			require.Equal(t, tc.applied, committed)
		})
	}
}

// A renewal reply's authority is chosen when it arrives. Retirement can end,
// or the commit can release the tenure, before its guard is stored.
func TestRenewalReplyAfterRetirementEnds(t *testing.T) {
	p := New(&flakyIdleRelay{}, sessionstore.NewMemory())
	require.NoError(t, p.EnableRestart())
	lease := sessionstore.ControlLease{Holder: "control", Epoch: 1}
	started := time.Now()
	retirementGuard := func() *controlGuard {
		return &controlGuard{lease: lease, deadline: started.Add(RetirementLeaseTTL), ttl: RetirementLeaseTTL}
	}
	p.restart.retiring.Store(true)
	p.publishGuard(retirementGuard())
	require.Equal(t, RetirementLeaseTTL, p.restart.guard.Load().ttl)
	// A declined attempt ended retirement while the reply was in flight.
	p.restart.retiring.Store(false)
	p.publishGuard(retirementGuard())
	g := p.restart.guard.Load()
	require.Equal(t, ControlLeaseTTL, g.ttl)
	require.Equal(t, started.Add(ControlLeaseTTL), g.deadline)
	// The commit released the tenure: a late reply restores no authority.
	p.restart.retiring.Store(true)
	p.restart.committed.Store(true)
	p.restart.guard.Store(nil)
	p.publishGuard(retirementGuard())
	require.Nil(t, p.restart.guard.Load())
	require.False(t, p.controlAuthority())
}

// Control requests the commit only after every worker confirmed its stop and
// every relay released its slot.
func TestIdleCommitRequiresConfirmedWorker(t *testing.T) {
	r := &flakyIdleRelay{}
	p := New(r, sessionstore.NewMemory())
	relays := []RelayBinding{{Relay: r}}
	p.idleRelays = idleRelayView{forwarders: map[Relay]string{r: "relay"}, frozen: map[Relay]bool{r: true}, released: map[Relay]bool{r: true}}
	w := &registration{name: "w"}
	w.observation.idle = &mediaworker.IdleWorkerRecord{}
	p.workers[w.name] = w
	_, ready := p.idleCommitReadyLocked(relays)
	require.False(t, ready, "an unconfirmed worker stop")
	w.observation.idle.Confirmed = true
	forwarders, ready := p.idleCommitReadyLocked(relays)
	require.True(t, ready)
	require.Equal(t, []string{"relay"}, forwarders)
	p.idleRelays.released = nil
	_, ready = p.idleCommitReadyLocked(relays)
	require.False(t, ready, "a frozen slot that has not released its tenure")
}

// A successor that never saw a named relay serving maps it by slot ID, and
// binds the slot's frozen forwarder into the commit.
func TestIdleRelayViewMapsNamedSlot(t *testing.T) {
	store := sessionstore.NewMemory()
	r := &flakyIdleRelay{}
	p := NewWithConfig(r, store, Config{IdleQuietInterval: time.Hour})
	authorizeLongControl(t, p)
	_, err := p.EnableStoreProfile(t.Context())
	require.NoError(t, err)
	guard := p.restart.guard.Load().lease
	gate := store
	obs, err := gate.ObserveIdle(t.Context(), guard)
	require.NoError(t, err)
	ok, err := gate.ProposeIdle(t.Context(), guard, obs, obs.StoreTime.Add(time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	obs, err = gate.ObserveIdle(t.Context(), guard)
	require.NoError(t, err)
	named := []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "default"}, Relay: r}}
	require.NoError(t, p.refreshIdleRelays(t.Context(), obs, named))
	require.Empty(t, p.idleRelays.frozen)
	playRelayStop(t, store, guard, obs, func() {})
	require.NoError(t, p.refreshIdleRelays(t.Context(), obs, named))
	require.True(t, p.idleRelays.released[r])
	forwarders, ready := p.idleCommitReadyLocked(named)
	require.True(t, ready)
	require.Equal(t, []string{"relay"}, forwarders)
}

// lostReread loses the commit reply without running the script and fails
// the first rereads of the primary while the store otherwise stays reachable.
type lostReread struct {
	*sessionstore.Memory
	failures atomic.Int32 // rereads still to fail; negative fails all
	rereads  atomic.Int32
}

func (s *lostReread) CommitIdle(context.Context, sessionstore.ControlLease, sessionstore.IdleCommit) (bool, error) {
	return false, context.DeadlineExceeded
}

func (s *lostReread) IdleCommitted(ctx context.Context, generation string) (bool, error) {
	s.rereads.Add(1)
	if s.failures.Load() != 0 {
		s.failures.Add(-1)
		return false, sessionstore.ErrTransient
	}
	return s.Memory.IdleCommitted(ctx, generation)
}

// Characterization: a reread that fails a few times and then answers still
// settles the attempt from the primary.
func TestIdleCommitRereadRetriesTransientFailure(t *testing.T) {
	store := &lostReread{Memory: sessionstore.NewMemory()}
	store.failures.Store(2)
	p, retirement, long := readyIdleRetirement(t, store)
	p.restart.guard.Store(&controlGuard{lease: long.lease, deadline: time.Now().Add(1500 * time.Millisecond), ttl: RetirementLeaseTTL})
	committed, err := p.commitIdle(t.Context(), retirement)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, committed)
	require.EqualValues(t, 3, store.rereads.Load())
}

// After a lost commit reply, a reread that keeps failing while the store is
// reachable is bounded: control declines after a few renew intervals and
// returns to the one-second lease, so it never stays retiring indefinitely.
func TestIdleCommitBoundsUnknownOutcome(t *testing.T) {
	store := &lostReread{Memory: sessionstore.NewMemory()}
	store.failures.Store(-1)
	p, retirement, long := readyIdleRetirement(t, store)
	started := time.Now()
	deadline := started.Add(1500 * time.Millisecond)
	p.restart.guard.Store(&controlGuard{lease: long.lease, deadline: deadline, ttl: RetirementLeaseTTL})
	type outcome struct {
		committed bool
		err       error
	}
	done := make(chan outcome, 1)
	go func() {
		committed, err := p.retireIdle(t.Context(), retirement, func() {})
		done <- outcome{committed, err}
	}()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(time.Until(deadline) + idleOutcomeReadLimit + 2*time.Second):
		t.Fatal("the reread after a lost commit reply is unbounded")
	}
	require.False(t, got.committed)
	require.ErrorIs(t, got.err, errIdleOutcomeUnknown)
	require.ErrorIs(t, got.err, context.DeadlineExceeded)
	require.False(t, time.Now().Before(deadline.Add(idleOutcomeReadLimit)), "the reread outlasts a few renew intervals")
	require.Greater(t, store.rereads.Load(), int32(1))
	require.False(t, p.restart.retiring.Load(), "control leaves retirement")
	clamped := p.restart.guard.Load()
	require.Equal(t, ControlLeaseTTL, clamped.ttl)
	require.Equal(t, deadline.Add(ControlLeaseTTL-RetirementLeaseTTL), clamped.deadline)
}

// Control runs only the generation it was started for. Another desired
// generation exists only after an idle commit retired that one, and has its
// own control: the stale control releases its claim and exits.
func TestControlRunsOnlyItsGeneration(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		start := func(generation string) *Plane {
			p := NewWithConfig(&flakyIdleRelay{}, store, Config{IdleQuietInterval: time.Hour, Generation: generation})
			p.SetRelayReady(true)
			require.NoError(t, p.EnableRestart())
			_, err := p.EnableStoreProfile(ctx)
			require.NoError(t, err)
			return p
		}
		control := store.(sessionstore.ControlStore)
		lease, err := control.ClaimControl(ctx, "installer", ControlLeaseTTL)
		require.NoError(t, err)
		obs, err := store.(sessionstore.IdleStore).ObserveIdle(ctx, lease)
		require.NoError(t, err)
		installed := obs.Generation
		require.NoError(t, control.ReleaseControl(ctx, lease))

		stale := start("retired-generation")
		err = stale.RunManaged(ctx, nil)
		require.ErrorIs(t, err, ErrIdleCommitted)
		require.ErrorContains(t, err, installed)
		require.NoError(t, stale.ReleaseControl(ctx))
	})
}
