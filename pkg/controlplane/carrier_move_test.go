package controlplane

import (
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// A host can refuse the call from a function worker again and again, while
// another one can take it before the function's lifetime ends.
func TestReleasedCarrierMovePrefersAnotherHost(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hosts   []string
		refuse  []string // the hosts that refuse each move
		drained string
		tries   []string // the host of each try, or "" while every host is full
		busy    int      // the try from which host a has more calls than host b
	}{
		{"other host takes it", []string{"a", "b"}, []string{"a"}, "", []string{"a", "b"}, 0},
		{"third host takes it", []string{"a", "b", "c"}, []string{"a", "b"}, "", []string{"a", "b", "c"}, 0},
		{"every host refuses", []string{"a", "b"}, []string{"a", "b"}, "", []string{"a", "b", "a", "b"}, 0},
		{"the last refuser has fewer calls", []string{"a", "b"}, []string{"a", "b"}, "", []string{"a", "b", "a", "b"}, 3},
		{"every host is full after a refusal", []string{"a", "b"}, []string{"a"}, "", []string{"a", "", "b"}, 0},
		{"other host takes no calls", []string{"a", "b"}, []string{"a"}, "b", []string{"a", "a", "a"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forCarrierStores(t, func(t *testing.T, s carrierTestStore) {
				ctx := t.Context()
				p := New(&fakeRelay{}, s)
				p.config.CarrierCredentials, p.config.CarrierWorker = StaticCarrierCredentials{}, "cold"
				workers := map[string]*budgetRetryWorker{}
				pairs := map[*registration]relayPairAck{}
				for i, name := range append([]string{"cold"}, tc.hosts...) {
					w := &budgetRetryWorker{fakeWorker: &fakeWorker{name: name, instance: "dial-out:" + name, store: s, addr: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(17001+i)), running: map[string]bool{}}}
					require.NoError(t, p.register(name, w.addr, w, w.instance, "", true))
					workers[name], pairs[p.workers[name]] = w, relayPairAck{epoch: 1, instance: w.instance}
				}
				p.relaySet = map[string]RelayBinding{"r1": {Relay: &fakeRelay{}, epoch: 1, pairs: pairs}}
				authorizeLongControl(t, p)
				for _, name := range tc.refuse {
					workers[name].refuse.Store(true)
				}
				if tc.drained != "" {
					require.NoError(t, p.MarkDraining(tc.drained))
				}

				// The call changed to the relay, and its allocation is released.
				const id = "turnabcdefghijklmnop"
				guard, cold := p.restart.guard.Load().lease, workers["cold"]
				lease, err := s.ClaimCarrier(ctx, guard, id, cold.OwnerID(), time.Minute, sessionstore.CarrierAllocation{Nonce: "allocation", SlotEpoch: 1, Public: cold.addr, Private: cold.addr})
				require.NoError(t, err)
				rec, at, err := s.Carrier(ctx, id)
				require.NoError(t, err)
				pending, changed := at, rec
				pending.Pending, changed.Generation = "r1", 1
				require.NoError(t, s.CASCarrier(ctx, guard, at, pending, rec, changed))
				at = sessionstore.RelayAssignment{Slot: "r1", Generation: 1}
				require.NoError(t, s.CommitRelay(ctx, lease, pending, at))
				released := changed
				released.Release = sessionstore.CarrierReleased
				require.NoError(t, s.CASCarrier(ctx, guard, at, at, changed, released))
				cold.running[id] = true
				c := p.adoptCreatedCall(lease, "r1")

				tries := map[string]int64{}
				for i, name := range tc.tries {
					c.carrierMoveAfter = time.Time{}
					if i+1 == tc.busy {
						p.workers["a"].reserved = 5
					}
					if name == "" {
						p.config.WorkerCallCap = 1
						for _, host := range tc.hosts {
							p.workers[host].reserved++
						}
						require.ErrorIs(t, p.moveReleasedCarrier(ctx, id), ErrAtCapacity)
						p.config.WorkerCallCap = 0
						for _, host := range tc.hosts {
							p.workers[host].reserved--
						}
						continue
					}
					err := p.moveReleasedCarrier(ctx, id)
					tries[name]++
					for _, host := range tc.hosts {
						require.Equal(t, tries[host], workers[host].attempts.Load(), "try %d on host %s", i+1, host)
					}
					if workers[name].refuse.Load() {
						require.ErrorIs(t, err, mediaworker.ErrMoveBudget)
						require.True(t, cold.runs(id))
					} else {
						require.NoError(t, err)
						require.True(t, workers[name].runs(id))
						require.Empty(t, c.carrierRefusedBy)
						// The refusal of a later move between hosts is not one of these.
						_, err = p.Move(ctx, id, "a")
						require.ErrorIs(t, err, mediaworker.ErrMoveBudget)
						require.Empty(t, c.carrierRefusedBy)
					}
				}
			})
		})
	}
}
