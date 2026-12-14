package relay

import (
	"errors"
	"net/netip"
	"time"

	"github.com/relaishq/relais/internal/relayleg"
	"github.com/relaishq/relais/pkg/sessionstore"
)

type legBinding struct {
	confirmed    bool
	controlEpoch uint64
	owner        sessionstore.OwnerID
	address      netip.AddrPort
	expires      time.Time
	observed     netip.AddrPort
	drainFor     netip.AddrPort
}

// ExpectWorker admits only a hello, never media or a route. Control must still
// confirm the token/address pair with AddBoundWorker. Pending tokens expire.
func (r *Relay) ExpectWorker(token string, owner sessionstore.OwnerID) error {
	r.enrollmentMu.Lock()
	defer r.enrollmentMu.Unlock()
	return r.expectWorker(token, owner, 0)
}
func (r *Relay) expectWorker(token string, owner sessionstore.OwnerID, epoch uint64) error {
	if !owner.IsValid() || !owner.DialOut() {
		return errors.New("relay: expected a dial-out owner")
	}
	if len(relayleg.Binding(relayleg.Hello, token, netip.AddrPort{})) == 0 {
		return errors.New("relay: invalid leg token")
	}
	r.registryMu.Lock()
	defer r.registryMu.Unlock()
	if r.bindings == nil {
		r.bindings = make(map[string]legBinding)
	}
	now := time.Now()
	for key, b := range r.bindings {
		if !b.expires.IsZero() && now.After(b.expires) {
			delete(r.bindings, key)
		}
	}
	if b, ok := r.bindings[token]; ok {
		if b.owner != owner || b.controlEpoch != epoch {
			return errors.New("relay: token already issued to another owner")
		}
		return nil
	}
	if len(r.bindings) >= 4096 {
		return errors.New("relay: leg binding capacity")
	}
	r.bindings[token] = legBinding{owner: owner, controlEpoch: epoch, expires: now.Add(5 * time.Second)}
	return nil
}
func (r *Relay) AddBoundWorker(address netip.AddrPort, token string, owner sessionstore.OwnerID) error {
	r.enrollmentMu.Lock()
	defer r.enrollmentMu.Unlock()
	if err := r.confirmBinding(address, token, owner, 0, r.routeRevision.Load()); err != nil {
		return err
	}
	r.notifyRestore()
	return nil
}
func (r *Relay) confirmBinding(address netip.AddrPort, token string, owner sessionstore.OwnerID, epoch, revision uint64) error {
	r.forwardMu.Lock()
	defer r.forwardMu.Unlock()
	r.workerForwardMu.Lock()
	defer r.workerForwardMu.Unlock()
	r.registryMu.Lock()
	defer r.registryMu.Unlock()
	b, ok := r.bindings[token]
	if !ok || b.controlEpoch != epoch || b.owner != owner || b.address != address || !b.expires.IsZero() && (b.observed != address || time.Now().After(b.expires)) {
		return errors.New("relay: leg token not bound to address")
	}
	if b.confirmed && r.ownerRoutes[owner] == address {
		return nil
	}
	if err := r.installOwnerLocked(owner, address, revision); err != nil {
		return err
	}
	for key, prior := range r.bindings {
		if key != token && prior.owner == owner && (prior.address == address || prior.drainFor == address) {
			installed := r.routeRevision.Add(1)
			r.lastRevocation.Store(installed)
			r.endpointOwners[address] = enrolledOwner{id: owner, installed: installed, evidence: revision}
			delete(r.bindings, key)
		}
	}
	b.confirmed = true
	b.expires = time.Time{}
	b.drainFor = netip.AddrPort{}
	r.bindings[token] = b
	delete(r.drainTargets, address)
	return nil
}
func (r *Relay) legBinding(packet []byte, from netip.AddrPort) bool {
	kind, token, _, ok := relayleg.ParseBinding(packet)
	if !ok {
		return false
	}
	if kind == relayleg.Observed {
		return true
	}
	valid := r.observeLeg(token, from)
	// A valid keepalive at a new source reports it but never changes a binding
	// or an allowlist entry. Only control can drain and replace that identity.
	if valid {
		_, _ = r.workers.WriteToUDPAddrPort(relayleg.Binding(relayleg.Observed, token, from), from)
	}
	return true
}

// observeLeg binds a token once. Rebinding remains control's decision.
func (r *Relay) observeLeg(token string, from netip.AddrPort) bool {
	r.registryMu.Lock()
	defer r.registryMu.Unlock()
	b, known := r.bindings[token]
	valid := known && (b.expires.IsZero() || time.Now().Before(b.expires))
	if valid {
		if !b.address.IsValid() {
			b.address = from
		}
		b.observed = from
		r.bindings[token] = b
	}
	return valid
}

// PrepareRebind authorizes only drain barriers, never media or lease routes.
// The relay must have observed To under this control-issued token.
func (r *Relay) PrepareRebind(from, to netip.AddrPort, token string) error {
	r.enrollmentMu.Lock()
	defer r.enrollmentMu.Unlock()
	return r.prepareRebind(from, to, token)
}
func (r *Relay) prepareRebind(from, to netip.AddrPort, token string) error {
	r.registryMu.Lock()
	defer r.registryMu.Unlock()
	b, ok := r.bindings[token]
	if !ok || b.observed != to || !b.expires.IsZero() && time.Now().After(b.expires) {
		return errors.New("relay: unobserved rebind address")
	}
	if r.ownerRoutes[b.owner] != from {
		return errors.New("relay: rebind owner mismatch")
	}
	if from == to {
		if !b.confirmed || b.address != from {
			return errors.New("relay: original endpoint requires fresh enrollment")
		}
		delete(r.drainTargets, from)
		b.drainFor = netip.AddrPort{}
		r.bindings[token] = b
		return nil
	}
	if _, ok := r.endpointOwners[to]; ok && to != from {
		return errors.New("relay: rebind address already registered")
	}
	if !r.drainTupleAvailable(b.owner, to) {
		return errors.New("relay: rebind address is draining for another owner")
	}
	if r.drainTargets == nil {
		r.drainTargets = make(map[netip.AddrPort]netip.AddrPort)
	}
	r.drainTargets[from] = to
	b.expires = time.Time{}
	b.drainFor = from
	r.bindings[token] = b
	return nil
}
func (r *Relay) barrierEndpoint(from netip.AddrPort) netip.AddrPort {
	r.registryMu.RLock()
	defer r.registryMu.RUnlock()
	if to := r.drainTargets[from]; to.IsValid() {
		return to
	}
	return from
}

// RegisterOwner authorizes an inbound worker's static endpoint. Dial-out
// process nonces are reserved for the token-bound enrollment path.
func (r *Relay) RegisterOwner(owner sessionstore.OwnerID, endpoint netip.AddrPort) error {
	r.enrollmentMu.Lock()
	defer r.enrollmentMu.Unlock()
	return r.registerOwner(owner, endpoint, r.routeRevision.Load())
}
func (r *Relay) registerOwner(owner sessionstore.OwnerID, endpoint netip.AddrPort, revision uint64) error {
	if !owner.IsValid() || owner.DialOut() || !endpoint.IsValid() || endpoint.Port() == 0 {
		return errors.New("relay: static registration requires an inbound owner and endpoint")
	}
	r.registryMu.Lock()
	err := r.installOwnerLocked(owner, unmap(endpoint), revision)
	r.registryMu.Unlock()
	if err == nil {
		r.notifyRestore()
	}
	return err
}

// Caller holds registryMu. A temporary barrier route also reserves its tuple.
func (r *Relay) drainTupleAvailable(owner sessionstore.OwnerID, endpoint netip.AddrPort) bool {
	for from, to := range r.drainTargets {
		if to == endpoint && r.endpointOwners[from].id != owner {
			return false
		}
	}
	return true
}

func (r *Relay) installOwnerLocked(owner sessionstore.OwnerID, endpoint netip.AddrPort, revision uint64) error {
	if !r.drainTupleAvailable(owner, endpoint) {
		return errors.New("relay: worker endpoint is draining for another owner")
	}
	if other, bound := r.endpointOwners[endpoint]; bound && other.id != owner {
		return errors.New("relay: endpoint belongs to another owner")
	}
	if old := r.ownerRoutes[owner]; old.IsValid() && old != endpoint {
		if r.drainTargets[old] != endpoint {
			return errors.New("relay: worker endpoint changed before drain")
		}
		delete(r.replayPacing, old)
		delete(r.endpointOwners, old)
		delete(r.drainTargets, old)
		for token, b := range r.bindings {
			if b.address == old {
				delete(r.bindings, token)
			}
		}
		r.lastRevocation.Store(r.routeRevision.Add(1))
	}
	if r.ownerRoutes == nil {
		r.ownerRoutes = make(map[sessionstore.OwnerID]netip.AddrPort)
	}
	r.ownerRoutes[owner] = endpoint
	if r.endpointOwners == nil {
		r.endpointOwners = make(map[netip.AddrPort]enrolledOwner)
	}
	if r.endpointOwners[endpoint].id != owner {
		r.endpointOwners[endpoint] = enrolledOwner{id: owner, installed: r.routeRevision.Add(1), evidence: revision}
	}
	return nil
}

func (r *Relay) endpointOwner(addr netip.AddrPort) sessionstore.OwnerID {
	r.registryMu.RLock()
	defer r.registryMu.RUnlock()
	return r.endpointOwners[addr].id
}

func (r *Relay) ownerEndpoint(owner sessionstore.OwnerID) netip.AddrPort {
	r.registryMu.RLock()
	defer r.registryMu.RUnlock()
	return r.ownerRoutes[owner]
}

func (r *Relay) resolveOwner(owner sessionstore.OwnerID, epoch uint64, err error) (workerLeg, uint64, error) {
	if err != nil {
		return workerLeg{}, 0, err
	}
	endpoint := r.ownerEndpoint(owner)
	if !endpoint.IsValid() {
		return workerLeg{}, 0, sessionstore.ErrNotFound
	}
	return workerLeg{endpoint, owner}, epoch, nil
}
