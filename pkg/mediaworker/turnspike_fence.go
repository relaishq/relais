//go:build turnspike

package mediaworker

import (
	"errors"
	"net/netip"
	"time"
)

// Both send sites (before enqueue and at allocation.WriteTo) check the same
// generation, peer and independently refreshed outbound consent under session.mu.
func (g *d1Generation) maySend(peer netip.AddrPort, now time.Time) bool {
	s := g.s
	if !g.live() || s.currentLeg() != g.carrier.leg || s.revokedRelayLegs[g.carrier.leg] || s.state.ICE.LocalUfrag != g.creds.LocalUfrag || s.state.ICE.RemoteAddr != peer || g.selected != peer {
		return false
	}
	for _, p := range g.pairs {
		if p.addr == peer {
			return p.valid && now.Before(p.lastOK.Add(defaultConsentTimeout))
		}
	}
	return false
}

func (c *d1Carrier) frameLocked(s *session, peer netip.AddrPort, raw []byte) ([]byte, error) {
	if s.currentLeg() != c.leg {
		return raw, nil
	}
	v, ok := c.generations.Load(s.state.ICE.LocalUfrag)
	if !ok {
		return nil, ErrRelayUnsupported
	}
	g := v.(*d1Generation)
	if !g.maySend(peer, time.Now()) {
		return nil, ErrRelayUnsupported
	}
	buf := make([]byte, 0, 17+len(raw))
	buf = append(buf, 0xf1)
	buf = append(buf, g.token[:]...)
	return append(buf, raw...), nil
}

var ErrSpikeStalePacket = errors.New("turnspike: stale carrier datagram")

// SpikeBridgeSend serializes the final application send with switch and cutoff.
// Bytes already accepted by the network before a switch can arrive later.
func (w *Worker) SpikeBridgeSend(peer netip.AddrPort, wire []byte, send func([]byte) error) error {
	c := w.cfg.carrier.(*d1Carrier)
	if len(wire) < 18 || wire[0] != 0xf1 {
		return ErrSpikeStalePacket
	}
	v, ok := c.packets.Load([16]byte(wire[1:17]))
	if !ok {
		return ErrSpikeStalePacket
	}
	g := v.(*d1Generation)
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if !g.maySend(peer, time.Now()) || !w.conn.(*relayConn).allowed(c.leg) {
		return ErrSpikeStalePacket
	}
	return send(wire[17:])
}

// SpikeLastOutbound exposes the authenticated selected-pair clock to the test.
func (w *Worker) SpikeLastOutbound(id string) time.Time {
	s := w.session(id)
	if s == nil {
		return time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := w.cfg.carrier.(*d1Carrier).generations.Load(s.state.ICE.LocalUfrag)
	if !ok {
		return time.Time{}
	}
	g := v.(*d1Generation)
	for _, p := range g.pairs {
		if p.addr == g.selected {
			return p.lastOK
		}
	}
	return time.Time{}
}

// SpikeReplayBridgeWire injects an already-framed callback through the real
// worker UDP socket to exercise queued output and reuse of the local leg port.
func (w *Worker) SpikeReplayBridgeWire(peer netip.AddrPort, wire []byte) error {
	c := w.cfg.carrier.(*d1Carrier)
	_, e := w.sendVia(wire, peer, c.leg)
	return e
}
