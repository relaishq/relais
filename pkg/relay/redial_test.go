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
// answer until the stickiness window passes.
func TestEndedSessionReleasesCallerAddress(t *testing.T) {
	for name, slot := range map[string]string{"single relay": "", "named slot": "r1"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := sessionstore.NewMemory()
			sys := startTestRelay(t, Config{Owners: store, SlotID: slot})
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

			// The live call keeps its address.
			for refused := uint64(1); refused <= 3; refused++ {
				c.send(t, bindingRequest(t, sessionB), sys.relay.PublicAddr())
				require.Eventually(t, func() bool { return sys.relay.Stats().FlowsRejected == refused }, receiveTimeout, time.Millisecond)
			}
			w.expectNothing(t)

			// A lease that is only missing proves no end.
			sys.relay.routeMu.Lock()
			sys.relay.resolved(sessionA, workerLeg{}, sessionstore.ErrNotFound, []waiter{{caller: c.addr(), blocking: true}})
			sys.relay.routeMu.Unlock()
			require.Equal(t, sessionA, sys.relay.flows.blocking(c.addr(), sessionB, time.Now()))

			lease, err := store.Get(ctx, sessionA)
			require.NoError(t, err)
			require.NoError(t, store.Release(ctx, lease))
			c.send(t, bindingRequest(t, sessionB), sys.relay.PublicAddr())
			require.Eventually(t, func() bool { return sys.relay.flows.blocking(c.addr(), sessionB, time.Now()) == "" }, receiveTimeout, time.Millisecond)
			sys.connect(t, c, w, sessionB)
		})
	}
}
