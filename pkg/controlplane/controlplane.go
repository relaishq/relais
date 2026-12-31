// Package controlplane coordinates moves and crash takeovers without changing
// the caller's connection. Run detects heartbeat timeouts and resumes dead
// workers' calls from stored snapshots with counter margins. Planned moves
// freeze the old worker, transfer a fenced lease,
// reroute the relay and resume the new worker from the final snapshot.
// A bounded relay hold and a private drain barrier bracket the sequence so
// caller packets wait in order instead of disappearing between owners.
// A per-call lock prevents overlapping moves; a failed move resumes the old
// worker after restoring ownership, even if reverse notification fails.
// Workers are reached through a small interface so a later process boundary
// can use the same coordination rules.
package controlplane

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/internal/movediag"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

var (
	// ErrMoveInProgress refuses overlapping coordination of the same call.
	ErrMoveInProgress = errors.New("controlplane: move in progress")
	// ErrUnknownCall means this control plane no longer tracks the call.
	ErrUnknownCall = errors.New("controlplane: unknown call")
	// ErrNoTarget means no non-draining destination is available.
	ErrNoTarget = errors.New("controlplane: no non-draining target worker")
	// ErrAtCapacity is a definite, retryable admission refusal.
	ErrAtCapacity = errors.New("controlplane: workers at capacity")
)

// Worker is the media boundary, local or remote. Resume must either adopt the
// supplied lease and run the session, or fail without running it.
type Worker interface {
	CreateSession(ctx context.Context, offer string) (string, string, error)
	EndSession(sessionID string) error
	ExportSession(sessionID string) ([]byte, error)
	ResumeSession(state []byte, opts mediaworker.ResumeOptions) (string, error)
}

// ReplayRecoveryWorker can request fresh video after a lossy relay replay.
// Targets without this capability retain ordinary frame-cache/PLI recovery.
type ReplayRecoveryWorker interface {
	RequestKeyframe(context.Context, string) error
}

// Relay is the trusted routing boundary, satisfied by *relay.Relay.
type Relay interface {
	HoldSession(ctx context.Context, sessionID string, from netip.AddrPort) error
	MoveSession(sessionID string, from, to netip.AddrPort) error
	ReleaseSession(sessionID string, to netip.AddrPort) (int, error)
	ForgetSession(sessionID string)
}

// TenureRelay identifies the transferred lease when a receiver address is reused.
// Older/fake routing implementations can keep the original Relay interface.
type TenureRelay interface {
	MoveSessionAtEpoch(string, netip.AddrPort, netip.AddrPort, uint64) error
}

// ExportReleaseRelay releases a planned hold to an owner that resumed from
// an exact, margin-zero export, replaying retained input that export did not
// consume (ADR 0009). *relay.Relay and RemoteRelay implement it.
type ExportReleaseRelay interface {
	ReleaseAfterExport(string, netip.AddrPort, map[uint32]relay.ConsumedInput) (relay.ReleaseReply, error)
}

// ExportMoveRelay moves a planned hold's route only after the old owner's
// output up to its export fence has been forwarded (ADR 0009).
type ExportMoveRelay interface {
	MoveSessionAfterExport(string, netip.AddrPort, netip.AddrPort, uint64) error
}

// ReplayRelay is the optional phase-2 caller-media cache capability. Both
// *relay.Relay and RemoteRelay implement it; phase-1/fake relays remain valid.
type ReplayRelay interface {
	BeginReplay(context.Context, string, netip.AddrPort, map[uint32]uint64) (relay.ReplayPlan, error)
	ReplaySession(context.Context, string, netip.AddrPort) (relay.ReplayResult, error)
}

type registration struct {
	carrierAdmitUntil time.Time // local deadline estimated from authenticated worker age

	carrierCapable bool
	agent          string              // WorkerStatus.Agent of the process, guarded by Plane.mu
	legMu          sync.Mutex          // serializes relay enrollment with retirement
	wakeChallenge  workerWakeChallenge // guarded by instanceMu
	// retiring fences the removal of this registration. It is guarded by
	// Plane.mu. retireFunction sets it before its last checks and clears it if
	// they fail. retireWorker sets it when the removal begins. From then on
	// nothing clears it: a lost reply can hide that the record is gone, so the
	// fence ends only with the registration or with this control.
	// While it is set, no create, enrollment, rebind, link or replacement may
	// start on the registration. One that started before can still finish: the
	// removal waits for it under the link admission and then checks again.
	retiring         bool
	lastContact      time.Time // authenticated contact during the rejoin handshake
	instanceMu       sync.Mutex
	instance         string
	linkSequence     uint64 // process identity from the last authenticated hello, guarded by Plane.mu
	linkInstance     string
	rebindTarget     netip.AddrPort
	operatorDraining bool // stored as drain:<name>; the worker's own stop is observation.stopping
	previousAddr     netip.AddrPort
	inventoryOnce    sync.Once
	inventoryReader  func(context.Context) (mediaworker.WorkerStatus, error)
	preservedIntents []*call      // abandoned intents; cleaned after recovery jobs release call locks
	transfers        int          // store Transfer requests in flight; guarded by Plane.mu
	outgoingMoves    int          // synchronous planned moves retaining this registration
	createMu         sync.RWMutex // isolate create observation cuts to this worker
	name             string
	addr             netip.AddrPort
	worker           Worker
	observation      workerObservation
	reserved         int             // incoming creates/moves; counted when balancing
	createKeys       map[string]bool // in-flight creates, including uncertain replies
	rollbackSlots    int             // source protection, used only by placement load
	retryingMoves    bool
}

type call struct {
	relayEpisodeMu sync.Mutex    // serializes journal access without holding the operation lock
	relayEpisode   *relayEpisode // guarded by relayEpisodeMu

	relayNotMovableSlot   string // guarded by stateMu; last drain report, local to this control
	relayNotMovableReason string // guarded by stateMu

	relayTarget    string             // guarded by controlMu
	relayUnplanned bool               // guarded by controlMu
	relayCancel    context.CancelFunc // guarded by controlMu; published with c.mu ownership
	relayCapable   bool
	relaySlot      string     // guarded by stateMu; placement hint, never authorization
	relayEndReason string     // guarded by stateMu
	relayEndDetail RelayEvent // guarded by stateMu; evidence detail for relay_change_failed
	relayMode      string     // guarded by stateMu; accepted confirmation mode, "" until loaded
	relayStall     uint64     // guarded by stateMu; generation a caller reported stalled
	progressTokens float64    // guarded by stateMu; media-progress rate limit
	progressAt     time.Time  // guarded by stateMu
	eventOpen      bool
	relayWake      chan struct{}               // guarded by stateMu; wakes the single event stream
	relayEvent     *RelayEvent                 // guarded by stateMu
	relayRejected  bool                        // guarded by stateMu; applies only to relayEvent
	relayTiming    relayTiming                 // guarded by stateMu; this control's own attempt times for metrics
	intent         *sessionstore.ControlIntent // guarded by mu
	terminal       bool                        // reads hold mu or the plane registry lock; writes hold both
	lease          sessionstore.Lease          // guarded by stateMu; last observed placed tenure
	lossLease      sessionstore.Lease          // guarded by mu; immutable token for terminal cleanup
	cleanupPending bool                        // guarded by the plane registry lock
	cleanupLeases  []sessionstore.Lease        // guarded by mu; retained routed tenures
	cleanupRelay   Relay                       // guarded by mu; pinned across terminal cleanup retries
	cleanupLegacy  bool
	cleanupPlanned bool
	cleanupAfter   time.Time
	cleanupDelay   time.Duration

	observedCleanup        *observedCleanup // guarded by mu
	cleanupJournalPending  bool             // retry the journal before conditional effects
	forgottenDuringCleanup bool             // registry lock; keep only the pending fallback on this call
	cleanupRestored        bool             // introduced by the last durable rebuild
	pendingRelayLoss       string           // retain the exact End attempt while the deployment handoff retries
	committedLossEpoch     uint64           // exact terminal handoff acknowledged by the deployment slot
	deferredLoss           *deferredLoss    // retry only the terminal decision after an uncertain write
	retiringMembership     bool             // keep retrying the same durable handoff after an unknown write reply
	cleanupWithoutJournal  bool             // capacity fallback; never acknowledge a journal row
	cleanupError           string           // last failed attempt, guarded by the plane registry lock

	// carrierRefusedBy has the hosts that refused the move off the carrier in
	// this round, the latest one last. Guarded by mu.
	carrierRefusedBy []sessionstore.OwnerID

	// hungUp records a completed End; retained retries keep this call.
	coldAnswerCommitted    atomic.Bool
	carrierRetryGeneration uint64        // guarded by stateMu
	carrierMoveAfter       time.Time     // guarded by mu
	carrierMoveDelay       time.Duration // guarded by mu
	carrierRetryAfter      time.Time     // guarded by stateMu
	carrierReleased        atomic.Bool
	hungUp                 atomic.Bool
	mu                     sync.Mutex // serializes moves, takeovers, End and terminal reconciliation
	id                     string
	// controlMu guards the routing holder and operator priority. Operators retain
	// the ordinary fail-fast rule against other operators, but wait for Control.
	controlMu      sync.Mutex
	controlActive  bool
	controlCancel  context.CancelFunc
	controlContext context.Context // immutable while the Control holder owns mu
	controlWaiters int
	// stateMu protects the completed-move metadata below. Never hold it
	// across I/O or while acquiring mu or the plane's registry lock.
	stateMu       sync.Mutex
	lastMove      *time.Time
	lastMoveStart *time.Time
	moveCount     uint64
	takeoverCount uint64
	lastMoveKind  string
}

// Plane owns the registry and call metadata. The store remains authoritative
// for ownership. New and Register must be called before accepting calls.
type Plane struct {
	turnTrialBounds
	// Non-nil after the startup capability check. Closed when durable
	// registrations have been checked under the claimed control lease.
	producerCoverage chan struct{}
	inheritedIdle    atomic.Bool
	// idleRelays is the relay evidence for the open proposal (guarded by mu).
	idleRelays          idleRelayView
	relayPlacement      sync.RWMutex // orders create admission against relay drain
	relaySet            map[string]RelayBinding
	routeRemovals       map[string]routeRemoval
	singleRelayInstance string
	relayControlEpoch   uint64
	ignoredRelayRecords map[string]bool
	requestProof        workerauth.Verifier
	credential          workerauth.Credential
	dynamicWorkers      bool
	fixedWorkers        map[string]bool
	joinMu              sync.Mutex
	links               *WorkerLinks
	launcher            *functionLauncher
	recovery            *moveRecovery
	restart             *restartState
	inventory           keyInventoryCache
	metrics             planeMetrics
	relayMetrics        *relayMetrics
	mu                  sync.Mutex
	relay               Relay
	store               sessionstore.Store
	workers             map[string]*registration
	calls               map[string]*call
	ttl                 time.Duration
	incomingChanged     chan struct{}
	workerChanged       chan struct{}
	config              Config
	events              [recentTakeoverLimit]MoveResult
	eventNext           int
	eventCount          int
	lostCount           uint64
	lossesByCause       map[string]uint64
	running             bool
	loadVersion         uint64 // invalidates lease listings when reservations settle
	pool                *PoolSample
	poolFailed          bool
	pendingWorkers      map[string]bool
	bootstrap           bool
	relayReady          bool
	refusals            map[string]uint64
}

// New returns an empty control plane. Drive Run with the
// application lifetime context to enable automatic crash detection.
func New(r Relay, store sessionstore.Store) *Plane { return NewWithConfig(r, store, Config{}) }

// NewWithConfig changes the death-detection intervals and takeover bounds.
// Run must be driven with an application-owned lifetime context.
func NewWithConfig(r Relay, store sessionstore.Store, config Config) *Plane {
	config = config.defaults()
	p := &Plane{
		relay:           r,
		config:          config,
		store:           store,
		workers:         make(map[string]*registration),
		calls:           make(map[string]*call),
		lossesByCause:   make(map[string]uint64),
		pendingWorkers:  make(map[string]bool),
		refusals:        map[string]uint64{"no_target": 0, "at_capacity": 0},
		relayMetrics:    newRelayMetrics(),
		ttl:             config.LeaseTTL,
		incomingChanged: make(chan struct{}),
		workerChanged:   make(chan struct{}),
	}
	p.recovery = &moveRecovery{plane: p, pending: make(map[*registration]map[string]*moveTransfer)}
	p.metrics.started = time.Now()
	return p
}

// Register names a worker by its unique private relay-leg address.
func (p *Plane) Register(name string, addr netip.AddrPort, worker Worker) error {
	if p.producerCoverage != nil {
		if err := checkWorkerProducer(context.Background(), name, worker); err != nil {
			return err
		}
	}
	instance, agent, err := staticWorkerInstance(name, worker)
	if err != nil {
		return err
	}
	return p.register(name, addr, worker, instance, agent, true)
}

func (p *Plane) register(name string, addr netip.AddrPort, worker Worker, instance, agent string, enroll bool) error {
	if name == "" || worker == nil || !addr.IsValid() && !p.workerUsesLink(name, worker) {
		return errors.New("controlplane: worker needs name, address and interface")
	}
	p.relayPlacement.RLock()
	defer p.relayPlacement.RUnlock()

	p.mu.Lock()

	if _, ok := p.workers[name]; ok {
		p.mu.Unlock()
		return errors.New("controlplane: duplicate worker name")
	}

	for _, w := range p.workers {
		if addr.IsValid() && w.addr == addr {
			p.mu.Unlock()
			return errors.New("controlplane: duplicate worker address")
		}
	}

	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if enroll {
		if err := p.configureWorkerRelays(ctx, worker); err != nil {
			return err
		}
	}
	idle, err := p.workerIdleRecord(ctx, name)
	if err != nil {
		return err
	}
	err = p.saveRegistration(ctx, name, addr, worker, instance, agent)
	if err != nil {
		return err
	}

	p.mu.Lock()
	if _, exists := p.workers[name]; exists {
		p.mu.Unlock()
		return errors.New("controlplane: duplicate worker name")
	}
	for _, w := range p.workers {
		if addr.IsValid() && w.addr == addr {
			p.mu.Unlock()
			return errors.New("controlplane: duplicate worker address")
		}
	}
	observation := newWorkerObservation(time.Now(), p.bootstrap && len(p.relaySet) == 0)
	observation.idle = idle
	if idle != nil {
		observation.deathCycle = idle.Target.DeathCycle
	}
	observation.linkDown = p.workerUsesLink(name, worker)
	p.workers[name] = &registration{name: name, addr: addr, worker: worker, observation: observation, instance: instance, agent: agent}
	delete(p.pendingWorkers, name)
	p.loadVersion++
	p.observationChangedLocked()
	p.mu.Unlock()
	if p.restart != nil {
		select {
		case p.restart.authority <- struct{}{}:
		default:
		}
	}
	if w, ok := worker.(interface{ StartHeartbeats(mediaworker.Heartbeats) }); ok {
		w.StartHeartbeats(p)
	}
	return nil
}

// SetRelay replaces the relay after a harness restart. In-flight moves keep
// their routing boundary; the caller of SetRelay must serialize the restart.
func (p *Plane) SetRelay(r Relay) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.relay = r
}

// pick reserves capacity under mu, but never holds mu across store I/O.
func (p *Plane) pick(ctx context.Context, name string, exclude netip.AddrPort) (*registration, error) {
	return p.pickExcluding(ctx, name, map[netip.AddrPort]bool{exclude: true})
}

func (p *Plane) pickExcluding(ctx context.Context, name string, excluded map[netip.AddrPort]bool) (*registration, error) {
	return p.pickCapacity(ctx, name, excluded, false, "")
}

// A lease may appear and its reservation disappear while ListByWorker is in
// flight. Re-read after settlement; otherwise an old list can admit too much.
// No registry lock spans store I/O. Retries have a fixed bound.
func (p *Plane) pickCapacity(ctx context.Context, name string, excluded map[netip.AddrPort]bool, overflow bool, existingID string) (*registration, error) {
	slot := ""
	p.mu.Lock()
	relaySet := len(p.relaySet) > 0
	if c := p.calls[existingID]; c != nil {
		c.stateMu.Lock()
		slot = c.relaySlot
		c.stateMu.Unlock()
	}
	p.mu.Unlock()
	if relaySet && existingID != "" && slot == "" {
		if store, ok := p.store.(sessionstore.RelayAssignments); ok {
			_, assignment, err := store.RelayOwner(ctx, existingID)
			if err != nil && !errors.Is(err, sessionstore.ErrNotFound) {
				return nil, err
			}
			slot = assignment.Slot
		}
	}
	return p.pickCapacityMatching(ctx, name, excluded, overflow, existingID, func(w *registration) bool {
		return p.workerAtRelayLocked(w, slot)
	})
}

// New placement requires the selected pair itself to be joined. Only moves
// and takeover may use another joined slot while a call's slot is unavailable.
func (p *Plane) pickCapacityAtRelay(ctx context.Context, name string, excluded map[netip.AddrPort]bool, slot string) (*registration, error) {
	return p.pickCapacityMatching(ctx, name, excluded, false, "", func(w *registration) bool {
		return len(p.relaySet) == 0 || p.relayPairLocked(w, slot)
	})
}

// atRelay is checked under the registry lock, before and after store sampling.
// overflow marks a recovery: it also ignores the call cap, and takes a worker
// whose status is unread when no other is left.
func (p *Plane) pickCapacityMatching(ctx context.Context, name string, excluded map[netip.AddrPort]bool, overflow bool, existingID string, atRelay func(*registration) bool) (*registration, error) {
	// A capped recovery can reserve the tenure it already owns.
	if p.config.WorkerCallCap == 0 {
		existingID = ""
	}
	for range 32 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		version := p.loadVersion
		fits := func(w *registration) bool {
			k := w.observation.knowledge()
			return (k.eligible || overflow && k.recoveryTarget) && p.hostPlacementLocked(w) && atRelay(w)
		}
		candidates := make([]*registration, 0, len(p.workers))
		for _, w := range p.workers {
			if (name == "" || w.name == name) && fits(w) && !excluded[w.addr] {
				candidates = append(candidates, w)
			}
		}
		p.mu.Unlock()
		loads := make(map[*registration]workerLoad, len(candidates))
		for _, w := range candidates {
			load, err := p.readWorkerLoad(ctx, w, existingID)
			if err != nil {
				return nil, err
			}
			loads[w] = load
		}
		p.mu.Lock()
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if p.config.WorkerCallCap > 0 && version != p.loadVersion {
			p.mu.Unlock()
			continue
		}
		var best *registration
		load, ready, unread := int(^uint(0)>>1), false, false
		for _, w := range candidates {
			if p.workers[w.name] != w || !fits(w) {
				continue
			}
			ready = true
			n := loads[w].leases + loads[w].incoming(w) + w.rollbackSlots
			if !overflow && p.config.WorkerCallCap > 0 && n >= p.config.WorkerCallCap {
				continue
			}
			known := w.observation.knowledge().eligible
			if best != nil && unread == known {
				if known {
					best, load, unread = w, n, false
				}
				continue
			}
			if n < load || n == load && (best == nil || w.name < best.name) {
				best, load, unread = w, n, !known
			}
		}
		if best == nil {
			p.mu.Unlock()
			if ready {
				return nil, ErrAtCapacity
			}
			return nil, ErrNoTarget
		}
		best.reserved++
		p.loadVersion++
		p.mu.Unlock()
		return best, nil
	}
	return nil, fmt.Errorf("controlplane: placement changed during sampling: %w", sessionstore.ErrTransient)
}

func (p *Plane) unreserve(w *registration) {
	p.unreserveCreate(w, "")
}

func (p *Plane) unreserveCreate(w *registration, key string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	delete(w.createKeys, key)
	w.reserved--
	p.loadVersion++
	p.observationChangedLocked()
	close(p.incomingChanged)
	p.incomingChanged = make(chan struct{})
}

func (p *Plane) forget(c *call) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.forgetLocked(c)
}

func (p *Plane) forgetLocked(c *call) {
	if p.calls[c.id] == c {
		if c.observedCleanup != nil {
			// A successor can end while the original call still owes cleanup.
			c.forgottenDuringCleanup = true
		} else {
			delete(p.calls, c.id)
		}
	}
}

// trackedLocked: the registry still holds this call, not a later one with its
// ID. The registry lock is held.
func (p *Plane) trackedLocked(c *call) bool {
	return p.calls[c.id] == c && !c.forgottenDuringCleanup
}

func (p *Plane) lookup(id string) (*call, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	c := p.calls[id]
	if c == nil || c.forgottenDuringCleanup {
		return nil, ErrUnknownCall
	}

	return c, nil
}

func (p *Plane) owner(addr netip.AddrPort) *registration {
	for _, w := range p.workers {
		if w.addr == addr {
			return w
		}
	}

	return nil
}

// Create starts a call on the least-loaded non-draining worker. name can
// pin a worker for a test, but cannot bypass draining.
func (p *Plane) Create(ctx context.Context, offer, name string) (string, string, error) {
	reply, err := p.create(ctx, CreateInput{Caller: "control", Offer: offer, Worker: name}, "", sessionstore.ControlLease{})
	return reply.ID, reply.Answer, err
}

func (p *Plane) create(ctx context.Context, in CreateInput, key string, authority sessionstore.ControlLease) (result mediaworker.CreateReply, createErr error) {
	offer, name := in.Offer, in.Worker
	if p.restart != nil {
		if _, ok := p.store.(sessionstore.MembershipJournal); !ok || p.restart.cleanupJournal == nil {
			return mediaworker.CreateReply{}, ErrNotReady
		}
	}
	if err := p.requireMutationReady(); err != nil {
		return mediaworker.CreateReply{}, err
	}
	if p.producerCoverage != nil && authority.Holder == "" {
		var err error
		authority, err = p.controlLease()
		if err != nil {
			return mediaworker.CreateReply{}, err
		}
	}
	defer func() {
		// With a cold carrier, a reserved call that gets none waits for the media
		// host. Signaling with activation repeats its create every 100 ms, so
		// control refused nothing.
		waits := p.config.CarrierCredentials != nil && in.Wake != nil && in.Wake.Generation != "" && errors.Is(createErr, ErrNoTarget)
		if waits {
			return
		}
		if createErr != nil {
			p.metrics.callErrors.Add(1)
			p.mu.Lock()
			if errors.Is(createErr, ErrAtCapacity) {
				p.refusals["at_capacity"]++
				p.config.Failures.Report(failurereport.CallRefusedAtCapacity)
			} else if errors.Is(createErr, ErrNoTarget) {
				p.refusals["no_target"]++
				p.config.Failures.Report(failurereport.CallRefusedNoTarget)
			}
			p.mu.Unlock()
		} else {
			p.metrics.calls.Add(1)
		}
	}()
	p.mu.Lock()
	attempts := len(p.workers)
	ready := p.readyLocked()
	p.mu.Unlock()

	p.relayPlacement.RLock()
	defer p.relayPlacement.RUnlock()
	slot := ""
	slotErr := ErrNoTarget
	if ready {
		slot, slotErr = p.pickRelay(ctx, "", name)
	}
	if slotErr != nil && !errors.Is(slotErr, ErrNoTarget) {
		return mediaworker.CreateReply{}, slotErr
	}
	excluded := make(map[netip.AddrPort]bool, attempts)
	var w *registration
	var id, answer string
	var createKey string
	var placed sessionstore.Lease
	var carrier *mediaworker.CarrierConfig
	for range max(1, attempts) {
		err := slotErr
		if err == nil {
			w, err = p.pickCapacityAtRelay(ctx, name, excluded, slot)
		}
		if key != "" && p.config.CarrierCredentials != nil && (errors.Is(err, ErrNoTarget) || errors.Is(err, ErrAtCapacity)) {
			placementErr := err
			p.relayPlacement.RUnlock() // a launcher may need to register or enroll the worker
			w, carrier, err = p.coldPlacement(ctx, in)
			p.relayPlacement.RLock()
			if errors.Is(err, errCarrierHostWait) {
				err = ErrNoTarget
			} else if errors.Is(err, ErrNoTarget) {
				err = placementErr
			}
			if carrier != nil {
				slot = ""
			}
		}
		if err != nil {
			return mediaworker.CreateReply{}, err
		}
		keyed, supported := w.worker.(keyedWorker)
		attemptKey := key
		if p.restart != nil && key == "" {
			attemptKey = mediaworker.NewCreateKey()
		}
		scoped := attemptKey != "" && supported && p.restart != nil
		var intent createIntent
		if scoped {
			intent = p.scopedIntent(w, in.binding(), slot, key != "")
			intent.Carrier = carrier != nil
			if p.producerCoverage != nil || intent.Carrier {
				intent.OfferDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(offer)))
			}
			intent.Public, intent.replaces = in.public, in.failed
			if in.Wake != nil {
				res := *in.Wake
				res.Dispatched = true // persisted only by the atomic begin operation
				intent.Wake = &res
			}
			if intent.Instance == "" {
				// In-process registrations may not have a heartbeat identity.
				if local, ok := w.worker.(interface {
					StatusSnapshot() mediaworker.WorkerStatus
				}); ok {
					intent.Instance = local.StatusSnapshot().Instance
				}
			}
			if intent.Instance == "" {
				if in.Wake != nil {
					p.unreserve(w)
					return mediaworker.CreateReply{}, ErrNoTarget
				}
				if key == "" {
					// A directly registered HTTP worker may precede its first
					// heartbeat. Bind its process identity before dispatch.
					remote, ok := w.worker.(*RemoteWorker)
					if !ok {
						p.unreserve(w)
						return mediaworker.CreateReply{}, ErrCreateNotSent
					}
					status, statusErr := remote.Status(ctx)
					if statusErr != nil || status.Instance == "" || status.Address != w.addr {
						p.unreserve(w)
						if errors.Is(statusErr, privateapi.ErrUncertain) {
							statusErr = errors.Unwrap(statusErr)
						}
						return mediaworker.CreateReply{}, errors.Join(ErrCreateNotSent, statusErr)
					}
					intent.Instance = status.Instance
				}
			}
			if intent.Instance == "" {
				// Keep a placement refusal through the caller's retry window.
				intent.Disposition = "not_sent"
				err = p.putControlRecord(ctx, authority, key, intent)
				if err == nil {
					err = ErrCreateNotSent
				}
			} else {
				createKey, err = p.startCreateIntent(ctx, w, attemptKey, intent, authority)
			}
		} else if attemptKey != "" {
			err = ErrNoTarget
		} else {
			createKey, err = p.startCreateIntent(ctx, w, "create:"+randomToken(), createIntent{}, authority)
		}
		if err != nil {
			p.unreserve(w)
			if errors.Is(err, sessionstore.ErrDispatchFenced) {
				return mediaworker.CreateReply{}, p.waitForRetirement(ctx, authority, attemptKey, in)
			}
			return mediaworker.CreateReply{}, err
		}
		createCtx := sessionstore.WithCreateReservation(ctx, createKey)
		placed = sessionstore.Lease{}
		if scoped {
			var reply mediaworker.CreateReply
			request := mediaworker.CreateRequest{Carrier: carrier, Instance: intent.Instance, Offer: offer, Reservation: createKey, Binding: intent.Binding, RelaySlot: slot, Target: w.addr}
			if p.producerCoverage != nil || carrier != nil {
				request.Authority = authority
			}
			reply, err = dispatchScopedCreate(createCtx, keyed, intent, request)
			id, answer, placed = reply.ID, reply.Answer, reply.Lease
			if err == nil && (reply.Answer == "" || reply.ID == "" || reply.Lease.SessionID != reply.ID || reply.Lease.Worker != p.ownerID(w) || reply.Lease.Epoch == 0) {
				err = mediaworker.ErrCreatePending
			}
		} else if worker, ok := w.worker.(relayChangeWorker); ok && slot != "" {
			id, answer, placed, err = worker.CreateSessionAtRelay(createCtx, offer, slot)
		} else if worker, ok := w.worker.(interface {
			CreateSessionWithLease(context.Context, string) (string, string, sessionstore.Lease, error)
		}); ok {
			id, answer, placed, err = worker.CreateSessionWithLease(createCtx, offer)
		} else {
			id, answer, err = w.worker.CreateSession(createCtx, offer)
		}
		if finishErr := p.finishDispatchedCreate(createKey, w, placed, err); finishErr != nil {
			return mediaworker.CreateReply{}, finishErr
		}
		if err == nil {
			break
		}
		p.unreserveCreate(w, createKey)
		// Only the worker's definite draining refusal proves nothing was
		// accepted. Never replay uncertain, canceled, timed-out or unknown
		// create outcomes, even if they also wrap the draining sentinel.
		if key != "" || !errors.Is(err, mediaworker.ErrDraining) || errors.Is(err, privateapi.ErrUncertain) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return mediaworker.CreateReply{}, err
		}
		excluded[w.addr] = true
		name = "" // A raced pinned create may use a different live worker.
		w = nil
	}
	if w == nil {
		return mediaworker.CreateReply{}, ErrNoTarget
	}
	defer p.unreserveCreate(w, createKey)

	observed := placed
	if placed.Epoch == 0 {
		placed = sessionstore.Lease{SessionID: id, Worker: p.ownerID(w)}
		observed = placed
		if lease, err := p.store.Get(ctx, id); err == nil {
			observed = lease
		}
	}
	if carrier != nil {
		slot = "turn:" + id
	}
	p.adoptCreatedCall(observed, slot)
	return mediaworker.CreateReply{ID: id, Answer: answer, Lease: placed}, nil
}

// End waits for a move already in progress, then hangs up the current owner.
func (p *Plane) End(ctx context.Context, id string) error {
	if err := p.requireMutationReady(); err != nil {
		return err
	}
	return p.end(ctx, id, nil)
}
func (p *Plane) end(ctx context.Context, id string, expected *sessionstore.Lease) (endErr error) {
	c, err := p.lookup(id)
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terminal {
		if c.hungUp.Load() {
			return nil
		}
		return sessionstore.ErrNotFound
	}

	lease, err := p.store.Get(ctx, id)
	if err != nil {
		if errors.Is(err, sessionstore.ErrEnded) {
			p.expiredLocked(ctx, c)
			return nil
		}
		if errors.Is(err, sessionstore.ErrNotFound) {
			p.expiredLocked(ctx, c)
		}

		return err
	}

	if expected != nil && !sameTenure(lease, *expected) {
		return sessionstore.ErrLeaseLost
	}
	p.mu.Lock()
	w := p.leaseOwnerLocked(lease.Worker)
	p.mu.Unlock()
	if w == nil {
		return ErrUnknownCall
	}

	if err := p.beginIntent(ctx, c, "end", lease); err != nil {
		return err
	}
	defer func() {
		if endErr == nil {
			p.finishIntent(c)
		}
	}()
	if err := w.worker.EndSession(id); err != nil {
		if errors.Is(err, mediaworker.ErrUnknownSession) {
			// Fencing may remove ownership after End's first read. A worker's
			// missing session does not prove that an explicit hangup ended it.
			current, readErr := p.store.Get(ctx, id)
			if errors.Is(readErr, sessionstore.ErrEnded) {
				p.expiredLocked(ctx, c)
				return nil
			}
			if errors.Is(readErr, sessionstore.ErrNotFound) {
				p.expiredLocked(ctx, c)
				return err
			}
			if readErr != nil {
				return readErr
			}
			if current.Worker != lease.Worker || current.Epoch != lease.Epoch {
				c.rememberLease(current)
				return sessionstore.ErrLeaseLost
			}
			if p.store.Release(ctx, lease) == nil {
				// Release is a successful no-op for a stale or expired token. A
				// committed marker, not a nil reply alone, proves a normal end.
				_, releaseReadErr := p.store.Get(ctx, id)
				if errors.Is(releaseReadErr, sessionstore.ErrEnded) {
					if err := p.finishEndedCall(ctx, c, lease); err != nil {
						return err
					}
				} else if errors.Is(releaseReadErr, sessionstore.ErrNotFound) {
					p.expiredLocked(ctx, c)
				}
			}
		}

		return err
	}
	// EndSession closes the worker even when its best-effort store release
	// fails. Commit the explicit hangup ourselves with the retained fenced token;
	// a stale release cannot remove a successor's ownership.
	releaseErr := p.store.Release(ctx, lease)
	current, readErr := p.store.Get(ctx, id)
	if errors.Is(readErr, sessionstore.ErrEnded) {
		return p.finishEndedCall(ctx, c, lease)
	}
	if errors.Is(readErr, sessionstore.ErrNotFound) {
		p.expiredLocked(ctx, c)
		return readErr
	}
	if readErr != nil {
		return readErr
	}
	c.rememberLease(current)
	if !sameTenure(current, lease) {
		return sessionstore.ErrLeaseLost
	}
	if releaseErr != nil {
		return releaseErr
	}
	return fmt.Errorf("controlplane: end release unconfirmed: %w", sessionstore.ErrTransient)
}

func (p *Plane) finishEndedCall(ctx context.Context, c *call, lease sessionstore.Lease) error {
	if err := p.finishCarrierHangup(ctx, lease); err != nil {
		return err
	}
	if (c.deferredLoss != nil || c.pendingRelayLoss != "") && sameTenure(c.lossLease, lease) {
		// The hangup ended the call before its loss could. Only the cleanup of
		// that loss is still owed. It clears the intent, and it can retry.
		c.deferredLoss, c.pendingRelayLoss = nil, ""
		c.hungUp.Store(true)
		p.cleanupExpired(ctx, c)
		return nil
	}
	if p.restart != nil && p.restart.cleanupJournal != nil {
		if err := p.retireMember(ctx, lease, nil); err != nil {
			return err
		}
	} else {
		p.deleteFrames(c.id)
	}
	p.mu.Lock()
	c.stateMu.Lock()
	if c.lease.Epoch <= lease.Epoch {
		c.hungUp.Store(true)
		p.forgetLocked(c)
	}
	c.stateMu.Unlock()
	p.mu.Unlock()
	p.finishIntent(c)
	return nil
}

// MoveResult records coordination timings; the harness measures media gaps
// separately at the caller.
type MoveResult struct {
	SnapshotAge        time.Duration               `json:"snapshot_age,omitempty"`
	CheckpointStoredAt time.Time                   `json:"checkpoint_stored_at"`
	CheckpointAge      time.Duration               `json:"checkpoint_age,omitempty"`
	Checkpoint         mediaworker.CheckpointState `json:"checkpoint"`
	CheckpointPolicy   string                      `json:"checkpoint_policy,omitempty"`
	SequenceMargin     uint16                      `json:"sequence_margin,omitempty"`
	SRTCPIndexMargin   uint32                      `json:"srtcp_index_margin,omitempty"`
	Kind               string                      `json:"kind"`
	DetectedAt         time.Time                   `json:"detected_at,omitempty"`
	LastHeartbeat      time.Time                   `json:"last_heartbeat,omitempty"`
	LossCause          string                      `json:"loss_cause,omitempty"`
	Lost               bool                        `json:"lost,omitempty"`
	ID                 string                      `json:"id"`
	From               string                      `json:"from"`
	To                 string                      `json:"to"`
	Start              time.Time                   `json:"start"`
	End                time.Time                   `json:"end"`
	Result             mediaworker.HandoverResult  `json:"result"`
	// Error is empty on success, otherwise the per-call drain/move failure.
	Error string `json:"error,omitempty"`
}

// Move waits within a bounded budget for Control and fails fast against
// another move or drain. Empty to picks
// the least-loaded non-draining worker other than the current owner.
func (p *Plane) Move(ctx context.Context, id, to string) (res MoveResult, moveErr error) {
	if err := p.requireMutationReady(); err != nil {
		return res, err
	}
	if !movediag.Enabled() {
		return p.moveRequest(ctx, id, to)
	}
	ctx = movediag.Begin(ctx)
	event := movediag.NewEvent(ctx, "move", "planned_move")
	defer func() { res.Result.MoveDiagnosticID = movediag.ID(ctx); movediag.Default.Finish(event, moveErr != nil) }()
	return p.moveRequest(ctx, id, to)
}

func (p *Plane) moveRequest(ctx context.Context, id, to string) (MoveResult, error) {
	c, err := p.lookup(id)
	if err != nil {
		return MoveResult{}, err
	}

	if err := c.lockOperator(ctx, false); err != nil {
		return MoveResult{}, err
	}
	defer c.mu.Unlock()
	if c.terminal {
		return MoveResult{}, ErrUnknownCall
	}

	lease, err := p.store.Get(ctx, id)
	if err != nil {
		return MoveResult{}, err
	}

	source, err := p.ownerAddress(lease.Worker)
	if err != nil {
		return MoveResult{}, err
	}
	if err := p.waitWorkerLink(ctx, source); err != nil {
		return MoveResult{}, err
	}

	target, err := p.pickCapacity(ctx, to, map[netip.AddrPort]bool{source: true}, false, id)
	if err != nil {
		return MoveResult{}, err
	}
	defer p.unreserve(target)

	return p.recovery.moveLocked(ctx, c, lease, target)
}

// Keep Drain's historical HTTP 500 for an unknown worker while retaining a
// typed not-found cause and a worker-specific diagnostic. The private mark
// endpoint explicitly returns 404 for this same lookup failure.
type unknownWorkerError struct{ error }

func (e *unknownWorkerError) Unwrap() error { return e.error }

// MarkDraining is an idempotent placement fence. It does not wait for
// reservations, acquire call locks or drain slots, or move any sessions.
func (p *Plane) MarkDraining(name string) error {
	if err := p.requireMutationReady(); err != nil {
		return err
	}
	_, err := p.markDraining(name, false)
	return err
}

// markDraining records an operator's mark durably. The mark of a worker's own
// shutdown (self) ends with the process that set it, so it stays in memory: a
// restarted control reads it from that process. Without a known process it
// cannot end by itself and is kept like an operator's.
func (p *Plane) markDraining(name string, self bool) (*registration, error) {
	if p.dynamicWorkerName(name) {
		p.joinMu.Lock()
		defer p.joinMu.Unlock()
	}
	stopping := ""
	p.mu.Lock()
	known := p.workers[name]
	if self && known != nil {
		stopping = known.processInstanceLocked()
	}
	p.mu.Unlock()
	if known == nil {
		return nil, &unknownWorkerError{fmt.Errorf("controlplane: unknown worker %q: %w", name, sessionstore.ErrNotFound)}
	}
	if p.restart != nil && stopping == "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := p.controlRecord(ctx, "drain:"+name, true); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.workers[name]
	if w == nil {
		return nil, &unknownWorkerError{fmt.Errorf("controlplane: unknown worker %q: %w", name, sessionstore.ErrNotFound)}
	}
	changed := !w.observation.knowledge().draining
	if stopping != "" {
		w.observation.markStopping(stopping)
	} else {
		w.operatorDraining = true
		w.observation.markDraining()
	}
	if changed {
		p.observationChangedLocked()
	}
	return w, nil
}

// Drain blocks new selections immediately. Existing calls move concurrently,
// at most drainParallelism at a time: a call waiting its turn keeps flowing
// on the old worker, so running more moves than there are CPUs would only
// lengthen every held call's gap. Reservations keep concurrent selections
// balanced. With no destination it
// moves nothing. It marks draining before waiting up to one second for
// incoming reservations, then includes those calls in the drain.
func (p *Plane) Drain(ctx context.Context, name string) ([]MoveResult, error) {
	return p.drain(ctx, name, nil, false)
}

// A non-nil source is an already fenced automatic rebind, not an operator drain.
// self is the worker's own shutdown.
func (p *Plane) drain(ctx context.Context, name string, source *registration, self bool) (moves []MoveResult, drainErr error) {
	if err := p.requireMutationReady(); err != nil {
		return nil, err
	}
	defer func() {
		if drainErr != nil {
			p.metrics.drainErrors.Add(1)
			p.config.Failures.Report(failurereport.DrainFailed)
		} else {
			p.metrics.drains.Add(1)
		}
	}()
	w := source
	if w == nil {
		var err error
		w, err = p.markDraining(name, self)
		if err != nil {
			return nil, err
		}
	}
	if err := p.waitWorkerLink(ctx, w.addr); err != nil {
		return nil, err
	}

	p.mu.Lock()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()

	for w.reserved != 0 {
		changed := p.incomingChanged
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, errors.New("controlplane: draining; incoming work did not finish within one second")
		}

		p.mu.Lock()
	}

	p.mu.Unlock()
	leases, err := p.store.ListByWorker(ctx, p.ownerID(w))
	if err != nil {
		return nil, err
	}
	type job struct {
		lease  sessionstore.Lease
		target *registration
		c      *call
		err    error
	}

	jobs := make([]job, 0, len(leases))
	for _, lease := range leases {
		p.mu.Lock()
		c := p.calls[lease.SessionID]
		p.mu.Unlock()
		// Do not promise a second destination slot for a call whose operator
		// already owns coordination. Keep its typed partial outcome while
		// leaving capacity available to the other calls in this drain.
		if p.config.WorkerCallCap > 0 && c != nil && c.operatorInProgress() {
			jobs = append(jobs, job{lease: lease, c: c, err: ErrMoveInProgress})
			continue
		}
		target, pickErr := p.pickCapacity(ctx, "", map[netip.AddrPort]bool{w.addr: true}, false, lease.SessionID)
		if pickErr != nil {
			for _, j := range jobs {
				if j.target != nil {
					p.unreserve(j.target)
				}
			}
			return nil, pickErr
		}

		jobs = append(jobs, job{lease: lease, target: target, c: c})
	}
	results := make([]MoveResult, len(jobs))
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, drainParallelism())
	for i, j := range jobs {
		wg.Go(func() {
			results[i] = MoveResult{ID: j.lease.SessionID, From: w.name}
			if j.target != nil {
				defer p.unreserve(j.target)
				results[i].To = j.target.name
			}
			defer func() {
				if errs[i] != nil {
					results[i].Error = errs[i].Error()
				}
			}()
			if j.err != nil {
				errs[i] = j.err
				return
			}
			sem <- struct{}{}
			defer func() { <-sem }()

			if j.c == nil {
				errs[i] = ErrUnknownCall
				return
			}

			if err := j.c.lockOperator(ctx, false); err != nil {
				errs[i] = err
				return
			}
			defer j.c.mu.Unlock()

			// Re-read after taking the move lock: a completed move may have changed
			// the owner since Drain listed the leases.
			current, err := p.store.Get(ctx, j.lease.SessionID)
			if err != nil {
				errs[i] = err
				return
			}
			if current.Worker != p.ownerID(w) || current.Epoch != j.lease.Epoch {
				errs[i] = sessionstore.ErrLeaseLost
				return
			}

			results[i], errs[i] = p.recovery.moveLocked(ctx, j.c, current, j.target)
		})
	}
	wg.Wait()
	return results, errors.Join(errs...)
}

// WorkerStatus describes one registered worker and its live lease count.
type WorkerStatus struct {
	Link            *WorkerLinkStatus `json:"worker_link,omitempty"`
	Name            string            `json:"name"`
	Address         netip.AddrPort    `json:"address"`
	Draining        bool              `json:"draining"`
	Recovering      bool              `json:"recovering"`
	Dead            bool              `json:"dead"`
	LivenessUnknown bool              `json:"liveness_unknown,omitempty"`
	LastHeartbeat   time.Time         `json:"last_heartbeat"`
	Calls           int               `json:"call_count"`
	// RelayPairEpochs names slots acknowledged by the current worker process at the current relay epoch.
	RelayPairEpochs map[string]uint64 `json:"relay_pair_epochs,omitempty"`
}

// CallStatus describes current lease ownership and successful moves.
type CallStatus struct {
	ID            string         `json:"id"`
	Owner         string         `json:"owner"`
	Address       netip.AddrPort `json:"owner_address"`
	Epoch         uint64         `json:"lease_epoch"`
	LastMove      *time.Time     `json:"last_move"`
	MoveCount     uint64         `json:"move_count"`
	TakeoverCount uint64         `json:"takeover_count"`
	LastMoveKind  string         `json:"last_move_kind"`
	// Relay is set only with a configured relay set.
	Relay *CallRelayStatus `json:"relay,omitempty"`
	// LastMoveStart is the control-clock start of the last completed move when it was planned.
	LastMoveStart *time.Time `json:"last_move_start,omitempty"`
}

// RelayStatus describes placement eligibility and live calls on a named slot.
type RelayStatus struct {
	Name     string `json:"name"`
	Draining bool   `json:"draining"`
	Lost     bool   `json:"lost"`
	Pending  bool   `json:"pending"`
	Error    string `json:"error,omitempty"`
	Calls    int    `json:"call_count"`
}

// Status is the HTTP view of workers, relays and live calls.
type Status struct {
	Rebuild          *RebuildStatus     `json:"rebuild,omitempty"`
	Workers          []WorkerStatus     `json:"workers"`
	Relays           []RelayStatus      `json:"relays,omitempty"`
	Calls            []CallStatus       `json:"calls"`
	Takeovers        []MoveResult       `json:"takeovers"`
	LostCount        uint64             `json:"lost_count"`
	Ready            bool               `json:"ready"`
	Pool             PoolSample         `json:"pool"`
	SessionStoreKeys KeyInventoryStatus `json:"session_store_keys"`
	// StoreRequirements is the check control made when it started.
	StoreRequirements *sessionstore.Requirements `json:"store_requirements,omitempty"`
}

// Status lists live calls and reconciles definitive ownership loss.
func (p *Plane) Status(ctx context.Context) (Status, error) {
	inventory := p.keyInventoryStatus(ctx)
	_ = p.SamplePool(ctx)
	p.mu.Lock()
	workers := make([]*registration, 0, len(p.workers))
	for _, w := range p.workers {
		workers = append(workers, w)
	}
	// Copy registry flags here; metadata uses its own brief lock below.
	status := Status{SessionStoreKeys: inventory, StoreRequirements: p.config.StoreRequirements, Workers: []WorkerStatus{}, Calls: []CallStatus{}, Takeovers: p.recentTakeovers(), LostCount: p.lostCount}
	for _, w := range workers {
		knowledge := w.observation.knowledge()
		worker := WorkerStatus{Link: p.linkStatusLocked(w), Name: w.name, Address: w.addr, Draining: knowledge.draining, Dead: knowledge.dead, LivenessUnknown: knowledge.livenessUnknown, Recovering: knowledge.recovering, LastHeartbeat: knowledge.lastHeartbeat}
		for slot, binding := range p.relaySet {
			if p.relayPairLocked(w, slot) {
				if worker.RelayPairEpochs == nil {
					worker.RelayPairEpochs = make(map[string]uint64)
				}
				worker.RelayPairEpochs[slot] = binding.epoch
			}
		}
		status.Workers = append(status.Workers, worker)
	}

	calls := make(map[string]*call, len(p.calls))
	for id, c := range p.calls {
		calls[id] = c
	}
	relays := len(p.relaySet) > 0
	p.mu.Unlock()
	for _, c := range calls {
		p.mu.Lock()
		terminal := c.terminal
		p.mu.Unlock()
		if terminal {
			continue
		}
		// Sample completed-move metadata before reading authoritative ownership.
		// An in-flight transfer may advance the lease before its move completes;
		// the next poll will include that move's metadata. Live polling never takes
		// the coordination lock, so it cannot reject a real move. Missing
		// ownership uses TryLock and an authoritative recheck for termination.
		c.stateMu.Lock()
		cs := CallStatus{ID: c.id, LastMove: c.lastMove, LastMoveStart: c.lastMoveStart, MoveCount: c.moveCount, TakeoverCount: c.takeoverCount, LastMoveKind: c.lastMoveKind}
		c.stateMu.Unlock()
		lease, err := p.statusLease(ctx, c.id)
		if errors.Is(err, sessionstore.ErrNotFound) || errors.Is(err, sessionstore.ErrEnded) {
			if c.mu.TryLock() {
				p.expiredLocked(ctx, c)
				c.mu.Unlock()
			}
			continue
		}
		if err != nil {
			return Status{}, err
		}

		if relays {
			if cs.Relay, err = p.relayStatus(ctx, c.id); err != nil {
				return Status{}, err
			}
		}
		c.rememberLease(lease)
		cs.Owner, cs.Epoch = lease.Worker.Name, lease.Epoch
		p.mu.Lock()
		if w := p.leaseOwnerLocked(lease.Worker); w != nil {
			cs.Address = w.addr
		}
		p.mu.Unlock()

		status.Calls = append(status.Calls, cs)
	}
	dispatchOpen := p.dispatchOpen(ctx)
	p.mu.Lock()
	// Revalidate every sampled call at the same cut as terminal accounting.
	// A later lease read can block after an earlier call was assembled, and
	// terminal remains true even when cleanup clears cleanupPending.
	live := status.Calls[:0]
	for _, cs := range status.Calls {
		c := calls[cs.ID]
		if p.calls[cs.ID] == c && c.liveAtEpochLocked(cs.Epoch) {
			live = append(live, cs)
		}
	}
	status.Calls = live
	status.Rebuild = p.rebuildStatusLocked()
	status.Ready, status.Pool = dispatchOpen && p.readyLocked(), p.poolLocked(time.Now())
	status.Takeovers, status.LostCount = p.recentTakeovers(), p.lostCount
	for name, binding := range p.relaySet {
		status.Relays = append(status.Relays, RelayStatus{Name: name, Draining: binding.draining, Lost: binding.lost, Pending: binding.pending, Error: binding.admissionError})
	}
	p.mu.Unlock()
	counts := make(map[string]int, len(status.Workers))
	relayCounts := make(map[string]int, len(status.Relays))
	for _, cs := range status.Calls {
		counts[cs.Owner]++
		if cs.Relay != nil {
			relayCounts[cs.Relay.Slot]++
		}
	}
	for i := range status.Workers {
		status.Workers[i].Calls = counts[status.Workers[i].Name]
	}
	for i := range status.Relays {
		status.Relays[i].Calls = relayCounts[status.Relays[i].Name]
	}
	sort.Slice(status.Relays, func(i, j int) bool { return status.Relays[i].Name < status.Relays[j].Name })
	sort.Slice(status.Workers, func(i, j int) bool { return status.Workers[i].Name < status.Workers[j].Name })
	sort.Slice(status.Calls, func(i, j int) bool { return status.Calls[i].ID < status.Calls[j].ID })
	return status, nil
}

// The registry lock protects terminal accounting and the attached cleanup.
func (c *call) liveAtEpochLocked(epoch uint64) bool {
	return !c.terminal && !c.hungUp.Load() && !c.forgottenDuringCleanup && (c.observedCleanup == nil || epoch > c.observedCleanup.Lease.Epoch)
}

// Redis can refuse fresh sockets briefly while draining connections queued
// during an outage. Status retries only authoritative reads, never effects or
// cached ownership, within a bounded part of the private HTTP request budget.
func (p *Plane) statusLease(ctx context.Context, id string) (sessionstore.Lease, error) {
	if p.restart == nil {
		return p.store.Get(ctx, id)
	}
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for {
		lease, err := p.store.Get(bounded, id)
		if !errors.Is(err, sessionstore.ErrTransient) || bounded.Err() != nil {
			return lease, err
		}
		if !restartWait(bounded, 100*time.Millisecond) {
			return lease, err
		}
	}
}

// drainParallelism bounds the moves a drain runs at once: one per CPU the
// process may use, at most 16.
func drainParallelism() int {
	return min(max(runtime.GOMAXPROCS(0), 1), 16)
}
