package controlplane

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type carrierCleanupRelay struct {
	*admissionRelay
	forgotten []sessionstore.Lease
}

func (r *carrierCleanupRelay) ForgetSessionTenure(_ context.Context, l sessionstore.Lease) error {
	r.forgotten = append(r.forgotten, l)
	return nil
}

func TestColdCarrierTerminalCleanupResumesIdle(t *testing.T) {
	for _, cut := range []string{"observed", "restored_journal", "pending_R1"} {
		t.Run(cut, func(t *testing.T) {
			forCarrierStores(t, func(t *testing.T, s carrierTestStore) {
				ctx := t.Context()
				p := NewWithConfig(nil, s, Config{IdleQuietInterval: time.Minute})
				authorizeLongControl(t, p)
				guard := p.restart.guard.Load().lease
				leases := s.(sessionstore.RelayLeases)
				p.relaySet = map[string]RelayBinding{}
				for _, id := range []string{"r1", "r2"} {
					holder := sessionstore.RelayProcess{Owner: id, PID: 1, Start: "test", Host: "test", Namespace: "test", Executable: "test"}
					l, err := leases.ClaimRelay(ctx, id, holder, time.Minute)
					require.NoError(t, err)
					l, err = leases.ActivateRelay(ctx, l)
					require.NoError(t, err)
					r := &carrierCleanupRelay{admissionRelay: &admissionRelay{lease: l}}
					r.online.Store(true)
					p.relaySet[id] = RelayBinding{Slot: mediaworker.RelaySlot{ID: id}, Relay: r, instance: holder.Owner, epoch: l.Epoch}
				}
				id := "turnabcdefghijklmnop"
				a := sessionstore.CarrierAllocation{Nonce: "nonce", SlotEpoch: 1, Public: netip.MustParseAddrPort("192.0.2.1:25000"), Private: netip.MustParseAddrPort("127.0.0.1:24000")}
				l, err := s.ClaimCarrier(ctx, guard, id, sessionstore.OwnerID{Name: "cold", Instance: "dial-out:one"}, time.Minute, a)
				require.NoError(t, err)
				if cut == "pending_R1" {
					rec, at, err := s.Carrier(ctx, id)
					require.NoError(t, err)
					pending, next := at, rec
					pending.Pending = "r1"
					next.Generation = 1
					require.NoError(t, s.CASCarrier(ctx, guard, at, pending, rec, next))
				}
				require.NoError(t, s.Release(ctx, l))
				j := p.restart.cleanupJournal
				if cut != "restored_journal" {
					p.adoptCreatedCall(l, "turn:"+id)
				} else {
					d := observedCleanup{Lease: l, Slots: []string{"turn:" + id}}
					require.NoError(t, d.persist(ctx, j, guard))
					rows, err := j.CleanupRecords(ctx, guard)
					require.NoError(t, err)
					require.NoError(t, p.restoreObservedCleanups(rows))
				}
				var quiet idleWindow
				require.NoError(t, p.checkIdle(ctx, nil, &quiet))
				require.True(t, quiet.start.IsZero())
				for range 3 {
					p.reconcileOwnership(ctx)
				}
				rows, err := j.CleanupRecords(ctx, guard)
				require.NoError(t, err)
				require.Empty(t, rows)
				require.Empty(t, p.restart.cleanups)
				for slot, b := range p.relaySet {
					got := b.Relay.(*carrierCleanupRelay).forgotten
					if cut == "pending_R1" && slot == "r1" {
						require.Len(t, got, 1)
						require.True(t, sameTenure(l, got[0]))
					} else {
						require.Empty(t, got)
					}
				}
				require.NoError(t, p.checkIdle(ctx, nil, &quiet))
				require.False(t, quiet.start.IsZero())
				quiet.start = quiet.start.Add(-p.config.IdleQuietInterval)
				require.NoError(t, p.checkIdle(ctx, nil, &quiet))
				obs, err := s.(sessionstore.IdleStore).ObserveIdle(ctx, guard)
				require.NoError(t, err)
				require.True(t, obs.Proposed)
			})
		})
	}
}
