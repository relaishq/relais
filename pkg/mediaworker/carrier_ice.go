package mediaworker

import (
	"cmp"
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
	"github.com/relaishq/relais/pkg/sessionstore"
)

// The bridge owns the socket. Each ICE generation owns only its checklist and
// transactions. All mutable pair state is protected by its session's mutex.

type carrierICE struct {
	guard        sessionstore.ControlLease
	allocation   sessionstore.CarrierAllocation
	cutoff       bool // protected by session.mu; irreversible before bridge close
	released     bool // protected by session.mu
	bridge       *carrierBridge
	eligible     func(netip.Addr) bool
	leg, mapped  netip.AddrPort
	generations  sync.Map // local ufrag -> *carrierGeneration
	packets      sync.Map // random packet token -> generation
	transactions sync.Map // transaction ID -> *carrierGeneration
}
type carrierConsentRequest struct {
	peer   netip.AddrPort
	sentAt time.Time
}
type carrierGeneration struct {
	consents map[[12]byte]carrierConsentRequest
	token    [16]byte
	carrier  *carrierICE
	s        *session
	creds    iceState
	public   netip.AddrPort
	tie      uint64
	role     ice.Role
	pairs    []*carrierPair
	selected netip.AddrPort
}
type carrierPair struct {
	addr                      netip.AddrPort
	priority                  uint32
	valid, triggered, wanted  bool
	request                   *stun.Message
	sentRole                  ice.Role
	retries                   int
	requestSent, next, lastOK time.Time
}

const carrierCheckInterval = 50 * time.Millisecond
const carrierPeerPriority = 110<<24 | 65535<<8 | 255

// Chrome keeps remote candidates across restarts. Each requested generation
// must outrank its predecessor, including R1 retries after a rollback. Keep
// component 1 in the low byte and the advertised priority within 31 bits.
const coldPriority = 65535<<8 | 255
const firstRollbackPriority = 2<<24 | coldPriority
const maxCarrierGeneration = 2 + (1<<31-1-firstRollbackPriority)>>8

func carrierPriority(generation uint64) uint64 {
	if generation <= 2 {
		return generation<<24 | coldPriority // original cold, R1 and rollback priorities
	}
	return firstRollbackPriority + (generation-2)<<8
}

func (c *carrierICE) answerLocked(s *session, creds *iceState, candidates []carrierCandidate, answer string) string {
	leg, public := s.currentLeg(), s.worker.MediaAddr()
	if creds.Relay != nil {
		leg, public = creds.Relay.Leg, creds.Relay.Public
	}
	var generation uint64
	if p := s.pendingRestart; p != nil {
		generation = p.from.Generation + 1
	}
	priority := carrierPriority(generation)
	if leg != c.leg {
		if s.pendingRestart != nil {
			candidate := fmt.Sprintf("1 1 udp %d %s %d typ host", priority, public.Addr(), public.Port())
			return strings.Replace(answer, hostCandidate(public), candidate, 1)
		}
		return answer
	}
	g := &carrierGeneration{consents: map[[12]byte]carrierConsentRequest{}, carrier: c, s: s, creds: *creds, public: public, role: ice.Controlled, tie: carrierTiebreaker()}
	for _, candidate := range candidates {
		if s.carrierPeers[candidate.addr.Addr()] {
			g.addOffer(candidate.addr, candidate.priority)
		}
	}
	rand.Read(g.token[:])
	c.packets.Store(g.token, g)
	c.generations.Store(creds.LocalUfrag, g)
	go g.run()
	candidate := fmt.Sprintf("2 1 udp %d %s %d typ relay raddr %s rport %d", priority, public.Addr(), public.Port(), c.mapped.Addr(), c.mapped.Port())
	return strings.Replace(strings.Replace(answer, "a=ice-lite\r\n", "", 1), hostCandidate(public), candidate, 1)
}

func carrierTiebreaker() uint64 {
	var b [8]byte
	rand.Read(b[:])
	return binary.BigEndian.Uint64(b[:])
}

func (g *carrierGeneration) addOffer(addr netip.AddrPort, priority uint32) {
	i := slices.IndexFunc(g.pairs, func(p *carrierPair) bool { return p.addr == addr })
	if i < 0 {
		g.pairs = append(g.pairs, &carrierPair{addr: addr, priority: priority})
	} else {
		g.pairs[i].priority = max(priority, g.pairs[i].priority)
	}
	slices.SortStableFunc(g.pairs, func(a, b *carrierPair) int { return cmp.Compare(b.priority, a.priority) })
	if len(g.pairs) > 4 {
		g.pairs = g.pairs[:4]
	}
}

func (g *carrierGeneration) authenticatedPair(addr netip.AddrPort) *carrierPair {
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
	p := &carrierPair{addr: addr}
	g.pairs = append(g.pairs, p)
	return p
}

// Check generation, leg and cutoff even for packets already in flight.
func (g *carrierGeneration) live() bool {
	s := g.s
	if s.nomination != nil && !s.state.ICE.RemoteAddr.IsValid() && !time.Now().Before(s.nomination.deadline) {
		return false
	}
	if s.fenced.Load() || s.ctx.Err() != nil {
		return false
	}
	p := s.pendingRestart
	if p != nil && p.ice.LocalUfrag == g.creds.LocalUfrag && s.relayRestartAllowed(p) {
		return true
	}
	return !s.revokedRelayLegs[g.carrier.leg] && s.state.ICE.LocalUfrag == g.creds.LocalUfrag && s.currentLeg() == g.carrier.leg
}

func (c *carrierICE) requestLocked(s *session, creds *iceState, msg *stun.Message, from netip.AddrPort) (bool, bool, error) {
	value, ok := c.generations.Load(creds.LocalUfrag)
	if !ok {
		if creds.Relay == nil || creds.Relay.Leg == c.leg {
			return false, false, errWrongUfrag
		}
		return true, msg.Contains(stun.AttrUseCandidate), nil
	}
	g := value.(*carrierGeneration)
	if !g.live() || c.bridge != nil && !s.carrierPeers[from.Addr()] {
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
			_, _ = g.sendCheck(reply.Raw, from)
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

func (g *carrierGeneration) clear(p *carrierPair) {
	if p.request != nil {
		g.carrier.transactions.Delete(p.request.TransactionID)
	}
	p.request = nil
	p.retries = 0
}
func (g *carrierGeneration) pruneConsent(now time.Time) {
	for id, req := range g.consents {
		if now.IsZero() || !now.Before(req.sentAt.Add(g.s.worker.cfg.consentTimeout)) {
			delete(g.consents, id)
			g.carrier.transactions.Delete(id)
		}
	}
}
func (g *carrierGeneration) flip() {
	g.pruneConsent(time.Time{})
	if g.role == ice.Controlled {
		g.role = ice.Controlling
	} else {
		g.role = ice.Controlled
	}
	g.selected = netip.AddrPort{}
	g.tie = carrierTiebreaker()
	for _, p := range g.pairs {
		g.clear(p)
		p.wanted, p.triggered, p.valid = false, true, false
		p.next = time.Time{}
	}
}

func (g *carrierGeneration) run() {
	// Start each pacing interval after the previous tick has completed. A
	// delayed goroutine must not send two checks on adjacent queued ticks.
	timer := time.NewTimer(carrierCheckInterval)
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
			timer.Reset(carrierCheckInterval)
		}
	}
}

func (g *carrierGeneration) tick(now time.Time) bool {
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
func nextCarrierConsent(t time.Time) time.Time {
	return t.Add(4*time.Second + time.Duration(randtime.Int64N(int64(2*time.Second))))
}

func (g *carrierGeneration) send(p *carrierPair, now time.Time) {
	username := stun.NewUsername(g.creds.RemoteUfrag + ":" + g.creds.LocalUfrag)
	key := stun.NewShortTermIntegrity(g.creds.RemotePwd)
	if g.selected == p.addr {
		g.pruneConsent(now)
		m := stun.MustBuild(stun.TransactionID, stun.BindingRequest, username, key, stun.Fingerprint)
		g.consents[m.TransactionID] = carrierConsentRequest{p.addr, now}
		g.carrier.transactions.Store(m.TransactionID, g)
		_, _ = g.sendCheck(m.Raw, p.addr)
		p.next = nextCarrierConsent(now)
		return
	}
	if p.request == nil {
		attrs := []stun.Setter{stun.TransactionID, stun.BindingRequest, username, ice.PriorityAttr(carrierPeerPriority), ice.AttrControl{Role: g.role, Tiebreaker: g.tie}}
		if g.role == ice.Controlling && p.valid {
			attrs = append(attrs, ice.UseCandidate())
		}
		attrs = append(attrs, key, stun.Fingerprint)
		p.request = stun.MustBuild(attrs...)
		// Retries reuse this transaction ID. A response can acknowledge
		// the first send even when it arrives after a retransmission.
		p.requestSent = now
		p.sentRole = g.role
		g.carrier.transactions.Store(p.request.TransactionID, g)
	}
	_, _ = g.sendCheck(p.request.Raw, p.addr)
	p.next = now.Add((500 * time.Millisecond) << min(p.retries, 4))
	p.retries++
}
func (c *carrierICE) response(msg *stun.Message, from, leg netip.AddrPort) {
	if leg != c.leg || (msg.Type != stun.BindingSuccess && msg.Type != stun.BindingError) {
		return
	}
	value, ok := c.transactions.Load(msg.TransactionID)
	if !ok {
		return
	}
	g := value.(*carrierGeneration)
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if !g.live() || stun.NewShortTermIntegrity(g.creds.RemotePwd).Check(msg) != nil || stun.Fingerprint.Check(msg) != nil {
		return
	}
	now := time.Now()
	timeout := g.s.worker.cfg.consentTimeout
	if req, ok := g.consents[msg.TransactionID]; ok {
		var mapped stun.XORMappedAddress
		if req.peer != from || g.selected != from || !now.Before(req.sentAt.Add(timeout)) || msg.Type != stun.BindingSuccess || mapped.GetFrom(msg) != nil || mapped.String() != g.public.String() {
			return
		}
		for _, p := range g.pairs {
			if p.addr == from && now.Before(p.lastOK.Add(timeout)) {
				delete(g.consents, msg.TransactionID)
				c.transactions.Delete(msg.TransactionID)
				if req.sentAt.After(p.lastOK) {
					p.lastOK = req.sentAt
					if g.s.state.ICE.LocalUfrag == g.creds.LocalUfrag {
						g.s.consent.Reset(time.Until(p.lastOK.Add(timeout)))
					}
				}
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
		if g.selected == from && !now.Before(p.lastOK.Add(timeout)) {
			return
		}
		if mapped.GetFrom(msg) != nil || mapped.String() != g.public.String() || !now.Before(p.requestSent.Add(timeout)) {
			return
		}
		nominated := p.request.Contains(stun.AttrUseCandidate) || p.wanted
		g.clear(p)
		p.valid, p.triggered = true, false
		if p.requestSent.After(p.lastOK) {
			p.lastOK = p.requestSent
		}
		p.next = time.Time{}
		if g.selected == p.addr {
			if g.s.state.ICE.LocalUfrag == g.creds.LocalUfrag {
				g.s.consent.Reset(time.Until(p.lastOK.Add(timeout)))
			}
			p.next = nextCarrierConsent(p.lastOK)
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
			s.consent.Reset(time.Until(p.lastOK.Add(timeout)))
			p.next = nextCarrierConsent(p.lastOK)
			// The PLI uses the same outbound consent fence as media.
			// Publish selection before sending it on the rollback generation.
			if switched {
				s.requestKeyframe("relay-change")
			}
		}
		return
	}
}

func (c *carrierICE) ownsLeg(leg netip.AddrPort) bool { return c.leg == leg }
