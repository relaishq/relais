package packettrace

import (
	"net"
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The dispatch runs this in a fresh network namespace with only loopback up.
func TestLinuxCollectorCountsOnlyMatchingAudio(t *testing.T) {
	if os.Getenv("RELAIS_TEST_PACKET_CAPTURE") != "1" {
		t.Skip("requires an isolated Linux network namespace and permission to enter it and open packet sockets")
	}
	t.Run("finalized", func(t *testing.T) { checkLinuxAudioCapture(t, NewJournal()) })
	t.Run("checkpointed", func(t *testing.T) { checkLinuxAudioCapture(t, NewCheckpointJournal()) })
}

func checkLinuxAudioCapture(t *testing.T, j *Journal) {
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
	if j.writers != nil {
		var in, out bool
		sequence := 1
		require.Eventually(t, func() bool {
			receipt, ok := j.Checkpoint(Caller, sequence)
			if !ok || receipt.Final != 0 {
				return false
			}
			sequence++
			for _, e := range receipt.Chunks[0].Events {
				in = in || e.Hop == CallerIn
				out = out || e.Hop == CallerOut
			}
			return in && out
		}, 5*time.Second, 10*time.Millisecond)
	}
	collector.Close()
	collector = nil
	stream := j.Archive().Streams[0]
	// Linux reports twice the requested size for socket bookkeeping.
	require.Equal(t, 64<<20, stream.ReceiveBufferBytes)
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

// Run in the workflow's disposable network namespace. Queue a real datagram
// before taking the interface down, so the socket has both sk_err and data.
func TestLinuxCollectorDrainsRetiringInterface(t *testing.T) {
	if os.Getenv("RELAIS_TEST_PACKET_CAPTURE") != "1" {
		t.Skip("requires the isolated capture rehearsal")
	}
	initNS, err := os.Stat("/proc/1/ns/net")
	require.NoError(t, err)
	here, err := os.Stat("/proc/self/ns/net")
	require.NoError(t, err)
	require.False(t, os.SameFile(initNS, here), "requires an isolated namespace")
	interfaces, err := net.Interfaces()
	require.NoError(t, err)
	require.Len(t, interfaces, 1)
	require.Equal(t, "lo", interfaces[0].Name)
	c := CaptureConfig{Source: Caller, Interface: "lo", CallerIP: netip.MustParseAddr("127.0.0.1"), Relays: [2]netip.Addr{netip.MustParseAddr("127.77.0.2"), netip.MustParseAddr("127.77.0.3")}}
	c.LocalIP = c.CallerIP
	legs := c.legs()
	fd, err := captureSocket(c, legs)
	require.NoError(t, err)
	t.Cleanup(func() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	})
	sender, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(c.CallerIP, 0)))
	require.NoError(t, err)
	defer sender.Close()
	data := make([]byte, 24)
	data[0], data[1] = 0x80, 111
	_, err = sender.WriteToUDPAddrPort(data, netip.AddrPortFrom(c.Relays[0], publicPort))
	require.NoError(t, err)
	n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 1000)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NoError(t, exec.Command("ip", "link", "set", "lo", "down").Run())
	t.Cleanup(func() { require.NoError(t, exec.Command("ip", "link", "set", "lo", "up").Run()) })

	j := NewJournal()
	collector := &Collector{stop: make(chan struct{}), done: make(chan struct{})}
	collector.Retiring()
	close(collector.stop)
	collector.drain(fd, legs, j.open(Caller, 0, func() Stats { return socketStats(fd) }))
	fd = -1 // drain closed it
	stream := j.Archive().Streams[0]
	require.Positive(t, stream.Stats.Packets)
	require.Equal(t, stream.Stats.Packets, stream.Records)
	require.True(t, stream.Stats.clean())
}
