package relay

import (
	"context"
	"errors"
	"net/netip"
	"sort"
	"sync"
	"time"

	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// routeWrites coalesces by session and caller. A single off-path writer orders
// nomination, movement and deletion, bounds store concurrency, and gives each
// queued operation a deadline. Overflow is counted, never waited on by UDP.
type routeWrites struct {
	relay   *Relay
	queue   chan string
	mu      sync.Mutex
	pending map[string]*routeWrite
	count   int
}
type routeWrite struct {
	routes map[netip.AddrPort]routeSnapshot
	forget bool
}

func newRouteWrites(r *Relay) *routeWrites {
	p := &routeWrites{relay: r, queue: make(chan string, r.cfg.MaxQueuedLookups), pending: make(map[string]*routeWrite)}
	r.running.Add(1)
	go p.run()
	return p
}
func (p *routeWrites) enqueue(id string, snapshot *routeSnapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	task := p.pending[id]
	if task == nil {
		if len(p.pending) >= cap(p.queue) {
			p.relay.routeWritesDropped.Add(1)
			return
		}
		task = &routeWrite{routes: make(map[netip.AddrPort]routeSnapshot)}
		p.pending[id] = task
		p.queue <- id
	}
	if snapshot == nil {
		p.count -= len(task.routes)
		task.routes = make(map[netip.AddrPort]routeSnapshot)
		task.forget = true
		return
	}
	if _, ok := task.routes[snapshot.record.Caller]; !ok {
		if p.count >= p.relay.cfg.MaxQueuedLookups {
			p.relay.routeWritesDropped.Add(1)
			return
		}
		p.count++
	}
	// A pending nomination survives coalescing with its next renewal or move.
	previous := task.routes[snapshot.record.Caller]
	snapshot.nominated = snapshot.nominated || previous.nominated
	task.routes[snapshot.record.Caller] = *snapshot
}
func (p *routeWrites) run() {
	defer p.relay.running.Done()
	for {
		select {
		case <-p.relay.ctx.Done():
			return
		case id := <-p.queue:
			p.mu.Lock()
			task := p.pending[id]
			delete(p.pending, id)
			p.count -= len(task.routes)
			p.mu.Unlock()
			if task.forget {
				ctx, cancel := context.WithTimeout(p.relay.ctx, p.relay.cfg.OwnerLookupTimeout)
				err := p.relay.cfg.Routes.ForgetRoutes(ctx, id)
				cancel()
				if err != nil {
					p.relay.routeWritesFailed.Add(1)
				}
			}
			for _, snapshot := range task.routes {
				p.write(snapshot)
			}
		}
	}
}
func (p *routeWrites) write(snapshot routeSnapshot) {
	r := p.relay
	// Never relabel old worker evidence with a successor's epoch. A move queues
	// a fresh snapshot with that owner, retaining the original consent time.
	ctx, cancel := context.WithTimeout(r.ctx, r.cfg.OwnerLookupTimeout)
	defer cancel()
	lease, err := r.cfg.Routes.Get(ctx, snapshot.record.SessionID)
	if err != nil {
		if !errors.Is(err, sessionstore.ErrNotFound) {
			r.routeWritesFailed.Add(1)
		}
		return
	}
	if lease.Worker != snapshot.owner || r.ownerEndpoint(lease.Worker) != snapshot.worker || snapshot.record.Generation != 0 && snapshot.record.Generation != lease.Epoch {
		return
	}
	current, ok := r.flows.forwardRoute(snapshot.record.Caller)
	if !ok || current.owner != snapshot.owner || current.worker != snapshot.worker || current.session != snapshot.record.SessionID {
		return
	}
	snapshot.record.Generation = lease.Epoch
	err = r.cfg.Routes.PutRoute(ctx, snapshot.record, snapshot.nominated)
	if err != nil {
		if !errors.Is(err, sessionstore.ErrLeaseLost) && !errors.Is(err, sessionstore.ErrNotFound) {
			r.routeWritesFailed.Add(1)
		}
		return
	}
	r.routeWritesDone.Add(1)
}

func (r *Relay) persist(caller netip.AddrPort, force bool) {
	if r.persistence == nil {
		return
	}
	if snapshot, ok := r.flows.snapshot(caller, force, time.Now()); ok {
		snapshot.record.Slot = r.cfg.SlotID
		r.persistence.enqueue(snapshot.record.SessionID, &snapshot)
	}
}

// A pending caller must still belong to this exact session tenure and have
// current authenticated evidence when its worker eventually enrolls.
type restoreTenure struct {
	owner   sessionstore.OwnerID
	epoch   uint64
	callers map[netip.AddrPort]time.Time
}

// Enrollment only wakes the single restore worker. Repeated POSTs can leave
// at most one wake queued, including while the store is slow or unavailable.
func (r *Relay) notifyRestore() {
	select {
	case r.restoreWake <- struct{}{}:
	default:
	}
}

const maxRestoreAttempts = 3

func (r *Relay) restoreEnrolledOwners() {
	defer r.running.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.restoreWake:
		}
		owners := r.pendingRestoreOwners()
		for attempt := 1; len(owners) > 0; attempt++ {
			complete := r.restoreRoutes(owners)
			if complete || attempt == maxRestoreAttempts {
				r.routeMu.Lock()
				for id, pending := range r.restoreTenures {
					if owners[pending.owner] && r.ownerEndpoint(pending.owner).IsValid() {
						delete(r.restoreTenures, id)
					}
				}
				r.routeMu.Unlock()
				break
			}
			select {
			case <-r.ctx.Done():
				return
			case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
			}
			// Include only remaining eligible owners from this batch. A later
			// enrollment has its own wake and full retry budget.
			remaining := r.pendingRestoreOwners()
			for owner := range owners {
				if !remaining[owner] {
					delete(owners, owner)
				}
			}
		}
	}
}

func (r *Relay) pendingRestoreOwners() map[sessionstore.OwnerID]bool {
	owners := make(map[sessionstore.OwnerID]bool)
	r.routeMu.Lock()
	defer r.routeMu.Unlock()
	r.registryMu.RLock()
	defer r.registryMu.RUnlock()
	for _, pending := range r.restoreTenures {
		if r.ownerRoutes[pending.owner].IsValid() {
			owners[pending.owner] = true
		}
	}
	return owners
}

func (r *Relay) expirePendingRestores(now time.Time) {
	r.routeMu.Lock()
	defer r.routeMu.Unlock()
	for id, pending := range r.restoreTenures {
		for caller, deadline := range pending.callers {
			if !now.Before(deadline) {
				delete(pending.callers, caller)
			}
		}
		if len(pending.callers) == 0 {
			delete(r.restoreTenures, id)
		}
	}
}

func (r *Relay) loadRestoreBatch(ctx context.Context) ([]sessionstore.Route, map[string]sessionstore.Lease, error) {
	var routes []sessionstore.Route
	var leases map[string]sessionstore.Lease
	var loadErr error
	if loader, ok := r.cfg.Routes.(sessionstore.RouteLoader); ok {
		routes, leases, loadErr = loader.LoadRouteOwners(ctx, r.cfg.MaxFlows)
	} else {
		routes, loadErr = r.cfg.Routes.LoadRoutes(ctx, r.cfg.MaxFlows)
		leases = make(map[string]sessionstore.Lease)
		seen := make(map[string]bool)
		for _, route := range routes {
			if seen[route.SessionID] {
				continue
			}
			seen[route.SessionID] = true
			lease, err := r.cfg.Routes.Get(ctx, route.SessionID)
			if err == nil {
				leases[route.SessionID] = lease
			} else if errors.Is(err, sessionstore.ErrNotFound) {
				// ErrEnded carries the released tenure, not a live owner. Preserve
				// known absence without accidentally restoring that token's epoch.
				leases[route.SessionID] = sessionstore.Lease{}
			} else {
				loadErr = errors.Join(loadErr, err)
			}
		}
	}
	return routes, leases, loadErr
}

// On startup, remember only eligible tenures. An authenticated enrollment
// reads the bounded batch again: a caller's consent, nomination, assignment
// or lease may have changed while the relay had no worker endpoint.
func (r *Relay) restoreRoutes(owners map[sessionstore.OwnerID]bool) bool {
	if r.cfg.Routes == nil || r.cfg.DisableRouteRestore {
		return true
	}
	startup := owners == nil
	ctx, cancel := context.WithTimeout(r.ctx, r.cfg.RouteRestoreTimeout)
	defer cancel()
	routes, leases, loadErr := r.loadRestoreBatch(ctx)
	// An address can have records in different session hashes. Pick the most
	// recently authenticated evidence, independent of SCAN/map iteration order.
	sort.Slice(routes, func(i, j int) bool {
		if !routes[i].LastAuthenticated.Equal(routes[j].LastAuthenticated) {
			return routes[i].LastAuthenticated.After(routes[j].LastAuthenticated)
		}
		if !routes[i].ConfirmedAt.Equal(routes[j].ConfirmedAt) {
			return routes[i].ConfirmedAt.After(routes[j].ConfirmedAt)
		}
		return routes[i].SessionID < routes[j].SessionID
	})
	decided := make(map[netip.AddrPort]bool)
	for _, route := range routes {
		if route.Slot != r.cfg.SlotID {
			continue
		}
		// Even an unavailable assignment read reserves the newest address.
		duplicate := decided[route.Caller]
		decided[route.Caller] = true
		// A known unrelated tenure already reserved its caller above. Its
		// slot assignment cannot authorize any owner in this enrollment batch.
		if lease, known := leases[route.SessionID]; !startup && known && !owners[lease.Worker] {
			continue
		}
		if r.cfg.SlotID != "" {
			lease, assignment, err := r.cfg.Owners.(sessionstore.RelayOwners).RelayOwner(ctx, route.SessionID)
			if err != nil || !assignment.Allows(r.cfg.SlotID) || lease.Epoch != route.Generation {
				if err != nil && !errors.Is(err, sessionstore.ErrNotFound) {
					loadErr = errors.Join(loadErr, err)
				}
				if startup {
					r.routesRestoreSkipped.Add(1)
				}
				continue
			}
			leases[route.SessionID] = lease
		}
		// The newest record decides this address even when its owner is unknown.
		// Falling back would route it to a different, older session.
		lease, ok := leases[route.SessionID]
		eligible := ok && !duplicate && lease.Epoch == route.Generation && time.Now().Before(route.ExpiresAt)
		if !startup {
			if eligible && owners[lease.Worker] {
				r.restoreEnrolledRoute(route, lease.Worker)
			}
			continue
		}
		r.routesRestoreSkipped.Add(1)
		if eligible {
			if r.restoreTenures == nil {
				r.restoreTenures = make(map[string]*restoreTenure)
			}
			pending := r.restoreTenures[route.SessionID]
			if pending == nil {
				pending = &restoreTenure{owner: lease.Worker, epoch: lease.Epoch, callers: make(map[netip.AddrPort]time.Time)}
				r.restoreTenures[route.SessionID] = pending
			}
			pending.callers[route.Caller] = minTime(route.ExpiresAt, route.LastAuthenticated.Add(r.cfg.RouteStickinessWindow))
		} else if ok && lease.Epoch != route.Generation || duplicate || !time.Now().Before(route.ExpiresAt) {
			if ctx.Err() == nil {
				loadErr = errors.Join(loadErr, r.cfg.Routes.DeleteRoute(ctx, route))
			}
		}
	}
	if loadErr != nil {
		r.routesRestoreFailed.Add(1)
		r.log.Errorf("partial route restore: restored=%d skipped=%d failed=1: %v", r.routesRestored.Load(), r.routesRestoreSkipped.Load(), loadErr)
	} else {
		r.log.Infof("route restore: restored=%d skipped=%d failed=0", r.routesRestored.Load(), r.routesRestoreSkipped.Load())
	}
	return loadErr == nil
}

// Move/forget invalidate the startup tenure under routeMu. Store reads
// never hold packet-path locks. A fresh flow always wins.
func (r *Relay) restoreEnrolledRoute(route sessionstore.Route, owner sessionstore.OwnerID) {
	r.forwardMu.Lock()
	defer r.forwardMu.Unlock()
	r.routeMu.Lock()
	defer r.routeMu.Unlock()
	pending := r.restoreTenures[route.SessionID]
	if pending == nil || pending.owner != owner || pending.epoch != route.Generation || !time.Now().Before(pending.callers[route.Caller]) {
		return
	}
	endpoint := r.ownerEndpoint(owner)
	if !endpoint.IsValid() {
		return
	}
	delete(pending.callers, route.Caller)
	if len(pending.callers) == 0 {
		delete(r.restoreTenures, route.SessionID)
	}
	if r.flows.restore(route, workerLeg{endpoint, owner}, time.Now()) {
		r.routesRestored.Add(1)
	}
}

func isNomination(pkt []byte) bool {
	if !isSTUN(pkt) {
		return false
	}
	msg := &stun.Message{Raw: pkt}
	return msg.Decode() == nil && msg.Type == stun.BindingRequest && msg.Contains(stun.AttrUseCandidate)
}
