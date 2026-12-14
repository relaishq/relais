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

func TestCarrierAbortFencesRealWorkerAndRetainsAllocation(t *testing.T) {
	ctx := t.Context()
	cfg, server := localCarrierServer(t, nil)
	w := carrierTestWorker(t)
	store := w.cfg.Relay.Owners.(*sessionstore.Memory)
	original, err := store.ClaimControl(ctx, "first", 30*time.Second)
	require.NoError(t, err)
	raw := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
	id, _, _, err := w.createAuthorizedCarrier(ctx, raw, cfg, netip.Addr.IsLoopback, carrierLoopback, original)
	require.NoError(t, err)
	rec, at, err := store.Carrier(ctx, id)
	require.NoError(t, err)
	pending := at
	pending.Pending = "r1"
	attempt := rec
	attempt.Generation = 1
	attempt.AttemptEpoch = original.Epoch
	require.NoError(t, store.CASCarrier(ctx, original, at, pending, rec, attempt))
	require.NoError(t, store.ReleaseControl(ctx, original))
	successor, err := store.ClaimControl(ctx, "second", 30*time.Second)
	require.NoError(t, err)
	s := w.session(id)
	restore := &pendingRestart{from: at, ice: iceState{Relay: &RelaySlot{ID: "r1", Leg: w.LocalAddr()}}, aborted: make(chan struct{})}
	s.mu.Lock()
	s.pendingRestart = restore
	s.mu.Unlock()
	err = w.AbortCarrierRestart(ctx, CarrierCommand{Guard: original, Record: attempt})
	require.ErrorIs(t, err, sessionstore.ErrLeaseLost)
	wrong := attempt
	wrong.Nonce = "another-allocation"
	require.ErrorIs(t, w.AbortCarrierRestart(ctx, CarrierCommand{Guard: successor, Record: wrong}), ErrStaleTenure)
	select {
	case <-restore.aborted:
		t.Fatal("stale abort revoked the pending restart")
	default:
	}
	cmd := CarrierCommand{Guard: successor, Record: attempt}
	require.NoError(t, w.AbortCarrierRestart(ctx, cmd))
	require.NoError(t, w.AbortCarrierRestart(ctx, cmd))
	select {
	case <-restore.aborted:
	default:
		t.Fatal("pending restart still open")
	}
	s.mu.Lock()
	cleared := s.pendingRestart == nil
	retired := s.relayAborted
	leg := s.currentLeg()
	s.mu.Unlock()
	require.True(t, cleared)
	require.EqualValues(t, 1, retired)
	require.Equal(t, rec.Private, leg)
	require.Equal(t, 1, server.AllocationCount())
	require.NoError(t, store.CASCarrier(ctx, successor, pending, sessionstore.RelayAssignment{Slot: at.Slot, Generation: 1}, attempt, attempt))
	require.ErrorIs(t, w.AbortCarrierRestart(ctx, cmd), ErrStaleTenure)
}
