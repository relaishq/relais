package relay

import (
	"errors"
	"net/netip"
	"time"

	"github.com/relaishq/relais/internal/relayleg"
	"github.com/relaishq/relais/pkg/sessionstore"
)

type legBinding struct {
	owner    sessionstore.OwnerID
	address  netip.AddrPort
	expires  time.Time
	observed netip.AddrPort
	drainFor netip.AddrPort
}

// ExpectWorker admits only a hello, never media or a route. Control must still
// confirm the token/address pair with AddBoundWorker. Pending tokens expire.
func (r *Relay) ExpectWorker(token string, owner sessionstore.OwnerID) error {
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
		if b.owner != owner {
			return errors.New("relay: token already issued to another owner")
		}
		return nil
	}
	if len(r.bindings) >= 4096 {
		return errors.New("relay: leg binding capacity")
	}
	r.bindings[token] = legBinding{owner: owner, expires: now.Add(5 * time.Second)}
	return nil
}
func (r *Relay) AddBoundWorker(address netip.AddrPort, token string, owner sessionstore.OwnerID) error {
	if err := r.confirmBinding(address, token, owner); err != nil {
		return err
	}
	r.notifyRestore()
	return nil
}
func (r *Relay) confirmBinding(address netip.AddrPort, token string, owner sessionstore.OwnerID) error {
	r.registryMu.Lock()
	defer r.registryMu.Unlock()
	b, ok := r.bindings[token]
	if !ok || b.owner != owner || b.address != address || !b.expires.IsZero() && time.Now().After(b.expires) {
		return errors.New("relay: leg token not bound to address")
	}
	if err := r.installOwnerLocked(owner, address); err != nil {
		return err
	}
	for key, prior := range r.bindings {
		if key != token && (prior.address == address || prior.drainFor == address) {
			delete(r.bindings, key)
		}
	}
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
	r.registryMu.Lock()
	defer r.registryMu.Unlock()
	b, ok := r.bindings[token]
	if !ok || b.observed != to || !b.expires.IsZero() && time.Now().After(b.expires) {
		return errors.New("relay: unobserved rebind address")
	}
	if r.ownerRoutes[b.owner] != from {
		return errors.New("relay: rebind owner mismatch")
	}
	if _, ok := r.registry[from]; !ok {
		return errors.New("relay: rebind source not registered")
	}
	if _, ok := r.registry[to]; ok && to != from {
		return errors.New("relay: rebind address already registered")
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
	if !owner.IsValid() || owner.DialOut() || !endpoint.IsValid() {
		return errors.New("relay: static registration requires an inbound owner and endpoint")
	}
	r.registryMu.Lock()
	err := r.installOwnerLocked(owner, unmap(endpoint))
	r.registryMu.Unlock()
	if err == nil {
		r.notifyRestore()
	}
	return err
}

func (r *Relay) installOwnerLocked(owner sessionstore.OwnerID, endpoint netip.AddrPort) error {
	if old := r.ownerRoutes[owner]; old.IsValid() && old != endpoint && r.drainTargets[old] != endpoint {
		return errors.New("relay: worker endpoint changed before drain")
	}
	if r.ownerRoutes == nil {
		r.ownerRoutes = make(map[sessionstore.OwnerID]netip.AddrPort)
	}
	r.ownerRoutes[owner] = endpoint
	r.registry[endpoint] = struct{}{}
	if r.legInstances == nil {
		r.legInstances = make(map[netip.AddrPort]string)
	}
	r.legInstances[endpoint] = owner.Instance
	return nil
}

func (r *Relay) ownerEndpoint(owner sessionstore.OwnerID) netip.AddrPort {
	r.registryMu.RLock()
	defer r.registryMu.RUnlock()
	return r.ownerRoutes[owner]
}

func (r *Relay) resolveOwner(owner sessionstore.OwnerID, epoch uint64, err error) (netip.AddrPort, uint64, error) {
	if err != nil {
		return netip.AddrPort{}, 0, err
	}
	endpoint := r.ownerEndpoint(owner)
	if !endpoint.IsValid() {
		return netip.AddrPort{}, 0, sessionstore.ErrNotFound
	}
	return endpoint, epoch, nil
}
