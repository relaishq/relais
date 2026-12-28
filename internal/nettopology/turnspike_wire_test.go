//go:build turnspike

package nettopology

import (
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/stretchr/testify/require"
)

// Observe the TURN control socket and the allocated peer socket separately.
// The latter sees actual caller source addresses even when permission denies them.
type turnTap struct {
	net.PacketConn
	observe func([]byte, net.Addr, bool)
}

func (c *turnTap) ReadFrom(b []byte) (int, net.Addr, error) {
	n, peer, err := c.PacketConn.ReadFrom(b)
	if err == nil {
		c.observe(b[:n], peer, false)
	}
	return n, peer, err
}
func (c *turnTap) WriteTo(b []byte, peer net.Addr) (int, error) {
	n, err := c.PacketConn.WriteTo(b, peer)
	if err == nil {
		c.observe(b[:n], peer, true)
	}
	return n, err
}

type carrierWire struct {
	mu               sync.Mutex
	mapped           netip.AddrPort
	stunRequests     int
	stunReplies      int
	stunMapped       netip.AddrPort
	trace            channelTrace
	peer             netip.AddrPort // expected translated caller tuple
	channel          uint16
	bind             [12]byte
	peerChecks       int
	lastMedia        time.Time
	deleted          time.Time
	creates, deletes int
}

// Count only the translated peer's indications and bound channel. Cross-direction
// packets can interleave while the client is receiving the bind response.
type channelTrace struct {
	dataBeforeRequest int
	dataAfterSuccess  int
	bindSucceeded     bool
	sendBeforeChannel int
	sendAfterChannel  int
	channelToWorker   int
	channelFromWorker int
}

func (trace channelTrace) requireTransition(t *testing.T) {
	t.Helper()
	require.Positive(t, trace.dataBeforeRequest, "TURN must send a Data indication before ChannelBind")
	require.True(t, trace.bindSucceeded, "no matching ChannelBind success")
	// The server's relay loop runs beside the bind handler. It can already use the
	// channel before the success is sent, and one packet that it looked up before
	// the bind can still leave as a Data indication afterwards.
	require.LessOrEqual(t, trace.dataAfterSuccess, 1, "TURN kept sending Data indications after ChannelBind success")
	require.Positive(t, trace.channelToWorker, "TURN never sent ChannelData to worker")
	require.Positive(t, trace.sendBeforeChannel, "worker never sent a Send indication before ChannelData")
	require.Positive(t, trace.channelFromWorker, "worker never switched to ChannelData")
	require.Zero(t, trace.sendAfterChannel, "worker reverted to Send indications after ChannelData")
}

func udpTuple(a net.Addr) netip.AddrPort {
	p := a.(*net.UDPAddr).AddrPort()
	return netip.AddrPortFrom(p.Addr().Unmap(), p.Port())
}
func (w *carrierWire) control(b []byte, _ net.Addr, out bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(b) >= 4 && b[0]>>6 == 1 {
		if binary.BigEndian.Uint16(b) == w.channel {
			if out {
				w.trace.channelToWorker++
			} else {
				w.trace.channelFromWorker++
			}
		}
		return
	}
	m := &stun.Message{Raw: b}
	if !stun.IsMessage(b) || m.Decode() != nil {
		return
	}
	var address stun.XORMappedAddress
	switch {
	case !out && m.Type == stun.BindingRequest:
		w.stunRequests++
	case out && m.Type == stun.BindingSuccess && address.GetFrom(m) == nil:
		w.stunReplies++
		w.stunMapped = udpTuple(&net.UDPAddr{IP: address.IP, Port: address.Port})
	case out && m.Type == stun.NewType(stun.MethodAllocate, stun.ClassSuccessResponse) && address.GetFrom(m) == nil:
		w.mapped = udpTuple(&net.UDPAddr{IP: address.IP, Port: address.Port})
	case out && m.Type == stun.NewType(stun.MethodChannelBind, stun.ClassSuccessResponse) && m.TransactionID == w.bind && w.channel != 0:
		w.trace.bindSucceeded = true
	case address.GetFromAs(m, stun.AttrXORPeerAddress) == nil && address.String() == w.peer.String():
		switch {
		case out && m.Type == stun.NewType(stun.MethodData, stun.ClassIndication):
			if w.channel == 0 {
				w.trace.dataBeforeRequest++
			} else if w.trace.bindSucceeded {
				w.trace.dataAfterSuccess++
			}
		case !out && m.Type == stun.NewType(stun.MethodSend, stun.ClassIndication):
			if w.trace.channelFromWorker == 0 {
				w.trace.sendBeforeChannel++
			} else {
				w.trace.sendAfterChannel++
			}
		case !out && m.Type == stun.NewType(stun.MethodChannelBind, stun.ClassRequest):
			channel, err := m.Get(stun.AttrChannelNumber)
			if err == nil && len(channel) == 4 {
				w.channel = binary.BigEndian.Uint16(channel)
				w.bind = m.TransactionID
			}
		}
	}
}
func (w *carrierWire) atPeer(b []byte, peer net.Addr, out bool) {
	actual := udpTuple(peer)
	if actual.Addr() != w.peer.Addr() || w.peer.Port() != 0 && actual.Port() != w.peer.Port() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !out && stun.IsMessage(b) && len(b) >= 20 && binary.BigEndian.Uint16(b) == stun.BindingRequest.Value() {
		w.peerChecks++
	}
	if out && len(b) >= 12 && b[0]>>6 == 2 && (b[1] < 192 || b[1] > 223) {
		w.lastMedia = time.Now()
	}
}

type carrierGenerator struct {
	turn.RelayAddressGeneratorStatic
	open func() (net.PacketConn, error)
	wire *carrierWire
}

func (g *carrierGenerator) AllocatePacketConn(turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	c, err := g.open()
	if err != nil {
		return nil, nil, err
	}
	return &turnTap{c, g.wire.atPeer}, c.LocalAddr(), nil
}

// Drop only replies to live worker transactions. Match Chrome's requests to
// worker successes separately, on the same peer tuple and during the fault.
type consentCut struct {
	mu                sync.Mutex
	active            bool
	peer              netip.AddrPort
	worker, chrome    map[[12]byte]bool
	dropped, answered int
	lastAnswered      time.Time
	bridgePeer        netip.AddrPort
}

func (c *consentCut) observe(b []byte, peer netip.AddrPort, out bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !out {
		c.bridgePeer = peer
	}
	if peer != c.peer || !stun.IsMessage(b) {
		return false
	}
	m := &stun.Message{Raw: b}
	if m.Decode() != nil {
		return false
	}
	switch {
	case out && m.Type == stun.BindingRequest:
		c.worker[m.TransactionID] = true
	case c.active && !out && m.Type == stun.BindingRequest:
		c.chrome[m.TransactionID] = true
	case !out && m.Type == stun.BindingSuccess && c.worker[m.TransactionID]:
		delete(c.worker, m.TransactionID)
		if c.active {
			c.dropped++
			return true
		}
	case out && m.Type == stun.BindingSuccess && c.chrome[m.TransactionID]:
		delete(c.chrome, m.TransactionID)
		c.answered++
		c.lastAnswered = time.Now()
	}
	return false
}
func TestTurnSpikeDirectionalFilter(t *testing.T) {
	peer := netip.MustParseAddrPort("127.0.0.1:40001")
	c := consentCut{peer: peer, worker: map[[12]byte]bool{}, chrome: map[[12]byte]bool{}}
	req := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	resp := stun.MustBuild(stun.NewTransactionIDSetter(req.TransactionID), stun.BindingSuccess)
	require.False(t, c.observe(req.Raw, peer, true))
	c.active = true // an already in-flight response must also be suppressed
	require.False(t, c.observe(resp.Raw, netip.AddrPort{}, false))
	require.True(t, c.observe(resp.Raw, peer, false))
	require.False(t, c.observe(req.Raw, peer, false))
	require.False(t, c.observe(resp.Raw, peer, true))
	require.Equal(t, 1, c.answered)
}

func TestTurnSpikeSTUNDiscoveryTrace(t *testing.T) {
	var w carrierWire
	mapped := stun.XORMappedAddress{IP: net.IPv4(192, 0, 2, 2), Port: 40000}
	request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	success := stun.MustBuild(stun.NewTransactionIDSetter(request.TransactionID), stun.BindingSuccess, &mapped)
	w.control(request.Raw, nil, false)
	w.control(success.Raw, nil, true)
	require.Equal(t, 1, w.stunRequests)
	require.Equal(t, 1, w.stunReplies)
	require.Equal(t, "192.0.2.2:40000", w.stunMapped.String())
	require.False(t, w.mapped.IsValid(), "worker Allocate must have separate mapping evidence")
}

func TestTurnSpikeTraceDetectsLateIndications(t *testing.T) {
	peer := netip.MustParseAddrPort("192.0.2.2:40001")
	wire := carrierWire{peer: peer, channel: 0x4001, trace: channelTrace{bindSucceeded: true}}
	channelData := []byte{0x40, 0x01, 0, 1, 0xff}
	wire.control(channelData, nil, true)
	wire.control(channelData, nil, false)
	address := stun.XORMappedAddress{IP: peer.Addr().AsSlice(), Port: int(peer.Port())}
	for _, method := range []stun.Method{stun.MethodSend, stun.MethodData} {
		msg := stun.MustBuild(stun.TransactionID, stun.NewType(method, stun.ClassIndication))
		require.NoError(t, address.AddToAs(msg, stun.AttrXORPeerAddress))
		wire.control(msg.Raw, nil, method == stun.MethodData)
	}
	require.Equal(t, 1, wire.trace.dataAfterSuccess)
	require.Equal(t, 1, wire.trace.sendAfterChannel)
}
