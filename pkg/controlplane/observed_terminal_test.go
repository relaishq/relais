package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"

	"github.com/stretchr/testify/require"
)

// Pin managed worker-side end classification and the separation between status
// observation and conditional relay cleanup.
func TestObservedWorkerEndCleansExactTenureWithoutCountingLoss(t *testing.T) {
	p, _, _, relay := setup(t)
	authorizeTestControl(t, p)
	recorder := &terminalTenureRelay{fakeRelay: relay}
	p.SetRelay(recorder)
	ctx := t.Context()
	id, _, err := p.Create(ctx, "offer", "a")
	require.NoError(t, err)
	lease, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	require.NoError(t, p.store.Release(ctx, lease))

	status, err := p.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.Calls)
	require.Zero(t, status.LostCount)
	require.Empty(t, recorder.forgottenTenures)
	p.reconcileOwnership(ctx)
	require.Len(t, recorder.forgottenTenures, 1)
	require.Equal(t, id, recorder.forgottenTenures[0].SessionID)
	require.True(t, sameTenure(lease, recorder.forgottenTenures[0]))
	p.reconcileOwnership(ctx)
	require.Len(t, recorder.forgottenTenures, 1)
}

type unavailableCleanupRelay struct {
	*terminalTenureRelay
	blocked bool
}

func (r *unavailableCleanupRelay) ForgetSessionTenure(ctx context.Context, l sessionstore.Lease) error {
	if err := r.terminalTenureRelay.ForgetSessionTenure(ctx, l); err != nil {
		return err
	}
	if r.blocked {
		return sessionstore.ErrTransient
	}
	return nil
}

func TestObservedTerminalRebuildPreservesReclaimedCall(t *testing.T) {
	for _, outcome := range []string{"ended", "expired"} {
		t.Run(outcome, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				first, a, b, r := setup(t)
				first.store, a.store, b.store = store, store, store
				oldRelay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}
				first.SetRelay(oldRelay)
				cache := framecache.NewMemory(framecache.Limits{})
				first.config.FrameCache = cache
				authorizeTestControl(t, first)
				id, _, err := first.Create(ctx, "offer", "a")
				require.NoError(t, err)
				old, err := store.Get(ctx, id)
				require.NoError(t, err)
				if outcome == "ended" {
					require.NoError(t, store.Release(ctx, old))
				} else {
					_, err = store.Renew(ctx, old, time.Millisecond)
					require.NoError(t, err)
					require.Eventually(t, func() bool {
						_, err := store.Get(ctx, id)
						return errors.Is(err, sessionstore.ErrNotFound)
					}, time.Second, time.Millisecond)
				}
				first.reconcileOwnership(ctx)
				require.Len(t, oldRelay.forgottenTenures, 1)
				journal := store.(sessionstore.CleanupJournal)
				records, err := journal.CleanupRecords(ctx, first.restart.guard.Load().lease)
				require.NoError(t, err)
				require.Len(t, records, 1)
				for _, data := range records {
					var record observedCleanup
					require.NoError(t, json.Unmarshal(data, &record))
					require.Equal(t, old.SessionID, record.Lease.SessionID)
					require.True(t, sameTenure(old, record.Lease))
				}
				// Force the worker fixture to reuse the ID on a real second create.
				a.next = 0
				nextID, _, err := first.Create(ctx, "new offer", "a")
				require.NoError(t, err)
				require.Equal(t, id, nextID)
				next, err := store.Get(ctx, id)
				require.NoError(t, err)
				require.Greater(t, next.Epoch, old.Epoch)
				frame := framecache.Frame{Track: framecache.Track{Kind: "video", SSRC: 1}, Keyframe: true, Packets: []framecache.Packet{{Marker: true, Payload: []byte("successor")}}}
				require.NoError(t, cache.Append(ctx, id, frame))

				// Abandon the first controller without releasing its authority.
				oldAuthority := first.restart.guard.Load().lease
				_, err = journal.RenewControl(ctx, oldAuthority, time.Millisecond)
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					_, err := journal.CleanupRecords(ctx, oldAuthority)
					return errors.Is(err, sessionstore.ErrLeaseLost)
				}, time.Second, time.Millisecond)
				freshRelay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: &fakeRelay{}}, blocked: true}
				fresh := New(freshRelay, store)
				fresh.config.FrameCache = cache
				require.NoError(t, fresh.Register("a", a.addr, a))
				authorizeTestControl(t, fresh)
				fresh.SetRelayReady(true)
				require.NoError(t, fresh.rebuild(ctx, nil))
				status, err := fresh.Status(ctx)
				require.NoError(t, err)
				require.Len(t, status.Calls, 1)
				require.Equal(t, next.Epoch, status.Calls[0].Epoch)

				records, err = journal.CleanupRecords(ctx, fresh.restart.guard.Load().lease)
				require.NoError(t, err)
				require.Len(t, records, 1)
				freshRelay.blocked = false
				fresh.reconcileOwnership(ctx)
				require.Len(t, freshRelay.forgottenTenures, 1, "successor control still owes the old route")
				require.True(t, sameTenure(old, freshRelay.forgottenTenures[0]))
				fresh.reconcileOwnership(ctx)
				require.Len(t, freshRelay.forgottenTenures, 1, "acknowledged cleanup is complete")
				records, err = journal.CleanupRecords(ctx, fresh.restart.guard.Load().lease)
				require.NoError(t, err)
				require.Empty(t, records)
				current, err := store.Get(ctx, id)
				require.NoError(t, err)
				require.True(t, sameTenure(next, current))
				frames, err := cache.Current(ctx, id, frame.Track)
				require.NoError(t, err)
				require.Len(t, frames, 1)
				require.Equal(t, frame.Packets, frames[0].Packets)
			})
		})
	}
}

func TestCreateAdoptionRetainsCurrentTenureAndRelay(t *testing.T) {
	p, a, _, _ := setup(t)
	first, err := p.store.Claim(t.Context(), "seen", a.OwnerID(), time.Minute)
	require.NoError(t, err)
	c := p.adoptCreatedCall(first, "initial")
	later, err := p.store.Transfer(t.Context(), first, p.ownerID(p.workers["b"]), time.Minute)
	require.NoError(t, err)
	require.Same(t, c, p.adoptCreatedCall(later, "later"))
	require.Same(t, c, p.adoptCreatedCall(first, "stale"))
	require.Equal(t, later, c.lease)
	require.Equal(t, "initial", c.relaySlot)
}

func TestCreateWithoutLeaseReplyTracksStoreTenure(t *testing.T) {
	p, _, _, _ := setup(t)
	reply, err := p.create(t.Context(), CreateInput{Offer: "offer", Worker: "a"}, "", sessionstore.ControlLease{})
	require.NoError(t, err)
	require.Zero(t, reply.Lease.Epoch)
	current, err := p.store.Get(t.Context(), reply.ID)
	require.NoError(t, err)
	c, err := p.lookup(reply.ID)
	require.NoError(t, err)
	require.Equal(t, current, c.lease)
}

type observedJournalFault struct {
	*sessionstore.Memory
	failWrite bool
	failClear bool
	entered   chan struct{}
	proceed   chan struct{}
}

func (s *observedJournalFault) PutCleanupRecord(ctx context.Context, authority sessionstore.ControlLease, key string, data json.RawMessage) error {
	if len(data) != 0 && s.entered != nil {
		close(s.entered)
		select {
		case <-s.proceed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if len(data) != 0 && s.failWrite || len(data) == 0 && s.failClear {
		return sessionstore.ErrTransient
	}
	return s.Memory.PutCleanupRecord(ctx, authority, key, data)
}

func TestObservedCleanupWaitsForJournalAndRetriesClear(t *testing.T) {
	p, _, _, r := setup(t)
	s := &observedJournalFault{Memory: p.store.(*sessionstore.Memory), failWrite: true}
	p.store = s
	relay := &terminalTenureRelay{fakeRelay: r}
	p.SetRelay(relay)
	authorizeTestControl(t, p)
	ctx := t.Context()
	id, _, err := p.Create(ctx, "offer", "a")
	require.NoError(t, err)
	old, err := s.Get(ctx, id)
	require.NoError(t, err)
	require.NoError(t, s.Release(ctx, old))
	p.reconcileOwnership(ctx)
	require.Empty(t, relay.forgottenTenures)
	require.Len(t, p.restart.cleanups, 1)
	s.failWrite, s.failClear = false, true
	for _, job := range p.restart.cleanups {
		job.cleanupAfter = time.Time{}
	}
	p.reconcileOwnership(ctx)
	require.Len(t, relay.forgottenTenures, 1)
	rows, err := s.CleanupRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	s.failClear = false
	for _, job := range p.restart.cleanups {
		job.cleanupAfter = time.Time{}
	}
	p.reconcileOwnership(ctx)
	require.Len(t, relay.forgottenTenures, 2)
	require.True(t, sameTenure(old, relay.forgottenTenures[1]))
	rows, err = s.CleanupRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestAdmissionDuringTerminalJournalKeepsNewIncarnation(t *testing.T) {
	p, a, _, r := setup(t)
	s := &observedJournalFault{Memory: p.store.(*sessionstore.Memory), entered: make(chan struct{}), proceed: make(chan struct{})}
	p.store = s
	p.SetRelay(&terminalTenureRelay{fakeRelay: r})
	authorizeTestControl(t, p)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	id, _, err := p.Create(ctx, "offer", "a")
	require.NoError(t, err)
	old, err := s.Get(ctx, id)
	require.NoError(t, err)
	require.NoError(t, s.Release(ctx, old))
	done := make(chan struct{})
	go func() { defer close(done); p.reconcileOwnership(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-s.entered:
	case <-ctx.Done():
		t.Fatal("terminal observation did not reach the journal")
	}
	a.next = 0
	newID, _, err := p.Create(ctx, "second offer", "a")
	require.NoError(t, err)
	require.Equal(t, id, newID)
	close(s.proceed)
	<-done
	p.reconcileOwnership(ctx)
	status, err := p.Status(ctx)
	require.NoError(t, err)
	require.Len(t, status.Calls, 1)
	require.Greater(t, status.Calls[0].Epoch, old.Epoch)
}

func TestObservedWorkerEndRestoresCommittedRelaySlot(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	first, _ := handoffPlane(t, store, true)
	old := handoffCalls(t, first, 2)[1]
	authorizeTestControl(t, first)
	require.NoError(t, store.Release(ctx, old))
	_, err := first.Status(ctx)
	require.NoError(t, err)
	// Stop after recording the obligation and before any relay cleanup.
	require.NoError(t, first.ReleaseControl(ctx))
	next, relays := handoffPlane(t, store, true)
	authorizeTestControl(t, next)
	require.NoError(t, next.rebuild(ctx, nil))
	next.reconcileOwnership(ctx)
	require.Equal(t, []string{fmt.Sprintf("forget-%d", old.Epoch)}, relays[1].commands[old.SessionID])
	require.Empty(t, relays[0].commands)
}

func TestRestoredCleanupRetriesBlockedRelayWithoutRepeatingLoss(t *testing.T) {
	p, a, _, r := setup(t)
	relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}
	p.SetRelay(relay)
	authorizeTestControl(t, p)
	ctx := t.Context()
	lease, err := p.store.Claim(ctx, "already-ended", a.OwnerID(), time.Minute)
	require.NoError(t, err)
	require.NoError(t, p.store.Release(ctx, lease))
	d := observedCleanup{Lease: lease, Slots: []string{""}}
	require.NoError(t, d.persist(ctx, p.restart.cleanupJournal, p.restart.guard.Load().lease))
	p.SetRelayReady(true)
	require.NoError(t, p.rebuild(ctx, nil))
	p.reconcileOwnership(ctx)
	require.Len(t, relay.forgottenTenures, 1)
	p.reconcileOwnership(ctx)
	require.Len(t, relay.forgottenTenures, 1)
	records, err := p.restart.cleanupJournal.CleanupRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Contains(t, records, d.key())
	status, err := p.Status(ctx)
	require.NoError(t, err)
	require.Zero(t, status.LostCount)
	require.Empty(t, status.Calls)
}

func TestObservedEndAfterUnseenTransferCleansMarker(t *testing.T) {
	for _, managed := range []bool{true, false} {
		t.Run(fmt.Sprintf("managed=%t", managed), func(t *testing.T) {
			p, _, b, r := setup(t)
			relay := &terminalTenureRelay{fakeRelay: r}
			p.SetRelay(relay)
			if managed {
				authorizeTestControl(t, p)
			}
			ctx := t.Context()
			id, _, err := p.Create(ctx, "offer", "a")
			require.NoError(t, err)
			old, err := p.store.Get(ctx, id)
			require.NoError(t, err)
			moved, err := p.store.Transfer(ctx, old, b.OwnerID(), time.Minute)
			require.NoError(t, err)
			require.NoError(t, p.store.Release(ctx, moved))
			if managed {
				status, err := p.Status(ctx)
				require.NoError(t, err)
				require.Empty(t, status.Calls)
				require.Equal(t, 1, status.Rebuild.PendingCleanups)
				require.NoError(t, p.ReleaseControl(ctx))
				p = New(relay, p.store)
				authorizeTestControl(t, p)
				p.SetRelayReady(true)
				require.NoError(t, p.rebuild(ctx, nil))
			}
			p.reconcileOwnership(ctx)
			var epochs []uint64
			for _, lease := range relay.forgottenTenures {
				epochs = append(epochs, lease.Epoch)
			}
			require.Contains(t, epochs, moved.Epoch)
			if managed {
				require.Contains(t, epochs, old.Epoch)
			}
		})
	}
}

func TestObservedEndWithFullJournalStillCleans(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			p, a, _, r := setup(t)
			fault := &observedJournalFault{Memory: p.store.(*sessionstore.Memory)}
			p.store = fault
			relay := &terminalTenureRelay{fakeRelay: r}
			p.SetRelay(relay)
			cache := framecache.NewMemory(framecache.Limits{})
			p.config.FrameCache = cache
			ctx := t.Context()
			// Legacy admissions have no reserved cleanup capacity.
			id, _, err := p.Create(ctx, "offer", "a")
			require.NoError(t, err)
			authorizeTestControl(t, p)
			journal := p.restart.cleanupJournal
			authority := p.restart.guard.Load().lease
			started := time.Now()
			authority, err = journal.RenewControl(ctx, authority, 30*time.Second)
			require.NoError(t, err)
			p.restart.guard.Store(&controlGuard{lease: authority, deadline: started.Add(30 * time.Second)})
			for key, data := range fullCleanupRows(t, a.addr) {
				require.NoError(t, journal.PutCleanupRecord(ctx, authority, key, data))
			}
			_, _, err = p.Create(ctx, "full", "a")
			require.ErrorIs(t, err, ErrAtCapacity)
			require.Equal(t, 1, a.next)
			l, err := p.store.Get(ctx, id)
			require.NoError(t, err)
			frame := framecache.Frame{Track: framecache.Track{Kind: "video", SSRC: 3}, Keyframe: true, Packets: []framecache.Packet{{Marker: true, Payload: []byte("terminal")}}}
			require.NoError(t, cache.Append(ctx, id, frame))
			require.NoError(t, p.store.Release(ctx, l))
			if retry {
				fault.failWrite = true
				p.reconcileOwnership(ctx)
				require.Empty(t, relay.forgottenTenures)
				fault.failWrite = false
				for _, c := range p.restart.cleanups {
					c.cleanupAfter = time.Time{}
				}
			}
			p.reconcileOwnership(ctx)
			require.Len(t, relay.forgottenTenures, 1)
			require.True(t, sameTenure(l, relay.forgottenTenures[0]))
			frames, err := cache.Current(ctx, id, frame.Track)
			require.NoError(t, err)
			require.Empty(t, frames)
			require.Empty(t, p.restart.cleanups)
			rows, err := journal.CleanupRecords(ctx, authority)
			require.NoError(t, err)
			require.Len(t, rows, sessionstore.MaxCleanupRecords)
		})
	}
}

func TestRestoredCleanupReportsUnconfiguredSlot(t *testing.T) {
	p, a, _, r := setup(t)
	p.SetRelay(&terminalTenureRelay{fakeRelay: r})
	authorizeTestControl(t, p)
	ctx := t.Context()
	lease := sessionstore.Lease{SessionID: "missing-target", Worker: a.OwnerID(), Epoch: 42}
	d := observedCleanup{Lease: lease, Slots: []string{"removed-slot"}}
	require.NoError(t, d.persist(ctx, p.restart.cleanupJournal, p.restart.guard.Load().lease))
	p.SetRelayReady(true)
	require.NoError(t, p.rebuild(ctx, nil))
	p.reconcileOwnership(ctx)
	status := p.RebuildStatus()
	require.Equal(t, 1, status.PendingCleanups)
	require.Equal(t, 1, status.StuckCleanups)
	require.Contains(t, status.CleanupError, "removed-slot")
	require.Contains(t, status.CleanupError, "missing-target")
	rows, err := p.restart.cleanupJournal.CleanupRecords(ctx, p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Contains(t, rows, d.key())
}

func TestCleanupReceiptsSeparateSessionsSharingEpoch(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		p, a, _, r := setup(t)
		p.store = store
		relay := &terminalTenureRelay{fakeRelay: r}
		p.SetRelay(relay)
		authorizeTestControl(t, p)
		ctx := t.Context()
		journal := p.restart.cleanupJournal
		authority := p.restart.guard.Load().lease
		ids := []string{"short:session", strings.Repeat("s", 256)}
		for _, id := range ids {
			d := observedCleanup{Lease: sessionstore.Lease{SessionID: id, Epoch: 7, Worker: a.OwnerID()}, Slots: []string{""}}
			require.NoError(t, d.persist(ctx, journal, authority))
		}
		rows, err := journal.CleanupRecords(ctx, authority)
		require.NoError(t, err)
		for _, id := range ids {
			require.Contains(t, rows, "cleanup:observed:7:"+id)
		}
		p.SetRelayReady(true)
		require.NoError(t, p.rebuild(ctx, nil))
		p.reconcileOwnership(ctx)
		require.Len(t, relay.forgottenTenures, 2)
		rows, err = journal.CleanupRecords(ctx, authority)
		require.NoError(t, err)
		require.Empty(t, rows)
	})
}

func TestFullCleanupQueueStillSettlesReclaimedSession(t *testing.T) {
	for _, endSuccessor := range []bool{false, true} {
		t.Run(fmt.Sprintf("end_successor=%t", endSuccessor), func(t *testing.T) {
			p, a, _, r := setup(t)
			relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}
			p.SetRelay(relay)
			authorizeTestControl(t, p)
			ctx := t.Context()
			restoreFullCleanupQueue(t, p, a.addr)
			id, _, err := p.Create(ctx, "first", "a")
			require.NoError(t, err)
			old, err := p.store.Get(ctx, id)
			require.NoError(t, err)
			require.NoError(t, p.store.Release(ctx, old))
			p.reconcileOwnership(ctx)
			require.Len(t, p.restart.cleanups, sessionstore.MaxCleanupRecords)
			require.Len(t, relay.forgottenTenures, 1)
			a.next = 0
			newID, _, err := p.Create(ctx, "next", "a")
			require.NoError(t, err)
			require.Equal(t, id, newID)
			current, err := p.store.Get(ctx, id)
			require.NoError(t, err)
			require.Greater(t, current.Epoch, old.Epoch)
			status, err := p.Status(ctx)
			require.NoError(t, err)
			require.Len(t, status.Calls, 1)
			require.Equal(t, current.Epoch, status.Calls[0].Epoch)
			if endSuccessor {
				require.NoError(t, p.End(ctx, id))
				_, err = p.lookup(id)
				require.ErrorIs(t, err, ErrUnknownCall)
				intents, err := p.restart.store.ControlIntents(ctx)
				require.NoError(t, err)
				require.Empty(t, intents)
			}
			relay.blocked = false
			require.Eventually(t, func() bool {
				p.reconcileOwnership(ctx)
				return len(relay.forgottenTenures) > 1
			}, 3*time.Second, 20*time.Millisecond)
			require.Eventually(t, func() bool {
				p.reconcileOwnership(ctx)
				for _, l := range relay.forgottenTenures[1:] {
					if sameTenure(old, l) {
						return true
					}
				}
				return false
			}, 3*time.Second, 20*time.Millisecond)
			status, err = p.Status(ctx)
			require.NoError(t, err)
			if endSuccessor {
				require.Empty(t, status.Calls)
			} else {
				require.Len(t, status.Calls, 1)
				require.Equal(t, current.Epoch, status.Calls[0].Epoch)
			}
			require.Len(t, p.restart.cleanups, sessionstore.MaxCleanupRecords)
		})
	}
}

// Restoring 8,192 rows under the race detector can outlast the ordinary
// control TTL. These fixtures have no background lease keeper.
func restoreFullCleanupQueue(t *testing.T, p *Plane, addr netip.AddrPort) {
	t.Helper()
	started := time.Now()
	authority, err := p.restart.store.RenewControl(t.Context(), p.restart.guard.Load().lease, 30*time.Second)
	require.NoError(t, err)
	p.restart.guard.Store(&controlGuard{lease: authority, deadline: started.Add(30 * time.Second)})
	require.NoError(t, p.restoreObservedCleanups(fullCleanupRows(t, addr)))
}

func fullCleanupRows(t *testing.T, addr netip.AddrPort) map[string]json.RawMessage {
	t.Helper()
	rows := make(map[string]json.RawMessage, sessionstore.MaxCleanupRecords)
	for i := range sessionstore.MaxCleanupRecords {
		d := observedCleanup{Lease: sessionstore.Lease{SessionID: fmt.Sprintf("blocked-%d", i), Epoch: 7, Worker: testowner.ID("a")}, Slots: []string{"removed-slot"}}
		body, err := json.Marshal(d)
		require.NoError(t, err)
		rows[d.key()] = body
	}
	return rows
}

func TestAttachedEndShowsOnlyReclaimedCall(t *testing.T) {
	p, a, _, r := setup(t)
	p.SetRelay(&terminalTenureRelay{fakeRelay: r})
	authorizeTestControl(t, p)
	// Occupy all detached slots, forcing this observation to stay on its call.
	restoreFullCleanupQueue(t, p, a.addr)
	ctx := t.Context()
	id, _, err := p.Create(ctx, "first", "a")
	require.NoError(t, err)
	old, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	require.NoError(t, p.store.Release(ctx, old))
	status, err := p.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.Calls)
	c := p.calls[id]
	require.NotNil(t, c.observedCleanup)
	require.Contains(t, planeMetricsBody(p), "relais_control_active_calls 0\n")
	a.next = 0
	next, _, err := p.Create(ctx, "second", "a")
	require.NoError(t, err)
	require.Equal(t, id, next)
	status, err = p.Status(ctx)
	require.NoError(t, err)
	require.Len(t, status.Calls, 1)
	require.Greater(t, status.Calls[0].Epoch, old.Epoch)
	require.Contains(t, planeMetricsBody(p), "relais_control_active_calls 1\n")
	require.Same(t, c, p.calls[id])
}

func TestAttachedCleanupRetainsReclaimedTakeoverLoss(t *testing.T) {
	p, a, _, r := setup(t)
	relay := &unavailableCleanupRelay{terminalTenureRelay: &terminalTenureRelay{fakeRelay: r}, blocked: true}
	p.SetRelay(relay)
	authorizeTestControl(t, p)
	restoreFullCleanupQueue(t, p, a.addr)
	ctx := t.Context()
	id, _, err := p.Create(ctx, "first", "a")
	require.NoError(t, err)
	old, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	require.NoError(t, p.store.Release(ctx, old))
	_, err = p.Status(ctx)
	require.NoError(t, err)
	a.next = 0
	newID, _, err := p.Create(ctx, "second", "a")
	require.NoError(t, err)
	require.Equal(t, id, newID)
	next, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	source := p.workers["a"]
	expireObservedWorker(t, source)
	out := p.recovery.recover(ctx, source, next, time.Now())
	require.NotNil(t, out)
	require.True(t, out.Lost)
	c := p.calls[id]
	lost := c.lossLease
	require.GreaterOrEqual(t, lost.Epoch, next.Epoch)
	relay.blocked = false
	c.cleanupAfter = time.Time{}
	c.mu.Lock()
	p.cleanupExpired(ctx, c)
	c.mu.Unlock()
	require.True(t, c.cleanupPending, "successor still owes its own cleanup")
	intents, err := p.restart.store.ControlIntents(ctx)
	require.NoError(t, err)
	require.Len(t, intents, 1, "the takeover must remain recoverable")
	c.mu.Lock()
	p.cleanupExpired(ctx, c)
	c.mu.Unlock()
	require.NotContains(t, p.calls, id)
	ended, err := p.store.Get(ctx, id)
	require.ErrorIs(t, err, sessionstore.ErrEnded)
	require.True(t, sameTenure(lost, ended))
	p.reconcileOwnership(ctx) // settle the successor's detached exact-tenure debt
	require.True(t, sameTenure(lost, relay.forgottenTenures[len(relay.forgottenTenures)-1]))
	intents, err = p.restart.store.ControlIntents(ctx)
	require.NoError(t, err)
	require.Empty(t, intents)
}
