package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type registryRecorder struct {
	addresses []netip.AddrPort
	instance  string
	err       error
}

func (r *registryRecorder) RegisterOwner(_ context.Context, _ sessionstore.OwnerID, addr netip.AddrPort) error {
	r.addresses = append(r.addresses, addr)
	return r.err
}
func TestRelayRestartReRegistersOnlyLiveWorkers(t *testing.T) {
	plane, a, b, _ := setup(t)
	plane.mu.Lock()
	expireObservedWorker(t, plane.workers["a"])
	plane.mu.Unlock()
	registry := &registryRecorder{}
	require.NoError(t, plane.RegisterRelayWorkers(context.Background(), registry))
	require.Equal(t, []netip.AddrPort{b.addr}, registry.addresses)
	require.NotContains(t, registry.addresses, a.addr)
	registry.err = errors.New("relay unavailable")
	require.ErrorIs(t, plane.RegisterRelayWorkers(context.Background(), registry), registry.err)
}

func (r *registryRecorder) Status(context.Context) (relay.RelayStatus, error) {
	return relay.RelayStatus{Instance: r.instance}, nil
}
func TestRelayRestartAttemptsEveryWorkerOnTheFirstPoll(t *testing.T) {
	plane, a, b, _ := setup(t)
	remote := &registryRecorder{instance: "replacement", err: errors.New("worker needs fresh enrollment")}
	var registry RelayWorkerRegistry
	require.ErrorIs(t, registry.Sync(t.Context(), plane, remote), remote.err)
	require.ElementsMatch(t, []netip.AddrPort{a.addr, b.addr}, remote.addresses)
	require.Zero(t, registry.Registered())
}

// A successor restores a dial-out worker before its link returns. Only that
// worker's hello can enroll it, and its return may wait for rebuild to recover
// its calls, so relay readiness must not wait for it (#745).
func TestRelayReadinessSkipsWorkersWithDownLinks(t *testing.T) {
	plane, _, b, _ := setup(t)
	plane.mu.Lock()
	down := plane.workers["a"]
	down.observation.linkDown, down.observation.relayPending = true, true
	required := down.observation.knowledge().relayRequired
	plane.mu.Unlock()
	require.False(t, required)
	remote := &registryRecorder{instance: "successor"}
	var registry RelayWorkerRegistry
	require.NoError(t, registry.Sync(t.Context(), plane, remote))
	require.Equal(t, []netip.AddrPort{b.addr}, remote.addresses)
	plane.mu.Lock()
	defer plane.mu.Unlock()
	require.True(t, plane.relayReady)
}

func TestRelayRegistryFindsRejoinsAndLateRegistrationsOnSameInstance(t *testing.T) {
	plane, a, b, _ := setup(t)
	plane.mu.Lock()
	expireObservedWorker(t, plane.workers["a"])
	plane.workers["a"].observation.recoveryFinished(true)
	plane.mu.Unlock()
	remote := &registryRecorder{instance: "before"}
	var registry RelayWorkerRegistry
	ctx := context.Background()
	require.NoError(t, registry.Sync(ctx, plane, remote))
	require.Equal(t, []netip.AddrPort{b.addr}, remote.addresses)
	remote.instance = "after"
	remote.addresses = nil
	require.NoError(t, registry.Sync(ctx, plane, remote))
	require.Equal(t, []netip.AddrPort{b.addr}, remote.addresses)
	// Exercise the actual remote rejoin challenge/ACK path.
	reply, err := plane.remoteHeartbeat(context.Background(), "a", HeartbeatRequest{Address: a.addr})
	require.NoError(t, err)
	require.NotEmpty(t, reply.Token)
	_, err = plane.remoteHeartbeat(context.Background(), "a", HeartbeatRequest{Address: a.addr, Token: reply.Token})
	require.NoError(t, err)
	require.NoError(t, registry.Sync(ctx, plane, remote))
	require.ElementsMatch(t, []netip.AddrPort{a.addr, b.addr}, remote.addresses)
	require.NoError(t, registry.Sync(ctx, plane, remote))
	require.Len(t, remote.addresses, 2, "successful adds are not repeated on every tick")
	c := &fakeWorker{name: "late", store: plane.store, addr: netip.MustParseAddrPort("127.0.0.1:3"), running: map[string]bool{}}
	require.NoError(t, plane.Register("late", c.addr, c))
	remote.err = errors.New("add failed")
	require.Error(t, registry.Sync(ctx, plane, remote))
	remote.err = nil
	require.NoError(t, registry.Sync(ctx, plane, remote))
	require.Equal(t, c.addr, remote.addresses[len(remote.addresses)-1])
}

func TestDrainedOrLostRelaySlotWaitsForNewInstance(t *testing.T) {
	for _, state := range []string{"draining", "lost"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			store := sessionstore.NewMemory()
			plane := New(&fakeRelay{}, store)
			configureRelayFixture(t, plane, relayTestSlots())
			slot := plane.relaySet["r1"].Slot
			worker, err := mediaworker.New(mediaworker.Config{Name: "w", Relay: &mediaworker.RelayConfig{Owners: store, Addr: slot.Leg, PublicAddr: slot.Public}})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, worker.Close()) })
			require.NoError(t, plane.Register("w", worker.LocalAddr(), worker))
			if state == "draining" {
				require.NoError(t, plane.DrainRelay(ctx, "r1"))
			} else {
				require.NoError(t, plane.loseRelay(ctx, "r1", 0))
			}
			remote := &registryRecorder{instance: "before"}
			registry := RelayWorkerRegistry{Slot: "r1"}
			for _, instance := range []string{"before", "after", "after"} {
				remote.instance = instance
				syncErr := registry.Sync(ctx, plane, remote)
				require.Error(t, syncErr, "status alone is not a leased relay admission")
				status, err := plane.Status(ctx)
				require.NoError(t, err)
				require.Equal(t, RelayStatus{Name: "r1", Draining: state == "draining", Lost: state == "lost", Pending: true, Error: syncErr.Error()}, status.Relays[0],
					"healthy polls and a new relay instance do not clear the mark")
			}
			// The marks are local to this control, rather than restored from the store.
			restarted := New(&fakeRelay{}, store)
			require.NoError(t, restarted.ConfigureRelaySet(ctx, relayTestSlots()))
			status, err := restarted.Status(ctx)
			require.NoError(t, err)
			require.Equal(t, []RelayStatus{{Name: "r1", Pending: true}, {Name: "r2", Pending: true}}, status.Relays)
			if state == "lost" {
				require.NoError(t, restarted.Register("w", worker.LocalAddr(), worker), "a pending worker can register without admitting the revoked slot")
				require.ErrorIs(t, worker.ConfigureRelays(ctx, mediaworker.RelaySetRequest{Slots: []mediaworker.RelaySlot{slot}, Epochs: map[string]uint64{"r1": 1}}), mediaworker.ErrRelayUnsupported, "worker cutoff still refuses the old epoch")
				status, err = restarted.Status(ctx)
				require.NoError(t, err)
				require.False(t, status.Ready, "registering without a joined pair cannot make control ready")
			}
		})
	}
}

func TestRelayRegistryKeepsCompletedDrainStatusWithoutError(t *testing.T) {
	store := sessionstore.NewMemory()
	relays := newAdmissionRelays(t, store)
	plane := New(relays[0], store)
	configureAdmission(t, plane, relays)
	registerAdmissionWorker(t, plane, store, relays[0].slot)
	for _, r := range relays {
		require.NoError(t, syncAdmission(t.Context(), plane, r))
	}
	require.NoError(t, plane.DrainRelay(t.Context(), "r1"))
	registry := RelayWorkerRegistry{Slot: "r1"}
	for range 2 {
		require.Error(t, registry.Sync(t.Context(), plane, relays[0]), "the same drained instance must retain failure backoff")
		response := httptest.NewRecorder()
		plane.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var status Status
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
		require.Equal(t, RelayStatus{Name: "r1", Draining: true}, status.Relays[0], "a completed drain is a steady state, not an admission error")
	}
	id := createAdmissionCall(t, plane)
	require.Equal(t, "r2", relayStatusOf(t, plane, id).Slot, "the same instance must remain excluded from placement")
}

func TestRelayRegistryKeepsExpectedAdmissionWaitsOutOfStatus(t *testing.T) {
	for _, state := range []string{"cut-off instance", "lost not empty", "draining not empty"} {
		t.Run(state, func(t *testing.T) {
			store := sessionstore.NewMemory()
			relays := newAdmissionRelays(t, store)
			plane := New(relays[0], store)
			configureAdmission(t, plane, relays)
			registerAdmissionWorker(t, plane, store, relays[0].slot)
			for _, r := range relays {
				require.NoError(t, syncAdmission(t.Context(), plane, r))
			}
			if state == "draining not empty" {
				require.NoError(t, plane.DrainRelay(t.Context(), "r1"))
			} else {
				require.NoError(t, plane.loseRelay(t.Context(), "r1", relays[0].lease.Epoch))
			}
			if state != "cut-off instance" {
				id := createAdmissionCall(t, plane)
				lease, current, err := store.RelayOwner(t.Context(), id)
				require.NoError(t, err)
				pending := current
				pending.Pending = "r1"
				require.NoError(t, store.CASRelay(t.Context(), lease, current, pending))
				replaceAdmissionRelay(t, store, relays[0])
			}
			registry := RelayWorkerRegistry{Slot: "r1"}
			require.Error(t, registry.Sync(t.Context(), plane, relays[0]), "an expected wait must retain failure backoff")
			response := httptest.NewRecorder()
			plane.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var status Status
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
			require.Equal(t, RelayStatus{Name: "r1", Lost: state != "draining not empty", Draining: state == "draining not empty", Pending: true}, status.Relays[0])
		})
	}
}

func TestRelayRegistryReportsAdmissionFaults(t *testing.T) {
	for _, fault := range []string{"status read", "invalid addresses"} {
		t.Run(fault, func(t *testing.T) {
			store := sessionstore.NewMemory()
			relays := newAdmissionRelays(t, store)
			plane := New(relays[0], store)
			configureAdmission(t, plane, relays)
			registerAdmissionWorker(t, plane, store, relays[0].slot)
			if fault == "status read" {
				relays[0].online.Store(false)
			} else {
				relays[0].slot.Leg = netip.AddrPort{}
			}
			registry := RelayWorkerRegistry{Slot: "r1"}
			err := registry.Sync(t.Context(), plane, relays[0])
			require.Error(t, err)
			status, statusErr := plane.Status(t.Context())
			require.NoError(t, statusErr)
			require.Equal(t, err.Error(), status.Relays[0].Error)
		})
	}
}
