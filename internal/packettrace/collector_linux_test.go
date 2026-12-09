package packettrace

import (
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The dispatch runs this in a fresh network namespace with only loopback up.
func TestLinuxCollectorCountsOnlyMatchingAudio(t *testing.T) {
	if os.Getenv("RELAIS_TEST_PACKET_CAPTURE") != "1" {
		t.Skip("requires an isolated Linux network namespace and permission to enter it and open packet sockets")
	}
	c := CaptureConfig{Source: Caller, Interface: "lo", NamespacePID: os.Getpid(), CallerIP: netip.MustParseAddr("127.0.0.1"), Relays: [2]netip.Addr{netip.MustParseAddr("127.77.0.2"), netip.MustParseAddr("127.77.0.3")}}
	c.LocalIP = c.CallerIP
	open := func(a netip.Addr, port uint16) *net.UDPConn {
		conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(a, port)))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		return conn
	}
	client, server := open(c.CallerIP, 0), open(c.Relays[0], publicPort)
	j := NewJournal()
	collector, err := Start(j, c)
	require.NoError(t, err)
	defer func() {
		if collector != nil {
			collector.Close()
		}
	}()
	payload := make([]byte, 90)
	payload[0], payload[1], payload[3] = 0x80, 111, 13
	send := func(from, to *net.UDPConn) {
		_, err := from.WriteToUDP(payload, to.LocalAddr().(*net.UDPAddr))
		require.NoError(t, err)
		buf := make([]byte, 100)
		n, _, err := to.ReadFromUDP(buf)
		require.NoError(t, err)
		require.Equal(t, payload, buf[:n])
	}
	send(client, server)
	send(server, client)
	payload[1] = 96
	send(server, client)
	collector.Close()
	collector = nil
	stream := j.Archive().Streams[0]
	require.True(t, stream.Stats.clean())
	require.Greater(t, stream.Stats.Reads, uint64(0))
	seen := map[Hop]bool{}
	var total uint64
	for _, ch := range stream.Chunks {
		for _, e := range ch.Events {
			require.EqualValues(t, 13, e.Seq)
			require.EqualValues(t, client.LocalAddr().(*net.UDPAddr).Port, e.Flow)
			seen[e.Hop] = true
			total++
		}
	}
	// Loopback can expose both PACKET_OUTGOING and the looped-back copy.
	require.Equal(t, map[Hop]bool{CallerOut: true, CallerIn: true}, seen)
	require.Equal(t, total, stream.Stats.Packets)
}
