//go:build turnspike

package callharness

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/stretchr/testify/require"
)

// Run two otherwise identical allocations through one real permission lifetime.
// Only the active allocation writes to the peer before the final probe.
func TestTURNSpikeRealPermissionLifetime(t *testing.T) {
	if testing.Short() {
		t.Skip("real 300-second TURN permission lifetime")
	}
	start := time.Now()
	type counters struct {
		sync.Mutex
		events []time.Duration
	}
	var timeline [2]counters
	var allocations [2]*spikeTURN
	peer := spikeUDP(t)
	defer peer.Close()
	readProbe := func(s *spikeTURN, want bool) {
		_, e := peer.WriteToUDPAddrPort([]byte("permission probe"), s.public)
		require.NoError(t, e)
		require.NoError(t, s.allocation.SetReadDeadline(time.Now().Add(500*time.Millisecond)))
		b := make([]byte, 64)
		n, _, e := s.allocation.ReadFrom(b)
		if want {
			require.NoError(t, e)
			require.Equal(t, "permission probe", string(b[:n]))
		} else {
			require.ErrorContains(t, e, "timeout")
		}
	}
	for i := range allocations {
		count := &timeline[i]
		s := spikeAllocate(t, time.Hour, 10*time.Minute, func(raw []byte, _ net.Addr, out bool) {
			if !out || !stun.IsMessage(raw) {
				return
			}
			m := &stun.Message{Raw: raw}
			if m.Decode() == nil && m.Type == stun.NewType(stun.MethodCreatePermission, stun.ClassSuccessResponse) {
				count.Lock()
				count.events = append(count.events, time.Since(start).Round(time.Millisecond))
				count.Unlock()
			}
		})
		allocations[i] = s
		require.NoError(t, s.client.CreatePermission(peer.LocalAddr()))
		readProbe(s, true)
	}
	_, e := allocations[1].allocation.WriteTo([]byte("first worker write"), peer.LocalAddr())
	require.NoError(t, e)
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	b := make([]byte, 64)
	n, _, e := peer.ReadFrom(b)
	require.NoError(t, e)
	require.Equal(t, "first worker write", string(b[:n]))
	time.Sleep(305 * time.Second)
	for i, s := range allocations {
		require.Equal(t, 1, s.server.AllocationCount())
		readProbe(s, i == 1)
		timeline[i].Lock()
		events := append([]time.Duration(nil), timeline[i].events...)
		timeline[i].Unlock()
		t.Logf("allocation=%d successful CreatePermission at %v probe at %s delivered=%t", i, events, time.Since(start), i == 1)
		if i == 0 {
			require.Len(t, events, 1)
		} else {
			require.GreaterOrEqual(t, len(events), 4)
			require.Greater(t, events[len(events)-1], 230*time.Second)
		}
	}
}
