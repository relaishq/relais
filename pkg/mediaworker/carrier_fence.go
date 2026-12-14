package mediaworker

import (
	"errors"
	"net/netip"
	"time"

	"github.com/pion/stun/v4"
)

const (
	carrierMediaFrame  byte = 0xf1
	carrierCheckFrame  byte = 0xf2
	carrierFrameHeader      = 17 // kind and random 16-byte generation token
)

// Enqueue and the final TURN socket write check the same
// generation, peer and independently refreshed outbound consent under session.mu.
func (g *carrierGeneration) maySend(peer netip.AddrPort, now time.Time) bool {
	deadline := g.sendDeadline(peer)
	return now.Before(deadline)
}

func (g *carrierGeneration) sendDeadline(peer netip.AddrPort) time.Time {
	s := g.s
	if g.live() && s.currentLeg() == g.carrier.leg && !s.revokedRelayLegs[g.carrier.leg] && s.state.ICE.LocalUfrag == g.creds.LocalUfrag && s.state.ICE.RemoteAddr == peer && g.selected == peer {
		for _, p := range g.pairs {
			if p.addr == peer && p.valid {
				return p.lastOK.Add(s.worker.cfg.consentTimeout)
			}
		}
	}
	return time.Time{}
}

func (c *carrierICE) frameLocked(s *session, peer netip.AddrPort, raw []byte) ([]byte, error) {
	if s.currentLeg() != c.leg {
		return raw, nil
	}
	v, ok := c.generations.Load(s.state.ICE.LocalUfrag)
	if !ok {
		return nil, ErrRelayUnsupported
	}
	g := v.(*carrierGeneration)
	if !g.maySend(peer, time.Now()) {
		return nil, ErrRelayUnsupported
	}
	return g.frame(carrierMediaFrame, raw), nil
}

func (g *carrierGeneration) frame(kind byte, raw []byte) []byte {
	buf := make([]byte, 0, carrierFrameHeader+len(raw))
	buf = append(buf, kind)
	buf = append(buf, g.token[:]...)
	return append(buf, raw...)
}

var errStaleCarrierPacket = errors.New("mediaworker: stale carrier datagram")

type carrierDatagram struct {
	g     *carrierGeneration
	peer  netip.AddrPort
	check bool
}

func (c *carrierICE) decodeFrame(peer netip.AddrPort, wire []byte) (carrierDatagram, bool) {
	if len(wire) <= carrierFrameHeader || (wire[0] != carrierMediaFrame && wire[0] != carrierCheckFrame) {
		return carrierDatagram{}, false
	}
	if wire[0] == carrierCheckFrame && !stun.IsMessage(wire[carrierFrameHeader:]) {
		return carrierDatagram{}, false
	}
	v, ok := c.packets.Load([16]byte(wire[1:carrierFrameHeader]))
	if !ok {
		return carrierDatagram{}, false
	}
	return carrierDatagram{v.(*carrierGeneration), peer, wire[0] == carrierCheckFrame}, true
}

// authorized runs under the session lock through the final UDP write.
func (d carrierDatagram) authorized(now time.Time) (time.Time, bool) {
	g := d.g
	if !g.s.worker.conn.(*relayConn).allowed(g.carrier.leg) {
		return time.Time{}, false
	}
	if d.check {
		return time.Time{}, g.live() && g.s.carrierPeers[d.peer.Addr()]
	}
	deadline := g.sendDeadline(d.peer)
	return deadline, now.Before(deadline)
}

func (g *carrierGeneration) sendCheck(raw []byte, peer netip.AddrPort) (int, error) {
	if g.carrier.bridge != nil {
		raw = g.frame(carrierCheckFrame, raw)
	}
	return g.s.worker.sendVia(raw, peer, g.carrier.leg)
}

func (s *session) sendBinding(creds *iceState, raw []byte, peer, leg netip.AddrPort) (int, error) {
	if c := s.carrier; c != nil && c.bridge != nil && c.ownsLeg(leg) {
		v, ok := c.generations.Load(creds.LocalUfrag)
		if !ok {
			return 0, errStaleCarrierPacket
		}
		return v.(*carrierGeneration).sendCheck(raw, peer)
	}
	return s.worker.sendVia(raw, peer, leg)
}
