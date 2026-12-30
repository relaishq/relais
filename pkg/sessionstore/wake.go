package sessionstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxWakeReservations bounds pending requests per deployment, including
// uncertain creates. A retry of an existing reservation consumes no new slot.
const MaxWakeReservations = 64

var (
	ErrDispatchFenced = errors.New("sessionstore: participant retirement fences dispatch")
	ErrWakeCapacity   = errors.New("sessionstore: wake reservation quota exhausted")
	ErrWakeConflict   = errors.New("sessionstore: wake reservation conflicts with stored request or state")
	ErrWakeExpired    = errors.New("sessionstore: wake reservation expired or replaced")
	ErrWakeDispatched = errors.New("sessionstore: call may already have been dispatched")
)

// WakeRequest identifies an authenticated first call. The trusted ingress binds
// ID to its caller and Digest to the offer and negotiated request options.
type WakeRequest struct {
	ID     string
	Digest [sha256.Size]byte
}

// WakeReservation names one incarnation of a request in an activation generation.
// Starting the runtime is retryable by Generation. Dispatching the create is
// a separate, one-way transition. A stale Attempt cannot dispatch a later retry.
type WakeReservation struct {
	RequestID  string `json:"id"`
	Generation string `json:"generation"`
	Attempt    string `json:"attempt"`
	Dispatched bool   `json:"dispatched"`
}

// WakeStore is the deployment gate for first signaling. ReserveWake may
// run before a control lease exists. Reserve does not refresh an existing TTL.
// A controller marks dispatch before issuing any create effect. After a lost
// reply, the next controller reconciles marked entries with the create journal.
// SettleWake removes an exact entry only after the caller has proved its outcome.
type WakeStore interface {
	ReserveWake(context.Context, WakeRequest, time.Duration) (WakeReservation, error)
	PendingWakes(context.Context, ControlLease) ([]WakeReservation, error)
	// MarkWakeDispatched returns the marked receipt for settlement on success.
	MarkWakeDispatched(context.Context, ControlLease, WakeReservation) (WakeReservation, error)
	SettleWake(context.Context, ControlLease, WakeReservation) error
}

// WakeCreateStore couples the exact wake attempt to its keyed create journal
// record. Begin publishes both before dispatch. Finish retains the outcome and
// releases the wake slot together. The request ID is the journal key.
type WakeCreateStore interface {
	WakeStore
	BeginWakeCreate(context.Context, ControlLease, WakeReservation, string, json.RawMessage) error
	// ReplaceWakeCreate begins the next attempt of a key in the place of its exact
	// finished row prior. In any other state of the key it changes nothing.
	ReplaceWakeCreate(ctx context.Context, lease ControlLease, res WakeReservation, binding string, prior, data json.RawMessage) error
	FinishWakeCreate(context.Context, ControlLease, WakeReservation, json.RawMessage) error
}

func validWakeRecord(id string, data json.RawMessage) bool {
	return strings.HasPrefix(id, "create:") && len(data) > 0 && controlRecordValid(id, data)
}

// carrierWorker names the function worker of a create that control admitted to
// a cold carrier, from the journal row that the worker checks as well.
func carrierWorker(data json.RawMessage) string {
	var row struct {
		Carrier bool   `json:"carrier"`
		Worker  string `json:"worker"`
	}
	if json.Unmarshal(data, &row) != nil || !row.Carrier {
		return ""
	}
	return row.Worker
}

func (req WakeRequest) validate(ttl time.Duration) error {
	if req.ID == "" || len(req.ID) > 128 || !utf8.ValidString(req.ID) || ttl < time.Millisecond || ttl > 10*time.Second {
		return errors.New("sessionstore: invalid wake request or lifetime")
	}
	return nil
}

type wakeEntry struct {
	WakeReservation
	digest  [sha256.Size]byte
	expires time.Time
}

func (m *Memory) pruneWakes(now time.Time) {
	for id, entry := range m.wakes {
		if !entry.Dispatched && !now.Before(entry.expires) {
			delete(m.wakes, id)
		}
	}
}

func (m *Memory) ReserveWake(ctx context.Context, req WakeRequest, ttl time.Duration) (WakeReservation, error) {
	if err := req.validate(ttl); err != nil {
		return WakeReservation{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return WakeReservation{}, err
	}
	return m.reserveWakeLocked(req, ttl, WakeReservation{})
}

func (m *Memory) reserveWakeLocked(req WakeRequest, ttl time.Duration, prior WakeReservation) (WakeReservation, error) {
	now := time.Now()
	m.pruneWakes(now)
	if prior.Attempt != "" {
		entry := m.wakes[req.ID]
		if entry.Attempt != prior.Attempt || entry.Generation != prior.Generation {
			return WakeReservation{}, ErrWakeExpired
		}
	}
	if entry, ok := m.wakes[req.ID]; ok {
		if entry.digest != req.Digest {
			return WakeReservation{}, ErrWakeConflict
		}
		return entry.WakeReservation, nil
	}
	if len(m.wakes) >= MaxWakeReservations {
		return WakeReservation{}, ErrWakeCapacity
	}
	if m.wakes == nil {
		m.wakes = make(map[string]wakeEntry)
	}
	m.admitIdleRequest()
	if m.wakeGeneration == "" {
		m.wakeGeneration = rand.Text()
	}
	res := WakeReservation{RequestID: req.ID, Generation: m.wakeGeneration, Attempt: rand.Text()}
	m.wakes[req.ID] = wakeEntry{res, req.Digest, now.Add(ttl)}
	return res, nil
}

func (req WakeRequest) validateQueued(prior WakeReservation, ttl time.Duration) error {
	if prior.RequestID != "" && prior.RequestID != req.ID || (prior.Generation == "") != (prior.Attempt == "") {
		return ErrWakeConflict
	}
	return req.validate(ttl)
}

// QueueRetirementWake binds a new request with the same control authority that
// attempted placement. A late delivery after reopening has nothing to queue.
func (m *Memory) QueueRetirementWake(ctx context.Context, guard ControlLease, req WakeRequest, prior WakeReservation, ttl time.Duration) error {
	if err := req.validateQueued(prior, ttl); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.holdsControl(guard) {
		return ErrLeaseLost
	}
	if !m.dispatchFenced() {
		return nil
	}
	_, err := m.reserveWakeLocked(req, ttl, prior)
	return err
}

// CreateRecorded is a pre-lease existence check for signaling admission errors.
func (m *Memory) CreateRecorded(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.createRecords[key] != nil, nil
}

// AbandonWake is the pre-lease launcher's proof of non-dispatch. It cannot
// release a newer attempt or any row control has already marked.
func (m *Memory) AbandonWake(ctx context.Context, res WakeReservation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	entry, ok := m.wakes[res.RequestID]
	if !ok || entry.Generation != res.Generation || entry.Attempt != res.Attempt {
		return ErrWakeExpired
	}
	if entry.Dispatched {
		return ErrWakeDispatched
	}
	delete(m.wakes, res.RequestID)
	return nil
}

func (m *Memory) PendingWakes(ctx context.Context, lease ControlLease) ([]WakeReservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !m.holdsControl(lease) {
		return nil, ErrLeaseLost
	}
	m.pruneWakes(time.Now())
	out := make([]WakeReservation, 0, len(m.wakes))
	for _, entry := range m.wakes {
		out = append(out, entry.WakeReservation)
	}
	return out, nil
}

func (m *Memory) updateWake(ctx context.Context, lease ControlLease, res WakeReservation, settle bool) (WakeReservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return WakeReservation{}, err
	}
	if !m.holdsControl(lease) {
		return WakeReservation{}, ErrLeaseLost
	}
	m.pruneWakes(time.Now())
	entry, ok := m.wakes[res.RequestID]
	if !ok || entry.Attempt != res.Attempt || entry.Generation != res.Generation {
		return WakeReservation{}, ErrWakeExpired
	}
	if settle {
		// A proof of non-dispatch is stale if another goroutine won dispatch.
		if entry.Dispatched != res.Dispatched {
			return WakeReservation{}, ErrWakeConflict
		}
		delete(m.wakes, res.RequestID)
		return entry.WakeReservation, nil
	}
	if entry.Dispatched {
		return WakeReservation{}, ErrWakeDispatched
	}
	if m.dispatchFenced() {
		return WakeReservation{}, ErrDispatchFenced
	}
	entry.Dispatched = true
	m.wakes[res.RequestID] = entry
	return entry.WakeReservation, nil
}

func (m *Memory) MarkWakeDispatched(ctx context.Context, lease ControlLease, res WakeReservation) (WakeReservation, error) {
	return m.updateWake(ctx, lease, res, false)
}

func (m *Memory) SettleWake(ctx context.Context, lease ControlLease, res WakeReservation) error {
	_, err := m.updateWake(ctx, lease, res, true)
	return err
}

func (m *Memory) BeginWakeCreate(ctx context.Context, lease ControlLease, res WakeReservation, binding string, data json.RawMessage) error {
	return m.writeWakeCreate(ctx, lease, res, &binding, nil, data)
}

func (m *Memory) ReplaceWakeCreate(ctx context.Context, lease ControlLease, res WakeReservation, binding string, prior, data json.RawMessage) error {
	return m.writeWakeCreate(ctx, lease, res, &binding, prior, data)
}

func (m *Memory) FinishWakeCreate(ctx context.Context, lease ControlLease, res WakeReservation, data json.RawMessage) error {
	return m.writeWakeCreate(ctx, lease, res, nil, nil, data)
}

func (m *Memory) writeWakeCreate(ctx context.Context, lease ControlLease, res WakeReservation, binding *string, prior, data json.RawMessage) error {
	if !validWakeRecord(res.RequestID, data) {
		return ErrControlLimit
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.holdsControl(lease) {
		return ErrLeaseLost
	}
	m.pruneWakes(time.Now())
	old := m.createRecords[res.RequestID]
	entry, ok := m.wakes[res.RequestID]
	warm := binding != nil && res.Generation == "" && res.Attempt == ""
	if !warm && (!ok || entry.Generation != res.Generation || entry.Attempt != res.Attempt) {
		if binding == nil && bytes.Equal(old, data) {
			return nil // lost finish acknowledgement, possibly followed by a new reservation
		}
		return ErrWakeExpired
	}
	if binding == nil {
		if old == nil || !entry.Dispatched {
			return ErrWakeConflict
		}
		if err := m.changeMembership(res.RequestID, membershipChange(ctx)); err != nil {
			return err
		}
		delete(m.wakes, res.RequestID)
	} else {
		if !bytes.Equal(old, prior) || warm && ok || !warm && (entry.Dispatched || hex.EncodeToString(entry.digest[:]) != *binding) {
			return ErrWakeConflict
		}
		if old == nil && len(m.createRecords) >= MaxCreateRecords {
			return ErrControlLimit
		}
		change := createMembership{reserve: true, replace: old != nil}
		if !warm {
			change.carrier = carrierWorker(data)
		}
		if err := m.changeMembership(res.RequestID, change); err != nil {
			return err
		}
		if !warm {
			entry.Dispatched = true
			m.wakes[res.RequestID] = entry
		}
		if m.createRecords == nil {
			m.createRecords = make(map[string]json.RawMessage)
		}
	}
	m.createRecords[res.RequestID] = bytes.Clone(data)
	return nil
}

// DesiredGeneration is the supervisor's pre-lease view of the deployment.
func (m *Memory) DesiredGeneration(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	m.pruneWakes(time.Now())
	return m.wakeGeneration, nil
}

// WakeState reads the desired generation without reserving, pruning or
// withdrawing idle. committedIdle requires a committed stop with no newer
// reservation; a deployment that never woke has neither.
func (m *Memory) WakeState(ctx context.Context) (generation string, committedIdle bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wakeGeneration, m.wakeGeneration == "" && m.idleSequence != 0, ctx.Err()
}
