//go:build turnspike

package mediaworker

import (
	"context"
	"errors"
	"net"
	"net/netip"

	"github.com/pion/ice/v4"
)

var ErrSpikeNoPeer = errors.New("turnspike: no usable candidate on the bundled transport")

// SpikeOfferPeers separates offer eligibility from transport. Never resolve mDNS.
// Public literals here are evaluated offline. Provider reachability is unknown.
func SpikeOfferPeers(raw string, eligible func(netip.Addr) bool) ([]net.Addr, error) {
	offer, err := parseOffer(raw)
	if err != nil {
		return nil, err
	}
	seen := map[netip.Addr]bool{}
	var peers []net.Addr
	for _, line := range offer.candidates {
		c, err := ice.UnmarshalCandidate(line)
		if err != nil || !c.NetworkType().IsUDP() || c.Component() != 1 || c.Port() < 1 || c.Port() > 65535 {
			continue
		}
		addr, err := netip.ParseAddr(c.Address())
		if err != nil || !addr.Is4() || seen[addr] {
			continue
		}
		if !eligible(addr) {
			continue
		}
		switch c.Type() {
		case ice.CandidateTypeServerReflexive, ice.CandidateTypeRelay, ice.CandidateTypeHost:
		default:
			continue
		}
		seen[addr] = true
		peers = append(peers, net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, uint16(c.Port()))))
	}
	if len(peers) == 0 {
		return nil, ErrSpikeNoPeer
	}
	return peers, nil
}

// SpikePublicIPv4 is the spike's original offline public-address policy.
func SpikePublicIPv4(addr netip.Addr) bool {
	return addr.Is4() && addr.IsGlobalUnicast() && !addr.IsPrivate() && !nonPublicV4(addr)
}

// Conservative global-unicast exclusions for this IPv4-only fixture.
func nonPublicV4(a netip.Addr) bool {
	for _, p := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4"} {
		if netip.MustParsePrefix(p).Contains(a) {
			return true
		}
	}
	return false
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
	carrier := w.cfg.carrier.(*d1Carrier)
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
		generation := value.(*d1Generation)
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
