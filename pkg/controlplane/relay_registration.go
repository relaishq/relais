package controlplane

import (
	"context"
	"errors"
	"net/netip"

	"github.com/relaishq/relais/pkg/relay"
)

// RegisterRelayWorkers restores a restarted relay's private-leg allowlist.
// It snapshots only live registrations and does not affect heartbeat/rejoin or
// lease ownership. Network work never holds the plane's registry lock.
func (p *Plane) RegisterRelayWorkers(ctx context.Context, relay interface {
	AddWorker(context.Context, netip.AddrPort) error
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
	registered map[netip.AddrPort]*registration
}

func (s *RelayWorkerRegistry) Sync(ctx context.Context, p *Plane, r interface {
	Status(context.Context) (relay.RelayStatus, error)
	AddWorker(context.Context, netip.AddrPort) error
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
		s.instance, s.registered = b.instance, map[netip.AddrPort]*registration{}
		var rejoined []*registration
		for worker, ack := range b.pairs {
			if ack.epoch == b.epoch && ack.instance == worker.instance && p.workers[worker.name] == worker {
				s.registered[worker.addr] = worker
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
		s.registered = make(map[netip.AddrPort]*registration)
	}
	p.mu.Lock()
	for addr, w := range s.registered {
		if p.workers[w.name] != w || w.observation.idle != nil {
			delete(s.registered, addr)
		}
	}
	workers := make([]*registration, 0, len(p.workers))
	for _, w := range p.workers {
		if w.observation.knowledge().relayEligible {
			workers = append(workers, w)
		}
	}
	p.mu.Unlock()
	for _, w := range workers {
		if s.registered[w.addr] != w {
			if err := p.enrollLeg(ctx, w, r); err != nil {
				return err
			}
			s.registered[w.addr] = w
		}
		p.mu.Lock()
		if p.workers[w.name] == w && w.observation.relayRegistered() {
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
	AddWorker(context.Context, netip.AddrPort) error
}) error {
	w.legMu.Lock()
	defer w.legMu.Unlock()
	p.mu.Lock()
	current := p.workers[w.name] == w && w.observation.knowledge().relayEligible
	instance := w.processInstanceLocked()
	p.mu.Unlock()
	if !current {
		return ErrNotReady
	}
	if remote, ok := r.(*RemoteRelay); ok && p.producerCoverage != nil {
		return remote.enrollInstance(ctx, w.addr, "", instance)
	}
	return r.AddWorker(ctx, w.addr)
}
