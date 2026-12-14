package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Each relay records commands independently, including those for calls with no
// local flow. Such commands can succeed on the real relay that missed the call.
type handoffRelayRecorder struct {
	*fakeRelay
	commands        map[string][]string
	firstCommand    func()
	loseReplayReply bool
}

func (r *handoffRelayRecorder) note(id, op string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands[id] = append(r.commands[id], op)
}

func (r *handoffRelayRecorder) HoldSession(_ context.Context, id string, _ netip.AddrPort) error {
	if r.firstCommand != nil {
		r.firstCommand()
	}
	r.note(id, "hold")
	return nil
}

func (r *handoffRelayRecorder) MoveSessionAfterExport(id string, _, _ netip.AddrPort, _ uint64) error {
	r.note(id, "export-move")
	return nil
}

func (r *handoffRelayRecorder) MoveSessionAtEpoch(id string, _, _ netip.AddrPort, _ uint64) error {
	r.note(id, "move")
	return nil
}

func (r *handoffRelayRecorder) ReleaseSession(id string, _ netip.AddrPort) (int, error) {
	r.note(id, "release")
	return 0, nil
}

func (r *handoffRelayRecorder) BeginReplay(_ context.Context, id string, _ netip.AddrPort, indexes map[uint32]uint64) (relay.ReplayPlan, error) {
	if indexes == nil {
		if r.firstCommand != nil {
			r.firstCommand()
		}
		r.note(id, "gate")
	} else {
		r.note(id, "prepare")
	}
	return relay.ReplayPlan{}, nil
}

func (r *handoffRelayRecorder) ReplaySession(_ context.Context, id string, _ netip.AddrPort) (relay.ReplayResult, error) {
	r.note(id, "replay")
	if r.loseReplayReply {
		r.loseReplayReply = false
		return relay.ReplayResult{}, privateapi.Uncertain(context.DeadlineExceeded)
	}
	return relay.ReplayResult{}, nil
}

func (r *handoffRelayRecorder) ForgetSessionTenure(_ context.Context, lease sessionstore.Lease) error {
	r.note(lease.SessionID, fmt.Sprintf("forget-%d", lease.Epoch))
	return nil
}

func handoffPlane(t *testing.T, store sessionstore.Store, named bool) (*Plane, []*handoffRelayRecorder) {
	t.Helper()
	bindings := relayTestSlots()
	var relays []*handoffRelayRecorder
	for i := range bindings {
		r := &handoffRelayRecorder{fakeRelay: &fakeRelay{}, commands: map[string][]string{}}
		relays = append(relays, r)
		bindings[i].Relay = r
	}
	p := New(relays[0], store)
	for i, name := range []string{"a", "b"} {
		addr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(17001+i))
		w := &relayProtocolWorker{fakeWorker: &fakeWorker{name: name, store: store, addr: addr, running: map[string]bool{}}}
		require.NoError(t, p.Register(name, addr, w))
	}
	if named {
		configureRelayFixture(t, p, bindings)
	}
	return p, relays
}

func handoffCalls(t *testing.T, p *Plane, count int) []sessionstore.Lease {
	t.Helper()
	var leases []sessionstore.Lease
	for i := range count {
		id, _, err := p.Create(t.Context(), "offer", "a")
		require.NoError(t, err)
		lease, err := p.store.Get(t.Context(), id)
		require.NoError(t, err)
		if len(p.relaySet) > 0 {
			_, at, err := p.store.(sessionstore.RelayAssignments).RelayOwner(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, []string{"r1", "r2"}[i], at.Slot)
		}
		require.NoError(t, p.store.PutState(t.Context(), lease, takeoverSnapshot(t, id, 0)))
		leases = append(leases, lease)
	}
	return leases
}

func TestWorkerHandoffUsesCallRelay(t *testing.T) {
	for _, named := range []bool{false, true} {
		for _, kind := range []string{"move", "takeover"} {
			t.Run(fmt.Sprintf("named=%t/%s", named, kind), func(t *testing.T) {
				forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
					p, relays := handoffPlane(t, store, named)
					leases := handoffCalls(t, p, 2)
					source := p.workers["a"]
					want := []string{"hold", "export-move", "release"}
					if kind == "takeover" {
						want = []string{"gate", "move", "prepare", "replay"}
						p.workers["b"].worker = &takeoverWorker{fakeWorker: p.workers["b"].worker.(*relayProtocolWorker).fakeWorker}
						expireObservedWorker(t, source)
					}
					// Both operations must reach their first relay command before either proceeds.
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					var entered atomic.Int32
					both := make(chan struct{})
					for _, r := range relays {
						r.firstCommand = func() {
							if entered.Add(1) == 2 {
								close(both)
							}
							select {
							case <-both:
							case <-ctx.Done():
								t.Error("handoffs did not overlap")
							}
						}
					}
					var wg sync.WaitGroup
					for _, lease := range leases {
						wg.Go(func() {
							if kind == "move" {
								_, err := p.Move(t.Context(), lease.SessionID, "b")
								if err != nil {
									t.Error(err)
								}
							} else if res := p.recovery.recover(t.Context(), source, lease, time.Now()); res == nil || res.Lost {
								t.Errorf("takeover %s: %+v", lease.SessionID, res)
							}
						})
					}
					wg.Wait()
					for i, lease := range leases {
						slot := 0
						if named {
							slot = i
						}
						require.Equal(t, want, relays[slot].commands[lease.SessionID], "commands on call's relay")
						require.Empty(t, relays[1-slot].commands[lease.SessionID], "other relay received call commands")
					}
				})
			})
		}
	}
}

func TestInterruptedHandoffRepairsCommittedRelay(t *testing.T) {
	for _, kind := range []string{"move", "takeover"} {
		t.Run(kind, func(t *testing.T) {
			store := sessionstore.NewMemory()
			first, _ := handoffPlane(t, store, true)
			lease := handoffCalls(t, first, 2)[1]
			intent := sessionstore.ControlIntent{ID: lease.SessionID, Token: "interrupted", Kind: kind, Lease: lease, Started: time.Now()}
			require.NoError(t, store.PutControlIntent(t.Context(), intent))
			restarted, relays := handoffPlane(t, store, true)
			authorizeTestControl(t, restarted)
			observations := map[string]mediaworker.InstalledSession{}
			want := []string{"move", "release"}
			if kind == "move" {
				installed := mediaworker.InstalledSession{ID: lease.SessionID, Owner: lease.Worker, Epoch: lease.Epoch}
				observations[fmt.Sprintf("%s/%d/%s", installed.ID, installed.Epoch, installed.Owner)] = installed
			} else {
				restarted.workers["b"].worker = &takeoverWorker{fakeWorker: restarted.workers["b"].worker.(*relayProtocolWorker).fakeWorker}
				want = []string{"gate", "move", "prepare", "replay"}
			}
			require.NoError(t, restarted.recovery.rebuild(t.Context(), intent, observations))
			require.Equal(t, want, relays[1].commands[lease.SessionID])
			require.Empty(t, relays[0].commands)
			intents, err := store.ControlIntents(t.Context())
			require.NoError(t, err)
			require.Empty(t, intents)
		})
	}
}

func TestTerminalHandoffCleansCallRelay(t *testing.T) {
	p, relays := handoffPlane(t, sessionstore.NewMemory(), true)
	lease := handoffCalls(t, p, 2)[1]
	p.workers["b"].worker.(*relayProtocolWorker).resumeError = true
	p.workers["a"].worker.(*relayProtocolWorker).resumeError = true
	res, err := p.Move(t.Context(), lease.SessionID, "b")
	require.Error(t, err)
	require.False(t, res.Result.RolledBack)
	ended, err := p.store.Get(t.Context(), lease.SessionID)
	require.ErrorIs(t, err, sessionstore.ErrEnded)
	require.Equal(t, []string{"hold", "export-move", "move", fmt.Sprintf("forget-%d", ended.Epoch)}, relays[1].commands[lease.SessionID])
	require.Empty(t, relays[0].commands)
}

type handoffOwnerReadFault struct {
	*sessionstore.Memory
	offline bool
}

func (s *handoffOwnerReadFault) Get(ctx context.Context, id string) (sessionstore.Lease, error) {
	if s.offline {
		return sessionstore.Lease{}, sessionstore.ErrTransient
	}
	return s.Memory.Get(ctx, id)
}

func TestUncertainReplayReconcilesBeforeWritingAgain(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprintf("named=%t", named), func(t *testing.T) {
			store := &handoffOwnerReadFault{Memory: sessionstore.NewMemory()}
			p, relays := handoffPlane(t, store, named)
			lease := handoffCalls(t, p, 2)[1]
			r := relays[0]
			if named {
				r = relays[1]
			}
			r.loseReplayReply = true
			source := p.workers["a"]
			p.workers["b"].worker = &takeoverWorker{fakeWorker: p.workers["b"].worker.(*relayProtocolWorker).fakeWorker}
			expireObservedWorker(t, source)
			require.Nil(t, p.recovery.recover(t.Context(), source, lease, time.Now()))
			want := []string{"gate", "move", "prepare", "replay"}
			require.Equal(t, want, r.commands[lease.SessionID])
			current, err := store.Get(t.Context(), lease.SessionID)
			require.NoError(t, err)
			if named {
				require.ErrorIs(t, p.ChangeRelay(t.Context(), lease.SessionID, "r1"), ErrMoveInProgress)
			}
			store.offline = true
			require.Nil(t, p.recovery.recover(t.Context(), source, current, time.Now()))
			require.Equal(t, want, r.commands[lease.SessionID], "no second relay write while ownership is unknown")
			store.offline = false
			res := p.recovery.recover(t.Context(), source, current, time.Now())
			require.NotNil(t, res)
			require.False(t, res.Lost)
			require.Equal(t, append(want, "move", "prepare", "replay"), r.commands[lease.SessionID])
			final, err := store.Get(t.Context(), lease.SessionID)
			require.NoError(t, err)
			require.Equal(t, current.Epoch, final.Epoch)
			if named {
				require.Empty(t, relays[0].commands)
			}
		})
	}
}

func TestWorkerMoveWaitsForSwitchedRelayCommit(t *testing.T) {
	store := sessionstore.NewMemory()
	p, relays := handoffPlane(t, store, true)
	lease := handoffCalls(t, p, 1)[0]
	from := sessionstore.RelayAssignment{Slot: "r1"}
	pending := from
	pending.Pending = "r2"
	require.NoError(t, store.CASRelay(t.Context(), lease, from, pending))
	p.workers["a"].worker.(*relayProtocolWorker).abortErr = mediaworker.ErrRelaySwitched
	_, err := p.Move(t.Context(), lease.SessionID, "b")
	require.Error(t, err, "the worker switched and its fenced commit is pending")
	for _, r := range relays {
		require.Empty(t, r.commands)
	}
	require.NoError(t, store.CommitRelay(t.Context(), lease, pending, sessionstore.RelayAssignment{Slot: "r2", Generation: 1}))
	_, err = p.Move(t.Context(), lease.SessionID, "b")
	require.NoError(t, err)
	require.Equal(t, []string{"hold", "export-move", "release"}, relays[1].commands[lease.SessionID])
	require.Empty(t, relays[0].commands)
}

// A worker can commit its ICE switch and end or expire before control observes
// either change. The terminal cleanup must use the actual last slot.
func TestTerminalCleanupAfterUnobservedRelayCommit(t *testing.T) {
	for _, end := range []string{"release", "expiry"} {
		t.Run(end, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, relays := handoffPlane(t, store, true)
				lease := handoffCalls(t, p, 1)[0]
				s := store.(sessionstore.RelayAssignments)
				from := sessionstore.RelayAssignment{Slot: "r1"}
				pending := from
				pending.Pending = "r2"
				require.NoError(t, s.CASRelay(t.Context(), lease, from, pending))
				require.NoError(t, s.CommitRelay(t.Context(), lease, pending, sessionstore.RelayAssignment{Slot: "r2", Generation: 1}))
				if end == "release" {
					require.NoError(t, store.Release(t.Context(), lease))
				} else {
					_, err := store.Renew(t.Context(), lease, time.Millisecond)
					require.NoError(t, err)
					require.Eventually(t, func() bool {
						_, err := store.Get(t.Context(), lease.SessionID)
						return errors.Is(err, sessionstore.ErrNotFound)
					}, time.Second, time.Millisecond)
				}
				p.reconcileOwnership(t.Context())
				_, err := p.lookup(lease.SessionID)
				require.ErrorIs(t, err, ErrUnknownCall)
				require.Equal(t, []string{fmt.Sprintf("forget-%d", lease.Epoch)}, relays[1].commands[lease.SessionID])
				require.Empty(t, relays[0].commands)
			})
		})
	}
}

func TestTakeoverResolvesConcurrentRelaySwitchAfterFencing(t *testing.T) {
	for _, switched := range []bool{false, true} {
		t.Run(fmt.Sprintf("switched=%t", switched), func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				p, relays := handoffPlane(t, store, true)
				lease := handoffCalls(t, p, 2)[1]
				start := sessionstore.RelayAssignment{Slot: "r2"}
				pending := start
				pending.Pending = "r1"
				assignments := store.(sessionstore.RelayAssignments)
				require.NoError(t, assignments.CASRelay(t.Context(), lease, start, pending))
				if switched {
					p.recovery.beforeTransfer = func() {
						require.NoError(t, assignments.CommitRelay(t.Context(), lease, pending, sessionstore.RelayAssignment{Slot: "r1", Generation: 1}))
					}
				}
				source := p.workers["a"]
				p.workers["b"].worker = &takeoverWorker{fakeWorker: p.workers["b"].worker.(*relayProtocolWorker).fakeWorker}
				expireObservedWorker(t, source)
				res := p.recovery.recover(t.Context(), source, lease, time.Now())
				require.NotNil(t, res)
				require.False(t, res.Lost)
				slot, index := "r2", 1
				if switched {
					slot, index = "r1", 0
				}
				current, at, err := assignments.RelayOwner(t.Context(), lease.SessionID)
				require.NoError(t, err)
				require.Greater(t, current.Epoch, lease.Epoch)
				require.Equal(t, sessionstore.RelayAssignment{Slot: slot, Generation: 1}, at)
				require.Equal(t, []string{"gate", "move", "prepare", "replay"}, relays[index].commands[lease.SessionID])
				require.Empty(t, relays[1-index].commands)
			})
		})
	}
}

func TestRestartCompletesAssignedRelayCleanup(t *testing.T) {
	for _, kind := range []string{"end", "takeover"} {
		t.Run(kind, func(t *testing.T) {
			store := sessionstore.NewMemory()
			first, _ := handoffPlane(t, store, true)
			lease := handoffCalls(t, first, 2)[1]
			intent := sessionstore.ControlIntent{ID: lease.SessionID, Token: "interrupted", Kind: kind, Lease: lease, Started: time.Now()}
			require.NoError(t, store.PutControlIntent(t.Context(), intent))
			require.NoError(t, store.Release(t.Context(), lease))
			p, relays := handoffPlane(t, store, true)
			authorizeTestControl(t, p)
			require.NoError(t, p.rebuild(t.Context(), nil))
			require.Equal(t, []string{fmt.Sprintf("forget-%d", lease.Epoch)}, relays[1].commands[lease.SessionID])
			require.Empty(t, relays[0].commands)
			intents, err := store.ControlIntents(t.Context())
			require.NoError(t, err)
			require.Empty(t, intents)
		})
	}
}

// Lose a successful retirement reply and its first reconciliation read.
type uncertainRelayRetirement struct {
	*sessionstore.Memory
	writes     int
	unreadable bool
	endOnWrite bool
}

func (s *uncertainRelayRetirement) CASRelay(ctx context.Context, lease sessionstore.Lease, from, to sessionstore.RelayAssignment) error {
	err := s.Memory.CASRelay(ctx, lease, from, to)
	if from.Pending != "" && to.Pending == "" {
		s.writes++
		if s.writes == 1 && err == nil {
			if s.endOnWrite {
				if endErr := s.Release(ctx, lease); endErr != nil {
					return endErr
				}
			} else {
				s.unreadable = true
			}
			return sessionstore.ErrTransient
		}
	}
	return err
}

func (s *uncertainRelayRetirement) RelayOwner(ctx context.Context, id string) (sessionstore.Lease, sessionstore.RelayAssignment, error) {
	if s.unreadable {
		s.unreadable = false
		return sessionstore.Lease{}, sessionstore.RelayAssignment{}, sessionstore.ErrTransient
	}
	return s.Memory.RelayOwner(ctx, id)
}

func TestTakeoverSettlesUncertainRelayRetirementBeforeRetry(t *testing.T) {
	store := &uncertainRelayRetirement{Memory: sessionstore.NewMemory()}
	p, relays := handoffPlane(t, store, true)
	lease := handoffCalls(t, p, 2)[1]
	from := sessionstore.RelayAssignment{Slot: "r2"}
	pending := from
	pending.Pending = "r1"
	require.NoError(t, store.CASRelay(t.Context(), lease, from, pending))
	source := p.workers["a"]
	p.workers["b"].worker = &takeoverWorker{fakeWorker: p.workers["b"].worker.(*relayProtocolWorker).fakeWorker}
	expireObservedWorker(t, source)
	res := p.recovery.recover(t.Context(), source, lease, time.Now())
	require.NotNil(t, res)
	require.False(t, res.Lost)
	require.Equal(t, 1, store.writes, "the first successful read proves the lost reply")
	require.Equal(t, []string{"gate", "move", "prepare", "replay"}, relays[1].commands[lease.SessionID])
	require.Empty(t, relays[0].commands)
}

type retainedNamedMoveStore struct {
	*retainedMoveStore
	sessionstore.RelayAssignments
}

func TestRetainedMoveKeepsAssignedRelayUntilTransferSettles(t *testing.T) {
	store := sessionstore.NewMemory()
	p, relays := handoffPlane(t, store, true)
	lease := handoffCalls(t, p, 2)[1]
	p.store = retainedNamedMoveStore{&retainedMoveStore{Store: store}, store}
	_, err := p.Move(t.Context(), lease.SessionID, "b")
	require.ErrorIs(t, err, sessionstore.ErrTransient)
	require.Equal(t, []string{"hold"}, relays[1].commands[lease.SessionID])
	require.ErrorIs(t, p.ChangeRelay(t.Context(), lease.SessionID, "r1"), ErrMoveInProgress)
	_, err = p.Move(t.Context(), lease.SessionID, "a")
	require.ErrorIs(t, err, ErrMoveInProgress)
	require.Equal(t, []string{"hold"}, relays[1].commands[lease.SessionID], "the uncertain transfer owns the first hold")
	source := p.workers["a"]
	res := p.recovery.recover(t.Context(), source, lease, time.Now())
	require.NotNil(t, res)
	require.False(t, res.Lost)
	require.True(t, p.workers["b"].worker.(*relayProtocolWorker).runs(lease.SessionID))
	require.Equal(t, []string{"hold", "export-move", "release"}, relays[1].commands[lease.SessionID])
	require.Empty(t, relays[0].commands)
}

func TestWorkerMoveStopsSettlementWhenLeaseHasEnded(t *testing.T) {
	store := &uncertainRelayRetirement{Memory: sessionstore.NewMemory(), endOnWrite: true}
	p, relays := handoffPlane(t, store, true)
	lease := handoffCalls(t, p, 2)[1]
	at := sessionstore.RelayAssignment{Slot: "r2"}
	pending := at
	pending.Pending = "r1"
	require.NoError(t, store.CASRelay(t.Context(), lease, at, pending))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := p.Move(ctx, lease.SessionID, "b")
	require.ErrorIs(t, err, sessionstore.ErrLeaseLost)
	require.Equal(t, 1, store.writes)
	for _, r := range relays {
		require.Empty(t, r.commands)
	}
}
