package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"

	"github.com/relaishq/relais/pkg/mediaworker"
)

// linkRecord preserves optional process identity across bootstrap observation
// writes. Older inbound records keep their existing fields and encoding.
func (p *Plane) linkRecord(ctx context.Context, name string) (FixedWorker, error) {
	records, err := p.linkRecords(ctx)
	if err != nil {
		return FixedWorker{}, err
	}
	var saved FixedWorker
	if data := records["worker:"+name]; len(data) != 0 {
		if err := json.Unmarshal(data, &saved); err != nil {
			return FixedWorker{}, err
		}
	}
	return saved, nil
}
func (p *Plane) linkRecords(ctx context.Context) (map[string]json.RawMessage, error) {
	if p.restart == nil {
		return nil, nil
	}
	lease, err := p.controlLease()
	if err != nil {
		return nil, err
	}
	return p.restart.store.ControlRecords(ctx, lease)
}
func (l *WorkerLinks) restoreIdentity(ctx context.Context, name string, e *linkEntry) error {
	saved, err := l.plane.linkRecord(ctx, name)
	if err != nil {
		return err
	}
	if saved.URL != "" && saved.URL != "dial-out" {
		return errors.New("controlplane: saved worker uses HTTP")
	}
	e.mu.Lock()
	if e.instance == "" && saved.Instance != "" {
		e.instance, e.activeInstance, e.sequence = saved.Instance, saved.Instance, saved.Sequence
		e.restoring = true
	}
	e.mu.Unlock()
	// Admission can beat the background rebuild. Restore the same conservative
	// registration here, including any unfinished address activation.
	if l.plane.restart != nil && saved.Address.IsValid() {
		return l.plane.registerObservedWorker(ctx, FixedWorker{Name: name, URL: "dial-out"}, &saved, e.remote, mediaworker.WorkerStatus{}, ErrWorkerLinkUnavailable)
	}
	return nil
}
func (p *Plane) saveLinkRecord(ctx context.Context, name string, address, previous netip.AddrPort, hello *LinkHello, cycle uint64) error {
	if p.restart == nil {
		return nil
	}
	saved, err := p.linkRecord(ctx, name)
	if err != nil {
		return err
	}
	saved.Name, saved.URL, saved.Address = name, "dial-out", address
	if hello != nil {
		saved.Instance, saved.Sequence, saved.DeathCycle = hello.Instance, hello.Sequence, cycle
		saved.Agent = p.storedAgent(hello.Status.Agent)
	}
	saved.PreviousAddress = nil
	if previous.IsValid() {
		saved.PreviousAddress = &previous
	}
	return p.controlRecord(ctx, "worker:"+name, saved)
}
