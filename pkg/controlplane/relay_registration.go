package controlplane

import (
	"context"
	"errors"
	"net/http"
	"net/netip"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// RegisterRelayWorkers restores a restarted relay's private-leg allowlist.
// It snapshots only live registrations and does not affect heartbeat/rejoin or
// lease ownership. Network work never holds the plane's registry lock.
func (p *Plane) RegisterRelayWorkers(ctx context.Context, relay interface {
	RegisterOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error
}) error {
	p.mu.Lock()
	workers := make([]*registration, 0, len(p.workers))
	for _, w := range p.workers {
		if w.observation.knowledge().relayEligible {
			workers = append(workers, w)
		}
	}
	p.mu.Unlock()
	for _, w := range workers {
		if err := p.enrollLeg(ctx, w, relay, nil); err != nil {
			return err
		}
	}
	return nil
}

// RelayWorkerRegistry is used by one polling loop. Successful registrations
// belong to one relay instance; late registrations and rejoins are discovered
// on every tick. Failed adds are retried without renewing leases or heartbeats.
type RelayWorkerRegistry struct {
	Slot         string
	instance     string
	epoch        uint64
	controlEpoch uint64
	registered   map[sessionstore.OwnerID]*registration
}

func (s *RelayWorkerRegistry) Sync(ctx context.Context, p *Plane, r interface {
	Status(context.Context) (relay.RelayStatus, error)
	RegisterOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error
}) error {
	if !p.controlAuthority() {
		return ErrNotReady
	}
	p.mu.Lock()
	set := len(p.relaySet) > 0
	p.mu.Unlock()
	if set {
		err := p.syncRelaySlot(ctx, s.Slot, r)
		p.mu.Lock()
		b, known := p.relaySet[s.Slot]
		if known {
			b.admissionError = ""
			// Expected admission waits are not relay faults.
			if err != nil && !errors.Is(err, errRelayAdmissionWaiting) {
				b.admissionError = err.Error()
			}
			p.relaySet[s.Slot] = b
		}
		s.instance, s.registered = b.instance, map[sessionstore.OwnerID]*registration{}
		var rejoined []*registration
		for worker, ack := range b.pairs {
			if ack.epoch == b.epoch && ack.instance == worker.instance && p.workers[worker.name] == worker {
				s.registered[worker.ownerIDLocked()] = worker
				if worker.observation.rejoinedIdle != nil {
					rejoined = append(rejoined, worker)
				}
			}
		}
		instance, epoch := b.instance, b.epoch
		p.mu.Unlock()
		for _, w := range rejoined {
			err = errors.Join(err, p.finishWorkerWake(ctx, w))
		}
		if err == nil && known {
			err = p.finishRelayWake(ctx, instance, epoch)
		}
		return err
	}
	status, err := r.Status(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.singleRelayInstance = status.Instance
	p.mu.Unlock()
	if err := p.finishRouteRemovals(ctx, "", r, &status); err != nil {
		return err
	}
	var controlEpoch uint64
	if p.restart != nil {
		guard, err := p.controlLease()
		if err != nil {
			return err
		}
		controlEpoch = guard.Epoch
	}
	fence := status.RouteFence(controlEpoch)
	if s.registered == nil || status.Instance != s.instance || fence.RelayEpoch != s.epoch || controlEpoch != s.controlEpoch {
		// Reset admission when the observed relay or controller tenure changes.
		// A failed status poll alone does not revoke established readiness.
		p.SetRelayReady(false)
		s.instance, s.epoch, s.controlEpoch = status.Instance, fence.RelayEpoch, controlEpoch
		s.registered = make(map[sessionstore.OwnerID]*registration)
	}
	p.mu.Lock()
	for owner, w := range s.registered {
		if p.workers[w.name] != w || w.ownerIDLocked() != owner || w.observation.idle != nil {
			delete(s.registered, owner)
		}
	}
	workers := make([]*registration, 0, len(p.workers))
	for _, w := range p.workers {
		// Only a connected link can enroll a dial-out worker, and its hello
		// does so itself. A down link must not hold readiness: rebuild may
		// need it to recover that worker's calls before the worker can return.
		if w.observation.knowledge().relayEligible && !w.observation.linkDown {
			workers = append(workers, w)
		}
	}
	p.mu.Unlock()
	var enrollErr error
	for _, w := range workers {
		owner := p.ownerID(w)
		if s.registered[owner] != w {
			if err := p.enrollLeg(ctx, w, r, &status); err != nil {
				// Start each surviving worker's rejoin on this poll.
				enrollErr = errors.Join(enrollErr, err)
				continue
			}
			s.registered[owner] = w
		}
		p.mu.Lock()
		if p.workers[w.name] == w && w.ownerIDLocked() == owner && w.observation.relayRegistered() {
			p.loadVersion++
			p.observationChangedLocked()
		}
		rejoined := w.observation.rejoinedIdle != nil
		p.mu.Unlock()
		if rejoined {
			if err := p.finishWorkerWake(ctx, w); err != nil {
				return err
			}
		}
	}
	if enrollErr != nil {
		return enrollErr
	}
	p.SetRelayReady(true)
	if status.Continuity == nil {
		return nil
	}
	return p.finishRelayWake(ctx, status.Instance, status.Continuity.Epoch)
}

// Instance identifies the relay observed by this single polling loop.
func (s *RelayWorkerRegistry) Instance() string { return s.instance }

// Registered counts successful allowlist entries in the observed instance.
func (s *RelayWorkerRegistry) Registered() int { return len(s.registered) }

// The address may be reused. Hold this registration's enrollment lock across
// the acknowledgement so retirement can revoke the exact instance afterwards.
func (p *Plane) enrollLeg(ctx context.Context, w *registration, r interface {
	RegisterOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error
}, status *relay.RelayStatus) (err error) {
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if err != nil && (p.workers[w.name] != w || w.retiring) {
			err = relayAdmissionWait(err) // it retires or changed meanwhile
		}
	}()
	if remote, ok := r.(*RemoteRelay); ok {
		pinned, err := remote.pinRoute(ctx, p, status)
		if err != nil {
			return err
		}
		r = pinned
	}
	if entry := p.workerEntry(w.name, w.worker); entry != nil {
		remote, ok := r.(*RemoteRelay)
		if !ok {
			return ErrNotReady
		}
		return p.links.enroll(ctx, entry, w, remote)
	}
	w.legMu.Lock()
	defer w.legMu.Unlock()
	p.mu.Lock()
	current := p.workers[w.name] == w && w.observation.knowledge().relayEligible
	owner := w.ownerIDLocked()
	p.mu.Unlock()
	if !current {
		return ErrNotReady
	}
	return r.RegisterOwner(ctx, owner, w.addr)
}

// enroll issues the first relay token on the already authenticated command stream.
func (l *WorkerLinks) enroll(ctx context.Context, e *linkEntry, w *registration, target *RemoteRelay) error {
	select {
	case e.admission <- struct{}{}:
		defer func() { <-e.admission }()
	case <-ctx.Done():
		return ctx.Err()
	}
	w.legMu.Lock()
	defer w.legMu.Unlock()
	e.mu.Lock()
	peer := e.peer
	e.mu.Unlock()
	p := l.plane
	p.mu.Lock()
	current := p.workers[w.name] == w && !w.retiring && w.observation.knowledge().relayEligible && !w.observation.linkDown
	owner := w.ownerIDLocked()
	p.mu.Unlock()
	if !current || peer == nil || !p.controlAuthority() {
		return ErrNotReady
	}
	if w.addr.IsValid() {
		if e.legRelay == nil || target.URL != e.legRelay.URL || e.legToken == "" {
			return ErrNotReady
		}
		err := target.enrollInstance(ctx, w.addr, e.legToken, owner)
		var refused *privateapi.HTTPError
		if errors.As(err, &refused) && refused.StatusCode == http.StatusConflict {
			// A replacement relay has no observation for the old token.
			// Rejoin through the signed hello, including live rebind refusal.
			peer.Close()
		}
		return err
	}
	// The first leg replaces this registration. Reserve it, so that no create
	// counts on the old one meanwhile, and wait for a create that already does.
	p.mu.Lock()
	busy := w.reserved != 0 || w.retiring
	if !busy {
		w.reserved++
	}
	p.mu.Unlock()
	if busy {
		return relayAdmissionWait(ErrNotReady)
	}
	defer p.unreserve(w)
	token := randomToken()
	if err := target.ExpectWorker(ctx, token, owner); err != nil {
		return err
	}
	var observed LinkAddress
	request := relay.WorkerRequest{Owner: owner, Token: token}
	err := privateapi.Do(ctx, &http.Client{Transport: peer, Timeout: privateapi.Timeout}, "http://worker", http.MethodPost, "/leg-bind", request, &observed, nil)
	if err == nil {
		err = target.enrollInstance(ctx, observed.Address, token, owner)
	}
	if err == nil {
		err = p.installFirstLeg(ctx, w, observed.Address)
	}
	if err != nil {
		peer.Close()
		return err
	}
	e.legRelay, e.legToken = target, token
	return nil
}

// The pending registration has no routable address and cannot receive ordinary
// placements. Its leases may already exist when the first tuple is confirmed.
func (p *Plane) installFirstLeg(ctx context.Context, old *registration, to netip.AddrPort) error {
	if !to.IsValid() || old.addr.IsValid() {
		return ErrNotReady
	}
	if err := p.saveLinkRecord(ctx, old.name, to, netip.AddrPort{}, nil, 0); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workers[old.name] != old || p.owner(to) != nil || !old.observation.knowledge().relayEligible {
		return ErrNotReady
	}
	next := &registration{carrierCapable: old.carrierCapable, agent: old.agent, carrierAdmitUntil: old.carrierAdmitUntil, name: old.name, addr: to, worker: old.worker, instance: old.instance, linkInstance: old.linkInstance, linkSequence: old.linkSequence, observation: old.observation, lastContact: old.lastContact, operatorDraining: old.operatorDraining}
	next.observation.relayRegistered()
	p.workers[old.name] = next
	p.loadVersion++
	p.observationChangedLocked()
	return nil
}

// RegisterInboundRoute registers an observed private worker under this controller's tenure.
func (p *Plane) RegisterInboundRoute(ctx context.Context, remote *RemoteRelay, owner sessionstore.OwnerID, addr netip.AddrPort) error {
	pinned, err := remote.pinRoute(ctx, p, nil)
	if err != nil {
		return err
	}
	return pinned.RegisterOwner(ctx, owner, addr)
}

// Caller serializes against enrollment of this registration.
func (p *Plane) removeOwnerRoutes(ctx context.Context, owner sessionstore.OwnerID, addr netip.AddrPort, required bool) error {
	if !required && (!owner.IsValid() || !addr.IsValid()) {
		return nil // A worker still awaiting its first identity or leg cannot have an installed route.
	}
	p.mu.Lock()
	relays := map[string]RelayBinding{"": {Relay: p.relay, instance: p.singleRelayInstance}}
	if len(p.relaySet) > 0 {
		relays = make(map[string]RelayBinding, len(p.relaySet))
		for slot, binding := range p.relaySet {
			relays[slot] = binding
		}
	}
	p.mu.Unlock()
	for slot, binding := range relays {
		leg := binding.Relay
		remote, ok := leg.(interface {
			RemoveOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error
		})
		if !ok {
			if required {
				return errors.New("controlplane: relay cannot revoke an idle worker instance")
			}
			continue // Embedded relays without an enrollment API have no private route to revoke.
		}
		if r, ok := leg.(*RemoteRelay); ok {
			if !required {
				removal := routeRemoval{Slot: slot, RelayInstance: binding.instance, Owner: owner, Address: addr}
				err := p.queueRouteRemoval(ctx, removal)
				if err == nil {
					continue
				}
				if !errors.Is(err, sessionstore.ErrControlLimit) {
					return err
				}
				// A full journal can still retire a worker by confirming the
				// exact delete directly, without consuming another record.
			}
			pinned, err := r.pinRoute(ctx, p, nil)
			if err != nil {
				return err
			}
			if !required && binding.instance != "" && pinned.routeFence.RelayInstance != binding.instance {
				continue
			}
			remote = pinned
		}
		if err := remote.RemoveOwner(ctx, owner, addr); err != nil && !errors.Is(err, relay.ErrOtherRouteOwner) {
			return err
		}
	}
	return nil
}
