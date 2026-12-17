//go:build turnspike

package callharness

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/stretchr/testify/require"
)

func TestTURNSpikeExpiry(t *testing.T) {
	// Keep real client timers and server authentication. Shorten only the
	// allocation lifetime and REST credential lifetime on this local server.
	type reply struct {
		code stun.ErrorCode
		at   time.Time
	}
	failed := make(chan reply, 8)
	requests := make(chan uint32, 8)
	s := spikeAllocate(t, time.Second, 8*time.Second, func(b []byte, _ net.Addr, out bool) {
		if !stun.IsMessage(b) {
			return
		}
		m := &stun.Message{Raw: b}
		if m.Decode() != nil || m.Type.Method != stun.MethodRefresh {
			return
		}
		if !out && m.Type.Class == stun.ClassRequest {
			if ttl, e := m.Get(stun.AttrLifetime); e == nil && len(ttl) == 4 {
				select {
				case requests <- binary.BigEndian.Uint32(ttl):
				default:
				}
			}
		}
		if out && m.Type.Class == stun.ClassErrorResponse {
			var a stun.ErrorCodeAttribute
			if a.GetFrom(m) == nil {
				select {
				case failed <- reply{a.Code, time.Now()}:
				default:
				}
			}
		}
	})
	start := time.Now()
	peer := spikeUDP(t)
	defer peer.Close()
	require.NoError(t, s.client.CreatePermission(peer.LocalAddr()))
	probe := func(want string, success bool) {
		_, e := peer.WriteToUDPAddrPort([]byte(want), s.public)
		require.NoError(t, e)
		require.NoError(t, s.allocation.SetReadDeadline(time.Now().Add(400*time.Millisecond)))
		buf := make([]byte, 64)
		n, _, e := s.allocation.ReadFrom(buf)
		if success {
			require.NoError(t, e)
			require.Equal(t, want, string(buf[:n]))
			return
		}
		require.Error(t, e)
		require.ErrorContains(t, e, "timeout")
	}
	probe("before", true)
	var first reply
	select {
	case first = <-failed:
	case <-time.After(6 * time.Second):
		t.Fatal("no rejected automatic refresh")
	}
	require.Equal(t, stun.CodeBadRequest, first.code)
	require.Equal(t, uint32(8), <-requests)
	require.Equal(t, 1, s.server.AllocationCount())
	probe("after rejected refresh", true)
	require.Eventually(t, func() bool { return s.server.AllocationCount() == 0 }, 6*time.Second, 10*time.Millisecond)
	expired := time.Since(start)
	probe("after allocation expiry", false)
	t.Logf("REST TTL=1s allocation=8s first auto-refresh ttl=8s at %s code=%d; existing permission still delivered; allocation count 0 at %s and client read timed out", first.at.Sub(start), first.code, expired)
}
