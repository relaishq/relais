package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
)

// observeHTTPInstance retains the predecessor's identity until its leases have
// settled and the returning process acknowledges the existing rejoin token.
func (p *Plane) observeHTTPInstance(ctx context.Context, name string, address netip.AddrPort, instance, token string) error {
	if instance == "" {
		return nil
	}
	p.mu.Lock()
	w := p.workers[name]
	p.mu.Unlock()
	if w == nil {
		return errors.New("controlplane: unknown worker instance")
	}
	w.instanceMu.Lock()
	defer w.instanceMu.Unlock()
	p.mu.Lock()
	// Observation during rebuild must not revive a generation with an
	// unconfirmed deletion or block the reconciliation that will retry it.
	if (w.retiring || w.observation.idle != nil) && p.workers[name] == w {
		p.mu.Unlock()
		return nil
	}
	if p.workers[name] != w || w.addr != address {
		p.mu.Unlock()
		return errors.New("controlplane: worker instance address changed")
	}
	if w.instance == instance {
		p.mu.Unlock()
		return nil
	}
	agent := "" // unknown without the store profile; cold calls then wait for a host
	if p.producerCoverage != nil && !p.workerUsesLink(name, w.worker) {
		p.mu.Unlock()
		status, err := w.recoveryInventory(ctx)
		if err != nil {
			return err
		}
		if err := coveredWorkerStatus(name, status); err != nil {
			return err
		}
		agent = status.Agent
		if status.Instance != instance || status.Address != address {
			return fmt.Errorf("%w: worker %q changed during rejoin", errProducerCoverage, name)
		}
		p.mu.Lock()
		if p.workers[name] != w {
			p.mu.Unlock()
			return errors.New("controlplane: worker registration changed")
		}
	}
	if w.instance != "" && !w.observation.dead {
		p.workerInstanceDiedLocked(w)
	}
	if w.observation.dead && (!w.observation.recovered || token == "" || token != w.observation.rejoinToken) {
		p.mu.Unlock()
		return nil
	}
	old := w.ownerIDLocked()
	p.mu.Unlock()
	w.legMu.Lock()
	defer w.legMu.Unlock()
	if old.IsValid() {
		if err := p.removeOwnerRoutes(ctx, old, address, false); err != nil {
			return err
		}
	}
	if err := p.saveRegistration(ctx, name, address, w.worker, instance, agent); err != nil {
		return err
	}
	p.mu.Lock()
	if p.bootstrap && len(p.relaySet) == 0 {
		w.observation.relayPending = true
	}
	w.instance, w.agent = instance, agent
	p.mu.Unlock()
	return nil
}

func (p *Plane) workerInstanceDiedLocked(w *registration) {
	w.observation.detect(time.Now(), 0)
	w.observation.recoveryFinished(false)
	w.observation.deathTransferIssued = w.transfers > 0
	p.metrics.detections.Add(1)
	p.config.Failures.Report(failurereport.WorkerDeclaredDead)
	p.loadVersion++
	p.observationChangedLocked()
}
