package mediaworker

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/iceufrag"
	"github.com/relaishq/relais/internal/relayleg"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Install the chosen generations under the worker lock to isolate the
// release/rollback race on a real TURN allocation.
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
	require.ErrorIs(t, w.AbortCarrierRestart(ctx, CarrierCommand{Guard: guard, Record: rec}), ErrRelaySwitched)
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
	// A restart message can arrive after the last-write cutoff, even if
	// the store accepted a racing rollback from the releasing record.
	replay, err := w.ReleaseCarrier(ctx, current)
	require.NoError(t, err)
	require.Equal(t, ack, replay)
	pending := at
	pending.Pending = rec.Slot
	rollback := rec
	rollback.Release = sessionstore.CarrierActive
	rollback.ReleaseAfter = 0
	rollback.Generation++
	require.NoError(t, store.CASCarrier(ctx, guard, at, pending, rec, rollback))
	_, err = w.RestartRelaySession(ctx, id, RestartRequest{Generation: rollback.Generation, Slot: rec.Slot, Offer: raw})
	require.ErrorIs(t, err, sessionstore.ErrRelayConflict)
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

func TestCarrierFirstRelayEnrollment(t *testing.T) {
	for _, first := range []string{"ordinary", "retained_carrier", "unused"} {
		t.Run(first, func(t *testing.T) {
			carrier := first == "retained_carrier"
			ctx := t.Context()
			w := configuredCarrierTestWorker(t, Config{ListenAddr: "0.0.0.0:0"})
			w.MarkLinkReady()
			raw := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
			call := func() {
				cfg, _ := localCarrierServer(t, nil)
				_, _, _, err := w.createCarrierSession(ctx, raw, cfg, netip.Addr.IsLoopback, carrierLoopback)
				require.NoError(t, err)
			}
			if carrier {
				call()
			} else if first == "ordinary" {
				_, _, err := w.CreateSession(ctx, raw)
				require.NoError(t, err)
			}
			slot := RelaySlot{ID: "r1", Leg: w.cfg.Relay.Addr, Public: w.cfg.Relay.PublicAddr}
			req := RelaySetRequest{Slots: []RelaySlot{slot}, Epochs: map[string]uint64{"r1": 1}}
			err := w.ConfigureRelays(ctx, req)
			if first == "ordinary" {
				require.ErrorIs(t, err, ErrRelayUnsupported)
				return
			}
			require.NoError(t, err)
			if first == "unused" {
				call() // a retry of its reservation can still use it
			}
			slot.ID = "r2"
			require.ErrorIs(t, w.ConfigureRelays(ctx, RelaySetRequest{Slots: []RelaySlot{slot}, Epochs: map[string]uint64{"r2": 1}}), ErrRelayUnsupported)
		})
	}
}

// After an idle stop, control cuts the stopped relay off at a new function
// worker before that worker's first enrollment (#924).
func TestCarrierRelayCutoffKeepsEnrollmentLeg(t *testing.T) {
	ctx := t.Context()
	leg := listenTestUDP(t)
	addr := udpAddrPort(leg.LocalAddr())
	w, err := New(Config{Name: "cold", ListenAddr: "0.0.0.0:0", Relay: &RelayConfig{Addr: addr, PublicAddr: addr, Owners: sessionstore.NewMemory(), DialOut: true}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	w.MarkLinkReady()
	turn, _ := localCarrierServer(t, nil)
	raw := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
	_, _, _, err = w.createCarrierSession(ctx, raw, turn, netip.Addr.IsLoopback, carrierLoopback)
	require.NoError(t, err)
	go func() { // the relay answers each signed hello
		buf := make([]byte, 1500)
		for {
			n, from, err := leg.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			if kind, token, _, ok := relayleg.ParseBinding(buf[:n]); ok && kind == relayleg.Hello {
				_, _ = leg.WriteToUDPAddrPort(relayleg.Binding(relayleg.Observed, token, from), from)
			}
		}
	}()
	caller := netip.MustParseAddrPort("192.0.2.9:4567")
	enroll := func(epoch uint64) error {
		return w.ConfigureRelays(ctx, relayEnrollment([]RelaySlot{{ID: "r1", Leg: addr, Public: addr}}, epoch))
	}
	bind := func(token string) error {
		bounded, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		_, err := w.BindRelay(bounded, token)
		return err
	}
	// The second round cuts off an enrolled relay.
	for i, token := range []string{strings.Repeat("a1", 16), strings.Repeat("b2", 16)} {
		epoch := uint64(i + 1)
		require.NoError(t, w.ConfigureRelays(ctx, RelaySetRequest{Cutoffs: map[string]uint64{"r1": epoch}}))
		_, err = w.sendVia([]byte{0x80, 111}, caller, addr)
		require.ErrorIs(t, err, ErrRelayUnsupported, "a cut off leg carries no media")
		require.NoError(t, bind(token), "the returning relay must be able to enroll again")
		require.ErrorIs(t, enroll(epoch), ErrRelayUnsupported, "the cut off tenure stays refused")
		require.NoError(t, enroll(epoch+1))
		_, err = w.sendVia([]byte{0x80, 111}, caller, addr)
		require.NoError(t, err)
	}
}
