package relay

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// RouteFence names the relay observed by control. Revision advances on
// revocation, so a delayed install cannot recreate a deleted route.
type RouteFence struct {
	RelayInstance string `json:"relay_instance"`
	RelayEpoch    uint64 `json:"relay_epoch"`
	ControlEpoch  uint64 `json:"control_epoch"`
	Revision      uint64 `json:"revision"`
}

type enrolledOwner struct {
	id        sessionstore.OwnerID
	installed uint64
	evidence  uint64 // revision of the command that installed this binding
}

type WorkerRouteRequest struct {
	Owner   sessionstore.OwnerID `json:"owner"`
	Address netip.AddrPort       `json:"address"`
	Token   string               `json:"token,omitempty"`
	Fence   RouteFence           `json:"fence"`
}

func (s RelayStatus) RouteFence(controlEpoch uint64) RouteFence {
	f := RouteFence{RelayInstance: s.Instance, ControlEpoch: controlEpoch, Revision: s.RouteRevision}
	if s.Continuity != nil {
		f.RelayEpoch = s.Continuity.Epoch
	}
	return f
}

// ErrOtherRouteOwner means the current tuple-to-owner mapping differs from
// the conditional delete. The named predecessor is absent from this tuple.
var ErrOtherRouteOwner = errors.New("relay: requested owner is absent from this worker tuple")

var errStaleRoute = errors.New("relay: stale worker route evidence")

// Store reads serialize with other control commands, never with packet sends.
// Established flows remain available while control or its store is unavailable.
func (r *Relay) checkRouteFence(ctx context.Context, f RouteFence) error {
	expected := RelayStatus{Instance: r.instance, Continuity: r.cfg.Continuity}.RouteFence(f.ControlEpoch)
	if f.Revision > r.routeRevision.Load() || f.RelayInstance == "" || f.RelayInstance != expected.RelayInstance || f.RelayEpoch != expected.RelayEpoch || !r.forwardingAllowed() {
		return errStaleRoute
	}
	store, ok := r.cfg.Owners.(sessionstore.RouteAuthority)
	if !ok {
		return errors.New("relay: worker enrollment requires a control authority store")
	}
	return store.CheckRouteAuthority(ctx, f.ControlEpoch)
}

type routeCommand uint8

const (
	expectRoute routeCommand = iota
	installBoundRoute
	installInboundRoute
	deleteRoute
)

func (r *Relay) workerRoute(ctx context.Context, op routeCommand, req WorkerRouteRequest) error {
	r.enrollmentMu.Lock()
	defer r.enrollmentMu.Unlock()
	if err := r.checkRouteFence(ctx, req.Fence); err != nil {
		return err
	}
	if !req.Owner.IsValid() {
		return errStaleRoute
	}
	addr := unmap(req.Address)
	if op != expectRoute && (!addr.IsValid() || addr.Port() == 0) {
		return errStaleRoute
	}
	if op == deleteRoute {
		return r.removeOwner(req.Owner, addr, req.Fence.Revision)
	}
	if req.Fence.Revision < r.lastRevocation.Load() {
		// A rebind advances the revision in the successful install itself.
		// Only acknowledge the exact still-installed tuple and bound token.
		if r.currentRouteRetry(op, req, addr) {
			return nil
		}
		return errStaleRoute
	}
	switch op {
	case expectRoute:
		return r.expectWorker(req.Token, req.Owner, req.Fence.ControlEpoch)
	case installInboundRoute:
		if req.Token != "" {
			return errStaleRoute
		}
		return r.registerOwner(req.Owner, addr, req.Fence.Revision)
	default:
		if err := r.confirmBinding(addr, req.Token, req.Owner, req.Fence.ControlEpoch, req.Fence.Revision); err != nil {
			return err
		}
		r.notifyRestore()
		return nil
	}
}

func (r *Relay) currentRouteRetry(op routeCommand, req WorkerRouteRequest, addr netip.AddrPort) bool {
	r.registryMu.RLock()
	defer r.registryMu.RUnlock()
	token, ok := r.bindings[req.Token]
	sameToken := ok && token.owner == req.Owner && token.controlEpoch == req.Fence.ControlEpoch
	if op == expectRoute {
		return sameToken && (token.expires.IsZero() || time.Now().Before(token.expires))
	}
	installed := r.endpointOwners[addr]
	if installed.id != req.Owner || (req.Fence.Revision < installed.installed && req.Fence.Revision != installed.evidence) {
		return false
	}
	if op == installInboundRoute {
		return !req.Owner.DialOut() && req.Token == ""
	}
	return sameToken && token.confirmed && token.address == addr
}

func (r *Relay) prepareFencedRebind(ctx context.Context, req RebindRequest) error {
	r.enrollmentMu.Lock()
	defer r.enrollmentMu.Unlock()
	if err := r.checkRouteFence(ctx, req.Fence); err != nil {
		return err
	}
	r.registryMu.RLock()
	b, ok := r.bindings[req.Token]
	r.registryMu.RUnlock()
	if !ok || req.Fence.Revision < r.lastRevocation.Load() || b.owner != req.Owner || b.controlEpoch != req.Fence.ControlEpoch {
		return errStaleRoute
	}
	return r.prepareRebind(req.From, req.To, req.Token)
}

// Per-relay enrollment is authoritative for an owner. Address-only callers
// capture the process at entry; a concurrent replacement cannot inherit it.
func (r *Relay) commandLeg(addr netip.AddrPort, owner sessionstore.OwnerID) workerLeg {
	if owner != (sessionstore.OwnerID{}) {
		return workerLeg{r.ownerEndpoint(owner), owner}
	}
	addr = unmap(addr)
	return workerLeg{addr, r.endpointOwner(addr)}
}
func (r *Relay) liveLeg(leg workerLeg) bool {
	return leg.addr.IsValid() && leg.owner.IsValid() && r.ownerEndpoint(leg.owner) == leg.addr
}
