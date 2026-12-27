package callharness

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// TestRedialFromSameAddress: a caller that hangs up can call again at once
// from the same UDP address, on either relay (#586).
func TestRedialFromSameAddress(t *testing.T) {
	forAgentStores(t, func(t *testing.T, store sessionstore.Store) {
		_, _, h, _, _ := relayChangeTopology(t, store, false, false)
		addr := "127.0.0.1:0"
		h.external.CallerSocket = func() (net.PacketConn, error) {
			conn, err := net.ListenPacket("udp4", addr)
			if err == nil {
				addr = conn.LocalAddr().String()
			}
			return conn, err
		}
		for range 5 {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			c, err := h.Dial(ctx, CallOptions{RelayChange: true})
			require.NoError(t, err)
			_, err = c.Hangup(ctx)
			require.NoError(t, err)
			cancel()
		}
	})
}
