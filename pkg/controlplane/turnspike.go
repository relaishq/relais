//go:build turnspike

package controlplane

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"

	"github.com/relaishq/relais/internal/privateapi"
)

const turnSpike = true

// SpikeProbeLateLeg sends a command through the registered HTTP/2 worker link.
func (l *WorkerLinks) SpikeProbeLateLeg(ctx context.Context, name string, leg netip.AddrPort, token string) (netip.AddrPort, error) {
	entry := l.entry(name)
	if entry == nil {
		return netip.AddrPort{}, ErrNoTarget
	}
	var observed netip.AddrPort
	e := privateapi.Do(ctx, entry.remote.Client, entry.remote.URL, http.MethodPost, "/turnspike-bind", struct {
		Leg   netip.AddrPort
		Token string
	}{leg, token}, &observed, nil)
	return observed, e
}

// SpikeEnrollLate accepts only an R1 route proven equal to this call's current
// leased owner. It never rewrites the owner's identity to fit a different NAT.
func (l *WorkerLinks) SpikeEnrollLate(ctx context.Context, name, id string, r *RemoteRelay, leg netip.AddrPort) (netip.AddrPort, error) {
	lease, err := l.plane.store.Get(ctx, id)
	if err != nil {
		return netip.AddrPort{}, err
	}
	token := randomToken()
	if err = r.ExpectWorker(ctx, token); err != nil {
		return netip.AddrPort{}, err
	}
	seen, err := l.SpikeProbeLateLeg(ctx, name, leg, token)
	if err != nil {
		return seen, err
	}
	if seen != lease.Worker {
		return seen, fmt.Errorf("observed %s differs from leased owner %s", seen, lease.Worker)
	}
	return seen, r.AddBoundWorker(ctx, seen, token)
}

func (p *Plane) spikePendingCheck(id string, worker netip.AddrPort, generation uint64) bool {
	p.mu.Lock()
	owner := p.owner(worker)
	p.mu.Unlock()
	if owner == nil {
		return false
	}
	w, ok := owner.worker.(interface{ SpikePendingCheck(string, uint64) bool })
	return ok && w.SpikePendingCheck(id, generation)
}
