package controlplane

import (
	"context"
	"net/netip"
	"sync/atomic"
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
		{"slotless in a two-relay set", func(r []*admissionRelay) []RelayBinding {
			return []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: slotlessRelay{r[0]}}, {Slot: mediaworker.RelaySlot{ID: "r2"}, Relay: r[1]}}
		}, map[string]string{"r1": `relay listed as "r1" did not report a slot; start it with -relay-slot r1 -relay-lease r1, or replace a relay binary older than slot reporting`}},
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

// misreportingRelay reports a configured slot override, as a replacement
// process started with the wrong -relay-slot would.
type misreportingRelay struct {
	*admissionRelay
	report atomic.Pointer[string]
}

func (r *misreportingRelay) Status(ctx context.Context) (relay.RelayStatus, error) {
	status, err := r.admissionRelay.Status(ctx)
	if slot := r.report.Load(); slot != nil {
		status.Slot = *slot
	}
	return status, err
}

// A misconfigured replacement of an admitted relay must invalidate the old
// instance's pairs before refusing, so no call is placed through the slot
// until a correctly configured replacement is admitted again.
func TestMisconfiguredRelayReplacementInvalidatesAdmittedSlot(t *testing.T) {
	store := sessionstore.NewMemory()
	relays := newAdmissionRelays(t, store)
	first := &misreportingRelay{admissionRelay: relays[0]}
	p := New(first, store)
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	require.NoError(t, p.ConfigureRelaySet(t.Context(), []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: first}, {Slot: mediaworker.RelaySlot{ID: "r2"}, Relay: relays[1]}}))
	registerAdmissionWorker(t, p, store, relays[0].slot)
	sync := func(slot string, r interface {
		Status(context.Context) (relay.RelayStatus, error)
		RegisterOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error
	}) error {
		registry := RelayWorkerRegistry{Slot: slot}
		return registry.Sync(t.Context(), p, r)
	}
	eligible := func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.relayPairLocked(p.workers["w"], "r1")
	}
	require.NoError(t, sync("r1", first))
	require.NoError(t, sync("r2", relays[1]))
	require.True(t, eligible())

	replaceAdmissionRelay(t, store, relays[0])
	wrong := "rx"
	first.report.Store(&wrong)
	require.ErrorIs(t, sync("r1", first), ErrRelaySlotMismatch)
	require.False(t, eligible(), "the replaced instance's pairs must not stay eligible")
	require.True(t, relaySlotStatus(t, p, "r1").Pending)
	for range 3 {
		require.Equal(t, "r2", relayStatusOf(t, p, createAdmissionCall(t, p)).Slot)
	}

	first.report.Store(nil)
	require.NoError(t, sync("r1", first))
	require.True(t, eligible(), "the corrected replacement joins again")
	require.Equal(t, RelayStatus{Name: "r1"}, relaySlotStatus(t, p, "r1"))
}

// The cold carrier configures one named relay. A v0.5.0 relay there reports no
// slot and is still admitted; a wrong reported slot is always refused.
func TestSingleConfiguredRelaySlotIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		report *string
		err    error
	}{{"slotless admitted", new(""), nil}, {"wrong slot refused", new("rx"), ErrRelaySlotMismatch}} {
		t.Run(tc.name, func(t *testing.T) {
			store := sessionstore.NewMemory()
			only := &misreportingRelay{admissionRelay: newAdmissionRelays(t, store)[0]}
			only.report.Store(tc.report)
			p := New(only, store)
			p.ConfigureWorkerRegistration(fixtureCredential, false)
			require.NoError(t, p.ConfigureRelaySet(t.Context(), []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: only}}))
			registerAdmissionWorker(t, p, store, only.slot)
			registry := RelayWorkerRegistry{Slot: "r1"}
			err := registry.Sync(t.Context(), p, only)
			if tc.err == nil {
				require.NoError(t, err)
				require.Equal(t, RelayStatus{Name: "r1"}, relaySlotStatus(t, p, "r1"))
				return
			}
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, RelayStatus{Name: "r1", Pending: true, Error: err.Error()}, relaySlotStatus(t, p, "r1"))
		})
	}
}
