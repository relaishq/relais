package controlplane

import (
	"context"
	"maps"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// PoolSample is one pool observation. Demand is absent until an authoritative
// lease listing succeeds. Failed refreshes retain the last observation and its
// timestamp; age and stale distinguish it from a current zero-demand pool.
type PoolSample struct {
	Demand        *int              `json:"demand"`
	Cap           int               `json:"worker_call_cap"`
	Ready         int               `json:"ready_workers"`
	Draining      int               `json:"draining_workers"`
	Unreachable   int               `json:"unreachable_workers"`
	NeverAnswered int               `json:"never_answered_workers"`
	Pending       int               `json:"pending_workers"`
	Reservations  int               `json:"reservations"`
	Refusals      map[string]uint64 `json:"refusals"`
	OverCapCalls  int               `json:"over_cap_calls"`
	SampledAt     time.Time         `json:"sampled_at"`
	AgeSeconds    float64           `json:"age_seconds"`
	Stale         bool              `json:"stale"`
}

// BeginBootstrap records the fixed configured pool before serving requests.
// Local planes do not need it. Relay readiness is explicit for process control.
func (p *Plane) BeginBootstrap(names []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bootstrap, p.relayReady = true, false
	p.fixedWorkers = make(map[string]bool, len(names))
	for _, name := range names {
		p.fixedWorkers[name] = true
		p.pendingWorkers[name] = true
	}
	p.loadVersion++
}

// SetRelayReady gates creates on a successful relay allowlist sync.
func (p *Plane) SetRelayReady(ready bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.relayReady = ready
}

// AdmissionReady reports whether ordinary placement can dispatch at this observation.
func (p *Plane) AdmissionReady() bool {
	return p.admissionReady(context.Background())
}

func (p *Plane) admissionReady(ctx context.Context) bool {
	if !p.dispatchOpen(ctx) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.readyLocked()
}

func (p *Plane) dispatchOpen(ctx context.Context) bool {
	if p.config.IdleQuietInterval == 0 && !p.inheritedIdle.Load() {
		return true
	}
	reader, ok := p.store.(sessionstore.RetirementReadiness)
	if !ok {
		return false
	}
	fenced, err := reader.DispatchFenced(ctx)
	return err == nil && !fenced
}

func (p *Plane) readyLocked() bool {
	if !p.mutationReady() {
		return false
	}
	if len(p.relaySet) == 0 && p.bootstrap && !p.relayReady {
		return false
	}
	for _, w := range p.workers {
		if w.observation.knowledge().eligible && p.hostPlacementLocked(w) && p.workerRelayReadyLocked(w) {
			return true
		}
	}
	return false
}

// Health is the control observation safe to publish without authentication.
type Health struct {
	State string `json:"state"`
}

const (
	Serving                = "serving"
	RelayRedundancyMissing = "relay_redundancy_missing"
	ControlUnavailable     = "control_unavailable"
)

// Health probes never reserve a wake. A deployment using idle also needs
// the primary's current dispatch fence before it can report serving.
func (p *Plane) health(ctx context.Context) Health {
	if !p.dispatchOpen(ctx) {
		return Health{State: ControlUnavailable}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.readyLocked() {
		return Health{State: ControlUnavailable}
	}
	if len(p.relaySet) > 1 {
		for _, w := range p.workers {
			if !w.observation.knowledge().eligible || !p.hostPlacementLocked(w) {
				continue
			}
			paths := 0
			for id, binding := range p.relaySet {
				if !binding.draining && p.relayPairLocked(w, id) {
					paths++
					if paths == 2 {
						break
					}
				}
			}
			// A worker with no path cannot receive a new call. A placeable
			// worker with just one path cannot switch that call's relay.
			if paths == 1 {
				return Health{State: RelayRedundancyMissing}
			}
		}
	}
	return Health{State: Serving}
}

type workerLoad struct {
	leases    int
	published []string
}

func (p *Plane) readWorkerLoad(ctx context.Context, w *registration, existingID string) (workerLoad, error) {
	leases, err := p.store.ListByWorker(ctx, p.ownerID(w))
	if err != nil {
		return workerLoad{}, err
	}
	load := workerLoad{leases: len(leases)}
	p.mu.Lock()
	if len(w.createKeys) == 0 && existingID == "" {
		p.mu.Unlock()
		return load, nil
	}
	// Only copy outstanding keys. Scan the possibly much larger lease list
	// outside the registry lock.
	pending := maps.Clone(w.createKeys)
	p.mu.Unlock()
	for _, lease := range leases {
		if lease.SessionID == existingID {
			load.leases--
			continue
		}
		if pending[lease.CreateReservation] {
			load.published = append(load.published, lease.CreateReservation)
			delete(pending, lease.CreateReservation)
		}
	}
	return load, nil
}

// The reservation still protects drain and recovery until the reply settles.
// For capacity it covers only work absent from this particular lease listing.
func (l workerLoad) incoming(w *registration) int {
	incoming := w.reserved
	for _, key := range l.published {
		if w.createKeys[key] {
			incoming--
		}
	}
	return incoming
}

// SamplePool reads leases without holding mu and publishes the whole sample
// under one lock only if registry/reservation changes did not race the reads.
// Failure never replaces a previous demand with zero. The bounded retry leaves
// a stale sample under sustained churn instead of inventing a current sample.
func (p *Plane) SamplePool(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			p.mu.Lock()
			p.poolFailed = true
			p.mu.Unlock()
		}
	}()
	for range 8 {
		p.mu.Lock()
		version := p.loadVersion
		workers := make([]*registration, 0, len(p.workers))
		for _, w := range p.workers {
			workers = append(workers, w)
		}
		p.mu.Unlock()
		sampledAt := time.Now()
		loads := make(map[*registration]workerLoad, len(workers))
		for _, w := range workers {
			load, listErr := p.readWorkerLoad(ctx, w, "")
			if listErr != nil {
				return listErr
			}
			loads[w] = load
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		p.mu.Lock()
		if version != p.loadVersion {
			p.mu.Unlock()
			continue
		}
		demand := 0
		sample := PoolSample{Cap: p.config.WorkerCallCap, Pending: len(p.pendingWorkers), SampledAt: sampledAt, NeverAnswered: len(p.pendingWorkers)}
		for _, w := range workers {
			incoming := loads[w].incoming(w)
			demand += loads[w].leases + incoming
			sample.Reservations += incoming
			if sample.Cap > 0 {
				sample.OverCapCalls += max(0, loads[w].leases-sample.Cap)
			}
			knowledge := w.observation.knowledge()
			if knowledge.eligible && !p.workerRelayReadyLocked(w) {
				knowledge.poolClass = workerPoolPending
			}
			switch knowledge.poolClass {
			case workerPoolPending:
				sample.Pending++
			case workerPoolUnreachable:
				sample.Unreachable++
			case workerPoolDraining:
				sample.Draining++
			default:
				sample.Ready++
			}
		}
		if len(p.pendingWorkers) == 0 {
			sample.Demand = &demand
		}
		p.pool, p.poolFailed = &sample, false
		p.mu.Unlock()
		return nil
	}
	return sessionstore.ErrTransient
}

func (p *Plane) poolLocked(now time.Time) PoolSample {
	if p.pool == nil {
		return PoolSample{Cap: p.config.WorkerCallCap, NeverAnswered: len(p.pendingWorkers), Refusals: maps.Clone(p.refusals), Stale: true}
	}
	sample := *p.pool
	sample.Refusals = maps.Clone(p.refusals)
	sample.AgeSeconds = max(0, now.Sub(sample.SampledAt).Seconds())
	sample.Stale = sample.Demand == nil || p.poolFailed || now.Before(sample.SampledAt) || now.Sub(sample.SampledAt) > p.config.PoolSampleMaxAge
	return sample
}

// PoolSnapshot returns the cached observation without touching the store. It
// remains available in HTTP error responses when ownership reads also fail.
func (p *Plane) PoolSnapshot() PoolSample {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.poolLocked(time.Now())
}
