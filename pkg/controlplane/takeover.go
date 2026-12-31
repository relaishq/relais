package controlplane

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Config bounds crash detection and recovery. Zero values select defaults.
// The application drives Run with its lifetime context; registration connects
// in-process heartbeats (100 ms by default). Death after 400 ms excludes the
// worker from placement. Recovery takes leases without waiting for expiry,
// gates caller media when the relay cache is enabled, and resumes snapshots.
//
// Transient errors preserve retry state, including already transferred leases.
// Terminal missing-state/exhausted-target outcomes release with a fresh bounded
// context. Status retains 256 recent events plus lifetime per-call counts.
// Returning liveness does not grant eligibility. Recovery either confirms an
// unfenced live source or settles and requires the existing drop/rejoin ACK.
// Preservation is one decision for the whole worker death cycle (ADR 0013).
type Config struct {
	CarrierCredentials  CarrierCredentials
	CarrierWorker       string // fixed dial-out name, or the function name prefix with a launcher
	CarrierMaxCalls     int    // function workers at once with a launcher (zero selects sessionstore.MaxWakeReservations)
	CarrierReleaseGrace time.Duration
	CarrierPreSwitch    time.Duration
	CarrierOuter        time.Duration
	CarrierMaxLifetime  time.Duration
	// UsageWindow is the fixed UTC reporting interval in the managed store profile.
	UsageWindow time.Duration
	// IdleQuietInterval enables idle proposals and empty worker retirement on a managed store profile.
	IdleQuietInterval time.Duration
	// IdleClockMargin is subtracted from control authority before the idle
	// commit, for a store clock that steps back on failover. Zero selects
	// DefaultIdleClockMargin; operators can only raise it.
	IdleClockMargin time.Duration
	// Generation is the desired generation this control was started for:
	// the activation unit instance. Only an idle commit replaces a desired
	// generation, so a control that finds another one exits (ErrIdleCommitted)
	// and leaves it to that generation's own control. relais-control requires
	// it with IdleQuietInterval; empty skips the check (in-process tests).
	Generation string
	// WorkerCallCap limits calls plus incoming reservations; zero is unlimited.
	WorkerCallCap int
	// PoolSampleMaxAge marks cached telemetry stale (default five seconds).
	PoolSampleMaxAge time.Duration
	// StoreOutageBudget must match the workers (zero selects 30 seconds).
	StoreOutageBudget time.Duration
	// LeaseTTL overrides transfer lifetime, including outage headroom.
	LeaseTTL time.Duration
	// CheckpointEnvelope must match the workers' source-rate contract.
	CheckpointEnvelope mediaworker.CheckpointEnvelope
	// StoreRequirements is the store check made at startup, for Status.
	StoreRequirements *sessionstore.Requirements
	// Failures receives failure classes and timings; nil reports nothing.
	Failures *failurereport.Reporter
	// FrameCache is shared with the workers, for hangup/lost-call cleanup.
	FrameCache          framecache.Store
	DeadAfter           time.Duration // 400 ms without a heartbeat
	RetirementGrace     time.Duration // time since last contact before removing a recovered dynamic worker
	CheckInterval       time.Duration // 50 ms: detection adds at most one tick
	TakeoverParallelism int           // 16; never one goroutine per unbounded call set
	SequenceMargin      uint16        // 8192, below RTP's half sequence space
	SRTCPIndexMargin    uint32        // 128
}

func (c Config) defaults() Config {
	if c.CarrierPreSwitch <= 0 {
		c.CarrierPreSwitch = 3 * time.Second
	}
	if c.CarrierOuter <= 0 {
		c.CarrierOuter = 5 * time.Second
	}
	if c.CarrierMaxLifetime <= 0 {
		c.CarrierMaxLifetime = 15 * time.Minute
	}
	if c.CarrierReleaseGrace <= 0 {
		c.CarrierReleaseGrace = 500 * time.Millisecond
	}
	c.CheckpointEnvelope = c.CheckpointEnvelope.Defaults()
	if c.PoolSampleMaxAge <= 0 {
		c.PoolSampleMaxAge = 5 * time.Second
	}
	if c.LeaseTTL <= 0 {
		c.LeaseTTL = sessionstore.WorkerLeaseTTL(c.StoreOutageBudget)
	}
	if c.DeadAfter <= 0 {
		c.DeadAfter = 400 * time.Millisecond
	}
	if c.RetirementGrace <= 0 {
		// Allow twice a one-minute partition or worker reboot for the same
		// worker to reclaim its name. Call takeover still starts at DeadAfter.
		c.RetirementGrace = 2 * time.Minute
	}
	if c.CheckInterval <= 0 {
		c.CheckInterval = 50 * time.Millisecond
	}
	if c.TakeoverParallelism <= 0 {
		c.TakeoverParallelism = 16
	}
	if c.SequenceMargin == 0 {
		c.SequenceMargin = defaultSequenceMargin
	}
	if c.SRTCPIndexMargin == 0 {
		c.SRTCPIndexMargin = defaultSRTCPIndexMargin
	}
	return c
}

// Heartbeat records liveness. A declared-dead worker cannot rejoin until its
// old leases have been handled or an unfenced live source has been confirmed.
// Ordinary rejoin still asks the worker to fence/drop its old sessions first.
// A remote heartbeat implementation must honor ErrRejoinRequired too.
// A heartbeat does not clear an operator's draining flag.
func (p *Plane) Heartbeat(addr netip.AddrPort) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.owner(addr)
	if w == nil || w.retiring {
		return errors.New("controlplane: unknown worker heartbeat")
	}
	before := w.observation.knowledge()
	returned := w.observation.deathReturned
	_, changed, err := w.observation.heartbeat(workerHeartbeat{}, time.Time{})
	if changed {
		p.loadVersion++
	}
	if before.eligible != w.observation.knowledge().eligible || !returned && w.observation.deathReturned {
		p.observationChangedLocked()
	}
	return err
}

// Run detects failed workers until ctx ends, and waits for its bounded
// recovery jobs before returning. Register connects real workers' heartbeats;
// remote implementations can call Heartbeat through their own transport.
func (p *Plane) Run(ctx context.Context) error {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return errors.New("controlplane: detector already running")
	}
	p.running = true
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.running = false; p.mu.Unlock() }()
	stopInventory := p.startKeyInventory(ctx)
	defer stopInventory()
	ticker := time.NewTicker(p.config.CheckInterval)
	defer ticker.Stop()
	var wg sync.WaitGroup
	if p.restart == nil {
		wg.Go(func() { p.runRelayLoss(ctx) })
	}
	var reconciling bool
	var nextReconcile time.Time
	var reconcileMu sync.Mutex
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if !p.controlAuthority() || p.restart != nil && p.restart.stopping.Load() {
				continue
			}
			now := time.Now()
			reconcileMu.Lock()
			if !reconciling && !now.Before(nextReconcile) {
				reconciling = true
				nextReconcile = now.Add(min(p.ttl/2, 1500*time.Millisecond))
				wg.Go(func() {
					p.reconcileOwnership(ctx)
					p.retireDynamicWorkers(ctx)
					p.returnStoppedWorkers(ctx)
					_ = p.SamplePool(ctx)
					reconcileMu.Lock()
					reconciling = false
					reconcileMu.Unlock()
				})
			}
			reconcileMu.Unlock()
			p.mu.Lock()
			dead := []*registration{}
			planned := []*registration{}
			for _, w := range p.workers {
				detection := w.observation.detect(now, p.config.DeadAfter)
				if detection.recover {
					if detection.newDeath {
						p.metrics.detections.Add(1)
						p.config.Failures.Report(failurereport.WorkerDeclaredDead)
						w.observation.deathTransferIssued = w.transfers > 0
						p.observationChangedLocked()
					}
					dead = append(dead, w)
				} else if w.observation.knowledge().retryPlanned && !w.retryingMoves && p.recovery.hasWorkLocked(w, recoveryAll) {
					w.retryingMoves = true
					planned = append(planned, w)
				}
			}
			p.mu.Unlock()
			for _, w := range planned {
				wg.Go(func() {
					p.retryPlannedMoves(ctx, w, now)
					p.mu.Lock()
					w.retryingMoves = false
					p.mu.Unlock()
				})
			}
			for _, w := range dead {
				p.mu.Lock()
				cycle := w.observation.deathCycle
				p.mu.Unlock()
				wg.Go(func() {
					recovered := p.recoverWorker(ctx, w, now, cycle)
					p.mu.Lock()
					if w.observation.deathCycle == cycle {
						w.observation.recoveryFinished(recovered)
					}
					p.mu.Unlock()
				})
			}
		}
	}
}

func (p *Plane) recoverWorker(ctx context.Context, w *registration, detected time.Time, cycles ...uint64) bool {
	p.mu.Lock()
	cycle := w.observation.deathCycle
	if len(cycles) > 0 && cycles[0] != cycle {
		p.mu.Unlock()
		return false
	}
	p.mu.Unlock()
	unknown := p.unknownCreateReservations(w)
	p.mu.Lock()
	incoming := w.reserved > unknown
	p.mu.Unlock()
	// An already selected create/resume may still publish a lease or call.
	// Keep the registration dead and retry after its reservation settles.
	if incoming {
		return false
	}
	leases, err := p.store.ListByWorker(ctx, p.ownerID(w))
	if err != nil {
		return false
	}
	// Include leases already transferred to a target that never adopted.
	p.mu.Lock()
	seen := make(map[string]bool, len(leases))
	for _, lease := range leases {
		seen[lease.SessionID] = true
	}
	for _, pending := range p.recovery.workLocked(w, recoveryAll) {
		if !seen[pending.SessionID] {
			leases = append(leases, pending)
		}
	}
	p.mu.Unlock()
	jobs := make(chan sessionstore.Lease)
	var wg sync.WaitGroup
	for range min(len(leases), p.config.TakeoverParallelism) {
		wg.Go(func() {
			for lease := range jobs {
				p.recovery.recover(ctx, w, lease, detected, cycle)
			}
		})
	}
	for _, lease := range leases {
		jobs <- lease
	}
	close(jobs)
	wg.Wait()
	p.mu.Lock()
	preserved := w.observation.deathPreserved
	p.mu.Unlock()
	if preserved {
		p.recovery.finishPreservedIntents(ctx, w)
		return true
	}
	remaining, err := p.store.ListByWorker(ctx, p.ownerID(w))
	unknown = p.unknownCreateReservations(w)
	p.mu.Lock()
	noIncoming := w.reserved <= unknown && !p.recovery.hasWorkLocked(w, recoveryAll)
	p.mu.Unlock()
	return err == nil && len(remaining) == 0 && noIncoming
}

// ErrMoveBudgetExhausted marks terminal recovery loss after bounded worker
// memory pressure retries. It is neither an agent fault nor incompatibility.
var ErrMoveBudgetExhausted = errors.New("controlplane: move budget exhausted")

// Margins cover 100 ms between snapshots + 400 ms without heartbeat + a
// 50 ms detector tick. At 10,000 RTP packets/s, 5500 indexes could be used;
// 8192 adds 49% headroom (another 269 ms for scheduling/routing). At 100
// feedback packets/s, 128 SRTCP indexes exceed twice the baseline budget.
// Reserve another 10,000 indexes for the caller's own outage packets (2 s
// at 5,000 packets/s per track). The snapshot's retained advance reduces the
// retry budget: fresh state admits two default margins, not three. Higher
// configured margins or already silent tracks allow fewer attempts.
// CheckpointEnvelope enforces longer store stalls with scaled margins or loss.
const (
	recentTakeoverLimit     = 256
	takeoverBudget          = 1500 * time.Millisecond // leaves detection headroom below 2 s
	maxResumeAttempts       = 3                       // also limited by the snapshot's remaining sequence budget
	defaultSequenceMargin   = 8192
	defaultSRTCPIndexMargin = 128
)

// recordTakeover and recentTakeovers run under p.mu. The ring bounds both
// retained event memory and the work of every /status response.
func (p *Plane) recordTakeover(res MoveResult) {
	p.events[p.eventNext] = res
	p.eventNext = (p.eventNext + 1) % recentTakeoverLimit
	p.eventCount = min(p.eventCount+1, recentTakeoverLimit)
}

func (p *Plane) recentTakeovers() []MoveResult {
	out := make([]MoveResult, 0, p.eventCount)
	start := (p.eventNext - p.eventCount + recentTakeoverLimit) % recentTakeoverLimit
	for i := range p.eventCount {
		out = append(out, p.events[(start+i)%recentTakeoverLimit])
	}
	return out
}

func (p *Plane) lose(c *call, lease sessionstore.Lease, planned bool, routed ...sessionstore.Lease) {
	c.lossLease = lease
	c.cleanupLeases = nil
	for _, old := range routed {
		if old.Epoch != 0 && !sameTenure(old, lease) {
			c.cleanupLeases = append(c.cleanupLeases, old)
		}
	}
	// Also preserve unconditional local cleanup for legacy/fake relays, after
	// verifying there is no successor. Built-in relays always compare tenures.
	c.cleanupLegacy, c.cleanupPlanned = true, planned
	p.mu.Lock()
	c.cleanupPending = true
	p.mu.Unlock()
}

// Replace swaps a dead, fully recovered registration for a fresh worker.
// The replacement starts empty; old addresses must be removed from the relay
// registry by the application after every old lease has been handled.
func (p *Plane) Replace(name string, addr netip.AddrPort, worker Worker) error {
	if p.producerCoverage != nil {
		if err := checkWorkerProducer(context.Background(), name, worker); err != nil {
			return err
		}
	}
	return p.replaceWorker(name, addr, worker)
}

func (p *Plane) replaceWorker(name string, addr netip.AddrPort, worker Worker) error {
	if worker == nil || !addr.IsValid() && !p.workerUsesLink(name, worker) {
		return errors.New("controlplane: invalid replacement")
	}
	p.relayPlacement.RLock()
	defer p.relayPlacement.RUnlock()
	p.mu.Lock()
	old := p.workers[name]
	p.mu.Unlock()
	if old == nil {
		return errors.New("controlplane: replacement requires a recovered dead worker")
	}
	old.instanceMu.Lock()
	defer old.instanceMu.Unlock()
	p.mu.Lock()
	if p.workers[name] != old || old.retiring || !old.observation.canReplaceInstance(old.reserved) {
		p.mu.Unlock()
		return errors.New("controlplane: replacement requires a recovered dead worker")
	}
	for otherName, w := range p.workers {
		if addr.IsValid() && otherName != name && w.addr == addr {
			p.mu.Unlock()
			return errors.New("controlplane: duplicate worker address")
		}
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	leases, err := p.store.ListByWorker(ctx, p.ownerID(old))
	if err != nil || len(leases) != 0 {
		return errors.New("controlplane: replacement still has leases")
	}
	var instance, agent string
	if !p.workerUsesLink(name, worker) {
		// A dial-out worker has no command stream before its hello ends.
		if err := p.configureWorkerRelays(ctx, worker); err != nil {
			return err
		}
		instance, agent, err = staticWorkerInstance(name, worker)
		if err != nil {
			return err
		}
	}
	if !p.workerUsesLink(name, worker) {
		old.legMu.Lock()
		defer old.legMu.Unlock()
		if err := p.removeOwnerRoutes(ctx, p.ownerID(old), old.addr, false); err != nil {
			return err
		}
	}
	if err := p.saveRegistration(ctx, name, addr, worker, instance, agent); err != nil {
		return err
	}

	p.mu.Lock()
	idleReplacement := old.observation.idle != nil
	p.mu.Unlock()
	if !idleReplacement {
		if err := p.controlRecord(ctx, "drain:"+name, nil); err != nil {
			return err
		}
	}
	p.mu.Lock()
	if p.workers[name] != old || !old.observation.canReplaceInstance(old.reserved) {
		p.mu.Unlock()
		return errors.New("controlplane: replacement raced with rejoin or recovery")
	}
	for otherName, w := range p.workers {
		if addr.IsValid() && otherName != name && w.addr == addr {
			p.mu.Unlock()
			return errors.New("controlplane: duplicate worker address")
		}
	}
	observation := newWorkerObservation(time.Now(), false)
	observation.idle = old.observation.idle
	observation.linkDown = p.workerUsesLink(name, worker)
	if idleReplacement {
		observation.deathCycle = old.observation.deathCycle
		observation.draining = old.operatorDraining
	}
	p.workers[name] = &registration{name: name, addr: addr, worker: worker, instance: instance, agent: agent, observation: observation, operatorDraining: idleReplacement && old.operatorDraining}
	p.loadVersion++
	p.mu.Unlock()
	if w, ok := worker.(interface{ StartHeartbeats(mediaworker.Heartbeats) }); ok {
		w.StartHeartbeats(p)
	}
	return nil
}

func (p *Plane) retryPlannedMoves(ctx context.Context, w *registration, now time.Time) {
	p.mu.Lock()
	leases := p.recovery.workLocked(w, recoveryPlanned)
	p.mu.Unlock()
	jobs := make(chan sessionstore.Lease)
	var wg sync.WaitGroup
	for range min(len(leases), p.config.TakeoverParallelism) {
		wg.Go(func() {
			for lease := range jobs {
				p.recovery.recover(ctx, w, lease, now)
			}
		})
	}
	for _, lease := range leases {
		jobs <- lease
	}
	close(jobs)
	wg.Wait()
}

// deleteFrames applies only to a terminal call, never to the old worker's
// lost lease: the successor still needs that same shared cache.
func (p *Plane) deleteFrames(id string) {
	if p.config.FrameCache == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.config.FrameCache.DeleteSession(ctx, id)
}

// resetRecoveredDrain leaves the registration and its death/rejoin cycle
// intact. Never use Replace for recycling a remote process at the same address.
func (p *Plane) resetRecoveredDrain(name string) error {
	p.mu.Lock()
	old := p.workers[name]
	if old == nil || !old.observation.canReplace(old.reserved) {
		p.mu.Unlock()
		return errors.New("controlplane: drain reset requires a recovered dead worker")
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	leases, err := p.store.ListByWorker(ctx, p.ownerID(old))
	if err != nil || len(leases) != 0 {
		return errors.New("controlplane: drain reset still has leases")
	}
	if err := p.controlRecord(ctx, "drain:"+name, nil); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workers[name] != old || !old.observation.canReplace(old.reserved) {
		return errors.New("controlplane: drain reset raced with rejoin or recovery")
	}
	old.observation.resetDrain()
	old.operatorDraining = false
	old.observation.draining = old.rebindTarget.IsValid()
	return nil
}

// settledLocked reports that no assignment, move or recovery still holds w. A
// planned move that rolls back can give a lease to the process that it left.
func (p *Plane) settledLocked(w *registration) bool {
	return w.reserved == 0 && w.transfers == 0 && w.outgoingMoves == 0 && w.rollbackSlots == 0 && !w.retryingMoves &&
		len(w.preservedIntents) == 0 && !p.recovery.hasWorkLocked(w, recoveryAll)
}

// stopEndedLocked reports that another process of the worker has joined since
// the one that marked it for its own shutdown. A join waits for the recovery of
// its predecessor. An operator's mark never ends here.
func (p *Plane) stopEndedLocked(w *registration) bool {
	stopping := w.observation.stopping
	return stopping != "" && stopping != w.processInstanceLocked() && !w.operatorDraining && p.settledLocked(w)
}

// returnStoppedWorkers gives calls again to a worker that stopped and came
// back, without an operator, when nothing of its old process is left.
func (p *Plane) returnStoppedWorkers(ctx context.Context) {
	if !p.mutationReady() {
		return
	}
	var wg sync.WaitGroup
	p.mu.Lock()
	for _, w := range p.workers {
		if p.stopEndedLocked(w) {
			stopped := sessionstore.OwnerID{Name: w.name, Instance: w.observation.stopping}
			wg.Go(func() { p.returnStoppedWorker(ctx, w, stopped) })
		}
	}
	p.mu.Unlock()
	wg.Wait()
}

func (p *Plane) returnStoppedWorker(ctx context.Context, w *registration, stopped sessionstore.OwnerID) {
	// Nothing held w a moment ago, so no new lease of the stopped process can
	// follow an empty list.
	listCtx, cancel := context.WithTimeout(ctx, rebuildStatusTimeout)
	leases, err := p.store.ListByWorker(listCtx, stopped)
	cancel()
	if err != nil || len(leases) != 0 {
		return
	}
	// A process can stop before it has joined. Its mark then names the
	// predecessor, so ask the current process whether it is stopping too.
	statusCtx, cancel := context.WithTimeout(ctx, discoveryStatusTimeout)
	status, err := w.recoveryInventory(statusCtx)
	cancel()
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workers[w.name] != w || !p.stopEndedLocked(w) || w.observation.stopping != stopped.Instance || status.Instance != w.processInstanceLocked() {
		return
	}
	if status.Draining {
		w.observation.markStopping(status.Instance)
		return
	}
	w.observation.resetDrain()
	p.loadVersion++
	p.observationChangedLocked()
}
