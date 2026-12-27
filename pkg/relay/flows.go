package relay

import (
	"container/list"
	"encoding/binary"
	"net/netip"
	"sync"
	"time"

	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// maxOutstandingChecks is how many unanswered binding requests a caller's
// pending candidate, and separately its confirmed route, remember. A
// binding success counts only if it answers one of them.
const maxOutstandingChecks = 8

// flowTable maps each caller address to the worker its packets go to. It is
// a cache of the session-owner store, and no routing changes for a caller
// until the worker authenticates a binding request or the trusted control
// plane calls moveSession. A bounded hold brackets that move: caller packets
// wait for the new owner to resume, while worker replies continue flowing.
// The routing rules are:
//
//   - A caller has at most one confirmed route, which carries all of its
//     packets, and at most one pending candidate, which carries only its
//     binding requests for the candidate's session.
//   - A binding request the store routes to a worker the caller has no
//     confirmed route to becomes (or joins) the candidate. The confirmed
//     route, if any, is left alone.
//   - The candidate's worker answers with a STUN binding success only after
//     checking the request's ICE credentials. A binding success from that
//     worker whose transaction ID is one of the candidate's requests
//     promotes the candidate, unless the route is active for another
//     session (below). Nothing else does on the packet path: only trusted
//     moveSession bypasses promotion. The relay reads only STUN headers on
//     the worker leg.
//   - A confirmed route is active while its worker answers the route
//     session's own binding requests from the caller: a binding success
//     for one of the route's outstanding requests renews it, as of the
//     request's arrival. Within stickinessWindow of the last one, no
//     candidate for another session is admitted or promoted, so valid
//     credentials for another session cannot take an active caller's
//     address. Media, unanswered requests, and unmatched or replayed
//     successes renew nothing. The route's own session may always move.
//     A refused request makes the relay ask the store whether the route's
//     session has ended; an explicit end releases the address at once.
//   - Candidates expire after the pending timeout. Routes expire after the
//     idle timeout without caller packets, but not while active. At most
//     maxPending candidates exist, the oldest evicted first, and at most
//     maxFlows routes and candidates together. Confirmed routes are never
//     evicted: when only they fill the table, a new candidate is rejected.
//
// Without persistence, a restart loses which routes were active until each
// caller's next answered check. Optional persisted evidence restores the
// remaining consent window before packet loops start; see
// docs/adr/0003-persisted-relay-routes.md.
type flowTable struct {
	stickinessWindow time.Duration
	idleTimeout      time.Duration
	pendingTimeout   time.Duration
	maxFlows         int
	maxPending       int

	// Only buffered sessions subscribe, so event storage is bounded by MaxFlows.
	emptyWatch  map[string]bool
	emptyEvents map[string]bool
	mu          sync.Mutex
	callers     map[netip.AddrPort]*callerFlows
	sessions    map[string]map[netip.AddrPort]*callerFlows // confirmed and pending, bounded by callers
	routes      *list.List                                 // of *callerFlows with a route, most recently active first
	pending     *list.List                                 // of *callerFlows with a candidate, newest first
	evicted     uint64
	rejected    uint64
	promoted    uint64

	// moveEpochs is the highest non-zero lease epoch a trusted move applied
	// to each indexed session. It is dropped with the session's index entry,
	// so it is bounded by callers. Route epochs are reset by address-only
	// moves; this is not.
	moveEpochs map[string]uint64
}

// callerFlows is one caller's confirmed route and pending candidate.
type callerFlows struct {
	caller netip.AddrPort

	route                    *flow
	routeElem                *list.Element
	lastSeen                 time.Time // last caller packet on the route
	lastAuthenticated        time.Time // arrival of the route session's last answered request
	confirmedAt              time.Time
	lastPersistQueued        time.Time
	lastPersistAuthenticated time.Time
	nominationPending        bool
	consentBound             bool
	consentDeadline          time.Time
	routeChecks              bindingChecks // the route session's unanswered requests

	candidate       *flow
	candidateElem   *list.Element
	admitted        time.Time
	candidateChecks bindingChecks
}

// flow is where a caller's packets go: a worker, for a session.
type workerLeg struct {
	addr  netip.AddrPort
	owner sessionstore.OwnerID
}

type flow struct {
	owner   sessionstore.OwnerID
	worker  netip.AddrPort
	session string
	epoch   uint64 // trusted move/restore generation; zero only for legacy address-only stores
}

func (t *flowTable) noteEpoch(id string, leg workerLeg, epoch uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.sessions[id] {
		for _, f := range []*flow{c.route, c.candidate} {
			if f != nil && f.session == id && f.worker == leg.addr && f.owner == leg.owner && epoch >= f.epoch {
				f.epoch = epoch
			}
		}
	}
}

func (t *flowTable) forgetTenure(lease sessionstore.Lease, endpoint netip.AddrPort) (bool, netip.AddrPort) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// The store allocates a fresh global epoch for every claim and transfer.
	// It still identifies this tenure after the owner's leg has been removed.
	matchedEndpoint := endpoint
	matches := func(f *flow) bool {
		if f == nil || f.session != lease.SessionID {
			return false
		}
		if !endpoint.IsValid() && f.epoch == lease.Epoch {
			matchedEndpoint = f.worker
			return true
		}
		return f.worker == endpoint && (f.epoch == 0 || f.epoch == lease.Epoch)
	}
	for _, c := range t.sessions[lease.SessionID] {
		if matches(c.candidate) {
			t.dropCandidate(c)
		}
		if matches(c.route) {
			t.dropRoute(c)
		}
	}
	return len(t.sessions[lease.SessionID]) == 0, matchedEndpoint
}

type flowLimits struct {
	stickinessWindow time.Duration
	idleTimeout      time.Duration
	pendingTimeout   time.Duration
	maxFlows         int
	maxPending       int
}

func newFlowTable(limits flowLimits) *flowTable {
	if limits.stickinessWindow <= 0 {
		limits.stickinessWindow = DefaultRouteStickinessWindow
	}
	return &flowTable{
		stickinessWindow: limits.stickinessWindow,
		idleTimeout:      limits.idleTimeout,
		pendingTimeout:   limits.pendingTimeout,
		maxFlows:         limits.maxFlows,
		maxPending:       limits.maxPending,
		callers:          make(map[netip.AddrPort]*callerFlows),
		sessions:         make(map[string]map[netip.AddrPort]*callerFlows),
		moveEpochs:       make(map[string]uint64),
		routes:           list.New(),
		pending:          list.New(),
	}
}

// routeSTUN returns the worker for a caller's binding request without the
// store: the candidate's worker when the request is for the candidate's
// session, or else the route's worker when it is for the route's session.
// Either records the request, so its worker's answer can be matched.
func (t *flowTable) routeSTUN(caller netip.AddrPort, session string, txID [stun.TransactionIDSize]byte, now time.Time) (workerLeg, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	c := t.live(caller, now)
	switch {
	case c == nil:
		return workerLeg{}, false
	case c.candidate != nil && c.candidate.session == session:
		c.candidateChecks.record(txID, now)

		return workerLeg{c.candidate.worker, c.candidate.owner}, true
	case c.route != nil && c.route.session == session:
		c.routeChecks.record(txID, now)
		t.touch(c, now)

		return workerLeg{c.route.worker, c.route.owner}, true
	default:
		return workerLeg{}, false
	}
}

// route returns the worker for any other caller packet: only a confirmed
// route carries those.
func (t *flowTable) route(caller netip.AddrPort, now time.Time) (netip.AddrPort, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	c := t.live(caller, now)
	if c == nil || c.route == nil {
		return netip.AddrPort{}, false
	}
	t.touch(c, now)

	return c.route.worker, true
}

// admit places a binding request the store routed to worker. A request
// that matches the caller's confirmed route needs nothing; otherwise it
// becomes, or joins, the caller's candidate, and the confirmed route stays
// as it is. It reports false when the route is active for another session
// or the table has no room for a new candidate; the request is then
// dropped.
func (t *flowTable) admit(caller netip.AddrPort, leg workerLeg, session string, txID [stun.TransactionIDSize]byte, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.expire(now)
	c := t.callers[caller]
	if c != nil && c.route != nil && c.route.owner == leg.owner && c.route.worker == leg.addr && c.route.session == session {
		c.routeChecks.record(txID, now)
		return true
	}
	c, ok := t.propose(caller, flow{worker: leg.addr, owner: leg.owner, session: session}, now)
	if ok {
		c.candidateChecks.record(txID, now)
	}

	return ok
}

// reroute follows a change of a session's owner: when the caller's route
// or candidate for the session is at another worker, the owner becomes the
// caller's candidate. The confirmed route stays until the owner answers.
func (t *flowTable) reroute(caller netip.AddrPort, leg workerLeg, session string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	c := t.live(caller, now)
	if c == nil {
		return false
	}
	if c.candidate != nil && c.candidate.session == session && (c.candidate.owner != leg.owner || c.candidate.worker != leg.addr) {
		t.dropCandidate(c)
	}
	if c.route == nil || c.route.session != session || c.route.owner == leg.owner && c.route.worker == leg.addr {
		return false
	}
	_, ok := t.propose(caller, flow{worker: leg.addr, owner: leg.owner, session: session}, now)

	return ok
}

// staleMove reports whether a move's non-zero epoch is older than one
// already applied to the session. Epoch zero is never ordered.
func (t *flowTable) staleMove(session string, epoch uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return epoch != 0 && epoch < t.moveEpochs[session]
}

// moveSession re-points existing authenticated routes without admitting or
// evicting any route. Pending candidates and unanswered route requests for
// the moved session are discarded: their old owner's late answer must not
// undo the trusted move. A moved route keeps its last answered request
// time, so it stays exactly as active as it was. A non-zero epoch raises
// the session's applied move epoch.
func (t *flowTable) moveSession(session string, from, to workerLeg, epoch uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.sessions[session] {
		if c.candidate != nil && c.candidate.session == session {
			t.dropCandidate(c)
		}
		if c.route != nil && c.route.session == session && (from == (workerLeg{}) || c.route.worker == from.addr && c.route.owner == from.owner) {
			c.route.worker, c.route.owner = to.addr, to.owner
			c.route.epoch = 0 // address-only moves re-read the authoritative generation
			c.routeChecks = bindingChecks{}
		}
	}
	if t.sessions[session] != nil && epoch > t.moveEpochs[session] {
		t.moveEpochs[session] = epoch
	}
}

// answer reports whether worker may send pkt to caller, and promotes the
// caller's candidate when pkt is that worker's binding success for one of
// the candidate's requests; promoted is then the candidate's session. If
// the route has become active for another session meanwhile, the candidate
// is dropped with the packet instead. A worker may otherwise send only to
// callers it holds the confirmed route of, and its binding success for one
// of the route's requests renews the route.
func (t *flowTable) answer(caller netip.AddrPort, leg workerLeg, pkt []byte, now time.Time) (allowed bool, promoted string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	c := t.live(caller, now)
	if c == nil {
		return false, ""
	}
	txID, success := parseBindingSuccess(pkt)
	if c.candidate != nil && c.candidate.owner == leg.owner && c.candidate.worker == leg.addr && success {
		if sentAt, nominated, ok := c.candidateChecks.answerEvidence(txID); ok {
			// The route's session may have answered a check since this
			// candidate was admitted.
			if t.sticky(c, c.candidate.session, now) {
				t.dropCandidate(c)
				return false, ""
			}
			if c.route != nil && c.route.session == c.candidate.session {
				sentAt = maxTime(c.lastAuthenticated, sentAt)
			}
			newPair := c.route == nil || c.route.session != c.candidate.session
			t.promote(c, now)
			c.confirmedAt = now
			c.consentBound = false
			c.lastAuthenticated = sentAt
			c.consentDeadline = sentAt.Add(t.stickinessWindow)
			if nominated && newPair {
				t.renominate(c, now)
			}
			return true, c.route.session
		}
	}
	if c.route != nil && c.route.owner == leg.owner && c.route.worker == leg.addr {
		if success {
			if sentAt, _, ok := c.routeChecks.answerEvidence(txID); ok {
				c.consentBound = false
				c.lastAuthenticated = maxTime(c.lastAuthenticated, sentAt)
				c.consentDeadline = c.lastAuthenticated.Add(t.stickinessWindow)
			}
		}
		return true, ""
	}

	return false, ""
}

// forget drops a caller's route and candidate for a session that no longer
// has an owner.
func (t *flowTable) forget(caller netip.AddrPort, session string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	c, ok := t.callers[caller]
	if !ok {
		return
	}
	if c.candidate != nil && c.candidate.session == session {
		t.dropCandidate(c)
	}
	if c.route != nil && c.route.session == session {
		t.dropRoute(c)
	}
}

// sweep drops expired routes and candidates.
func (t *flowTable) sweep(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.callers {
		if c.route != nil && c.consentBound && !now.Before(c.consentDeadline) {
			t.dropRoute(c)
		}
	}

	t.expire(now)
}

type flowCounts struct {
	routes, pending             int
	evicted, rejected, promoted uint64
}

func (t *flowTable) counts() flowCounts {
	t.mu.Lock()
	defer t.mu.Unlock()

	return flowCounts{
		routes: t.routes.Len(), pending: t.pending.Len(),
		evicted: t.evicted, rejected: t.rejected, promoted: t.promoted,
	}
}

// forwardRoute returns the current authenticated worker and session for a
// caller without a store lookup. It is rechecked at the send boundary.
func (t *flowTable) forwardRoute(caller netip.AddrPort) (flow, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.live(caller, time.Now())
	if c == nil || c.route == nil {
		return flow{}, false
	}
	return *c.route, true
}

// sessionWorker supplies the current route on automatic hold release.
func (t *flowTable) sessionLeg(session string, fallback workerLeg) workerLeg {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.sessions[session] {
		if c.route != nil && c.route.session == session {
			return workerLeg{c.route.worker, c.route.owner}
		}
	}
	return fallback
}

// The helpers below run under mu.

func (t *flowTable) index(c *callerFlows, session string) {
	if t.sessions[session] == nil {
		t.sessions[session] = make(map[netip.AddrPort]*callerFlows)
	}
	t.sessions[session][c.caller] = c
}

func (t *flowTable) unindex(c *callerFlows, session string) {
	if c.route != nil && c.route.session == session || c.candidate != nil && c.candidate.session == session {
		return
	}
	delete(t.sessions[session], c.caller)
	if len(t.sessions[session]) == 0 {
		delete(t.sessions, session)
		delete(t.moveEpochs, session)
		if t.emptyWatch[session] {
			t.emptyEvents[session] = true
		}
	}
}

// propose makes f the caller's candidate, replacing any candidate it has,
// unless the route is active for another session or the table has no room
// for one.
func (t *flowTable) propose(caller netip.AddrPort, f flow, now time.Time) (*callerFlows, bool) {
	c := t.callers[caller]
	if t.sticky(c, f.session, now) {
		t.rejected++
		return nil, false
	}
	if c != nil && c.candidate != nil {
		if c.candidate.owner == f.owner && c.candidate.worker == f.worker && c.candidate.session == f.session {
			return c, true
		}
		t.dropCandidate(c) // frees a slot for the new candidate
		c = t.callers[caller]
	}

	for t.pending.Len() >= t.maxPending || t.routes.Len()+t.pending.Len() >= t.maxFlows {
		oldest := t.pending.Back()
		if oldest == nil {
			t.rejected++

			return nil, false
		}
		victim, _ := oldest.Value.(*callerFlows)
		t.dropCandidate(victim)
		t.evicted++
		c = t.callers[caller]
	}

	if c == nil {
		c = &callerFlows{caller: caller}
		t.callers[caller] = c
	}
	c.candidate = &f
	t.index(c, f.session)
	c.admitted = now
	c.candidateChecks = bindingChecks{}
	c.candidateElem = t.pending.PushFront(c)

	return c, true
}

// promote makes a caller's candidate its confirmed route.
func (t *flowTable) promote(c *callerFlows, now time.Time) {
	f := *c.candidate
	previous := ""
	if c.route != nil {
		previous = c.route.session
	}
	t.pending.Remove(c.candidateElem)
	c.candidate, c.candidateElem = nil, nil
	if c.route == nil {
		c.routeElem = t.routes.PushFront(c)
	} else {
		t.routes.MoveToFront(c.routeElem)
	}
	c.route = &f
	c.routeChecks = c.candidateChecks
	c.candidateChecks = bindingChecks{}
	if previous != "" && previous != f.session {
		t.unindex(c, previous)
	}
	c.lastSeen = now
	t.promoted++
}

// live returns a caller's flows after dropping whatever has expired.
func (t *flowTable) live(caller netip.AddrPort, now time.Time) *callerFlows {
	c, ok := t.callers[caller]
	if !ok {
		return nil
	}
	if c.candidate != nil && now.Sub(c.admitted) > t.pendingTimeout {
		t.dropCandidate(c)
	}
	if c.route != nil && c.consentBound && !now.Before(c.consentDeadline) {
		t.dropRoute(c)
	}
	if c.route != nil && now.Sub(c.lastSeen) > t.idleTimeout && !t.protected(c, now) {
		t.dropRoute(c)
	}
	if c.route == nil && c.candidate == nil {
		return nil // released
	}

	return c
}

// touch records caller activity on the confirmed route.
func (t *flowTable) touch(c *callerFlows, now time.Time) {
	if c.route != nil {
		c.lastSeen = now
		t.routes.MoveToFront(c.routeElem)
	}
}

// expire drops expired candidates and routes from the old end of each list.
func (t *flowTable) expire(now time.Time) {
	for e := t.pending.Back(); e != nil; e = t.pending.Back() {
		c, _ := e.Value.(*callerFlows)
		if now.Sub(c.admitted) <= t.pendingTimeout {
			break
		}
		t.dropCandidate(c)
	}
	for e := t.routes.Back(); e != nil; {
		c, _ := e.Value.(*callerFlows)
		if now.Sub(c.lastSeen) <= t.idleTimeout {
			break
		}
		previous := e.Prev()
		if !t.protected(c, now) { // an active route stays until its window lapses
			t.dropRoute(c)
		}
		e = previous
	}
}

func (t *flowTable) dropCandidate(c *callerFlows) {
	session := c.candidate.session
	t.pending.Remove(c.candidateElem)
	c.candidate, c.candidateElem = nil, nil
	t.unindex(c, session)
	t.release(c)
}

func (t *flowTable) dropRoute(c *callerFlows) {
	session := c.route.session
	t.routes.Remove(c.routeElem)
	c.route, c.routeElem = nil, nil
	c.routeChecks = bindingChecks{}
	c.lastAuthenticated = time.Time{}
	t.unindex(c, session)
	t.release(c)
}

// release forgets a caller with neither a route nor a candidate.
func (t *flowTable) release(c *callerFlows) {
	if c.route == nil && c.candidate == nil {
		delete(t.callers, c.caller)
	}
}

// sticky reports whether the caller's route is active for a session other
// than session, which then may not take the caller's address.
func (t *flowTable) sticky(c *callerFlows, session string, now time.Time) bool {
	return c != nil && c.route != nil && c.route.session != session && t.protected(c, now)
}

// blocking returns the session whose active route keeps session from the
// caller's address, or "" if none does.
func (t *flowTable) blocking(caller netip.AddrPort, session string, now time.Time) string {
	t.mu.Lock()
	defer t.mu.Unlock()

	c := t.callers[caller]
	if !t.sticky(c, session, now) {
		return ""
	}

	return c.route.session
}

// protected reports whether the route is active: its worker answered one of
// the route session's requests that arrived within the stickiness window.
func (t *flowTable) protected(c *callerFlows, now time.Time) bool {
	return !c.lastAuthenticated.IsZero() && now.Sub(c.lastAuthenticated) < t.stickinessWindow && (!c.consentBound || now.Before(c.consentDeadline))
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// bindingChecks remembers a few unanswered binding requests and when each
// arrived, overwriting the oldest when full. A binding success consumes its
// request, so a replayed or unmatched success counts for nothing. The
// request's arrival, not the answer's, is when the session was last active.
type bindingChecks struct {
	checks [maxOutstandingChecks]struct {
		id        [stun.TransactionIDSize]byte
		sentAt    time.Time
		nominated bool
	}
	next int
}

// record remembers a request; a retransmission keeps its first arrival.
func (b *bindingChecks) record(id [stun.TransactionIDSize]byte, now time.Time) {
	for _, check := range b.checks {
		if check.id == id && !check.sentAt.IsZero() {
			return
		}
	}
	b.checks[b.next].id = id
	b.checks[b.next].sentAt = now
	b.checks[b.next].nominated = false
	b.next = (b.next + 1) % len(b.checks)
}

// answer consumes the request a binding success answers and returns when
// it arrived.
func (b *bindingChecks) answer(id [stun.TransactionIDSize]byte) (time.Time, bool) {
	sentAt, _, ok := b.answerEvidence(id)
	return sentAt, ok
}

func (b *bindingChecks) answerEvidence(id [stun.TransactionIDSize]byte) (time.Time, bool, bool) {
	for i, check := range b.checks {
		if check.id == id && !check.sentAt.IsZero() {
			b.checks[i].sentAt = time.Time{}
			return check.sentAt, check.nominated, true
		}
	}
	return time.Time{}, false, false
}

// parseBindingSuccess returns the transaction ID of a STUN binding success
// response, read from its header only.
func parseBindingSuccess(pkt []byte) ([stun.TransactionIDSize]byte, bool) {
	var txID [stun.TransactionIDSize]byte
	if !isSTUN(pkt) || binary.BigEndian.Uint16(pkt[0:2]) != stun.BindingSuccess.Value() {
		return txID, false
	}
	copy(txID[:], pkt[8:20])

	return txID, true
}

// forgetSession removes every confirmed or pending route for a lost call.
func (t *flowTable) forgetSession(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.sessions[id] {
		if c.candidate != nil && c.candidate.session == id {
			t.dropCandidate(c)
		}
		if c.route != nil && c.route.session == id {
			t.dropRoute(c)
		}
	}
}

// markNomination remembers USE-CANDIDATE only on the request that the worker
// must subsequently authenticate. A spoofed or unmatched success changes nothing.
func (t *flowTable) markNomination(caller netip.AddrPort, tx [stun.TransactionIDSize]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.callers[caller]; c != nil {
		for _, checks := range []*bindingChecks{&c.routeChecks, &c.candidateChecks} {
			for i := range checks.checks {
				if checks.checks[i].id == tx && !checks.checks[i].sentAt.IsZero() {
					checks.checks[i].nominated = true
				}
			}
		}
	}
}
func (t *flowTable) renominate(c *callerFlows, now time.Time) {
	c.confirmedAt = now
	c.nominationPending = true
	for _, other := range t.sessions[c.route.session] {
		if other != c && other.route != nil && other.route.session == c.route.session {
			t.dropRoute(other)
		}
	}
}

type routeSnapshot struct {
	owner     sessionstore.OwnerID
	record    sessionstore.Route
	worker    netip.AddrPort
	nominated bool
}

func (t *flowTable) snapshot(caller netip.AddrPort, force bool, now time.Time) (routeSnapshot, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.callers[caller]
	if c == nil || c.route == nil || c.lastAuthenticated.IsZero() || !force && !c.nominationPending && (now.Sub(c.lastPersistQueued) < time.Second || !c.lastAuthenticated.After(c.lastPersistAuthenticated)) {
		return routeSnapshot{}, false
	}
	c.lastPersistQueued = now
	c.lastPersistAuthenticated = c.lastAuthenticated
	snapshot := routeSnapshot{record: sessionstore.Route{Caller: caller, SessionID: c.route.session, Generation: c.route.epoch, ConfirmedAt: c.confirmedAt, LastAuthenticated: c.lastAuthenticated, ExpiresAt: c.consentDeadline}, owner: c.route.owner, worker: c.route.worker, nominated: c.nominationPending}
	c.nominationPending = false
	return snapshot, true
}
func (t *flowTable) sessionCallers(id string) []netip.AddrPort {
	t.mu.Lock()
	defer t.mu.Unlock()
	callers := []netip.AddrPort{}
	for caller, c := range t.sessions[id] {
		if c.route != nil && c.route.session == id {
			callers = append(callers, caller)
		}
	}
	return callers
}
func (t *flowTable) restore(record sessionstore.Route, leg workerLeg, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !now.Before(record.ExpiresAt) || now.Sub(record.LastAuthenticated) >= t.stickinessWindow {
		return false
	}
	if t.callers[record.Caller] != nil {
		return false
	}
	if t.routes.Len()+t.pending.Len() >= t.maxFlows {
		return false
	}
	c := &callerFlows{caller: record.Caller, route: &flow{worker: leg.addr, owner: leg.owner, session: record.SessionID, epoch: record.Generation}, lastSeen: now, lastAuthenticated: record.LastAuthenticated, confirmedAt: record.ConfirmedAt, consentBound: true, consentDeadline: minTime(record.ExpiresAt, record.LastAuthenticated.Add(t.stickinessWindow))}
	t.callers[c.caller] = c
	c.routeElem = t.routes.PushFront(c)
	t.index(c, record.SessionID)
	return true
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// watchEmpty subscribes only after a confirmed caller allocated buffer metadata.
func (t *flowTable) watchEmpty(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.emptyWatch == nil {
		t.emptyWatch = make(map[string]bool)
		t.emptyEvents = make(map[string]bool)
	}
	t.emptyWatch[id] = true
}

// takeEmptySessions visits only flow-removal events, never all buffered calls.
// The caller holds forwardMu. A held session keeps its event until release.
func (t *flowTable) takeEmptySessions(holds map[string]*sessionHold) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var empty []string
	for id := range t.emptyEvents {
		if holds[id] != nil {
			continue
		}
		delete(t.emptyEvents, id)
		if len(t.sessions[id]) != 0 {
			continue
		}
		delete(t.emptyWatch, id)
		empty = append(empty, id)
	}
	return empty
}

func (t *flowTable) unwatchEmpty(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.emptyWatch, id)
	delete(t.emptyEvents, id)
}
