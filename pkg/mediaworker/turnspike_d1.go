//go:build turnspike

package mediaworker

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	randtime "math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
)

const turnSpike = true

// The bridge owns the socket. Each ICE generation owns only its checklist and
// transactions. All mutable pair state is protected by its session's mutex.

type d1Carrier struct {
	eligible     func(netip.Addr) bool
	leg, mapped  netip.AddrPort
	generations  sync.Map // local ufrag -> *d1Generation
	packets      sync.Map // random packet token -> generation
	transactions sync.Map // transaction ID -> *d1Generation
}
type d1ConsentRequest struct {
	peer  netip.AddrPort
	until time.Time
}
type d1Generation struct {
	consents map[[12]byte]d1ConsentRequest
	token    [16]byte
	carrier  *d1Carrier
	s        *session
	creds    iceState
	public   netip.AddrPort
	tie      uint64
	role     ice.Role
	pairs    []*d1Pair
	selected netip.AddrPort
}
type d1Pair struct {
	addr                     netip.AddrPort
	priority                 uint32
	valid, triggered, wanted bool
	request                  *stun.Message
	sentRole                 ice.Role
	retries                  int
	next, lastOK             time.Time
}

const d1Ta = 50 * time.Millisecond
const d1PeerPriority = 110<<24 | 65535<<8 | 255

// Chrome pairs a new local socket with retained remote candidates. While R1
// still answers STUN it can keep checking that host and never check a lower
// priority rollback relay. Order this spike's three advertised candidates
// by the path requested: cold carrier, then R1, then the rollback carrier.
const (
	d1ColdPriority     = 65535<<8 | 255
	d1R1Priority       = 1<<24 | d1ColdPriority
	d1RollbackPriority = 2<<24 | d1ColdPriority
)

// SpikeD1Config enables one bridge per worker for the tagged carrier fixture.
func SpikeD1Config(cfg Config, mapped netip.AddrPort, eligible func(netip.Addr) bool) Config {
	cfg.carrier = &d1Carrier{eligible: eligible, leg: cfg.Relay.Addr, mapped: mapped}
	return cfg
}

func (c *d1Carrier) answerLocked(s *session, creds *iceState, offer *remoteOffer, answer string) string {
	leg, public := s.currentLeg(), s.worker.MediaAddr()
	if creds.Relay != nil {
		leg, public = creds.Relay.Leg, creds.Relay.Public
	}
	if leg != c.leg {
		if s.pendingRestart != nil {
			candidate := fmt.Sprintf("1 1 udp %d %s %d typ host", d1R1Priority, public.Addr(), public.Port())
			return strings.Replace(answer, hostCandidate(public), candidate, 1)
		}
		return answer
	}
	g := &d1Generation{consents: map[[12]byte]d1ConsentRequest{}, carrier: c, s: s, creds: *creds, public: public, role: ice.Controlled, tie: d1Tie()}
	// Only offer IPs admitted by the fixture TURN permission policy.
	for _, line := range offer.candidates {
		cand, e := ice.UnmarshalCandidate(line)
		if e != nil || !cand.NetworkType().IsUDP() || cand.Component() != 1 || cand.Port() <= 0 || cand.Port() > 65535 {
			continue
		}
		ip, e := netip.ParseAddr(cand.Address())
		if e == nil && ip.Is4() && c.eligible(ip) && (cand.Type() == ice.CandidateTypeHost || cand.Type() == ice.CandidateTypeRelay || cand.Type() == ice.CandidateTypeServerReflexive) {
			g.addOffer(netip.AddrPortFrom(ip, uint16(cand.Port())), cand.Priority())
		}
	}
	rand.Read(g.token[:])
	c.packets.Store(g.token, g)
	c.generations.Store(creds.LocalUfrag, g)
	go g.run()
	priority := d1ColdPriority
	if s.pendingRestart != nil {
		priority = d1RollbackPriority
	}
	candidate := fmt.Sprintf("2 1 udp %d %s %d typ relay raddr %s rport %d", priority, public.Addr(), public.Port(), c.mapped.Addr(), c.mapped.Port())
	return strings.Replace(strings.Replace(answer, "a=ice-lite\r\n", "", 1), hostCandidate(public), candidate, 1)
}

func d1Tie() uint64 {
	var b [8]byte
	rand.Read(b[:])
	return binary.BigEndian.Uint64(b[:])
}

func (g *d1Generation) addOffer(addr netip.AddrPort, priority uint32) {
	for _, p := range g.pairs {
		if p.addr == addr {
			return
		}
	}
	g.pairs = append(g.pairs, &d1Pair{addr: addr, priority: priority})
	slices.SortStableFunc(g.pairs, func(a, b *d1Pair) int {
		if a.priority > b.priority {
			return -1
		}
		if a.priority < b.priority {
			return 1
		}
		return 0
	})
	if len(g.pairs) > 4 {
		g.pairs = g.pairs[:4]
	}
}

func (g *d1Generation) authenticatedPair(addr netip.AddrPort) *d1Pair {
	for _, p := range g.pairs {
		if p.addr == addr {
			return p
		}
	}
	if len(g.pairs) == 4 {
		// A new authenticated tuple gets a triggered check even if all four
		// signaled candidates were tried. Preserve the nominated pair.
		i := len(g.pairs) - 1
		if g.pairs[i].addr == g.selected {
			i--
		}
		g.clear(g.pairs[i])
		g.pairs = slices.Delete(g.pairs, i, i+1)
	}
	p := &d1Pair{addr: addr}
	g.pairs = append(g.pairs, p)
	return p
}

// Check generation, leg and cutoff even for packets already in flight.
func (g *d1Generation) live() bool {
	s := g.s
	if s.fenced.Load() || s.ctx.Err() != nil {
		return false
	}
	p := s.pendingRestart
	if p != nil && p.ice.LocalUfrag == g.creds.LocalUfrag && s.relayRestartAllowed(p) {
		return true
	}
	return !s.revokedRelayLegs[g.carrier.leg] && s.state.ICE.LocalUfrag == g.creds.LocalUfrag && s.currentLeg() == g.carrier.leg
}

func (c *d1Carrier) requestLocked(s *session, creds *iceState, msg *stun.Message, from netip.AddrPort) (bool, bool, error) {
	value, ok := c.generations.Load(creds.LocalUfrag)
	if !ok {
		if creds.Relay == nil || creds.Relay.Leg == c.leg {
			return false, false, errWrongUfrag
		}
		return true, msg.Contains(stun.AttrUseCandidate), nil
	}
	g := value.(*d1Generation)
	if !g.live() {
		return false, false, errWrongUfrag
	}
	var role ice.AttrControl
	var priority ice.PriorityAttr
	if !msg.Contains(stun.AttrICEControlling) && !msg.Contains(stun.AttrICEControlled) && !msg.Contains(stun.AttrPriority) && !msg.Contains(stun.AttrUseCandidate) && from == g.selected {
		return true, false, nil // RFC 7675 consent-only request
	}
	if msg.Contains(stun.AttrICEControlling) == msg.Contains(stun.AttrICEControlled) || role.GetFrom(msg) != nil || priority.GetFrom(msg) != nil {
		return false, false, errors.New("invalid ICE check")
	}
	if role.Role == g.role {
		if g.role == ice.Controlling && g.tie >= role.Tiebreaker || g.role == ice.Controlled && g.tie < role.Tiebreaker {
			reply := stun.MustBuild(stun.NewTransactionIDSetter(msg.TransactionID), stun.BindingError, stun.CodeRoleConflict, stun.NewShortTermIntegrity(creds.LocalPwd), stun.Fingerprint)
			_, _ = s.worker.sendVia(reply.Raw, from, c.leg)
			return false, false, errors.New("ICE role conflict")
		}
		g.flip()
	}
	p := g.authenticatedPair(from)
	if p.addr != g.selected && p.valid && !time.Now().Before(p.lastOK.Add(s.worker.cfg.consentTimeout)) {
		p.valid = false
	}
	if !p.valid {
		p.triggered = true
	}
	if msg.Contains(stun.AttrUseCandidate) && role.Role == ice.Controlling {
		p.wanted = true
	}
	selectNow := p.wanted && p.valid
	if selectNow && g.selected != from {
		g.selected = from
		if s.state.ICE.LocalUfrag == creds.LocalUfrag {
			s.consent.Reset(time.Until(p.lastOK.Add(s.worker.cfg.consentTimeout)))
		}
	}
	return selectNow, selectNow, nil
}

func (g *d1Generation) clear(p *d1Pair) {
	if p.request != nil {
		g.carrier.transactions.Delete(p.request.TransactionID)
	}
	p.request = nil
	p.retries = 0
}
func (g *d1Generation) pruneConsent(now time.Time) {
	for id, req := range g.consents {
		if now.IsZero() || !now.Before(req.until) {
			delete(g.consents, id)
			g.carrier.transactions.Delete(id)
		}
	}
}
func (g *d1Generation) flip() {
	g.pruneConsent(time.Time{})
	if g.role == ice.Controlled {
		g.role = ice.Controlling
	} else {
		g.role = ice.Controlled
	}
	g.selected = netip.AddrPort{}
	g.tie = d1Tie()
	for _, p := range g.pairs {
		g.clear(p)
		p.wanted, p.triggered, p.valid = false, true, false
		p.next = time.Time{}
	}
}

func (g *d1Generation) run() {
	// Start each pacing interval after the previous tick has completed. A
	// delayed goroutine must not send two checks on adjacent queued ticks.
	timer := time.NewTimer(d1Ta)
	defer timer.Stop()
	defer func() {
		g.s.mu.Lock()
		defer g.s.mu.Unlock()
		for _, p := range g.pairs {
			g.clear(p)
		}
		g.pruneConsent(time.Time{})
		g.carrier.generations.Delete(g.creds.LocalUfrag)
		g.carrier.packets.Delete(g.token)
	}()
	for {
		select {
		case <-g.s.ctx.Done():
			return
		case <-timer.C:
			g.s.mu.Lock()
			if !g.live() {
				g.s.mu.Unlock()
				return
			}
			closeSession := g.tick(time.Now())
			g.s.mu.Unlock()
			if closeSession {
				g.s.close()
				return
			}
			timer.Reset(d1Ta)
		}
	}
}

func (g *d1Generation) tick(now time.Time) bool {
	for _, p := range g.pairs {
		if p.addr == g.selected && now.Sub(p.lastOK) >= g.s.worker.cfg.consentTimeout {
			return true
		}
	}
	// One send per Ta. Triggered checks precede ordinary checks. Once selected,
	// check consent on that tuple at jittered five-second intervals with fresh transactions.
	for _, p := range g.pairs {
		if p.triggered {
			g.clear(p)
			p.triggered = false
			g.send(p, now)
			return false
		}
	}
	for _, p := range g.pairs {
		if g.selected.IsValid() && g.selected != p.addr || now.Before(p.next) {
			continue
		}
		if g.selected != p.addr && p.retries >= 7 {
			// Exhausted ordinary checks remain eligible for an inbound trigger.
			if p.request != nil {
				g.carrier.transactions.Delete(p.request.TransactionID)
				p.request = nil
			}
			continue
		}
		if p.valid && g.role == ice.Controlled && !g.selected.IsValid() {
			continue
		}
		g.send(p, now)
		return false
	}
	return false
}
func d1ConsentAt(t time.Time) time.Time {
	return t.Add(4*time.Second + time.Duration(randtime.Int64N(int64(2*time.Second))))
}

func (g *d1Generation) send(p *d1Pair, now time.Time) {
	username := stun.NewUsername(g.creds.RemoteUfrag + ":" + g.creds.LocalUfrag)
	key := stun.NewShortTermIntegrity(g.creds.RemotePwd)
	if g.selected == p.addr {
		g.pruneConsent(now)
		m := stun.MustBuild(stun.TransactionID, stun.BindingRequest, username, key, stun.Fingerprint)
		g.consents[m.TransactionID] = d1ConsentRequest{p.addr, now.Add(g.s.worker.cfg.consentTimeout)}
		g.carrier.transactions.Store(m.TransactionID, g)
		_, _ = g.s.worker.sendVia(m.Raw, p.addr, g.carrier.leg)
		p.next = d1ConsentAt(now)
		return
	}
	if p.request == nil {
		attrs := []stun.Setter{stun.TransactionID, stun.BindingRequest, username, ice.PriorityAttr(d1PeerPriority), ice.AttrControl{Role: g.role, Tiebreaker: g.tie}}
		if g.role == ice.Controlling && p.valid {
			attrs = append(attrs, ice.UseCandidate())
		}
		attrs = append(attrs, key, stun.Fingerprint)
		p.request = stun.MustBuild(attrs...)
		p.sentRole = g.role
		g.carrier.transactions.Store(p.request.TransactionID, g)
	}
	_, _ = g.s.worker.sendVia(p.request.Raw, p.addr, g.carrier.leg)
	p.next = now.Add((500 * time.Millisecond) << min(p.retries, 4))
	p.retries++
}
func (c *d1Carrier) response(msg *stun.Message, from, leg netip.AddrPort) {
	if leg != c.leg || (msg.Type != stun.BindingSuccess && msg.Type != stun.BindingError) {
		return
	}
	value, ok := c.transactions.Load(msg.TransactionID)
	if !ok {
		return
	}
	g := value.(*d1Generation)
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if !g.live() || stun.NewShortTermIntegrity(g.creds.RemotePwd).Check(msg) != nil || stun.Fingerprint.Check(msg) != nil {
		return
	}
	if req, ok := g.consents[msg.TransactionID]; ok {
		now := time.Now()
		var mapped stun.XORMappedAddress
		if req.peer != from || g.selected != from || !now.Before(req.until) || msg.Type != stun.BindingSuccess || mapped.GetFrom(msg) != nil || mapped.String() != g.public.String() {
			return
		}
		for _, p := range g.pairs {
			if p.addr == from && now.Before(p.lastOK.Add(g.s.worker.cfg.consentTimeout)) {
				delete(g.consents, msg.TransactionID)
				c.transactions.Delete(msg.TransactionID)
				p.lastOK = now
				g.s.consent.Reset(g.s.worker.cfg.consentTimeout)
				return
			}
		}
		return
	}
	for _, p := range g.pairs {
		if p.addr != from || p.request == nil || p.request.TransactionID != msg.TransactionID {
			continue
		}
		if msg.Type == stun.BindingError {
			var code stun.ErrorCodeAttribute
			if code.GetFrom(msg) == nil && code.Code == stun.CodeRoleConflict && p.sentRole == g.role {
				g.flip()
			}
			return
		}
		var mapped stun.XORMappedAddress
		if g.selected == from && !time.Now().Before(p.lastOK.Add(g.s.worker.cfg.consentTimeout)) {
			return
		}
		if mapped.GetFrom(msg) != nil || mapped.String() != g.public.String() {
			return
		}
		nominated := p.request.Contains(stun.AttrUseCandidate) || p.wanted
		g.clear(p)
		p.valid, p.triggered, p.lastOK = true, false, time.Now()
		p.next = time.Time{}
		if g.selected == p.addr {
			if g.s.state.ICE.LocalUfrag == g.creds.LocalUfrag {
				g.s.consent.Reset(g.s.worker.cfg.consentTimeout)
			}
			p.next = d1ConsentAt(p.lastOK)
			return
		}
		if nominated && g.s.worker.mapRelayAddr(from, g.s, c.leg) {
			s := g.s
			switched := false
			if pending := s.pendingRestart; pending != nil && pending.ice.LocalUfrag == g.creds.LocalUfrag && s.state.ICE.LocalUfrag != g.creds.LocalUfrag {
				pending.receive = from
				switched = s.switchRelayLocked(relayPath{c.leg, from})
				if !switched {
					return
				}
			} else {
				s.state.ICE.RemoteAddr = from
				s.nominatedOnce.Do(func() { close(s.nominated) })
			}
			g.selected = from
			s.consent.Reset(s.worker.cfg.consentTimeout)
			p.next = d1ConsentAt(p.lastOK)
			// The PLI uses the same outbound consent fence as media.
			// Publish selection before sending it on the rollback generation.
			if switched {
				s.requestKeyframe("relay-change")
			}
		}
		return
	}
}

func (c *d1Carrier) ownsLeg(leg netip.AddrPort) bool { return c.leg == leg }
