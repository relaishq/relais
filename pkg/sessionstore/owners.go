// Package sessionstore keeps fenced session ownership outside the media
// workers, together with their resumable state blobs. Each ownership change
// advances an epoch, so an old worker can
// neither renew nor release its successor's lease. Transitions compare the
// owner and epoch atomically across both Memory and Redis.
// The session ID is the worker's ICE username fragment, read by the relay
// from the caller's binding requests.
//
// PutState atomically checks an unexpired owner/epoch and copies the blob.
// GetState returns an isolated copy; Transfer retains it. Matching Release
// and expiry delete both lease and blob. Stale puts return ErrLeaseLost and
// stale releases cannot delete a successor's state. Memory stores copies in
// process; Redis seals state with AES-256-GCM.
package sessionstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	// ErrNotFound means no live lease exists, including an expired lease.
	ErrNotFound = errors.New("sessionstore: session not found")
	// ErrEnded means a matching live tenure was explicitly released. Get returns
	// its owner/epoch until the release tombstone expires, never a live lease.
	// It also matches ErrNotFound; callers distinguishing ends check it first.
	ErrEnded = fmt.Errorf("sessionstore: session ended: %w", ErrNotFound)
	// ErrLeaseHeld means Claim found an existing record, even if expired.
	ErrLeaseHeld = errors.New("sessionstore: lease held")
	// ErrLeaseLost means an epoch or owner is stale, or the lease expired.
	ErrLeaseLost = errors.New("sessionstore: lease lost")
)

// EndedRetention exceeds the detector window and ordinary transient outages.
const EndedRetention = 5 * time.Minute

// Lease identifies one tenure of a session's private relay-leg owner.
type Lease struct {
	SessionID string    `json:"session_id"`
	Worker    OwnerID   `json:"worker"`
	Epoch     uint64    `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at"`
	// CreateReservation identifies the placement that claimed this tenure.
	// Reconciliation reads it from the live lease or its worker index. It grants no ownership.
	CreateReservation string `json:"-"`
}

type createReservationKey struct{}

// WithCreateReservation associates a worker's Claim with the incoming create.
func WithCreateReservation(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, createReservationKey{}, key)
}

// CreateReservation returns the placement key for this request, if any.
func CreateReservation(ctx context.Context) string {
	key, _ := ctx.Value(createReservationKey{}).(string)
	return key
}

// Owners is the ownership lookup used on the relay's asynchronous path.
type Owners interface {
	// Owner returns the live worker identity, or ErrNotFound after expiry.
	Owner(ctx context.Context, sessionID string) (OwnerID, error)
}

// RouteAuthority verifies a controller's current epoch on the store clock.
// Epoch zero is valid only before a controller has ever claimed authority.
type RouteAuthority interface {
	CheckRouteAuthority(context.Context, uint64) error
}

// Store transitions are atomic compare-and-set operations. Expired leases
// cannot renew or transfer. Claim refuses any existing record, including an
// expired one. Lookups prune their session; listing prunes only the listed
// worker. Redis metadata also expires after configured retention. After pruning,
// the ID can be claimed again with a fresh global epoch. This does not resume or recover
// the expired session. Stale release is ignored, and epochs strictly increase
// on reclaim.
type Store interface {
	Owners
	RouteAuthority

	// Clock reads the clock of the node storing this session ID, never a
	// worker clock or a randomly selected Cluster node.
	Clock(context.Context, string) (time.Time, error)
	// Checkpoint verifies that state is still the latest blob and returns its
	// successful write time and age using that same clock.
	Checkpoint(context.Context, string, []byte) (Checkpoint, error)

	// PutState atomically checks the current unexpired lease and replaces the
	// resumable blob. Stale writers receive ErrLeaseLost. Bytes are copied.
	// Redis rejects a delayed superseded put with ErrStateSuperseded; that
	// error does not revoke the current lease.
	PutState(ctx context.Context, lease Lease, state []byte) error

	// GetState returns a copy of the latest blob for a live lease, or
	// ErrNotFound when there is no snapshot. Transfer preserves the blob.
	GetState(ctx context.Context, sessionID string) ([]byte, error)

	// Claim creates a lease for an unknown session. Any existing record,
	// including an expired one, returns ErrLeaseHeld. It never transfers a
	// recorded lease to a new owner. Expired records are pruned by lookups
	// and listing; claiming an ID after pruning receives a fresh global epoch.
	Claim(ctx context.Context, sessionID string, worker OwnerID, ttl time.Duration) (Lease, error)

	// Renew extends expiry only for the current unexpired owner and epoch.
	// A stale or expired token returns ErrLeaseLost.
	Renew(ctx context.Context, lease Lease, ttl time.Duration) (Lease, error)

	// Transfer atomically changes an unexpired lease's owner and increases
	// its epoch. A stale token returns ErrLeaseLost without changing anything.
	Transfer(ctx context.Context, from Lease, to OwnerID, ttl time.Duration) (Lease, error)

	// Get returns the current unexpired lease, ErrEnded with its released token,
	// or ErrNotFound. Expired records
	// can be deleted here; the old token remains invalid after any new claim.
	Get(ctx context.Context, sessionID string) (Lease, error)

	// Release removes only the matching owner and epoch. A live matching release
	// also retains an ended tombstone for EndedRetention. Stale release is a
	// successful no-op, including when the address has become owner again.
	Release(ctx context.Context, lease Lease) error

	// ListByWorker returns only unexpired leases, pruning expired records only
	// for the listed worker. Redis metadata also expires after retention.
	ListByWorker(ctx context.Context, worker OwnerID) ([]Lease, error)
}

// WorkerIndexRefresher is optional for stores with expiring worker indexes.
// The worker calls it once per renewal tick, alongside the lease renewals.
// Index lifetime must not depend on best-effort per-session repair jobs.
type WorkerIndexRefresher interface {
	RefreshWorkerIndex(context.Context, OwnerID, time.Duration) error
}

// Memory is a single-process store. Use NewMemory, not its zero value.
type Memory struct {
	usageConfig
	usage              memoryUsage
	createAnswers      map[string]publicAnswer // encrypted replies, removed with their journal rows
	idleRelays         map[string]*relayIdleSlot
	idleRelayHeader    RelayIdleProposal // generation and sequence of idleRelays; Slot unused
	retiringWorkers    map[string]bool
	retiringRelays     map[RelayIdleReceipt]bool
	relayRejoins       map[string]map[string]string // slot -> stopped instance -> fresh instance
	idleSequence       uint64
	idleProposed       bool
	idleProposer       uint64 // control epoch that last proposed or adopted
	wakeGeneration     string
	wakes              map[string]wakeEntry
	controlLease       ControlLease
	cleanupRecords     map[string]json.RawMessage
	liveMembers        map[string]string
	createRecords      map[string]json.RawMessage
	controlRecords     map[string]json.RawMessage
	controlIntents     map[string]ControlIntent
	relayLeases        map[string]RelayLease
	carriers           map[string]CarrierRecord
	relayAssignments   map[string]RelayAssignment
	relayConfirmations map[string][3]string // mode, encoded attempt, encoded episode
	relayCommits       map[string]RelayCommit
	mu                 sync.RWMutex
	leases             map[string]Lease
	ended              map[string]terminalLease // ExpiresAt is the cleanup retention deadline
	endedPruneAt       time.Time
	componentRecords   map[string]componentRecord
	componentCrypto    *Redis
	componentSequence  uint64
	states             map[string][]byte
	checkpoints        map[string]Checkpoint
	routes             map[routeKey]Route
	routeNominations   map[routeSessionKey]Route
	routeSessions      map[string]map[routeKey]struct{}
	epoch              uint64 // global; no per-session history survives release
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty in-memory fenced store.
func NewMemory() *Memory {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	return &Memory{componentRecords: make(map[string]componentRecord), componentCrypto: &Redis{keysByID: map[byte][]byte{0: key}}, leases: make(map[string]Lease), ended: make(map[string]terminalLease), states: make(map[string][]byte), checkpoints: make(map[string]Checkpoint), routes: make(map[routeKey]Route), routeNominations: make(map[routeSessionKey]Route), routeSessions: make(map[string]map[routeKey]struct{})}
}

func valid(id string, worker OwnerID, ttl time.Duration) bool {
	return id != "" && worker.IsValid() && ttl > 0
}

func same(a, b Lease) bool {
	return a.SessionID == b.SessionID && a.Worker == b.Worker && a.Epoch == b.Epoch
}

func (m *Memory) next(id string, worker OwnerID, ttl time.Duration, reservation string) Lease {
	delete(m.ended, id)
	m.epoch++
	lease := Lease{SessionID: id, Worker: worker, Epoch: m.epoch, ExpiresAt: time.Now().Add(ttl), CreateReservation: reservation}
	m.leases[id] = lease
	return lease
}

// Claim implements Store.
func (m *Memory) Claim(ctx context.Context, id string, worker OwnerID, ttl time.Duration) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	if !valid(id, worker, ttl) {
		return Lease{}, errors.New("sessionstore: claim needs a session ID, owner ID and positive TTL")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.leases[id]; ok {
		return Lease{}, ErrLeaseHeld
	}

	return m.claimLocked(ctx, id, worker, ttl), nil
}

func (m *Memory) claimLocked(ctx context.Context, id string, worker OwnerID, ttl time.Duration) Lease {
	delete(m.carriers, id)
	delete(m.componentRecords, id)
	delete(m.relayAssignments, id)
	delete(m.relayConfirmations, id)
	delete(m.relayCommits, id)
	return m.next(id, worker, ttl, CreateReservation(ctx))
}

// Renew implements Store.
func (m *Memory) Renew(ctx context.Context, lease Lease, ttl time.Duration) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	if ttl <= 0 {
		return Lease{}, errors.New("sessionstore: positive TTL required")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	current, ok := m.leases[lease.SessionID]
	if !ok || !same(current, lease) || !time.Now().Before(current.ExpiresAt) {
		return Lease{}, ErrLeaseLost
	}

	current.ExpiresAt = time.Now().Add(ttl)
	m.leases[lease.SessionID] = current
	return current, nil
}

// Transfer implements Store.
func (m *Memory) Transfer(ctx context.Context, from Lease, to OwnerID, ttl time.Duration) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	if !valid(from.SessionID, to, ttl) || from.Worker == to {
		return Lease{}, errors.New("sessionstore: transfer needs a different valid worker and positive TTL")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	current, ok := m.leases[from.SessionID]
	if !ok || !same(current, from) || !time.Now().Before(current.ExpiresAt) {
		return Lease{}, ErrLeaseLost
	}

	if rec, ok := m.carriers[from.SessionID]; ok && rec.Release != CarrierReleased {
		return Lease{}, ErrRelayTransition
	}
	if intent, ok := ctx.Value(transitionIntentKey{}).(transitionIntent); ok {
		record, exists := m.controlIntents[from.SessionID]
		if !exists || record.Token != intent.Token || intent.ID != from.SessionID {
			return Lease{}, ErrLeaseLost
		}
		record.Candidate = &Lease{SessionID: from.SessionID, Worker: to, Epoch: m.epoch + 1}
		m.controlIntents[from.SessionID] = record
	}
	m.forgetRoutes(from.SessionID)
	return m.next(from.SessionID, to, ttl, ""), nil
}

type terminalLease struct {
	Lease
	assignment RelayAssignment
	relaySlot  string
	ended      bool // an explicit release, as opposed to lease expiry
}

// Keep the last committed slot with its exact tenure for terminal route
// cleanup. The receipt confers no ownership or permission to forward media.
func (m *Memory) retireLease(lease Lease, ended bool) {
	now := time.Now()
	if !now.Before(m.endedPruneAt) {
		for id, old := range m.ended {
			if !now.Before(old.ExpiresAt) {
				delete(m.ended, id)
				delete(m.carriers, id)
			}
		}
		m.endedPruneAt = now.Add(time.Minute)
	}
	slot := m.relayAssignments[lease.SessionID].Slot
	if ended || slot != "" {
		if ended {
			lease.ExpiresAt = now
		}
		lease.ExpiresAt = lease.ExpiresAt.Add(EndedRetention)
		if now.Before(lease.ExpiresAt) {
			m.ended[lease.SessionID] = terminalLease{Lease: lease, assignment: m.relayAssignments[lease.SessionID], relaySlot: slot, ended: ended}
		}
	}
	delete(m.leases, lease.SessionID)
	delete(m.relayAssignments, lease.SessionID)
}

// Get implements Store.
func (m *Memory) Get(ctx context.Context, id string) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	lease, ok := m.leases[id]
	if !ok || !time.Now().Before(lease.ExpiresAt) {
		if ok {
			m.retireLease(lease, false)
		}
		delete(m.relayConfirmations, id)
		delete(m.relayCommits, id)
		delete(m.states, id)
		delete(m.checkpoints, id)
		delete(m.componentRecords, id)
		m.forgetRoutes(id)
		if ended, ok := m.ended[id]; ok {
			if time.Now().Before(ended.ExpiresAt) {
				if ended.ended {
					return ended.Lease, ErrEnded
				}
				return Lease{}, ErrNotFound
			}
			delete(m.ended, id)
			delete(m.carriers, id)
		}
		return Lease{}, ErrNotFound
	}

	return lease, nil
}

// Owner implements Store.
func (m *Memory) Owner(ctx context.Context, id string) (OwnerID, error) {
	lease, err := m.Get(ctx, id)
	return lease.Worker, err
}

// Release implements Store.
func (m *Memory) Release(ctx context.Context, lease Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if current, ok := m.leases[lease.SessionID]; ok && same(current, lease) {
		m.retireLease(current, time.Now().Before(current.ExpiresAt))
		delete(m.relayConfirmations, lease.SessionID)
		delete(m.relayCommits, lease.SessionID)
		delete(m.states, lease.SessionID)
		delete(m.checkpoints, lease.SessionID)
		delete(m.componentRecords, lease.SessionID)
		m.forgetRoutes(lease.SessionID)
	}

	return nil
}

// Use the same recovery horizon for in-memory and default Redis deployments.
func (m *Memory) IndexGrace() time.Duration { return DefaultIndexGrace }

func (m *Memory) CreateRecoveryClaims(ctx context.Context, worker OwnerID) ([]Lease, error) {
	return m.ListByWorker(ctx, worker)
}

// ListByWorker implements Store.
func (m *Memory) ListByWorker(ctx context.Context, worker OwnerID) ([]Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	leases := []Lease{}
	now := time.Now()
	for _, lease := range m.leases {
		if lease.Worker != worker {
			continue
		}
		if !now.Before(lease.ExpiresAt) {
			m.retireLease(lease, false)
			delete(m.relayConfirmations, lease.SessionID)
			delete(m.relayCommits, lease.SessionID)
			delete(m.states, lease.SessionID)
			delete(m.checkpoints, lease.SessionID)
			delete(m.componentRecords, lease.SessionID)
			m.forgetRoutes(lease.SessionID)
			continue
		}
		if lease.Worker == worker {
			leases = append(leases, lease)
		}
	}

	return leases, nil
}

// PutState implements Store. The lease check and blob write share a lock;
// Redis can implement the same operation with one script.
func (m *Memory) PutState(ctx context.Context, lease Lease, state []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.leases[lease.SessionID]
	if !ok || !same(current, lease) || !time.Now().Before(current.ExpiresAt) {
		return ErrLeaseLost
	}
	if _, ok := m.componentRecords[lease.SessionID]; ok {
		return ErrCheckpointLayout
	}
	m.states[lease.SessionID] = bytes.Clone(state)
	m.checkpoints[lease.SessionID] = Checkpoint{StoredAt: time.Now(), digest: sha256.Sum256(state)}
	return nil
}

// GetState implements Store.
func (m *Memory) GetState(ctx context.Context, id string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.leases[id]
	if !ok || !time.Now().Before(lease.ExpiresAt) {
		if ok {
			m.retireLease(lease, false)
		}
		delete(m.relayConfirmations, id)
		delete(m.relayCommits, id)
		delete(m.states, id)
		delete(m.checkpoints, id)
		delete(m.componentRecords, id)
		m.forgetRoutes(id)
		return nil, ErrNotFound
	}
	if _, ok := m.componentRecords[id]; ok {
		return nil, ErrCheckpointLayout
	}
	state, ok := m.states[id]
	if !ok {
		return nil, ErrNotFound
	}
	return bytes.Clone(state), nil
}
