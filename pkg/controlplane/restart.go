package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/internal/privateapi"
	agentv2 "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// ErrNotReady distinguishes process readiness from a worker agent's startup
// refusal. The wire retains the existing control_not_ready code and decodes as
// agentv2.ErrControlNotReady for compatibility with current clients.
var ErrNotReady error = &controlReadinessError{}

type controlReadinessError struct{}

func (*controlReadinessError) Error() string { return "controlplane: not ready for mutations" }
func (*controlReadinessError) Unwrap() error { return agentv2.ErrControlNotReady }

const ControlLeaseTTL = time.Second

// RetirementLeaseTTL bounds control authority only while a fenced, zero-work
// idle commit is attempted (ADR 0017, amendment 2026-12-15). With the clock
// margin, about four seconds remain for the commit. Ordinary operation keeps
// ControlLeaseTTL, so live-call recovery is unchanged.
const RetirementLeaseTTL = 5 * time.Second

// DefaultIdleClockMargin covers a store clock step back on failover.
const DefaultIdleClockMargin = time.Second

const controlRenewInterval = 250 * time.Millisecond
const controlRequestTimeout = 750 * time.Millisecond
const rebuildStatusTimeout = 250 * time.Millisecond

// FixedWorker names an operator-configured private HTTP endpoint. Saved relay
// addresses let a restart recover calls even when that worker is unreachable.
type FixedWorker struct {
	StoreProfile    bool            `json:"store_profile,omitempty"`
	Dynamic         bool            `json:"dynamic,omitempty"`
	RebindTarget    *netip.AddrPort `json:"rebind_target,omitempty"`
	Instance        string          `json:"instance,omitempty"`
	Sequence        uint64          `json:"sequence,omitempty"`
	DeathCycle      uint64          `json:"death_cycle,omitempty"`
	PreviousAddress *netip.AddrPort `json:"previous_address,omitempty"`
	Name            string          `json:"name"`
	URL             string          `json:"url"`
	Address         netip.AddrPort  `json:"address"`
}
type createIntent struct {
	Carrier     bool                          `json:"carrier,omitempty"`
	OfferDigest string                        `json:"offer_digest,omitempty"`
	Public      *publicCreateState            `json:"public,omitempty"`
	Wake        *sessionstore.WakeReservation `json:"wake,omitempty"`
	Instance    string                        `json:"instance,omitempty"`
	Binding     string                        `json:"binding,omitempty"`
	Address     netip.AddrPort                `json:"address,omitzero"`
	Slot        string                        `json:"slot,omitempty"`
	Retain      bool                          `json:"retain,omitempty"`
	Disposition string                        `json:"disposition,omitempty"`
	Worker      string                        `json:"worker"`
	Started     time.Time                     `json:"started"`
	admitted    sessionstore.Lease            // exact receipt retained for a local settlement retry
}

var errCreateStatus = errors.New("controlplane: create worker status unavailable")

// RestartOutcome is a typed result for an operation whose HTTP caller was lost.
// A live result does not claim uninterrupted media or replay a worker effect.
type RestartOutcome struct {
	Operation string `json:"operation"`
	ID        string `json:"id"`
	Outcome   string `json:"outcome"`
	Code      string `json:"code,omitempty"`
}
type RebuildStatus struct {
	PendingReservations   int              `json:"pending_reservations"`
	UnmatchedReservations int              `json:"unmatched_reservations"`
	SettledReservations   uint64           `json:"settled_reservations"`
	UnmatchedLiveMembers  int              `json:"unmatched_live_members"`
	PendingCleanups       int              `json:"pending_cleanups"`
	StuckCleanups         int              `json:"stuck_cleanups"`
	CleanupError          string           `json:"cleanup_error,omitempty"`
	Phase                 string           `json:"phase"`
	Started               time.Time        `json:"started"`
	ReadyAt               time.Time        `json:"ready_at,omitempty"`
	Duration              time.Duration    `json:"duration"`
	LeaseWait             time.Duration    `json:"lease_wait"`
	Error                 string           `json:"error,omitempty"`
	Outcomes              []RestartOutcome `json:"outcomes"`
}
type controlGuard struct {
	lease    sessionstore.ControlLease
	deadline time.Time     // local monotonic time; never compare clocks across hosts
	ttl      time.Duration // lease lifetime requested by the acknowledged renewal
}
type restartState struct {
	cleanupJournal sessionstore.CleanupJournal
	store          sessionstore.ControlStore
	guard          atomic.Pointer[controlGuard]
	ready          atomic.Bool
	mu             sync.Mutex
	status         RebuildStatus
	registrationMu sync.Mutex
	healthy        atomic.Bool
	renewalFailed  atomic.Bool
	stopping       atomic.Bool
	// storeLease mirrors the store outage that control reports as
	// control_store_unavailable: 0 before the first lease reply, then
	// storeLeaseAcknowledged or storeLeaseUnavailable.
	storeLease atomic.Int32
	// retiring refuses mutations and renews under RetirementLeaseTTL while
	// RunManaged attempts the idle commit. It never claims a new tenure.
	retiring atomic.Bool
	// committed marks this tenure released by its idle commit. A renewal
	// reply still in flight never restores its guard.
	committed atomic.Bool
	retire    chan idleRetirement
	authority chan struct{}
	logs      map[string]time.Time
	busyKeys  map[string]bool
	// superseded is nonzero from the moment when another control is known to
	// have held the lease until a rebuild dropped our earlier decisions.
	superseded atomic.Uint64
	creates    map[string]*pendingCreate
	// unlinkedSince records when this tenure first saw a saved dynamic
	// worker with no registration. Guarded by mu.
	unlinkedSince map[string]time.Time
	cleanups      map[string]*call // guarded by the plane registry lock, independent of live calls
}

func randomToken() string {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(token[:])
}

// EnableRestart must precede serving HTTP or calling RunManaged. In-process
// harnesses can retain the existing unmanaged Plane lifecycle.
func (p *Plane) EnableRestart() error {
	store, ok := p.store.(sessionstore.ControlStore)
	if !ok {
		return errors.New("controlplane: restart requires a durable control store")
	}
	cleanupJournal, _ := store.(sessionstore.CleanupJournal)
	p.restart = &restartState{store: store, cleanupJournal: cleanupJournal, cleanups: make(map[string]*call), authority: make(chan struct{}, 1), retire: make(chan idleRetirement, 1), status: RebuildStatus{Phase: "waiting_lease", Started: time.Now(), Outcomes: []RestartOutcome{}}}
	return nil
}
func (p *Plane) controlAuthority() bool {
	if p.restart == nil {
		return true
	}
	guard := p.restart.guard.Load()
	return guard != nil && time.Now().Before(guard.deadline)
}
func (p *Plane) mutationReady() bool {
	return p.restart == nil || !p.restart.stopping.Load() && !p.restart.retiring.Load() && p.restart.ready.Load() && p.controlMutationAuthority() && p.controlAuthority()
}

// A failed renewal does not revoke an acknowledged lease. Refuse new work
// near its deadline, while detection remains fenced by the actual deadline.
func (p *Plane) controlMutationAuthority() bool {
	if !p.restart.healthy.Load() {
		return false
	}
	guard := p.restart.guard.Load()
	return guard != nil && (!p.restart.renewalFailed.Load() || time.Now().Before(guard.deadline.Add(-controlRenewInterval)))
}
func (p *Plane) requireMutationReady() error {
	if !p.mutationReady() {
		return ErrNotReady
	}
	return nil
}

// leaseHeldElsewhere marks a tenure of another control that is still live.
const leaseHeldElsewhere = ^uint64(0)

// claimed compares a new tenure with this process's last one. Every claim of a
// free lease raises the epoch by one, so a larger step means that another
// control held it. A claim of our own looks the same if its reply was lost and
// its lease ended before the next claim; that only costs the slower path.
func (s *restartState) claimed(last, epoch uint64) {
	switch {
	case last == 0:
		s.superseded.Store(0) // nothing was decided yet
	case epoch != last+1:
		s.superseded.Store(epoch)
	}
}

// mustNotAskRejoin runs under the registry lock. An acknowledged rejoin makes a
// worker drop its sessions, and another control can have placed them.
func (p *Plane) mustNotAskRejoin(w *registration) bool {
	return p.restart != nil && p.restart.superseded.Load() != 0 && w.observation.dead && w.observation.recovered
}

// controlEpoch names the tenure under which a decision starts.
func (p *Plane) controlEpoch() uint64 {
	if p.restart == nil {
		return 0
	}
	if guard := p.restart.guard.Load(); guard != nil {
		return guard.lease.Epoch
	}
	return 0
}
func (p *Plane) controlLease() (sessionstore.ControlLease, error) {
	guard := p.restart.guard.Load()
	if guard == nil || !time.Now().Before(guard.deadline) {
		return sessionstore.ControlLease{}, ErrNotReady
	}
	return guard.lease, nil
}
func (p *Plane) RebuildStatus() *RebuildStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rebuildStatusLocked()
}

func (p *Plane) rebuildStatusLocked() *RebuildStatus {
	if p.restart == nil {
		return nil
	}
	p.restart.mu.Lock()
	status := p.restart.status
	for _, create := range p.restart.creates {
		status.PendingReservations++
		if create.unmatched {
			status.UnmatchedReservations++
		}
	}
	status.Outcomes = append([]RestartOutcome{}, status.Outcomes...)
	p.restart.mu.Unlock()
	count := func(c *call) {
		if !c.cleanupPending || c.observedCleanup == nil {
			return
		}
		status.PendingCleanups++
		if c.cleanupError != "" {
			status.StuckCleanups++
			if status.CleanupError == "" || c.cleanupError < status.CleanupError {
				status.CleanupError = c.cleanupError
			}
		}
	}
	for _, c := range p.restart.cleanups {
		count(c)
	}
	for _, c := range p.calls {
		count(c)
	}
	if status.ReadyAt.IsZero() {
		status.Duration = time.Since(status.Started)
	}
	return &status
}
func (p *Plane) rebuildPhase(phase string, err error) {
	p.restart.mu.Lock()
	defer p.restart.mu.Unlock()
	p.restart.status.Phase = phase
	p.restart.status.Error = ""
	if err != nil {
		p.restart.status.Error = err.Error()
		p.restartLogLocked("phase:"+phase, "control not ready phase=%s cause=%v", phase, err)
	}
}

func (p *Plane) restartLog(key, format string, args ...any) {
	p.restart.mu.Lock()
	defer p.restart.mu.Unlock()
	p.restartLogLocked(key, format, args...)
}
func (p *Plane) restartLogLocked(key, format string, args ...any) {
	if p.restart.logs == nil {
		p.restart.logs = map[string]time.Time{}
	}
	if time.Since(p.restart.logs[key]) < time.Second {
		return
	}
	p.restart.logs[key] = time.Now()
	log.Printf(format, args...)
}
func (p *Plane) restartOutcome(kind, id, outcome, code string) {
	p.restart.mu.Lock()
	defer p.restart.mu.Unlock()
	p.restartOutcomeLocked(kind, id, outcome, code)
}
func (p *Plane) restartOutcomeLocked(kind, id, outcome, code string) {
	status := &p.restart.status
	if len(status.Outcomes) == recentTakeoverLimit {
		status.Outcomes = status.Outcomes[1:]
	}
	status.Outcomes = append(status.Outcomes, RestartOutcome{Operation: kind, ID: id, Outcome: outcome, Code: code})
}
func (p *Plane) controlRecord(ctx context.Context, key string, value any) error {
	if p.restart == nil {
		return nil
	}
	lease, err := p.controlLease()
	if err != nil {
		return err
	}
	return p.putControlRecord(ctx, lease, key, value)
}
func (p *Plane) putControlRecord(ctx context.Context, lease sessionstore.ControlLease, key string, value any) error {
	var err error
	var data []byte
	if value != nil {
		data, err = json.Marshal(value)
		if err != nil {
			return err
		}
	}
	return p.restart.store.PutControlRecord(ctx, lease, key, data)
}
func (p *Plane) saveRegistration(ctx context.Context, name string, addr netip.AddrPort, worker Worker, instances ...string) error {
	if p.restart == nil {
		return nil
	}
	remote, ok := worker.(*RemoteWorker)
	if !ok {
		return errors.New("controlplane: managed worker requires HTTP observation")
	}
	if p.workerUsesLink(name, worker) {
		saved, err := p.linkRecord(ctx, name)
		if err != nil {
			return err
		}
		saved.StoreProfile = p.producerCoverage != nil
		saved.Name, saved.URL, saved.Address = name, "dial-out", addr
		saved.Dynamic = p.dynamicWorkerName(name)
		return p.controlRecord(ctx, "worker:"+name, saved)
	}
	saved, err := p.linkRecord(ctx, name)
	if err != nil {
		return err
	}
	if saved.Address != addr {
		saved.Instance = ""
	}
	saved.StoreProfile = p.producerCoverage != nil
	saved.Name, saved.URL, saved.Address = name, remote.URL, addr
	if len(instances) != 0 && instances[0] != "" {
		saved.Instance = instances[0]
	}
	saved.Dynamic = p.dynamicWorkers && !p.fixedWorkers[name]
	return p.controlRecord(ctx, "worker:"+name, saved)
}

// AuthorityChanges wakes relay registration when a lease becomes usable.
func (p *Plane) AuthorityChanges() <-chan struct{} {
	if p.restart == nil {
		return nil
	}
	return p.restart.authority
}

// BeginShutdown pauses work while the lease keeper protects handlers that are
// still draining. The caller cancels RunManaged only after handlers stop.
func (p *Plane) BeginShutdown() {
	if p.restart != nil {
		p.restart.stopping.Store(true)
		p.restart.ready.Store(false)
		p.rebuildPhase("stopping", nil)
	}
	if p.links != nil {
		p.links.Close()
	}
}

// A tenure owns its pending requests so a definitive loss can cancel them
// before a fresh claim; shutdown also waits for all callbacks to finish.
type controlRequestTenure struct {
	context.Context
	cancel context.CancelFunc
}

func newControlRequestTenure(ctx context.Context) controlRequestTenure {
	next, cancel := context.WithCancel(ctx)
	return controlRequestTenure{next, cancel}
}

const (
	storeLeaseAcknowledged int32 = 1
	storeLeaseUnavailable  int32 = 2
)

// storeOutage orders lease request results by request start (seq), so a
// late reply can neither reopen nor close an outage that later requests
// already decided.
type storeOutage struct {
	down                     time.Time
	lastSuccess, lastFailure uint64
}

// failed records an outage-class failure and reports whether it opened one.
func (o *storeOutage) failed(seq uint64, started time.Time) bool {
	if seq < o.lastSuccess {
		return false
	}
	o.lastFailure = max(o.lastFailure, seq)
	if !o.down.IsZero() {
		return false
	}
	o.down = started
	return true
}

// succeeded reports the outage it closed, if this request started after
// every failure seen.
func (o *storeOutage) succeeded(seq uint64) (time.Duration, bool) {
	o.lastSuccess = max(o.lastSuccess, seq)
	if o.down.IsZero() || seq < o.lastFailure {
		return 0, false
	}
	outage := time.Since(o.down)
	o.down = time.Time{}
	return outage, true
}

// maintainControl keeps trying the same tenure through transient store errors.
// A definitive lost lease requires a fresh claim and a full rebuild.
func (p *Plane) maintainControl(ctx context.Context, fatal chan<- error) {
	// Replies can take more than half the TTL. Keep a bounded pipeline of
	// same-tenure renewals; waiting an interval after each reply would lapse
	// local authority even when every store command succeeds.
	type result struct {
		lease      sessionstore.ControlLease
		err        error
		started    time.Time
		ttl        time.Duration
		generation uint64
		claiming   bool
		seq        uint64
	}
	const maxPending = 4
	replies := make(chan result, maxPending)
	tenure := newControlRequestTenure(ctx)
	var wg sync.WaitGroup
	defer func() { tenure.cancel(); wg.Wait() }()
	timer := time.NewTimer(0)
	defer timer.Stop()
	holder := randomToken()
	var lease sessionstore.ControlLease
	var lastEpoch uint64
	var lastSuccess time.Time
	var outage storeOutage
	var generation, issued uint64
	pending := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			// A retiring controller never claims: after a commit its tenure is gone.
			if pending == maxPending || lease.Holder == "" && (pending != 0 || p.restart.retiring.Load()) {
				timer.Reset(25 * time.Millisecond)
				continue
			}
			started := time.Now()
			requestLease, requestGeneration := lease, generation
			claiming := lease.Holder == ""
			ttl := ControlLeaseTTL
			if p.restart.retiring.Load() {
				ttl = RetirementLeaseTTL
			}
			bounded, stop := context.WithTimeout(tenure, controlRequestTimeout)
			pending++
			issued++
			seq := issued
			wg.Go(func() {
				defer stop()
				var next sessionstore.ControlLease
				var err error
				if claiming {
					next, err = p.restart.store.ClaimControl(bounded, holder, ttl)
				} else {
					next, err = p.restart.store.RenewControl(bounded, requestLease, ttl)
				}
				// The channel holds every pending reply, including canceled generations.
				replies <- result{next, err, started, ttl, requestGeneration, claiming, seq}
			})
			if !claiming {
				timer.Reset(controlRenewInterval)
			}
		case reply := <-replies:
			pending--
			if ctx.Err() != nil {
				return
			}
			if reply.generation != generation {
				continue
			}
			if reply.err == nil {
				deadline := reply.started.Add(p.authorityTTL(reply.ttl))
				if !time.Now().Before(deadline) {
					// A callback may outlive cancellation. Claims have no
					// periodic timer while pending, so explicitly retry.
					if reply.claiming {
						timer.Reset(0)
					}
					continue
				}
				if reply.started.Before(lastSuccess) {
					continue
				}
				lastSuccess = reply.started
				lease = reply.lease
				if reply.claiming {
					p.restart.claimed(lastEpoch, lease.Epoch)
				}
				lastEpoch = lease.Epoch
				if down, closed := outage.succeeded(reply.seq); closed {
					p.config.Failures.ReportTimed(failurereport.ControlStoreRecovered, down)
				}
				if outage.down.IsZero() {
					p.restart.storeLease.Store(storeLeaseAcknowledged)
				}
				wasAuthoritative := p.controlAuthority()
				wasHealthy := p.restart.healthy.Swap(true)
				p.restart.renewalFailed.Store(false)
				p.publishGuard(&controlGuard{lease: lease, deadline: deadline, ttl: p.authorityTTL(reply.ttl)})
				p.restart.mu.Lock()
				if p.restart.status.LeaseWait == 0 {
					p.restart.status.LeaseWait = time.Since(p.restart.status.Started)
				}
				p.restart.mu.Unlock()
				if reply.claiming || !wasHealthy || !wasAuthoritative || !p.restart.ready.Load() {
					select {
					case p.restart.authority <- struct{}{}:
					default:
					}
				}
				if reply.claiming {
					timer.Reset(max(time.Duration(0), controlRenewInterval-time.Since(reply.started)))
				}
				continue
			}
			switch {
			case errors.Is(reply.err, sessionstore.ErrLeaseLost):
				p.restart.healthy.Store(false)
				p.restart.ready.Store(false)
				p.restart.guard.Store(nil)
				lease = sessionstore.ControlLease{}
				generation++
				lastSuccess = time.Time{}
				tenure.cancel()
				tenure = newControlRequestTenure(ctx)
				p.config.Failures.Report(failurereport.ControlLeaseLost)
				p.rebuildPhase("lease_lost", reply.err)
				timer.Reset(0)
			case errors.Is(reply.err, sessionstore.ErrLeaseHeld), errors.Is(reply.err, sessionstore.ErrTransient), errors.Is(reply.err, context.DeadlineExceeded), errors.Is(reply.err, context.Canceled):
				if !reply.started.Before(lastSuccess) {
					p.restart.renewalFailed.Store(true)
				}
				// A held lease is another control's tenure, not an outage.
				if (errors.Is(reply.err, sessionstore.ErrTransient) || errors.Is(reply.err, context.DeadlineExceeded)) && outage.failed(reply.seq, reply.started) {
					p.config.Failures.Report(failurereport.ControlStoreUnavailable)
				}
				if !outage.down.IsZero() {
					p.restart.storeLease.Store(storeLeaseUnavailable)
				}
				if reply.claiming {
					if errors.Is(reply.err, sessionstore.ErrLeaseHeld) {
						p.restart.superseded.Store(leaseHeldElsewhere)
					}
					p.rebuildPhase("waiting_lease", reply.err)
					timer.Reset(50 * time.Millisecond)
				} else {
					p.restartLog("renewal", "control lease renewal failed; acknowledged deadline still applies: %v", reply.err)
					// Retry inside the readiness reserve so a recovered store
					// can acknowledge this tenure before the deadline lapses.
					timer.Reset(controlRenewInterval / 2)
				}
			default:
				p.restart.healthy.Store(false)
				p.restart.ready.Store(false)
				p.restart.guard.Store(nil)
				p.rebuildPhase("failed", reply.err)
				fatal <- fmt.Errorf("controlplane: control lease: %w", reply.err)
				return
			}
		}
	}
}

// RunManaged pauses detection at the local lease deadline, retains the process
// through store outages, and rebuilds after reacquisition. Renewal outlives
// cancellation until all recovery jobs have stopped.
func (p *Plane) RunManaged(ctx context.Context, workers []FixedWorker) error {
	if p.restart == nil {
		return errors.New("controlplane: EnableRestart required")
	}
	if p.config.IdleQuietInterval < 0 || (p.config.IdleQuietInterval > 0 && p.producerCoverage == nil) {
		return errors.New("controlplane: IdleQuietInterval must be nonnegative and positive values require EnableStoreProfile")
	}
	if margin := p.config.IdleClockMargin; margin != 0 && (margin < DefaultIdleClockMargin || margin >= RetirementLeaseTTL) {
		return fmt.Errorf("controlplane: IdleClockMargin must be at least %v and below the %v retirement lease", DefaultIdleClockMargin, RetirementLeaseTTL)
	}
	lossCtx, stopLoss := context.WithCancel(ctx)
	lossDone := make(chan struct{})
	go func() { defer close(lossDone); p.runRelayLoss(lossCtx) }()
	defer func() { stopLoss(); <-lossDone }()
	renewCtx, stopRenew := context.WithCancel(context.WithoutCancel(ctx))
	renewDone := make(chan struct{})
	fatal := make(chan error, 1)
	go func() { defer close(renewDone); p.maintainControl(renewCtx, fatal) }()
	var stopWork context.CancelFunc
	var workDone chan error
	stop := func() {
		p.restart.ready.Store(false)
		if stopWork != nil {
			stopWork()
			<-workDone
			stopWork = nil
		}
	}
	defer func() { stop(); stopRenew(); <-renewDone }()
	var built uint64
	var retryRetirement time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-fatal:
			return err
		case err := <-workDone:
			stopWork, workDone = nil, nil
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("controlplane: detector stopped unexpectedly: %v", err)
		case retirement := <-p.restart.retire:
			// Each attempt pauses work and takes the longer lease. After one
			// that did not commit, wait before honoring the next request.
			if time.Now().Before(retryRetirement) {
				continue
			}
			committed, err := p.retireIdle(ctx, retirement, stop)
			if committed {
				return ErrIdleCommitted
			}
			retryRetirement = time.Now().Add(p.idleCommitBackoff())
			if err != nil {
				p.restartLog("idle-commit", "idle commit not completed; control resumes: %v", err)
			} else {
				p.restartLog("idle-commit", "idle commit refused: the proposal or the deployment changed; control resumes")
			}
			continue
		default:
		}
		if p.restart.stopping.Load() {
			stop()
			if !restartWait(ctx, 25*time.Millisecond) {
				return nil
			}
			continue
		}
		guard := p.restart.guard.Load()
		if guard == nil || !time.Now().Before(guard.deadline) {
			stop()
			// Retain the completed rebuild's epoch. A successful renewal of
			// that tenure proves no successor acted; its live intents are ours.
			if guard != nil {
				p.rebuildPhase("renewing", errors.New("local control lease deadline elapsed; detection paused"))
			}
		} else if p.controlMutationAuthority() {
			if built != guard.lease.Epoch {
				stop()
				if err := p.rebuild(ctx, workers); err != nil {
					if errors.Is(err, errProducerCoverage) || errors.Is(err, ErrIdleCommitted) {
						return err
					}
					p.rebuildPhase("rebuilding", err)
				} else if current := p.restart.guard.Load(); current != nil && current.lease.Holder == guard.lease.Holder && current.lease.Epoch == guard.lease.Epoch && p.controlAuthority() && p.controlMutationAuthority() {
					built = guard.lease.Epoch
				}
			}
			if built == guard.lease.Epoch {
				if stopWork == nil {
					workCtx, cancel := context.WithCancel(ctx)
					stopWork = cancel
					workDone = make(chan error, 1)
					go func() { workDone <- p.runManagedWork(workCtx, workers) }()
				}
				p.restart.mu.Lock()
				p.restart.status.Phase, p.restart.status.Error = "ready", ""
				if p.restart.status.ReadyAt.IsZero() {
					p.restart.status.ReadyAt = time.Now()
					p.restart.status.Duration = time.Since(p.restart.status.Started)
				}
				p.restart.mu.Unlock()
				p.restart.ready.Store(true)
			}
		} else {
			p.restart.ready.Store(false)
			p.rebuildPhase("renewing", errors.New("renewal unavailable near local lease deadline; mutations paused"))
		}
		if !restartWait(ctx, 25*time.Millisecond) {
			return nil
		}
	}
}

func (p *Plane) runManagedWork(ctx context.Context, workers []FixedWorker) error {
	if p.config.IdleQuietInterval > 0 {
		idleCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); p.runIdleProposals(idleCtx, workers) }()
		defer func() { cancel(); <-done }()
	}
	discoverDone := make(chan struct{})
	go func() {
		defer close(discoverDone)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !p.controlAuthority() || p.restart.stopping.Load() {
					continue
				}
				for _, worker := range workers {
					if err := p.discoverWorker(ctx, worker, nil); err != nil {
						p.restartLog("worker:"+worker.Name, "worker discovery name=%s error=%v", worker.Name, err)
					}
				}
				p.reconcileCarriers(ctx)
				if err := p.reconcileCreates(ctx); err != nil {
					p.restartLog("creates", "create reconciliation error=%v", err)
				}
			}
		}
	}()
	err := p.Run(ctx)
	<-discoverDone
	return err
}

// ReleaseControl is called only after HTTP handlers and recovery jobs stopped.
func (p *Plane) ReleaseControl(ctx context.Context) error {
	if p.restart == nil {
		return nil
	}
	p.restart.ready.Store(false)
	guard := p.restart.guard.Swap(nil)
	if guard == nil {
		return nil
	}
	p.rebuildPhase("stopped", nil)
	return p.restart.store.ReleaseControl(ctx, guard.lease)
}
func restartWait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (p *Plane) discoverWorker(ctx context.Context, fixed FixedWorker, saved *FixedWorker) error {
	if fixed.URL == "dial-out" {
		return nil
	} // Registration arrives on the pushed link.

	worker := p.remoteWorker(fixed)
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	status, err := worker.Status(bounded)
	cancel()
	if err != nil {
		p.restartLog("worker:"+fixed.Name, "worker discovery name=%s error=%v", fixed.Name, err)
	}
	return p.registerObservedWorker(ctx, fixed, saved, worker, status, err)
}

func (p *Plane) registerObservedWorker(ctx context.Context, fixed FixedWorker, saved *FixedWorker, worker *RemoteWorker, status mediaworker.WorkerStatus, err error) error {
	if p.producerCoverage != nil {
		if err == nil {
			if e := coveredWorkerStatus(fixed.Name, status); e != nil {
				return e
			}
			if saved != nil && !saved.StoreProfile && (saved.Address != status.Address || saved.Instance != status.Instance) {
				return fmt.Errorf("%w: previous unverified instance of worker %q differs from the current worker (profile activation requires a fresh namespace)", errProducerCoverage, fixed.Name)
			}
		} else {
			if saved != nil && (!saved.StoreProfile || saved.URL != fixed.URL) {
				return fmt.Errorf("%w: saved registration for worker %q has no coverage for this endpoint (profile activation requires a fresh namespace)", errProducerCoverage, fixed.Name)
			}
			if saved == nil && fixed.URL != "dial-out" && !p.restart.ready.Load() {
				// Retry an unseen inbound worker before opening the HTTP gate.
				return fmt.Errorf("controlplane: waiting for fixed worker %q to report store profile coverage: %w", fixed.Name, err)
			}
		}
	}
	p.restart.registrationMu.Lock()
	defer p.restart.registrationMu.Unlock()
	p.mu.Lock()
	old := p.workers[fixed.Name]
	fenced := old != nil && old.observation.idle != nil
	p.mu.Unlock()
	if fenced {
		return nil
	}
	if fixed.URL == "dial-out" && err == nil && (old != nil && !old.addr.IsValid() || old == nil && (saved == nil || !saved.Address.IsValid())) {
		// Only a signed leg token can enroll this route. The command link's
		// status address can be on the other side of NAT.
		return nil
	}
	if old != nil {
		if err == nil && fixed.URL != "dial-out" && status.Address == old.addr {
			if e := p.observeHTTPInstance(ctx, fixed.Name, status.Address, status.Instance, ""); e != nil {
				return e
			}
		}
		if err == nil && status.Address != old.addr {
			// A changed private leg is a replacement, never proof its old calls ended.
			p.mu.Lock()
			canReplace := old.observation.knowledge().replacementReady
			p.mu.Unlock()
			if canReplace {
				return p.replaceWorker(fixed.Name, status.Address, worker)
			}
		}
		return nil
	}
	address := status.Address
	down := err != nil
	if down {
		if saved == nil || !saved.Address.IsValid() {
			return nil
		}
		address = saved.Address
	}
	if !down && (!status.InventoryKnown || status.Truncated) {
		return fmt.Errorf("controlplane: worker %s inventory unavailable or truncated", fixed.Name)
	}
	if saved != nil && saved.Address.IsValid() && saved.Address != address {
		// Recover the prior process before registering a new leg at this endpoint.
		address = saved.Address
		down = true
	}
	instance := status.Instance
	// A record with no instance establishes its baseline on the first observation.
	if saved != nil {
		instance = saved.Instance
	}
	// A down saved registration is metadata for death detection. It has no
	// eligible relay pair until the returning process acknowledges enrollment.
	if err := p.register(fixed.Name, address, worker, instance, !down); err != nil {
		return err
	}
	log.Printf("worker bootstrap name=%s attempt=1 result=registered", fixed.Name)
	p.mu.Lock()
	registration := p.workers[fixed.Name]
	if registration.observation.observeStatus(status, down, true) {
		p.loadVersion++
	}
	registration.operatorDraining = registration.observation.idle == nil && status.Draining
	if fixed.URL == "dial-out" && saved != nil {
		if saved.RebindTarget != nil {
			registration.rebindTarget = *saved.RebindTarget
			registration.observation.draining = true
		}
		registration.observation.deathCycle = saved.DeathCycle
		if saved.PreviousAddress != nil {
			registration.previousAddr = *saved.PreviousAddress
			registration.observation.draining = true
		}
	}
	p.mu.Unlock()
	if !down && fixed.URL != "dial-out" {
		return p.observeHTTPInstance(ctx, fixed.Name, address, status.Instance, "")
	}
	return nil
}

func (p *Plane) rebuild(ctx context.Context, fixed []FixedWorker) error {
	lease, err := p.controlLease()
	if err != nil {
		return err
	}
	if err := p.dropEarlierTenure(ctx); err != nil {
		return err
	}
	// Disabling new idle proposals does not retire stop intents inherited
	// from the previous control. Ordinary deployments keep their local probes.
	if p.config.IdleQuietInterval == 0 {
		if reader, ok := p.store.(sessionstore.RetirementReadiness); ok {
			used, err := reader.HasIdleHistory(ctx)
			if err != nil {
				return err
			}
			p.inheritedIdle.Store(used)
		}
	}
	records, err := p.restart.store.ControlRecords(ctx, lease)
	if err != nil {
		return err
	}
	if p.restart.cleanupJournal != nil {
		records, err := p.restart.cleanupJournal.CleanupRecords(ctx, lease)
		if err != nil {
			return err
		}
		if err := p.restoreObservedCleanups(records); err != nil {
			return err
		}
	}
	if err := p.restoreRelayCutoffs(records); err != nil {
		return err
	}
	saved := map[string]FixedWorker{}
	for key, data := range records {
		if strings.HasPrefix(key, "worker:") {
			var worker FixedWorker
			if err := json.Unmarshal(data, &worker); err != nil {
				return err
			}
			saved[worker.Name] = worker
		}
	}
	configured := map[string]bool{}
	for _, worker := range fixed {
		configured[worker.Name] = true
	}
	for name, worker := range saved {
		if !configured[name] && p.dynamicWorkerName(name) && worker.Dynamic {
			if worker.URL == "dial-out" {
				if p.links == nil {
					return fmt.Errorf("controlplane: saved worker %s requires dial-out", name)
				}
				p.links.ensureEntry(name)
			}
			fixed = append(fixed, worker)
			continue
		}
		if !configured[name] {
			err := fmt.Errorf("controlplane: saved worker %s missing from -worker; restore its fixed entry to recover its calls before removing it", name)
			if p.producerCoverage != nil {
				return fmt.Errorf("%w: %w", errProducerCoverage, err)
			}
			return err
		}
	}
	var wg sync.WaitGroup
	failures := make(chan error, len(fixed))
	type observation struct {
		name   string
		status mediaworker.WorkerStatus
	}
	observed := make(chan observation, len(fixed))
	for _, worker := range fixed {
		wg.Go(func() {
			var old *FixedWorker
			if value, ok := saved[worker.Name]; ok {
				old = &value
			}
			remote := p.remoteWorker(worker)
			bounded, stop := context.WithTimeout(ctx, rebuildStatusTimeout)
			status, statusErr := remote.Status(bounded)
			stop()
			if statusErr != nil {
				p.restartLog("worker:"+worker.Name, "worker discovery name=%s error=%v", worker.Name, statusErr)
			}
			if err := p.registerObservedWorker(ctx, worker, old, remote, status, statusErr); err != nil {
				failures <- err
			}
			if statusErr == nil {
				observed <- observation{worker.Name, status}
			}
		})
	}
	wg.Wait()
	close(observed)
	workerStatuses := map[string]mediaworker.WorkerStatus{}
	for item := range observed {
		workerStatuses[item.name] = item.status
	}
	close(failures)
	var discoveryErr error
	for err := range failures {
		discoveryErr = errors.Join(discoveryErr, err)
	}
	if discoveryErr != nil {
		return discoveryErr
	}
	// First reconstruct the registrations that can still own these routes.
	if err := p.restoreRouteRemovals(records); err != nil {
		return err
	}
	p.mu.Lock()
	registrations := make([]*registration, 0, len(p.workers))
	for _, worker := range p.workers {
		registrations = append(registrations, worker)
		if _, ok := records["drain:"+worker.name]; ok {
			worker.operatorDraining = true
			worker.observation.markDraining()
		}
	}
	relayReady := p.relayReady
	for _, worker := range registrations {
		if worker.observation.knowledge().relayRequired {
			relayReady = false
		}
	}
	p.mu.Unlock()
	if p.producerCoverage == nil && len(p.relaySet) == 0 && !relayReady && p.config.CarrierCredentials == nil {
		return fmt.Errorf("controlplane: relay workers not registered: %w", ErrNotReady)
	}
	observations := map[string]mediaworker.InstalledSession{}
	for _, worker := range registrations {
		status, known := workerStatuses[worker.name]
		owner := p.ownerID(worker)
		if known && (status.Address == worker.addr || owner.DialOut() && status.Instance == owner.Instance && !worker.addr.IsValid()) {
			if !status.InventoryKnown || status.Truncated {
				return fmt.Errorf("controlplane: worker %s inventory unavailable or truncated", worker.name)
			}
			p.mu.Lock()
			worker.observation.observeStatus(status, false, false)
			draining := worker.observation.idle == nil && status.Draining
			worker.operatorDraining = worker.operatorDraining || draining
			p.mu.Unlock()
			if draining {
				if err := p.controlRecord(ctx, "drain:"+worker.name, true); err != nil {
					return err
				}
			}
			for _, installed := range status.Inventory {
				if installed.Owner != p.ownerID(worker) {
					continue
				}
				lease, err := p.store.Get(ctx, installed.ID)
				if err == nil {
					p.rebuildCall(lease)
				} else if !errors.Is(err, sessionstore.ErrNotFound) && !errors.Is(err, sessionstore.ErrEnded) {
					return err
				}
				// The inventory cannot grant authority. Validate each observation below.
				if installed.Owner == p.ownerID(worker) {
					observations[installed.ID+"/"+fmt.Sprint(installed.Epoch)+"/"+installed.Owner.String()] = installed
				}
			}
		}
		leases, err := p.store.ListByWorker(ctx, p.ownerID(worker))
		if err != nil {
			return err
		}
		for _, lease := range leases {
			p.rebuildCall(lease)
		}
	}
	if routes, ok := p.store.(sessionstore.RouteLoader); ok {
		_, owners, err := routes.LoadRouteOwners(ctx, relay.DefaultMaxFlows)
		if err != nil {
			return err
		}
		for _, lease := range owners {
			p.rebuildCall(lease)
		}
	}
	intents, err := p.restart.store.ControlIntents(ctx)
	if err != nil {
		return err
	}
	if p.producerCoverage != nil {
		if p.config.IdleQuietInterval > 0 {
			// Install or recover the desired generation before opening the listener.
			obs, err := p.store.(sessionstore.IdleStore).ObserveIdle(ctx, lease)
			if err != nil {
				return err
			}
			// Run only the generation this control was started for. A
			// different one was installed by a reservation after an idle
			// commit retired ours, and has its own control.
			if g := p.config.Generation; g != "" && obs.Generation != g {
				return fmt.Errorf("%w: control runs generation %s, desired is %s", ErrIdleCommitted, g, obs.Generation)
			}
		}
		if err := p.checkRecoveredCoverage(ctx, lease, records, intents); err != nil {
			return err
		}
		if len(p.relaySet) == 0 && !relayReady && p.config.CarrierCredentials == nil {
			return fmt.Errorf("controlplane: relay workers not registered: %w", ErrNotReady)
		}
	}
	for _, intent := range intents {
		if strings.HasPrefix(intent.Kind, "relay-recovery") {
			current, e := p.store.Get(ctx, intent.Lease.SessionID)
			if errors.Is(e, sessionstore.ErrEnded) || errors.Is(e, sessionstore.ErrNotFound) || intent.Kind == "relay-recovery-complete" {
				if e = p.restart.store.DeleteControlIntent(ctx, intent.ID, intent.Token); e != nil {
					return e
				}
			} else if e != nil {
				return e
			} else {
				c := p.rebuildCall(current)
				c.stateMu.Lock()
				c.relayCapable = intent.Kind == relayIntentKind
				c.stateMu.Unlock()
				if e = p.restoreRelayEpisode(ctx, c, intent); e != nil {
					return e
				}
			}
			continue
		}
		if intent.Kind != "end" {
			if err := p.recovery.rebuild(ctx, intent, observations); err != nil {
				return err
			}
			continue
		}

		if err := p.rebuildEnd(ctx, intent); err != nil {
			return err
		}
	}
	// Creation reservations remain durable until candidate settlement and live
	// worker observations establish adoption or fenced cleanup.
	if err := p.reconcileCreatesObserved(ctx, workerStatuses); err != nil {
		return err
	}
	if err := p.reconcileLiveTenures(ctx, lease); err != nil {
		return err
	}
	// Drains keep their placement fence. A restart reports a typed partial result
	// instead of replaying the operator's sequence; a later Drain resumes it.
	for _, worker := range registrations {
		p.mu.Lock()
		draining := worker.observation.knowledge().draining
		p.mu.Unlock()
		if draining {
			p.restartOutcome("drain", worker.name, "partial", "interrupted")
		}
	}
	p.mu.Lock()
	cutoffs := map[string]uint64{}
	for id, b := range p.relaySet {
		if b.lost && b.cutoff > 0 {
			cutoffs[id] = b.cutoff
		}
	}
	p.mu.Unlock()
	for id, epoch := range cutoffs {
		if err := p.loseRelay(ctx, id, epoch); err != nil {
			p.restartLog("relay-cutoff:"+id, "relay cutoff pending slot=%s error=%v", id, err)
		}
	}
	p.resumeRelayAttempts(ctx)
	p.mu.Lock()
	p.relayControlEpoch = lease.Epoch
	p.mu.Unlock()
	return nil
}

// dropEarlierTenure forgets what this process observed and decided before
// another control held the lease: a worker that was declared dead here can run
// calls that the other control confirmed. Deaths, recovery deadlines and
// uncommitted losses are decided again from new observations. If nobody else
// held the lease, the old observations are still the best ones and stay.
// RunManaged has stopped the earlier tenure's detection and recovery.
func (p *Plane) dropEarlierTenure(ctx context.Context) error {
	mark := p.restart.superseded.Load()
	if mark == 0 {
		return nil
	}
	p.mu.Lock()
	for _, w := range p.workers {
		w.observation.newTenure(time.Now())
	}
	calls := make(map[*call]bool, len(p.calls)) // true: holds a recovery or a loss
	for _, c := range p.calls {
		calls[c] = c.cleanupPending
	}
	for _, entries := range p.recovery.pending {
		for _, transfer := range entries {
			calls[transfer.call] = true
		}
	}
	p.mu.Unlock()
	for c, holds := range calls {
		if holds {
			c.mu.Lock()
		} else if !c.mu.TryLock() {
			continue // do not wait for a running operation; it owns its intent
		}
		err := p.dropEarlierDecision(ctx, c)
		c.mu.Unlock()
		if err != nil {
			return err
		}
	}
	p.restart.superseded.CompareAndSwap(mark, 0) // a newer mark stays
	return nil
}

// dropEarlierDecision runs under the call lock. It keeps committed results and
// the cleanup that they owe. A relay loss also stays: its cutoff is durable and
// the worker was already told to end the session.
func (p *Plane) dropEarlierDecision(ctx context.Context, c *call) error {
	if c.terminal || c.hungUp.Load() || c.observedCleanup != nil || c.pendingRelayLoss != "" {
		return nil
	}
	committed := false
	if c.deferredLoss != nil {
		current, err := p.store.Get(ctx, c.id)
		committed = errors.Is(err, sessionstore.ErrEnded) || errors.Is(err, sessionstore.ErrNotFound)
		if err != nil && !committed {
			return err
		}
		if !committed {
			c.rememberLease(current)
			c.deferredLoss, c.retiringMembership = nil, false
			c.lossLease, c.cleanupLeases, c.cleanupRelay = sessionstore.Lease{}, nil, nil
			c.cleanupLegacy, c.cleanupPlanned = false, false
			c.cleanupAfter, c.cleanupDelay = time.Time{}, 0
		}
	}
	if !committed {
		c.intent = nil // the rebuild restores an intent that is still stored
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c.cleanupPending = committed
	for source, entries := range p.recovery.pending {
		if transfer := entries[c.id]; transfer != nil && transfer.call == c {
			if committed {
				// The loss still has to be counted. Leave it to the cleanup: the
				// takeover gets no retry if its worker is alive again.
				p.recovery.retainCleanupLocked(c, transfer)
			}
			delete(entries, c.id)
		}
		if len(entries) == 0 {
			delete(p.recovery.pending, source)
		}
	}
	return nil
}

// The persisted candidate can own the last committed relay slot even if its
// transfer reply was lost. The original tenure may still own the relay route.
func (p *Plane) forgetInterruptedTenures(ctx context.Context, intent sessionstore.ControlIntent) error {
	p.mu.Lock()
	named := len(p.relaySet) > 0
	p.mu.Unlock()
	if !named {
		return nil
	}
	if intent.Candidate != nil {
		r, err := p.terminalRelay(ctx, *intent.Candidate)
		if err != nil {
			return err
		}
		if cleaner, ok := r.(TenureCleanupRelay); ok {
			if err := cleaner.ForgetSessionTenure(ctx, *intent.Candidate); err != nil {
				return err
			}
			if !sameTenure(*intent.Candidate, intent.Lease) {
				return cleaner.ForgetSessionTenure(ctx, intent.Lease)
			}
			return nil
		}
	}
	return p.forgetTerminalTenure(ctx, intent.Lease)
}

func (p *Plane) forgetTerminalTenure(ctx context.Context, lease sessionstore.Lease) error {
	r, err := p.terminalRelay(ctx, lease)
	if err != nil {
		return err
	}
	if cleaner, ok := r.(TenureCleanupRelay); ok {
		return cleaner.ForgetSessionTenure(ctx, lease)
	}
	return nil
}

func (p *Plane) rebuildCall(lease sessionstore.Lease) *call {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rebuildCallLocked(lease)
}

func (p *Plane) rebuildCallLocked(lease sessionstore.Lease) *call {
	c := p.calls[lease.SessionID]
	if c == nil {
		c = &call{id: lease.SessionID, lease: lease}
		p.calls[c.id] = c
	}
	return c
}

func (p *Plane) beginIntent(ctx context.Context, c *call, kind string, lease sessionstore.Lease) error {
	if p.restart == nil {
		return nil
	}
	if !p.controlAuthority() {
		return ErrNotReady
	}
	if c.intent != nil {
		if c.intent.Kind != kind && (kind == "end" || c.intent.Kind == "end") {
			updated := *c.intent
			updated.Kind = kind
			updated.Lease = lease
			if err := p.restart.store.PutControlIntent(ctx, updated); err != nil {
				return err
			}
			c.intent = &updated
		}
		return nil
	}
	intent := sessionstore.ControlIntent{ID: c.id, Token: randomToken(), Kind: kind, Started: time.Now(), Lease: lease, CreateReservation: lease.CreateReservation}
	if err := p.restart.store.PutControlIntent(ctx, intent); err != nil {
		return err
	}
	c.intent = &intent
	return nil
}
func (p *Plane) finishIntent(c *call) {
	if p.restart == nil || c.intent == nil || !p.controlAuthority() {
		return
	}
	p.mu.Lock()
	// An observed cleanup predating this intent belongs to an older tenure.
	pending := c.cleanupPending && (c.observedCleanup == nil || c.lossLease.Epoch > c.observedCleanup.Lease.Epoch)
	pending = pending || p.recovery.pendingLocked(c.id)
	p.mu.Unlock()
	if pending {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if p.restart.store.DeleteControlIntent(ctx, c.id, c.intent.Token) == nil {
		c.intent = nil
	}
}

func (p *Plane) startCreateIntent(ctx context.Context, worker *registration, key string, intent createIntent, authority sessionstore.ControlLease) (string, error) {
	if p.restart != nil {
		worker.createMu.RLock()
		p.restart.mu.Lock()
		if p.restart.creates == nil {
			p.restart.creates = map[string]*pendingCreate{}
		}
		p.restart.creates[key] = &pendingCreate{worker: worker, active: true, reserved: true, intent: intent}
		p.restart.mu.Unlock()
		var err error
		if authority.Holder == "" {
			authority, err = p.controlLease()
		}
		if err == nil {
			if intent.Binding != "" {
				err = p.putCreateIntent(sessionstore.WithMembershipReservation(ctx), authority, key, intent)
			} else {
				err = p.putCreateIntent(ctx, authority, key, intent)
			}
		}
		if err != nil {
			if errors.Is(err, sessionstore.ErrControlLimit) || errors.Is(err, ErrAtCapacity) {
				err = ErrAtCapacity
			} else if intent.Wake != nil {
				// An unacknowledged begin can arrive after this goroutine
				// returns. A retry can win the same attempt in the meantime.
				// Only the installed journal can authorize its settlement.
				if errors.Is(err, sessionstore.ErrTransient) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					err = errors.Join(mediaworker.ErrCreatePending, err)
				}
			} else if intent.Binding != "" && authority.Holder != "" && !errors.Is(err, sessionstore.ErrWakeConflict) && !errors.Is(err, sessionstore.ErrDispatchFenced) {
				// The intent write may have landed. The worker never received a
				// command. Settle with the same authority used for that write.
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
				// Keep the refusal until key expiry. A delayed begin must find
				// this decision even when the caller had no retry key.
				intent.Disposition = "not_sent"
				_ = p.putControlRecord(cleanup, authority, key, intent)
				cancel()
			}
			p.restart.mu.Lock()
			delete(p.restart.creates, key)
			p.restart.mu.Unlock()
			worker.createMu.RUnlock()
			return "", err
		}
	}
	p.mu.Lock()
	if worker.createKeys == nil {
		worker.createKeys = make(map[string]bool)
	}
	worker.createKeys[key] = true
	p.mu.Unlock()
	return key, nil
}

type pendingCreate struct {
	intent    createIntent
	worker    *registration
	active    bool
	reserved  bool
	unmatched bool // last index observation had no matching claim
	settled   bool // a definite reply only needs a background journal clear
}

func (p *Plane) unknownCreateReservations(worker *registration) int {
	if p.restart == nil {
		return 0
	}
	p.restart.mu.Lock()
	defer p.restart.mu.Unlock()
	count := 0
	for _, pending := range p.restart.creates {
		if pending.worker == worker && !pending.active && !pending.settled && pending.reserved {
			count++
		}
	}
	return count
}

func (p *Plane) finishDispatchedCreate(key string, worker *registration, placed sessionstore.Lease, cause error) error {
	if p.restart == nil {
		return nil
	}
	defer worker.createMu.RUnlock()
	p.restart.mu.Lock()
	local := p.restart.creates[key]
	var intent createIntent
	if local != nil {
		intent = local.intent
	}
	if cause == nil {
		intent.admitted = placed
	}
	if mediaworker.IsScopedCreateKey(key) {
		intent.Disposition = createDisposition(cause)
	} else if cause == nil || errors.Is(cause, ErrCreateNotSent) || !errors.Is(cause, privateapi.ErrUncertain) && (errors.Is(cause, mediaworker.ErrUnsupportedOffer) || errors.Is(cause, mediaworker.ErrDraining)) {
		intent.Disposition = "settled" // one-shot create uses the original definite reply rules
	}
	if intent.Disposition == "" {
		if local != nil {
			local.active = false
		}
		p.restart.mu.Unlock()
		if intent.Binding != "" {
			return errors.Join(mediaworker.ErrCreatePending, privateapi.Uncertain(cause))
		}
		return privateapi.Uncertain(cause)
	}
	// The dispatch caller owns its reservation and releases it on a known
	// worker reply, even if the journal acknowledgement is lost.
	if local != nil {
		local.reserved = false
	}
	p.restart.mu.Unlock()
	_ = p.saveCreateDisposition(key, intent)
	return nil
}

func (p *Plane) reconcileCreates(ctx context.Context) error {
	return p.reconcileCreatesObserved(ctx, nil)
}

// A rebuild reuses failed observations even if a heartbeat arrived meanwhile.
// Heartbeats establish liveness, not an installed-session inventory.
func (p *Plane) reconcileCreatesObserved(ctx context.Context, observed map[string]mediaworker.WorkerStatus) error {
	lease, err := p.controlLease()
	if err != nil {
		return err
	}
	records, err := p.restart.store.ControlRecords(ctx, lease)
	if err != nil {
		return err
	}
	p.restart.mu.Lock()
	for key, local := range p.restart.creates {
		if !local.active {
			if _, ok := records[key]; !ok {
				records[key], _ = json.Marshal(local.intent)
			}
		}
	}
	p.restart.mu.Unlock()
	proof := make(createAbsenceScan)
	for key, data := range records {
		if !strings.HasPrefix(key, "create:") {
			continue
		}
		var create createIntent
		if err := json.Unmarshal(data, &create); err != nil {
			return err
		}
		p.mu.Lock()
		worker := p.workers[create.Worker]
		p.mu.Unlock()
		status, known := observed[create.Worker]
		readStatus := observed == nil || known && worker != nil && status.Address == worker.addr
		if create.Binding != "" {
			if err := p.reconcileScopedCreate(ctx, key, create, worker, readStatus, proof); err != nil {
				return err
			}
			continue
		}
		if worker == nil {
			return fmt.Errorf("controlplane: create record references unconfigured worker %s", create.Worker)
		}
		// Never queue a writer behind an active create. Each worker has its own
		// observation cut, so a slow worker cannot block admission elsewhere.
		if !worker.createMu.TryLock() {
			continue
		}
		err := p.reconcileCreate(ctx, key, worker, readStatus)
		worker.createMu.Unlock()
		if errors.Is(err, errCreateStatus) {
			// Rebuild must finish before heartbeat detection can establish death.
			// Keep this record reserved while observing the remaining records.
			p.restartLog("create-status:"+key, "create reconciliation record=%s worker=%s deferred: %v", key, worker.name, err)
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *Plane) reconcileCreate(ctx context.Context, key string, worker *registration, readStatus bool) error {
	p.restart.mu.Lock()
	local := p.restart.creates[key]
	settled := local != nil && local.settled
	p.restart.mu.Unlock()
	if !settled {
		if settler, ok := p.store.(interface {
			SettleWorkerTransitions(context.Context, sessionstore.OwnerID) error
		}); ok {
			if err := settler.SettleWorkerTransitions(ctx, p.ownerID(worker)); err != nil {
				return err
			}
		}
		leases, err := p.store.ListByWorker(ctx, p.ownerID(worker))
		if err != nil {
			return err
		}

		p.mu.Lock()
		disposition := worker.observation.knowledge().createDisposition
		dead := disposition == workerCreateRecover
		p.mu.Unlock()
		if !dead && (disposition == workerCreateWait || !readStatus) {
			// The record and reservation outlive this failed observation.
			// Normal ticks can observe again once a heartbeat proves liveness.
			return fmt.Errorf("%w: worker inventory not yet observed", errCreateStatus)
		}
		var status mediaworker.WorkerStatus
		var statusErr error
		if !dead {
			bounded, stop := context.WithTimeout(ctx, time.Second)
			status, statusErr = worker.worker.(*RemoteWorker).Status(bounded)
			stop()
			// Detection can establish death during the observation. Never
			// release committed claims if that happened while awaiting status.
			p.mu.Lock()
			dead = worker.observation.knowledge().createDisposition == workerCreateRecover
			p.mu.Unlock()
		}
		if dead {
			// The detector owns all committed claims, including a create whose
			// reply was lost. Never release a dead worker's recoverable calls.
			for _, lease := range leases {
				p.rebuildCall(lease)
			}
		} else {
			if statusErr != nil {
				// Only heartbeat expiry establishes death. Keep uncertain
				// admission reserved until observation succeeds or detection fires.
				return fmt.Errorf("%w: %w", errCreateStatus, statusErr)
			}
			if !status.InventoryKnown || status.Truncated || status.Address != worker.addr {
				return ErrNotReady
			}
			installed := map[string]mediaworker.InstalledSession{}
			for _, entry := range status.Inventory {
				if entry.Owner == p.ownerID(worker) {
					installed[entry.ID] = entry
				}
			}
			intents, err := p.restart.store.ControlIntents(ctx)
			if err != nil {
				return err
			}
			moving := map[string]bool{}
			for _, intent := range intents {
				moving[intent.ID] = true
			}
			for _, lease := range leases {
				p.rebuildCall(lease)
				entry, ok := installed[lease.SessionID]
				if ok && entry.Owner == lease.Worker && entry.Epoch == lease.Epoch || moving[lease.SessionID] {
					continue
				}
				// A keyed command may still be publishing its worker session.
				if mediaworker.IsScopedCreateKey(lease.CreateReservation) {
					continue
				}
				if err := p.store.Release(ctx, lease); err != nil {
					return err
				}
			}
		}
	}
	if err := p.controlRecord(ctx, key, nil); err != nil {
		return err
	}
	p.restart.mu.Lock()
	local = p.restart.creates[key]
	delete(p.restart.creates, key)
	delete(p.restart.logs, "create-status:"+key)
	p.restart.mu.Unlock()
	if local != nil && local.reserved {
		p.unreserveCreate(local.worker, key)
	}
	p.restartOutcome("create", strings.TrimPrefix(key, "create:"), "reconciled", "interrupted")
	return nil
}

func (p *Plane) remoteWorker(fixed FixedWorker) *RemoteWorker {
	if fixed.URL == "dial-out" && p.links != nil {
		if e := p.links.entry(fixed.Name); e != nil {
			return e.remote
		}
	}
	return p.HTTPWorker(fixed.Name, fixed.URL, nil)
}
