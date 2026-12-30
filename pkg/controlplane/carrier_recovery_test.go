package controlplane

import (
	"context"
	"net"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/pion/turn/v5"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Model committed worker generations and the
// caller's per-MID A reports, keeping the T3 store and recovery loop real.
type recoveryCarrierWorker struct {
	*relayProtocolWorker
	inv              mediaworker.InstalledSession
	commands         []sessionstore.CarrierRecord
	loseAck          bool
	answerCommits    int
	physicalReleases int
	allocation       net.PacketConn
}

func (w *recoveryCarrierWorker) Status(context.Context) (mediaworker.WorkerStatus, error) {
	return mediaworker.WorkerStatus{Instance: w.OwnerID().Instance, InventoryKnown: true, Inventory: []mediaworker.InstalledSession{w.inv}}, nil
}
func (w *recoveryCarrierWorker) CommitColdAnswer(context.Context, string) error {
	w.answerCommits++
	return nil
}
func (w *recoveryCarrierWorker) AbortCarrierRestart(ctx context.Context, cmd mediaworker.CarrierCommand) error {
	return w.AbortRelayRestart(ctx, cmd.Record.CallID, cmd.Record.Generation)
}
func (w *recoveryCarrierWorker) ReleaseCarrier(_ context.Context, cmd mediaworker.CarrierCommand) (sessionstore.CarrierRecord, error) {
	r := cmd.Record
	if w.inv.Carrier == nil || r.Generation != w.inv.Carrier.Generation || r.Nonce != w.inv.Carrier.Nonce {
		return sessionstore.CarrierRecord{}, mediaworker.ErrStaleTenure
	}
	w.commands = append(w.commands, r)
	if !w.inv.Carrier.Released {
		if err := w.allocation.Close(); err != nil {
			return sessionstore.CarrierRecord{}, err
		}
		w.physicalReleases++
		w.inv.Carrier.Released = true
	}
	if w.loseAck {
		w.loseAck = false
		return sessionstore.CarrierRecord{}, context.DeadlineExceeded
	}
	return r, nil
}

func openRecoveryAllocation(t *testing.T, provider StaticCarrierCredentials) net.PacketConn {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	cfg, err := provider.Mint(t.Context(), sessionstore.WakeReservation{})
	require.NoError(t, err)
	client, err := turn.NewClient(&turn.ClientConfig{Conn: conn, TURNServerAddr: cfg.Server.String(), Username: cfg.Username, Password: cfg.Password, RequestedAddressFamily: turn.RequestedAddressFamilyIPv4})
	require.NoError(t, err)
	t.Cleanup(client.Close)
	require.NoError(t, client.Listen())
	alloc, err := client.Allocate()
	require.NoError(t, err)
	t.Cleanup(func() { _ = alloc.Close() })
	return alloc
}

func TestColdCarrierRestartCuts(t *testing.T) {
	for _, cut := range []string{"turn_active_r1_pending", "r1_committed_without_A", "r1_A_later_than_outer", "A_durable_no_intent", "released_ACK_lost", "rollback_after_cutoff", "owner_gone", "allocation_gone", "R1_allocation_gone"} {
		t.Run(cut, func(t *testing.T) {
			forCarrierStores(t, func(t *testing.T, s carrierTestStore) {
				ctx := t.Context()
				w := &recoveryCarrierWorker{relayProtocolWorker: &relayProtocolWorker{fakeWorker: &fakeWorker{store: s, name: "cold", instance: "dial-out:one", addr: netip.MustParseAddrPort("127.0.0.1:17001")}}}
				provider, server, counted := localColdTURN(t)
				w.allocation = openRecoveryAllocation(t, provider)
				open := func() *Plane {
					p := New(&fakeRelay{}, s)
					require.NoError(t, p.register("cold", w.addr, w, w.instance, "", false))
					authorizeLongControl(t, p)
					return p
				}
				first := open()
				guard := first.restart.guard.Load().lease
				id := "turnabcdefghijklmnop"
				alloc := sessionstore.CarrierAllocation{Nonce: "original-allocation", SlotEpoch: 1, Public: w.allocation.LocalAddr().(*net.UDPAddr).AddrPort(), Private: w.addr}
				l, err := s.ClaimCarrier(ctx, guard, id, w.OwnerID(), time.Minute, alloc)
				require.NoError(t, err)
				w.inv = mediaworker.InstalledSession{ID: id, Owner: l.Worker, Epoch: l.Epoch, Carrier: &mediaworker.CarrierInventory{CarrierAllocation: alloc, AnswerCommitted: true}}
				rec, at, err := s.Carrier(ctx, id)
				require.NoError(t, err)
				switch cut {
				case "owner_gone":
					require.NoError(t, w.allocation.Close())
					require.NoError(t, s.Release(ctx, l))
				case "allocation_gone":
					require.NoError(t, w.allocation.Close())
					w.inv.Carrier = nil
				default:
					pending := at
					pending.Pending = "r1"
					attempt := rec
					attempt.Generation = 1
					attempt.AttemptEpoch = guard.Epoch
					attempt.OuterBy = time.Now().Add(time.Minute).UnixMilli()
					if cut == "r1_A_later_than_outer" {
						attempt.OuterBy = time.Now().UnixMilli()
					}
					attempt.PreSwitchBy = attempt.OuterBy - 2000
					require.NoError(t, s.CASCarrier(ctx, guard, at, pending, rec, attempt))
					if cut == "turn_active_r1_pending" {
						require.NoError(t, first.reconcileCarrier(ctx, id))
						_, same, err := s.Carrier(ctx, id)
						require.NoError(t, err)
						require.Equal(t, pending, same)
					}
					if cut != "turn_active_r1_pending" {
						at = sessionstore.RelayAssignment{Slot: "r1", Generation: 1}
						require.NoError(t, s.CommitRelay(ctx, l, pending, at))
						w.inv.Carrier.Generation = 1
						_, base, e := s.RelayConfirmation(ctx, id)
						require.NoError(t, e)
						proof := base
						bound := time.Now().Add(300 * time.Millisecond)
						if cut == "r1_A_later_than_outer" {
							bound = time.Now().Add(time.Minute)
						}
						proof.Attempt = &sessionstore.RelayAttempt{Generation: 1, From: rec.Slot, Slot: "r1", Kind: "planned", Phase: sessionstore.RelayPhaseSwitched, Required: []string{"audio", "video"}, Decoded: []string{"audio"}, StoreBound: bound, StoreDeadline: time.UnixMilli(attempt.OuterBy)}
						if cut != "r1_committed_without_A" && cut != "r1_A_later_than_outer" {
							proof.Attempt.Decoded = append(proof.Attempt.Decoded, "video")
						}
						require.NoError(t, s.CASRelayConfirmation(ctx, id, at, base, proof, time.Time{}, time.Time{}))
						if cut == "released_ACK_lost" || cut == "rollback_after_cutoff" {
							release := attempt
							release.Release = sessionstore.CarrierReleasing
							release.ReleaseAfter = time.Now().Add(-time.Second).UnixMilli()
							require.NoError(t, s.CASCarrier(ctx, guard, at, at, attempt, release))
							w.loseAck = true
							require.ErrorIs(t, first.reconcileCarrier(ctx, id), context.DeadlineExceeded)
							if cut == "rollback_after_cutoff" {
								rollback, staged := at, release
								rollback.Pending = rec.Slot
								staged.Generation, staged.Release = 2, sessionstore.CarrierActive
								require.NoError(t, s.CASCarrier(ctx, guard, at, rollback, release, staged))
							}
						}
						if cut == "R1_allocation_gone" {
							require.NoError(t, w.allocation.Close())
							w.inv.Carrier = nil
						}
					}
				}
				first.BeginShutdown()
				require.NoError(t, s.ReleaseControl(ctx, guard))
				next := open()
				next.adoptCreatedCall(l, "")
				next.config.CarrierReleaseGrace = 200 * time.Millisecond
				require.NoError(t, next.reconcileCarrier(ctx, id))
				result, a, err := s.Carrier(ctx, id)
				require.NoError(t, err)
				require.Equal(t, alloc, result.CarrierAllocation)
				switch cut {
				case "r1_A_later_than_outer":
					require.EqualValues(t, 2, result.Generation)
					require.Equal(t, rec.Slot, a.Pending, "first reconcile after the outer deadline stages rollback")
				case "turn_active_r1_pending", "r1_committed_without_A":
					require.NoError(t, next.commitColdAnswer(ctx, id))
					require.Zero(t, w.answerCommits, "matching committed inventory settles the handoff after restart")
					if cut == "r1_committed_without_A" {
						require.Empty(t, a.Pending)
						require.Empty(t, w.commands, "partial A cannot release")
						require.Eventually(t, func() bool {
							if e := next.reconcileCarrier(ctx, id); e != nil {
								return false
							}
							result, a, err = s.Carrier(ctx, id)
							return err == nil && a.Pending == rec.Slot
						}, 2*time.Second, 10*time.Millisecond)
					}
					require.Equal(t, rec.Slot, a.Pending)
					require.EqualValues(t, 2, result.Generation)
					c, err := next.lookup(id)
					require.NoError(t, err)
					require.EqualValues(t, 2, c.relayEvent.Generation)
					require.Equal(t, rec.Slot, c.relayEvent.Slot)
					require.NoError(t, s.CommitRelay(ctx, l, a, sessionstore.RelayAssignment{Slot: rec.Slot, Generation: 2}))
					w.inv.Carrier.Generation = 2
					active, before, err := s.RelayConfirmation(ctx, id)
					require.NoError(t, err)
					require.False(t, before.Confirmed(active))
					confirmed := before
					report := *before.Attempt
					report.Required = []string{"audio", "video"}
					report.Decoded = []string{"audio", "video"}
					report.Phase = sessionstore.RelayPhaseSwitched
					confirmed.Attempt = &report
					require.NoError(t, s.CASRelayConfirmation(ctx, id, active, before, confirmed, time.Time{}, time.Time{}))
					_, saved, err := s.RelayConfirmation(ctx, id)
					require.NoError(t, err)
					require.True(t, saved.Confirmed(active))
					t.Run("confirmed_rollback_retry", func(t *testing.T) {
						owner := next.workers[w.name]
						next.relaySet = map[string]RelayBinding{"r1": {epoch: 1, pairs: map[*registration]relayPairAck{owner: {epoch: 1, instance: owner.instance}}}}
						now, err := s.Clock(ctx, id)
						require.NoError(t, err)
						step := func(elapsed time.Duration, nominated bool, wanted string) {
							t.Helper()
							w.inv.Carrier.Nominated = nominated
							require.NoError(t, next.tryCarrierChange(ctx, next.restart.guard.Load().lease, l, active, result, w.inv.Carrier, now.Add(elapsed)))
							rec, assignment, err := s.Carrier(ctx, id)
							require.NoError(t, err)
							require.Equal(t, wanted, assignment.Pending)
							if wanted != "" {
								require.EqualValues(t, 3, rec.Generation)
								require.EqualValues(t, 3, c.relayEvent.Generation)
							}
						}
						step(0, true, "")
						step(time.Second-time.Millisecond, true, "")
						step(time.Second, false, "")
						step(time.Second, true, "r1")
					})
					require.Equal(t, 0, w.physicalReleases)
					require.Equal(t, 1, server.AllocationCount())
				case "A_durable_no_intent":
					require.Equal(t, sessionstore.CarrierReleasing, result.Release)
					require.Empty(t, w.commands)
					require.NoError(t, next.reconcileCarrier(ctx, id))
					require.Empty(t, w.commands, "release grace")
					require.Eventually(t, func() bool { return next.reconcileCarrier(ctx, id) == nil && w.physicalReleases == 1 }, 2*time.Second, 10*time.Millisecond)
					got, _, err := s.Carrier(ctx, id)
					require.NoError(t, err)
					require.Equal(t, sessionstore.CarrierReleased, got.Release)
				case "released_ACK_lost":
					require.Equal(t, sessionstore.CarrierReleased, result.Release)
					require.Len(t, w.commands, 2)
					require.Equal(t, w.commands[0], w.commands[1])
					require.Equal(t, 1, w.physicalReleases)
				case "rollback_after_cutoff":
					require.Equal(t, sessionstore.CarrierReleased, result.Release)
					require.NoError(t, next.reconcileCarrier(ctx, id))
					_, settled, err := s.Carrier(ctx, id)
					require.NoError(t, err)
					require.Equal(t, sessionstore.RelayAssignment{Slot: "r1", Generation: 2}, settled)
					c, err := next.lookup(id)
					require.NoError(t, err)
					require.Nil(t, c.relayEvent)
					require.Equal(t, 1, w.physicalReleases)
				case "R1_allocation_gone":
					require.Empty(t, result.End)
					require.Equal(t, sessionstore.CarrierReleased, result.Release)
					_, err = s.Get(ctx, id)
					require.NoError(t, err)
				default:
					require.Equal(t, sessionstore.ColdPathUnreachable, result.End)
				}
				require.EqualValues(t, 1, counted.count.Load())
			})
		})
	}
}

func TestCarrierEndsOneMinuteBeforeFunctionLimit(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, s carrierTestStore) {
		ctx := t.Context()
		const id = "turnabcdefghijklmnop"
		w := &recoveryCarrierWorker{relayProtocolWorker: &relayProtocolWorker{fakeWorker: &fakeWorker{store: s, name: "cold", instance: "dial-out:one", addr: netip.MustParseAddrPort("127.0.0.1:17003")}}}
		p := NewWithConfig(&fakeRelay{}, s, Config{CarrierMaxLifetime: 10 * time.Minute})
		require.NoError(t, p.register("cold", w.addr, w, w.instance, "", false))
		authorizeLongControl(t, p)
		alloc := sessionstore.CarrierAllocation{Nonce: "standalone", SlotEpoch: 1, Public: w.addr, Private: w.addr}
		lease, err := s.ClaimCarrier(ctx, p.restart.guard.Load().lease, id, w.OwnerID(), time.Minute, alloc)
		require.NoError(t, err)
		p.adoptCreatedCall(lease, "turn:"+id)
		w.inv = mediaworker.InstalledSession{ID: id, Owner: lease.Worker, Epoch: lease.Epoch, Carrier: &mediaworker.CarrierInventory{CarrierAllocation: alloc, WorkerAge: 9*time.Minute - time.Millisecond, AnswerCommitted: true, Nominated: true}}
		require.NoError(t, p.reconcileCarrier(ctx, id))
		_, err = s.Get(ctx, id)
		require.NoError(t, err)
		w.inv.Carrier.WorkerAge = 9 * time.Minute
		require.NoError(t, p.reconcileCarrier(ctx, id))
		rec, at, err := s.Carrier(ctx, id)
		require.NoError(t, err)
		require.Equal(t, sessionstore.CarrierFunctionLimit, rec.End)
		require.Empty(t, at.Pending)
		_, err = s.Get(ctx, id)
		require.ErrorIs(t, err, sessionstore.ErrEnded)
		events := httptest.NewRecorder()
		p.Handler().ServeHTTP(events, httptest.NewRequest("GET", "/calls/"+id+"/events", nil))
		require.Contains(t, events.Body.String(), sessionstore.CarrierFunctionLimit)
	})
}

// A controller that resumes after both deadlines must retire the old
// generation without offering a rollback whose recovery time already ran out.
// A relay that was told to stop exits even after a call withdrew the stop. The
// call stays on its allocation until that relay's replacement is enrolled.
func TestCarrierChangeWaitsForStoppedRelay(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, s carrierTestStore) {
		ctx := t.Context()
		w := &recoveryCarrierWorker{relayProtocolWorker: &relayProtocolWorker{fakeWorker: &fakeWorker{store: s, name: "cold", instance: "dial-out:one", addr: netip.MustParseAddrPort("127.0.0.1:17001")}}}
		p := NewWithConfig(&fakeRelay{}, s, Config{IdleQuietInterval: time.Minute})
		require.NoError(t, p.register("cold", w.addr, w, w.instance, "", false))
		authorizeLongControl(t, p)
		relaunched := leaveRetirementMarkers(t, p)
		guard, id := p.restart.guard.Load().lease, "turnabcdefghijklmnop"
		l, err := s.ClaimCarrier(ctx, guard, id, w.OwnerID(), time.Minute, sessionstore.CarrierAllocation{Nonce: "allocation", SlotEpoch: 1, Public: netip.MustParseAddrPort("127.0.0.1:17002"), Private: w.addr})
		require.NoError(t, err)
		owner := p.workers["cold"]
		p.relaySet = map[string]RelayBinding{"r1": {epoch: 1, pairs: map[*registration]relayPairAck{owner: {epoch: 1, instance: owner.instance}}}}
		change := func() string {
			t.Helper()
			rec, at, err := s.Carrier(ctx, id)
			require.NoError(t, err)
			require.NoError(t, p.tryCarrierChange(ctx, guard, l, at, rec, &mediaworker.CarrierInventory{AnswerCommitted: true, Nominated: true}, time.Now()))
			_, at, err = s.Carrier(ctx, id)
			require.NoError(t, err)
			return at.Pending
		}
		require.Empty(t, change())
		relaunched()
		require.Equal(t, "r1", change())
	})
}

func TestCarrierExpiredRollbackNeverPublishes(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, s carrierTestStore) {
		ctx := t.Context()
		const id = "turnabcdefghijklmnop"
		w := &recoveryCarrierWorker{relayProtocolWorker: &relayProtocolWorker{fakeWorker: &fakeWorker{store: s, name: "cold", instance: "dial-out:one", addr: netip.MustParseAddrPort("127.0.0.1:17003")}}}
		p := New(&fakeRelay{}, s)
		require.NoError(t, p.register("cold", w.addr, w, w.instance, "", false))
		authorizeLongControl(t, p)
		guard := p.restart.guard.Load().lease
		alloc := sessionstore.CarrierAllocation{Nonce: "retained", SlotEpoch: 1, Public: w.addr, Private: w.addr}
		lease, err := s.ClaimCarrier(ctx, guard, id, w.OwnerID(), time.Minute, alloc)
		require.NoError(t, err)
		c := p.adoptCreatedCall(lease, "turn:"+id)
		w.inv = mediaworker.InstalledSession{ID: id, Owner: lease.Worker, Epoch: lease.Epoch, Carrier: &mediaworker.CarrierInventory{CarrierAllocation: alloc, AnswerCommitted: true}}
		rec, at, err := s.Carrier(ctx, id)
		require.NoError(t, err)
		pending, attempt := at, rec
		pending.Pending = "r1"
		attempt.Generation, attempt.AttemptEpoch = 1, guard.Epoch
		now, err := s.Clock(ctx, id)
		require.NoError(t, err)
		attempt.OuterBy = now.Add(-relayRecoveryLimit - time.Second).UnixMilli()
		attempt.PreSwitchBy = attempt.OuterBy - 2000
		require.NoError(t, s.CASCarrier(ctx, guard, at, pending, rec, attempt))
		require.NoError(t, p.reconcileCarrier(ctx, id))
		got, _, err := s.Carrier(ctx, id)
		require.NoError(t, err)
		require.Equal(t, sessionstore.CarrierRecoveryFailed, got.End)
		require.Nil(t, c.relayEvent)
		_, err = s.Get(ctx, id)
		require.ErrorIs(t, err, sessionstore.ErrEnded)
	})
}
