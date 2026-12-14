//go:build turnspike

package mediaworker

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/pion/ice/v4"
)

const turnSpike = true

var ErrSpikeNoPeer = ErrNoCarrierCandidate

func SpikeOfferPeers(raw string, eligible func(netip.Addr) bool) ([]net.Addr, error) {
	offer, err := parseOffer(raw)
	if err != nil {
		return nil, err
	}
	peers := permissionPeers(carrierCandidates(offer, eligible))
	if len(peers) == 0 {
		return nil, ErrNoCarrierCandidate
	}
	return peers, nil
}

func SpikePublicIPv4(addr netip.Addr) bool { return publicCarrierIPv4(addr) }

// SpikeD1Config enables one bridge per worker for the tagged carrier fixture.
func SpikeD1Config(cfg Config, mapped netip.AddrPort, eligible func(netip.Addr) bool) Config {
	cfg.carrier = &carrierICE{eligible: eligible, leg: cfg.Relay.Addr, mapped: mapped}
	return cfg
}

var ErrSpikeNoNomination = errors.New("turnspike: cold nomination deadline; wait for host")

func (w *Worker) SpikePendingCheck(id string, generation uint64) bool {
	s := w.session(id)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pendingRestart
	return p != nil && p.from.Generation+1 == generation && p.receive.IsValid()
}

func (w *Worker) SpikeSameAssociation(id string) (func(onCarrier bool) bool, error) {
	s := w.session(id)
	if s == nil {
		return nil, ErrUnknownSession
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	connection := s.dtlsConn
	if connection == nil || s.srtpIn == nil {
		return nil, ErrNotEstablished
	}
	carrier := w.cfg.carrier
	return func(onCarrier bool) bool {
		if w.session(id) != s {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.dtlsConn != connection || carrier.ownsLeg(s.currentLeg()) != onCarrier {
			return false
		}
		if !onCarrier {
			return true
		}
		value, ok := carrier.generations.Load(s.state.ICE.LocalUfrag)
		if !ok {
			return false
		}
		generation := value.(*carrierGeneration)
		return generation.role == ice.Controlled && generation.selected.IsValid() && generation.selected == s.state.ICE.RemoteAddr
	}, nil
}

// SpikeAwaitNomination bounds one cold attempt. Release its session and TURN
// allocation before returning the placement fallback to the coordinator.
func (w *Worker) SpikeAwaitNomination(ctx context.Context, id string, closeAllocation func() error) error {
	s := w.session(id)
	if s == nil {
		return ErrUnknownSession
	}
	select {
	case <-s.nominated:
		return nil
	case <-ctx.Done():
		select {
		case <-s.nominated:
			return nil
		default:
		}
		return errors.Join(ErrSpikeNoNomination, w.EndSession(id), closeAllocation())
	}
}

// SpikeConsent returns the worker-selected tuple and its authenticated outbound consent clock.
func (w *Worker) SpikeConsent(id string) (netip.AddrPort, time.Time) {
	s := w.session(id)
	if s == nil {
		return netip.AddrPort{}, time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := w.cfg.carrier.generations.Load(s.state.ICE.LocalUfrag)
	if !ok {
		return netip.AddrPort{}, time.Time{}
	}
	g := v.(*carrierGeneration)
	for _, p := range g.pairs {
		if p.addr == g.selected {
			return p.addr, p.lastOK
		}
	}
	return netip.AddrPort{}, time.Time{}
}

var ErrSpikeStalePacket = errStaleCarrierPacket

func (w *Worker) SpikeBridgeSend(peer netip.AddrPort, wire []byte, send func([]byte) error) error {
	frame, ok := w.cfg.carrier.decodeFrame(peer, wire)
	if !ok {
		return errStaleCarrierPacket
	}
	frame.g.s.mu.Lock()
	defer frame.g.s.mu.Unlock()
	if _, ok = frame.authorized(time.Now()); !ok {
		return errStaleCarrierPacket
	}
	return send(wire[17:])
}

// SpikeCarrierFixture connects the tagged topology's synthetic routing slot and
// address policy to the production allocation, bridge, and session lifecycle.
func SpikeCarrierFixture(ctx context.Context, cfg Config, turn CarrierConfig, bind netip.Addr, eligible func(netip.Addr) bool, observe func([]byte, netip.AddrPort, bool) bool) (*Worker, netip.AddrPort, netip.AddrPort, func() error, error) {
	b, err := allocateCarrier(ctx, turn, bind, carrierLoopback)
	if err != nil {
		return nil, netip.AddrPort{}, netip.AddrPort{}, nil, err
	}
	b.allocation = &spikeObservedAllocation{b.allocation, observe}
	cfg.Relay.Addr, cfg.Relay.PublicAddr = udpAddrPort(b.local.LocalAddr()), b.public
	cfg = SpikeD1Config(cfg, b.mapped, eligible)
	cfg.carrier.bridge = b
	w, err := New(cfg)
	if err != nil {
		_ = b.close()
		return nil, netip.AddrPort{}, netip.AddrPort{}, nil, err
	}
	b.start(w, cfg.carrier)
	return w, cfg.Relay.Addr, b.mapped, b.close, nil
}

type spikeObservedAllocation struct {
	net.PacketConn
	observe func([]byte, netip.AddrPort, bool) bool
}

func (c *spikeObservedAllocation) ReadFrom(buf []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(buf)
		if err != nil || !c.observe(buf[:n], udpAddrPort(addr), false) {
			return n, addr, err
		}
	}
}
func (c *spikeObservedAllocation) WriteTo(buf []byte, to net.Addr) (int, error) {
	c.observe(buf, udpAddrPort(to), true)
	return c.PacketConn.WriteTo(buf, to)
}
