package relay

import (
	"context"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// TestEndedSessionReleasesCallerAddress: an active route keeps its caller's
// address from other sessions, but not once the store says its session ended.
// Otherwise a caller that hangs up and dials again from the same port gets no
// answer until the stickiness window passes. One lookup slot is enough.
func TestEndedSessionReleasesCallerAddress(t *testing.T) {
	for name, slot := range map[string]string{"single relay": "", "named slot": "r1"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := sessionstore.NewMemory()
			sys := startTestRelay(t, Config{Owners: store, SlotID: slot, MaxQueuedLookups: 1})
			w := sys.worker(t, sessionA)
			claimTestLease(t, store, sessionB, w.addr())
			if slot != "" {
				for _, id := range []string{sessionA, sessionB} {
					lease, err := store.Get(ctx, id)
					require.NoError(t, err)
					require.NoError(t, store.CASRelay(ctx, lease, sessionstore.RelayAssignment{}, sessionstore.RelayAssignment{Slot: slot}))
				}
			}
			c := newTestCaller(t)
			sys.connect(t, c, w, sessionA)
			redial := bindingRequest(t, sessionB)

			// The live call keeps its address, however often B asks.
			require.Eventually(t, func() bool {
				c.send(t, redial, sys.relay.PublicAddr())
				return sys.relay.Stats().FlowsRejected >= 3
			}, receiveTimeout, 10*time.Millisecond)
			w.expectNothing(t)
			require.False(t, sys.relay.ended(ctx, sessionA), "a live call has not ended")
			require.False(t, sys.relay.ended(ctx, "never-claimed"), "a missing lease proves no end")

			lease, err := store.Get(ctx, sessionA)
			require.NoError(t, err)
			require.NoError(t, store.Release(ctx, lease))
			// Retransmit one request, as ICE does, until the address is free.
			require.Eventually(t, func() bool {
				c.send(t, redial, sys.relay.PublicAddr())
				return sys.relay.flows.blocking(c.addr(), sessionB, time.Now()) == ""
			}, receiveTimeout, 10*time.Millisecond)
			c.send(t, redial, sys.relay.PublicAddr())
			w.expect(t, c.addr(), redial, "redial reaches the worker")
			sys.confirm(t, w, c, redial)
		})
	}
}
