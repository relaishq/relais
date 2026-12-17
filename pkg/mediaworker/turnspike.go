//go:build turnspike

package mediaworker

import (
	"context"
	"errors"
	"net"
	"net/netip"

	"github.com/pion/ice/v4"
	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/internal/relayleg"
)

var ErrSpikeNoPeer = errors.New("turnspike: no usable candidate on the bundled transport")

// SpikePermitOffer is called before creating a session or returning an answer.
// S0 deliberately permits only local destinations, including synthetic srflx/relay.
func SpikePermitOffer(client *turn.Client, raw string, loopbackHost bool) error {
	peers, err := SpikeOfferPeers(raw, loopbackHost)
	if err != nil {
		return err
	}
	for _, peer := range peers {
		if !peer.(*net.UDPAddr).IP.IsLoopback() {
			return errors.New("turnspike: public IP classification only; network confined to loopback")
		}
	}
	return client.CreatePermission(peers...)
}

// SpikeOfferPeers separates offer eligibility from transport. Never resolve mDNS.
// Public literals here are evaluated offline. Provider reachability is unknown.
func SpikeOfferPeers(raw string, loopbackHost bool) ([]net.Addr, error) {
	offer, err := parseOffer(raw)
	if err != nil {
		return nil, err
	}
	seen := map[netip.Addr]bool{}
	var peers []net.Addr
	for _, line := range offer.candidates {
		c, err := ice.UnmarshalCandidate(line)
		if err != nil || !c.NetworkType().IsUDP() || c.Component() != 1 || c.Port() == 0 {
			continue
		}
		addr, err := netip.ParseAddr(c.Address())
		if err != nil || !addr.Is4() || seen[addr] {
			continue
		}
		public := addr.IsGlobalUnicast() && !addr.IsPrivate() && !nonPublicV4(addr)
		if !public && !addr.IsLoopback() {
			continue
		}
		switch c.Type() {
		case ice.CandidateTypeServerReflexive, ice.CandidateTypeRelay:
		case ice.CandidateTypeHost:
			if !public && !loopbackHost {
				continue
			}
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

// SpikeBindTarget sends from the worker media socket after the late leg is
// configured. BindRelay itself always addresses the primary (cold) leg.
func (w *Worker) SpikeBindTarget(ctx context.Context, target netip.AddrPort, token string) (netip.AddrPort, error) {
	c := w.conn.(*relayConn)
	if !c.allowed(target) {
		return netip.AddrPort{}, ErrRelayUnsupported
	}
	c.bindingMu.Lock()
	c.bindingToken = token
	c.bindingMu.Unlock()
	if _, err := c.conn.WriteToUDPAddrPort(relayleg.Binding(relayleg.Hello, token, netip.AddrPort{}), target); err != nil {
		return netip.AddrPort{}, err
	}
	return w.WaitRelayObservation(ctx)
}

// SpikeFullICEPeer installs the tuple selected by the cold full agent. Only
// authenticated checks from that tuple renew consent while its leg is current.
func (w *Worker) SpikeFullICEPeer(id string, leg, peer netip.AddrPort, selected bool) bool {
	s := w.session(id)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fenced.Load() || s.currentLeg() != leg || s.revokedRelayLegs[leg] {
		return false
	}
	if selected {
		if !w.mapRelayAddr(peer, s, leg) {
			return false
		}
		s.state.ICE.RemoteAddr = peer
		s.nominatedOnce.Do(func() { close(s.nominated) })
	}
	if peer != s.state.ICE.RemoteAddr {
		return false
	}
	s.consent.Reset(w.cfg.consentTimeout)
	return true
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

// SpikeProbeLateLeg temporarily receives the authenticated observation from a
// second leg. The caller decides whether the observed tuple can be enrolled.
func (w *Worker) SpikeProbeLateLeg(ctx context.Context, target netip.AddrPort, token string) (netip.AddrPort, error) {
	c := w.conn.(*relayConn)
	c.peersMu.Lock()
	if c.peers == nil {
		c.peers = map[netip.AddrPort]bool{c.relay: true}
	}
	c.peers[target] = true
	c.peersMu.Unlock()
	observed, err := w.SpikeBindTarget(ctx, target, token)
	if err != nil || observed != w.LocalAddr() {
		c.peersMu.Lock()
		delete(c.peers, target)
		c.peersMu.Unlock()
	}
	return observed, err
}

var ErrSpikeNoNomination = errors.New("turnspike: cold nomination deadline; wait for host")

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
