package controlplane

import (
	"context"
	"net/netip"
	"testing"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func relaySlotStatus(t *testing.T, p *Plane, name string) RelayStatus {
	t.Helper()
	status, err := p.Status(t.Context())
	require.NoError(t, err)
	for _, s := range status.Relays {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("relay slot %s missing from status", name)
	return RelayStatus{}
}

// slotlessRelay is a relay started without -relay-slot: it holds the lease but
// skips the slot's assignment checks.
type slotlessRelay struct{ *admissionRelay }

func (r slotlessRelay) Status(ctx context.Context) (relay.RelayStatus, error) {
	status, err := r.admissionRelay.Status(ctx)
	status.Slot = ""
	return status, err
}

// #544: a -relay name that differs from the slot the relay serves is refused
// with a named reason in GET /status. Before, a typo surfaced only as the
// store's "session not found" and a swap as "relay change unsupported"; a
// relay without -relay-slot was admitted.
func TestRelaySlotMismatchIsRefusedWithNamedReason(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bindings func([]*admissionRelay) []RelayBinding
		refused  map[string]string
	}{
		{"typo", func(r []*admissionRelay) []RelayBinding {
			return []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: r[0]}, {Slot: mediaworker.RelaySlot{ID: "rx"}, Relay: r[1]}}
		}, map[string]string{"rx": `relay listed as "rx" serves slot "r2"`}},
		{"swapped", func(r []*admissionRelay) []RelayBinding {
			return []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: r[1]}, {Slot: mediaworker.RelaySlot{ID: "r2"}, Relay: r[0]}}
		}, map[string]string{"r1": `relay listed as "r1" serves slot "r2"`, "r2": `relay listed as "r2" serves slot "r1"`}},
		{"slotless", func(r []*admissionRelay) []RelayBinding {
			return []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: slotlessRelay{r[0]}}, {Slot: mediaworker.RelaySlot{ID: "r2"}, Relay: r[1]}}
		}, map[string]string{"r1": `relay listed as "r1" serves no slot; start it with -relay-slot r1`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := sessionstore.NewMemory()
			relays := newAdmissionRelays(t, store)
			p := New(relays[0], store)
			p.ConfigureWorkerRegistration(fixtureCredential, false)
			bindings := tc.bindings(relays)
			require.NoError(t, p.ConfigureRelaySet(t.Context(), bindings))
			registerAdmissionWorker(t, p, store, relays[0].slot)
			for _, b := range bindings {
				registry := RelayWorkerRegistry{Slot: b.Slot.ID}
				err := registry.Sync(t.Context(), p, b.Relay.(interface {
					Status(context.Context) (relay.RelayStatus, error)
					RegisterOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error
				}))
				got := relaySlotStatus(t, p, b.Slot.ID)
				reason, refused := tc.refused[b.Slot.ID]
				if !refused {
					require.NoError(t, err)
					require.False(t, got.Pending)
					continue
				}
				require.ErrorIs(t, err, ErrRelaySlotMismatch)
				require.Equal(t, RelayStatus{Name: b.Slot.ID, Pending: true, Error: ErrRelaySlotMismatch.Error() + ": " + reason}, got)
			}
			if len(tc.refused) == 1 {
				// The matching slot still serves calls; the refused one never does.
				id := createAdmissionCall(t, p)
				for name := range tc.refused {
					require.NotEqual(t, name, relayStatusOf(t, p, id).Slot)
				}
			}
		})
	}
}
