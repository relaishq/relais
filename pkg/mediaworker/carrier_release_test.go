package mediaworker

import (
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/iceufrag"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// T4 owns the live ICE switch. Install its resulting generation under the
// worker lock so this test exercises the T3 release handler and TURN socket.
func TestCarrierReleaseRejectsRollbackAndAcknowledgesOnce(t *testing.T) {
	ctx := t.Context()
	cfg, server := localCarrierServer(t, nil)
	w := carrierTestWorker(t)
	store := w.cfg.Relay.Owners.(*sessionstore.Memory)
	guard, err := store.ClaimControl(ctx, "control", 30*time.Second)
	require.NoError(t, err)
	raw := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
	id, _, lease, err := w.createAuthorizedCarrier(ctx, raw, cfg, netip.Addr.IsLoopback, carrierLoopback, guard)
	require.NoError(t, err)
	s := w.session(id)
	rec, at, err := store.Carrier(ctx, id)
	require.NoError(t, err)
	r1 := RelaySlot{ID: "r1", Leg: w.LocalAddr(), Public: w.LocalAddr()}
	turn := RelaySlot{ID: rec.Slot, Leg: rec.Private, Public: rec.Public}
	switchTo := func(slot RelaySlot) {
		t.Helper()
		pending := at
		pending.Pending = slot.ID
		next := rec
		next.Generation = at.Generation + 1
		next.Release = sessionstore.CarrierActive
		next.ReleaseAfter = 0
		require.NoError(t, store.CASCarrier(ctx, guard, at, pending, rec, next))
		at = sessionstore.RelayAssignment{Slot: slot.ID, Generation: next.Generation}
		require.NoError(t, store.CommitRelay(ctx, lease, pending, at))
		rec = next
		s.mu.Lock()
		s.state.ICE.LocalUfrag = iceufrag.Format(id, at.Generation)
		s.state.ICE.Relay = &slot
		s.mu.Unlock()
	}
	intent := func() CarrierCommand {
		next := rec
		next.Release = sessionstore.CarrierReleasing
		next.ReleaseAfter = time.Now().Add(-time.Millisecond).UnixMilli()
		require.NoError(t, store.CASCarrier(ctx, guard, at, at, rec, next))
		rec = next
		return CarrierCommand{Guard: guard, Record: next}
	}
	switchTo(r1)
	_, _, err = s.export()
	require.ErrorIs(t, err, ErrRelayUnsupported)
	stale := intent()
	wrong := stale
	wrong.Guard.Holder = "other-control"
	_, err = w.ReleaseCarrier(ctx, wrong)
	require.ErrorIs(t, err, sessionstore.ErrLeaseLost)
	switchTo(turn)
	_, err = w.ReleaseCarrier(ctx, stale)
	require.ErrorIs(t, err, ErrStaleTenure)
	require.Equal(t, 1, server.AllocationCount())
	switchTo(r1)
	current := intent()
	ack, err := w.ReleaseCarrier(ctx, current)
	require.NoError(t, err)
	require.Equal(t, current.Record, ack)
	replay, err := w.ReleaseCarrier(ctx, current)
	require.NoError(t, err)
	require.Equal(t, ack, replay)
	_, _, err = s.export()
	require.ErrorIs(t, err, ErrNotEstablished, "cutoff lifted the carrier export fence; the fixture has no DTLS handshake")
	require.Eventually(t, func() bool { return server.AllocationCount() == 0 }, time.Second, time.Millisecond)
}
