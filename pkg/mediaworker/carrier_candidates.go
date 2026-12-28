package mediaworker

import (
	"errors"
	"net"
	"net/netip"

	"github.com/pion/ice/v4"
)

// maxCarrierPeers bounds the TURN permissions of one allocation. Each distinct
// caller address needs one, and an offer can name about a thousand. A caller
// normally has one public IPv4 address per network interface.
const maxCarrierPeers = 8

var (
	ErrNoCarrierCandidate  = errors.New("mediaworker: no usable carrier candidate on the bundled transport")
	ErrTooManyCarrierPeers = errors.New("mediaworker: offer names too many carrier peer addresses")
)

type carrierCandidate struct {
	addr     netip.AddrPort
	priority uint32
}

func carrierCandidates(offer *remoteOffer, eligible func(netip.Addr) bool) []carrierCandidate {
	var candidates []carrierCandidate
	for _, line := range offer.candidates {
		c, err := ice.UnmarshalCandidate(line)
		if err != nil || !c.NetworkType().IsUDP() || c.Component() != 1 || c.Port() < 1 || c.Port() > 65535 {
			continue
		}
		ip, err := netip.ParseAddr(c.Address())
		if err != nil || !ip.Is4() || !eligible(ip) {
			continue
		}
		switch c.Type() {
		case ice.CandidateTypeHost, ice.CandidateTypeServerReflexive, ice.CandidateTypeRelay:
			candidates = append(candidates, carrierCandidate{netip.AddrPortFrom(ip, uint16(c.Port())), c.Priority()})
		}
	}
	return candidates
}

// admitCarrierCandidates returns the offer's usable candidates, or refuses the
// offer before any TURN request.
func admitCarrierCandidates(offer *remoteOffer, eligible func(netip.Addr) bool) ([]carrierCandidate, error) {
	candidates := carrierCandidates(offer, eligible)
	switch peers := len(permissionPeers(candidates)); {
	case peers == 0:
		return nil, ErrNoCarrierCandidate
	case peers > maxCarrierPeers:
		return nil, ErrTooManyCarrierPeers
	}
	return candidates, nil
}

func permissionPeers(candidates []carrierCandidate) []net.Addr {
	seen := make(map[netip.Addr]bool)
	var peers []net.Addr
	for _, c := range candidates {
		if !seen[c.addr.Addr()] {
			peers = append(peers, net.UDPAddrFromAddrPort(c.addr))
			seen[c.addr.Addr()] = true
		}
	}
	return peers
}

var nonPublicCarrierNetworks = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func publicCarrierIPv4(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, network := range nonPublicCarrierNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return true
}

// CarrierOfferEligible applies the same bundled transport, public IPv4 and
// address count checks used to install TURN permissions on the worker.
func CarrierOfferEligible(raw string) bool {
	offer, err := parseOffer(raw)
	if err != nil {
		return false
	}
	_, err = admitCarrierCandidates(offer, publicCarrierIPv4)
	return err == nil
}
