//go:build turnspike

package callharness

import (
	"context"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/sdp/v3"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestTURNSpikeCandidateEdges(t *testing.T) {
	raw, e := os.ReadFile("testdata/chrome-offer.sdp")
	require.NoError(t, e)
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if !strings.HasPrefix(line, "a=candidate:") {
			lines = append(lines, line)
		}
	}
	template := strings.Join(lines, "\r\n")
	offer := func(address string) string {
		return strings.Replace(template, "a=mid:0", "a=mid:0\r\na=candidate:1 1 udp 2130706431 "+address+" 22001 typ host", 1)
	}
	for _, host := range []string{"caller.local", "10.0.0.1", "100.64.0.4", "::1"} {
		_, e := mediaworker.SpikeOfferPeers(offer(host), false)
		require.ErrorIs(t, e, mediaworker.ErrSpikeNoPeer)
	}
	peers, e := mediaworker.SpikeOfferPeers(offer("1.1.1.1"), false)
	require.NoError(t, e)
	require.Len(t, peers, 1)
	require.Equal(t, "1.1.1.1", peers[0].(*net.UDPAddr).IP.String())
	s := spikeAllocate(t, time.Hour, 10*time.Minute, nil)
	store := sessionstore.NewMemory()
	w, _ := spikeWorker(t, s, store)
	// Only the SDP names .2. Actual authenticated checks originate on the
	// host's assigned .1, so no OS alias or network configuration is needed.
	mismatch := offer("127.0.0.2")
	require.NoError(t, mediaworker.SpikePermitOffer(s.client, mismatch, true))
	id, answer, e := w.CreateSession(t.Context(), mismatch)
	require.NoError(t, e)
	var a, o sdp.SessionDescription
	require.NoError(t, a.UnmarshalString(answer))
	require.NoError(t, o.UnmarshalString(mismatch))
	check, e := stun.Build(stun.TransactionID, stun.BindingRequest, stun.NewUsername(id+":"+spikeAttr(&o, "ice-ufrag")), ice.AttrControlling(42), ice.PriorityAttr(2130706431), ice.UseCandidateAttr{}, stun.NewShortTermIntegrity(spikeAttr(&a, "ice-pwd")), stun.Fingerprint)
	require.NoError(t, e)
	sock := spikeUDP(t)
	defer sock.Close()
	budget, cancel := context.WithTimeout(t.Context(), 750*time.Millisecond)
	defer cancel()
	fallback := make(chan error, 1)
	go func() { fallback <- w.SpikeAwaitNomination(budget, id, s.allocation.Close) }()
	begin := time.Now()
	attempts := 0
	deadline, _ := budget.Deadline()
	for budget.Err() == nil && time.Now().Before(deadline) {
		_, e = sock.WriteToUDPAddrPort(check.Raw, s.public)
		require.NoError(t, e)
		attempts++
		next := time.Now().Add(100 * time.Millisecond)
		if next.After(deadline) {
			next = deadline
		}
		require.NoError(t, sock.SetReadDeadline(next))
		b := make([]byte, 2048)
		_, _, e = sock.ReadFrom(b)
		require.ErrorContains(t, e, "timeout")
	}
	count := s.capture.snapshot()
	require.Equal(t, attempts, count[0].STUN)
	require.Zero(t, count[1].STUN)
	require.ErrorIs(t, <-fallback, mediaworker.ErrSpikeNoNomination)
	require.Eventually(t, func() bool { return s.server.AllocationCount() == 0 && w.SessionCount() == 0 }, time.Second, 10*time.Millisecond)
	t.Logf("offer=.2 wire=.1 authenticated probes=%d replies=0 budget=750ms cleaned in %s; next placement=wait-for-host; public host classified offline", attempts, time.Since(begin))
}

func TestTURNSpikeIPv6ControlIPv4Allocation(t *testing.T) {
	for _, strict := range []bool{false, true} {
		name := "listener-family"
		if strict {
			name = "RFC-IPv4-default"
		}
		t.Run(name, func(t *testing.T) {
			udp6 := func() *net.UDPConn {
				c, e := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
				require.NoError(t, e)
				return c
			}
			control := udp6()
			data := udp6()
			defer data.Close()
			const key = "loopback-dual-stack"
			var sawIPv6, wireDefault atomic.Bool
			tap := &spikeTap{control, func(raw []byte, peer net.Addr, out bool) {
				if out || !stun.IsMessage(raw) {
					return
				}
				m := &stun.Message{Raw: raw}
				if m.Decode() != nil || m.Type.Method != stun.MethodAllocate {
					return
				}
				sawIPv6.Store(peer.(*net.UDPAddr).IP.Equal(net.IPv6loopback))
				wireDefault.Store(!m.Contains(stun.AttrRequestedAddressFamily))
			}}
			srv, e := turn.NewServer(turn.ServerConfig{StrictAddressFamily: strict, Realm: "s0", AuthHandler: turn.LongTermTURNRESTAuthHandler(key, nil), PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: tap,
				RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1"}, PermissionHandler: func(_ net.Addr, ip net.IP) bool { return ip.IsLoopback() }}}})
			require.NoError(t, e)
			defer srv.Close()
			u, p, e := turn.GenerateLongTermTURNRESTCredentials(key, "v6", time.Minute)
			require.NoError(t, e)
			c, e := turn.NewClient(&turn.ClientConfig{Conn: data, TURNServerAddr: control.LocalAddr().String(), Username: u, Password: p, Realm: "s0", RequestedAddressFamily: turn.RequestedAddressFamilyIPv4})
			require.NoError(t, e)
			defer c.Close()
			require.NoError(t, c.Listen())
			a, e := c.Allocate()
			if !strict {
				require.ErrorContains(t, e, "508")
				require.True(t, sawIPv6.Load())
				require.True(t, wireDefault.Load())
				return
			}
			require.NoError(t, e)
			defer a.Close()
			require.True(t, sawIPv6.Load())
			require.True(t, wireDefault.Load())
			require.Equal(t, "127.0.0.1", a.LocalAddr().(*net.UDPAddr).IP.String())
			peer := spikeUDP(t)
			defer peer.Close()
			require.NoError(t, c.CreatePermission(peer.LocalAddr()))
			_, e = peer.WriteTo([]byte("IPv4 peer"), a.LocalAddr())
			require.NoError(t, e)
			require.NoError(t, a.SetReadDeadline(time.Now().Add(time.Second)))
			buf := make([]byte, 64)
			n, _, e := a.ReadFrom(buf)
			require.NoError(t, e)
			require.Equal(t, "IPv4 peer", string(buf[:n]))
			t.Log("Allocate from ::1, IPv4 wire default, allocated 127.0.0.1, IPv4 peer datagram delivered")
		})
	}
}
