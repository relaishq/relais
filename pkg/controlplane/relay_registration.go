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
		if err := p.enrollLeg(ctx, w, relay); err != nil {
			return err
		}
	}
	return nil
}

// RelayWorkerRegistry is used by one polling loop. Successful registrations
// belong to one relay instance; late registrations and rejoins are discovered
// on every tick. Failed adds are retried without renewing leases or heartbeats.
type RelayWorkerRegistry struct {
	Slot       string
	instance   string
	registered map[sessionstore.OwnerID]*registration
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
				if worker.rejoinedIdle != nil {
					rejoined = append(rejoined, worker)
				}
			}
		}
		p.mu.Unlock()
		for _, w := range rejoined {
			err = errors.Join(err, p.finishWorkerWake(ctx, w))
		}
		return err
	}
	status, err := r.Status(ctx)
	if err != nil {
		return err
	}
	if s.registered == nil || status.Instance != s.instance {
		// Reset admission only after observing a different relay instance.
		// A failed status poll alone does not revoke established readiness.
		p.SetRelayReady(false)
		s.instance = status.Instance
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
		if w.observation.knowledge().relayEligible {
			workers = append(workers, w)
		}
	}
	p.mu.Unlock()
	var enrollErr error
	for _, w := range workers {
		owner := p.ownerID(w)
		if s.registered[owner] != w {
			if err := p.enrollLeg(ctx, w, r); err != nil {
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
		rejoined := w.rejoinedIdle != nil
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
	return nil
}

// Instance identifies the relay observed by this single polling loop.
func (s *RelayWorkerRegistry) Instance() string { return s.instance }

// Registered counts successful allowlist entries in the observed instance.
func (s *RelayWorkerRegistry) Registered() int { return len(s.registered) }

// The address may be reused. Hold this registration's enrollment lock across
// the acknowledgement so retirement can revoke the exact instance afterwards.
func (p *Plane) enrollLeg(ctx context.Context, w *registration, r interface {
	RegisterOwner(context.Context, sessionstore.OwnerID, netip.AddrPort) error
}) error {
	w.legMu.Lock()
	defer w.legMu.Unlock()
	p.mu.Lock()
	current := p.workers[w.name] == w && w.observation.knowledge().relayEligible
	owner := w.ownerIDLocked()
	p.mu.Unlock()
	if !current {
		return ErrNotReady
	}
	if p.workerUsesLink(w.name, w.worker) {
		remote, ok := r.(*RemoteRelay)
		if !ok {
			return ErrNotReady
		}
		return p.links.enroll(ctx, w, remote)
	}
	return r.RegisterOwner(ctx, owner, w.addr)
}

// enroll issues the first relay token on the already authenticated command stream.
func (l *WorkerLinks) enroll(ctx context.Context, w *registration, target *RemoteRelay) error {
	e := l.entry(w.name)
	select {
	case e.admission <- struct{}{}:
		defer func() { <-e.admission }()
	case <-ctx.Done():
		return ctx.Err()
	}
	e.mu.Lock()
	peer := e.peer
	e.mu.Unlock()
	p := l.plane
	p.mu.Lock()
	current := p.workers[w.name] == w && w.observation.knowledge().relayEligible && !w.observation.linkDown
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
	next := &registration{name: old.name, addr: to, worker: old.worker, instance: old.instance, linkInstance: old.linkInstance, linkSequence: old.linkSequence, observation: old.observation, lastContact: old.lastContact, operatorDraining: old.operatorDraining}
	next.observation.relayRegistered()
	p.workers[old.name] = next
	p.loadVersion++
	p.observationChangedLocked()
	return nil
}
