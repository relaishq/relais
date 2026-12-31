package mediaworker

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// CarrierConfig contains the short-lived TURN credential for one placement.
type CarrierConfig struct {
	Server   netip.AddrPort `json:"server"`
	Username string         `json:"username"`
	Password string         `json:"password"`
}

// CreateCarrierSession places one cold call on a dedicated TURN allocation.
// Call CommitCarrierAnswer when control commits the answer to signaling.
// The allocated leg stays private to this session, outside the relay set.
func (w *Worker) CreateCarrierSession(ctx context.Context, offer string, cfg CarrierConfig) (id, answer string, lease sessionstore.Lease, err error) {
	return w.createCarrierSession(ctx, offer, cfg, publicCarrierIPv4, carrierLoopback)
}

var carrierLoopback = netip.MustParseAddrPort("127.0.0.1:0")

func (w *Worker) createCarrierSession(ctx context.Context, raw string, cfg CarrierConfig, eligible func(netip.Addr) bool, local netip.AddrPort) (id, answer string, lease sessionstore.Lease, err error) {
	return w.createAuthorizedCarrier(ctx, raw, cfg, eligible, local, sessionstore.ControlLease{})
}

func (w *Worker) createAuthorizedCarrier(ctx context.Context, raw string, cfg CarrierConfig, eligible func(netip.Addr) bool, local netip.AddrPort, guard sessionstore.ControlLease) (id, answer string, lease sessionstore.Lease, err error) {
	leg, ok := w.conn.(*relayConn)
	if !ok {
		return "", "", lease, ErrRelayUnsupported
	}
	if w.cfg.StoreProfile && guard.Holder == "" {
		return "", "", lease, ErrControlAdmission
	}
	if w.cfg.Relay.DialOut && !w.linkReady.Load() {
		return "", "", lease, ErrNotEstablished
	}
	offer, err := parseOffer(raw, w.callerVideo...)
	if err != nil {
		return "", "", lease, err
	}
	candidates, err := admitCarrierCandidates(offer, eligible)
	if err != nil {
		return "", "", lease, err
	}
	w.mu.Lock()
	if closed := w.closed; closed || w.draining {
		w.mu.Unlock()
		if closed {
			return "", "", lease, ErrClosed
		}
		return "", "", lease, ErrDraining
	}
	w.running.Add(1)
	w.mu.Unlock()
	defer w.running.Done()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-w.stopRenew:
			cancel()
		case <-ctx.Done():
		}
	}()
	// A specific IPv6 bind needs IPv6 loopback. Wildcard binds use IPv4
	// loopback, including [::] on a dual-stack socket. TURN always uses IPv4.
	if w.localAddr.Addr().Is6() && !w.localAddr.Addr().IsUnspecified() {
		local = netip.AddrPortFrom(netip.IPv6Loopback(), local.Port())
	}
	b, err := allocateCarrier(ctx, cfg, netip.IPv4Unspecified(), local)
	if err != nil {
		return "", "", lease, carrierUnavailable(err)
	}
	if err = b.permit(ctx, candidates); err != nil {
		return "", "", lease, carrierUnavailable(errors.Join(err, b.close()))
	}
	c := &carrierICE{allocation: sessionstore.CarrierAllocation{Nonce: rand.Text(), Public: b.public, Private: udpAddrPort(b.local.LocalAddr()), SlotEpoch: 1}, eligible: eligible, mapped: b.mapped, leg: udpAddrPort(b.local.LocalAddr()), bridge: b}
	leg.peersMu.Lock()
	if leg.carriers == nil {
		leg.carriers = make(map[netip.AddrPort]*carrierICE)
	}
	leg.carriers[c.leg] = c
	leg.peersMu.Unlock()
	b.detach = func() {
		leg.peersMu.Lock()
		delete(leg.carriers, c.leg)
		leg.peersMu.Unlock()
	}
	b.start(w, c)
	id, answer, err = w.admitOffer(ctx, raw, "", func(l sessionstore.Lease) { lease = l }, offer, c, guard, candidates)
	if err != nil {
		err = errors.Join(err, b.close())
	}
	return
}

// carrierUnavailable wraps a TURN failure that comes before the session claim.
func carrierUnavailable(err error) error {
	step := "carrier"
	if errors.Is(err, context.DeadlineExceeded) {
		step = "carrier_timeout"
	}
	return &createStepError{errors.Join(ErrCarrierUnavailable, err), step}
}

func (w *Worker) carrierOnLeg(addr netip.AddrPort) *carrierICE {
	if c := w.cfg.carrier; c != nil && c.leg == addr {
		return c
	}
	if conn, ok := w.conn.(*relayConn); ok {
		conn.peersMu.RLock()
		defer conn.peersMu.RUnlock()
		return conn.carriers[addr]
	}
	return nil
}

type carrierBridge struct {
	local          *net.UDPConn
	transport      *carrierTransport
	client         *turn.Client
	allocation     net.PacketConn
	public, mapped netip.AddrPort

	detach func()
	loops  sync.WaitGroup
	once   sync.Once
	err    error
}

// Pion returns the relayed address from Allocate but does not expose its
// XOR-MAPPED-ADDRESS. Capture the matching response on the same UDP socket.
type carrierTransport struct {
	*net.UDPConn
	server    netip.AddrPort
	writeMu   sync.Mutex                      // deadline and UDP write form one operation
	current   atomic.Pointer[carrierDatagram] // only the bridge writer calls allocation.WriteTo
	abandoned atomic.Bool                     // stop new setup transactions when placement is cancelled
	allocated atomic.Bool
	request   atomic.Pointer[[12]byte]
	mapped    chan netip.AddrPort
}

func udpAddrPort(a net.Addr) netip.AddrPort {
	addr := a.(*net.UDPAddr).AddrPort()
	return netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
}
func (c *carrierTransport) WriteTo(p []byte, to net.Addr) (int, error) {
	if c.abandoned.Load() && len(p) >= 2 {
		kind := binary.BigEndian.Uint16(p)
		if kind == stun.NewType(stun.MethodAllocate, stun.ClassRequest).Value() || kind == stun.NewType(stun.MethodCreatePermission, stun.ClassRequest).Value() {
			return 0, context.Canceled
		}
	}
	if !c.allocated.Load() && stun.IsMessage(p) {
		m := &stun.Message{Raw: p}
		if m.Decode() == nil && m.Type == stun.NewType(stun.MethodAllocate, stun.ClassRequest) {
			id := m.TransactionID
			c.request.Store(&id)
		}
	}
	// Pion can wait for permission before writing data. Take the session
	// lock here, at the UDP write, so that wait cannot delay a cutoff.
	if len(p) >= 4 && (p[0]>>6 == 1 || binary.BigEndian.Uint16(p) == stun.NewType(stun.MethodSend, stun.ClassIndication).Value()) {
		frame := c.current.Load()
		if frame == nil {
			return 0, errStaleCarrierPacket
		}
		frame.g.s.mu.Lock()
		defer frame.g.s.mu.Unlock()
		deadline, valid := frame.authorized(time.Now())
		if !valid {
			return 0, errStaleCarrierPacket
		}
		return c.write(p, to, deadline)
	}
	return c.write(p, to, time.Time{})
}

func (c *carrierTransport) write(p []byte, to net.Addr, consent time.Time) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	deadline := time.Now().Add(time.Second)
	if !consent.IsZero() && consent.Before(deadline) {
		deadline = consent
	}
	if err := c.SetWriteDeadline(deadline); err != nil {
		return 0, err
	}
	return c.UDPConn.WriteTo(p, to)
}

func (c *carrierTransport) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, from, err := c.UDPConn.ReadFrom(p)
		if err != nil {
			return 0, nil, err
		}
		if udpAddrPort(from) != c.server {
			continue
		}
		if !c.allocated.Load() && stun.IsMessage(p[:n]) {
			m := &stun.Message{Raw: p[:n]}
			id := c.request.Load()
			var mapped stun.XORMappedAddress
			if id != nil && m.Decode() == nil && m.TransactionID == *id && m.Type == stun.NewType(stun.MethodAllocate, stun.ClassSuccessResponse) && mapped.GetFrom(m) == nil {
				c.mapped <- udpAddrPort(&net.UDPAddr{IP: mapped.IP, Port: mapped.Port})
				c.allocated.Store(true)
			}
		}
		return n, from, nil
	}
}

// carrierPortWait bounds an allocation on one local port while another try can
// follow. An allocation takes two round trips to the TURN server.
const carrierPortWait = 500 * time.Millisecond

// allocateCarrier asks from up to three local ports, one after the other. A TURN
// service can stay silent to one port, however often Pion repeats the request,
// and answer another port at once. The last port has the rest of ctx.
func allocateCarrier(ctx context.Context, cfg CarrierConfig, bind netip.Addr, local netip.AddrPort) (*carrierBridge, error) {
	for range 2 {
		try, cancel := context.WithTimeout(ctx, carrierPortWait)
		b, err := allocateCarrierPort(try, cfg, bind, local)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return b, err
		}
	}
	return allocateCarrierPort(ctx, cfg, bind, local)
}

func allocateCarrierPort(ctx context.Context, cfg CarrierConfig, bind netip.Addr, local netip.AddrPort) (_ *carrierBridge, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !cfg.Server.Addr().Is4() || cfg.Server.Port() == 0 || cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("mediaworker: invalid IPv4 TURN endpoint or empty credential")
	}
	b := &carrierBridge{}
	defer func() {
		if err != nil {
			err = errors.Join(err, b.close())
		}
	}()
	socket, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(bind, 0)))
	if err != nil {
		return nil, err
	}
	transport := &carrierTransport{UDPConn: socket, server: cfg.Server, mapped: make(chan netip.AddrPort, 1)}
	b.transport = transport
	b.client, err = turn.NewClient(&turn.ClientConfig{Conn: transport, TURNServerAddr: cfg.Server.String(), Username: cfg.Username, Password: cfg.Password, RequestedAddressFamily: turn.RequestedAddressFamilyIPv4})
	if err != nil {
		return nil, err
	}
	if err = b.client.Listen(); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, b.cancelSetup)
	b.allocation, err = b.client.Allocate()
	if !stop() {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	select {
	case b.mapped = <-transport.mapped:
	default:
		return nil, errors.New("mediaworker: TURN Allocate response missing mapped address")
	}
	b.public = udpAddrPort(b.allocation.LocalAddr())
	b.local, err = net.ListenUDP("udp", net.UDPAddrFromAddrPort(local))
	return b, err
}

// Closing Pion transactions wakes a blocked Allocate or CreatePermission.
// Also reject a request whose transaction was inserted after cancellation.
// Keep the socket available to send Refresh(0) for an existing allocation.
func (b *carrierBridge) cancelSetup() {
	b.transport.abandoned.Store(true)
	b.client.Close()
}

func (b *carrierBridge) permit(ctx context.Context, candidates []carrierCandidate) error {
	peers := permissionPeers(candidates)
	if len(peers) == 0 {
		return ErrNoCarrierCandidate
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, b.cancelSetup)
	err := b.client.CreatePermission(peers...)
	if !stop() {
		return ctx.Err()
	}
	return err
}

func (b *carrierBridge) start(w *Worker, c *carrierICE) {
	// The bridge and worker share a host. A dial-out worker's relay-observed
	// address may belong to a NAT. Address its bound socket in both directions.
	workerAddr := w.localAddr
	if workerAddr.Addr().IsUnspecified() {
		workerAddr = netip.AddrPortFrom(c.leg.Addr(), workerAddr.Port())
	}
	b.loops.Go(func() {
		buf := make([]byte, 65536)
		for {
			n, addr, err := b.allocation.ReadFrom(buf)
			if err != nil {
				return
			}
			peer := udpAddrPort(addr)
			_, _ = b.local.WriteToUDPAddrPort(append(relay.AppendHeader(nil, peer), buf[:n]...), workerAddr)
		}
	})
	b.loops.Go(func() {
		buf := make([]byte, 65536)
		for {
			n, src, err := b.local.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			if src != workerAddr {
				continue
			}
			peer, raw, err := relay.ParseHeader(buf[:n])
			if err != nil {
				continue
			}
			frame, ok := c.decodeFrame(peer, raw)
			if !ok {
				continue
			}
			frame.g.s.mu.Lock()
			_, valid := frame.authorized(time.Now())
			frame.g.s.mu.Unlock()
			if valid {
				b.transport.current.Store(&frame)
				_, _ = b.allocation.WriteTo(raw[carrierFrameHeader:], net.UDPAddrFromAddrPort(peer))
				b.transport.current.Store(nil)
			}
		}
	})
}

func (b *carrierBridge) close() error {
	b.once.Do(func() {
		if b.detach != nil {
			b.detach()
		}
		if b.local != nil {
			_ = b.local.Close()
		}
		if b.allocation != nil {
			b.err = b.allocation.Close()
		}
		if b.client != nil {
			b.client.Close()
		}
		if b.transport != nil {
			_ = b.transport.Close()
		}
		b.loops.Wait()
	})
	return b.err
}
