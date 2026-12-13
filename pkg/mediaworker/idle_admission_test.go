package mediaworker

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Hold delivery of a command prepared before closure. The receiving process
// must still check its reservation before publishing a session-slot claim.
func TestDelayedWorkerCreateAcrossIdleProposal(t *testing.T) {
	forV2Stores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		leg := netip.MustParseAddrPort("127.0.0.1:1")
		w, err := New(Config{Name: "worker", StoreProfile: true, Relay: &RelayConfig{Addr: leg, PublicAddr: leg, Owners: store}})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		control, gate := store.(sessionstore.ControlStore), store.(sessionstore.IdleStore)
		guard, err := control.ClaimControl(ctx, "control", 30*time.Second)
		require.NoError(t, err)
		req := CreateRequest{Offer: testOffer(testOfferAttrs{}), Target: w.LocalAddr(), Instance: w.instance, Binding: strings.Repeat("a", 64), Reservation: NewCreateKey(), Authority: guard}
		deliver := make(chan struct{})
		result := make(chan error, 1)
		go func() {
			select {
			case <-deliver:
				_, err := w.CreateKeyed(ctx, req)
				result <- err
			case <-ctx.Done():
			}
		}()
		before, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err := gate.ProposeIdle(ctx, guard, before, before.StoreTime.Add(time.Second))
		require.NoError(t, err)
		require.True(t, ok)
		close(deliver)
		require.ErrorIs(t, <-result, ErrControlAdmission)
		require.Zero(t, w.SessionCount())
		row, err := json.Marshal(map[string]any{"offer_digest": fmt.Sprintf("%x", sha256.Sum256([]byte(req.Offer))), "worker": "w", "instance": req.Instance, "address": req.Target, "binding": req.Binding})
		require.NoError(t, err)
		require.NoError(t, control.PutControlRecord(sessionstore.WithMembershipReservation(ctx), guard, req.Reservation, row))
		admitted, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.False(t, admitted.Proposed)
		require.True(t, admitted.Busy)
		ok, err = gate.ProposeIdle(ctx, guard, admitted, admitted.StoreTime.Add(time.Second))
		require.NoError(t, err)
		require.False(t, ok)
		reply, err := w.CreateKeyed(ctx, req)
		require.NoError(t, err)
		require.NoError(t, control.PutControlRecord(sessionstore.WithMembershipAdmission(ctx, reply.Lease), guard, req.Reservation, nil))
		live, err := store.(sessionstore.MembershipJournal).HasLiveTenure(ctx, guard, reply.Lease)
		require.NoError(t, err)
		require.True(t, live)
	})
}
