package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"

	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Remote cleanup belongs to the relay poller. Save the exact predecessor
// before replacing its registration, including across a control restart.
type routeRemoval struct {
	Slot          string               `json:"slot"`
	RelayInstance string               `json:"relay_instance"`
	Owner         sessionstore.OwnerID `json:"owner"`
	Address       netip.AddrPort       `json:"address"`
}

func (r routeRemoval) key() string {
	return fmt.Sprintf("route-removal:%x", sha256.Sum256([]byte(r.Slot+"/"+r.Owner.String()+"/"+r.Address.String())))
}

func (p *Plane) queueRouteRemoval(ctx context.Context, r routeRemoval) error {
	key := r.key()
	if err := p.controlRecord(ctx, key, r); err != nil {
		return err
	}
	p.mu.Lock()
	_, exists := p.routeRemovals[key]
	if p.restart == nil && !exists && len(p.routeRemovals) >= sessionstore.MaxControlRecords {
		p.mu.Unlock()
		return sessionstore.ErrControlLimit
	}
	p.rememberRouteRemoval(key, r)
	pending := len(p.routeRemovals)
	p.mu.Unlock()
	// These records share the control journal with worker registrations. A retry
	// of the same removal stays silent.
	if p.restart != nil && !exists && pending >= sessionstore.MaxControlRecords/2 {
		slog.Warn("relay route cleanup fills the control journal; a new worker cannot register when it is full",
			"slot", r.Slot, "pending", pending, "limit", sessionstore.MaxControlRecords)
	}
	return nil
}

func (p *Plane) rememberRouteRemoval(key string, r routeRemoval) {
	if p.routeRemovals == nil {
		p.routeRemovals = make(map[string]routeRemoval)
	}
	p.routeRemovals[key] = r
}

func (p *Plane) restoreRouteRemovals(records map[string]json.RawMessage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	orphaned := map[string]int{}
	for key, data := range records {
		if strings.HasPrefix(key, "route-removal:") {
			var r routeRemoval
			if err := json.Unmarshal(data, &r); err != nil {
				return err
			}
			if !r.Owner.IsValid() || !r.Address.IsValid() || key != r.key() {
				return fmt.Errorf("controlplane: invalid route removal record %q", key)
			}
			p.rememberRouteRemoval(key, r)
			if _, configured := p.relaySet[r.Slot]; !configured && (r.Slot != "" || len(p.relaySet) > 0) {
				orphaned[r.Slot]++
			}
		}
	}
	// Keep them: the same relay process can come back with its old routes, and
	// those would block a new worker on the same address.
	for slot, n := range orphaned {
		p.restartLog("route-removal:"+slot, "relay route cleanup waits for a relay that is not configured slot=%q pending=%d", slot, n)
	}
	return nil
}

func (p *Plane) finishRouteRemovals(ctx context.Context, slot string, leg interface {
	Status(context.Context) (relay.RelayStatus, error)
}, status *relay.RelayStatus) error {
	remote, ok := leg.(*RemoteRelay)
	if !ok {
		return nil
	}
	p.mu.Lock()
	pending := make(map[string]routeRemoval)
	for key, r := range p.routeRemovals {
		if r.Slot == slot && p.leaseOwnerLocked(r.Owner) == nil {
			pending[key] = r
		}
	}
	p.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	target, err := remote.pinRoute(ctx, p, status)
	if err != nil {
		return err
	}
	var guard sessionstore.ControlLease
	if p.restart != nil {
		guard, err = p.controlLease()
		if err != nil || guard.Epoch != target.routeFence.ControlEpoch {
			return ErrNotReady
		}
	}
	for key, r := range pending {
		if r.RelayInstance == "" || r.RelayInstance == status.Instance {
			if err := target.RemoveOwner(ctx, r.Owner, r.Address); err != nil && !errors.Is(err, relay.ErrOtherRouteOwner) {
				slog.Warn("relay route cleanup deferred", "slot", slot, "owner", r.Owner, "error", err)
				return err
			}
		}
		if p.restart != nil {
			if err := p.putControlRecord(ctx, guard, key, nil); err != nil {
				return err
			}
		}
		p.mu.Lock()
		delete(p.routeRemovals, key)
		p.mu.Unlock()
	}
	// Deletes advance the relay-wide revision. Enroll only on the same
	// observed relay and control tenure with its new revision.
	fresh, err := target.refreshRoute(ctx, p)
	if err == nil {
		status.RouteRevision = fresh.routeFence.Revision
	}
	return err
}
