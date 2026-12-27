package sessionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	MaxControlRecords     = 1024
	MaxCreateRecords      = 1024
	MaxControlRecordBytes = 4096
	MaxControlIntents     = 8192
	MaxCleanupRecords     = 8192
	maxControlKeyBytes    = 256
	// Cleanup keys include the full session ID and a decimal uint64 epoch.
	maxCleanupKeyBytes = len("cleanup:observed:") + 20 + 1 + maxControlKeyBytes
)

var ErrControlLimit = errors.New("sessionstore: control metadata limit exceeded")

// ControlLease fences the single controller's metadata. It grants no session
// ownership. Expired tenures cannot renew; epoch history survives release.
type ControlLease struct {
	Holder    string    `json:"holder"`
	Epoch     uint64    `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ControlIntent contains only coordination metadata, never media/key material.
// Candidate is saved before a transfer can reach Redis. A successor settles it
// even when the old process never received the transition's reply.
type ControlIntent struct {
	// CreateReservation keeps the original placement key on the operation
	// when transfer or release removes it from the worker index.
	CreateReservation string    `json:"create_reservation,omitempty"`
	ID                string    `json:"id"`
	Token             string    `json:"token"`
	Kind              string    `json:"kind"`
	Started           time.Time `json:"started"`
	Lease             Lease     `json:"lease"`
	Candidate         *Lease    `json:"candidate,omitempty"`
	TransferSource    *Lease    `json:"transfer_source,omitempty"` // immediately preceding tenure on a retry or rollback
	// Seq is a relay episode proposal's decision number (ADR 0016 section 7):
	// begin succeeds only when it is the session record's seq + 1.
	Seq uint64 `json:"seq,omitempty"`
}

// ControlStore is the restart journal. Control-wide records use one slot;
// intents use the session's slot. No operation spans those slots. Callers must
// hold the control lease and persist an intent before starting its effects.
type ControlStore interface {
	ClaimControl(context.Context, string, time.Duration) (ControlLease, error)
	RenewControl(context.Context, ControlLease, time.Duration) (ControlLease, error)
	ReleaseControl(context.Context, ControlLease) error
	ControlRecords(context.Context, ControlLease) (map[string]json.RawMessage, error)
	PutControlRecord(context.Context, ControlLease, string, json.RawMessage) error
	// DeleteWorkerRegistration removes the named worker and its drain flag atomically.
	DeleteWorkerRegistration(context.Context, ControlLease, string) error
	PutControlIntent(context.Context, ControlIntent) error
	ControlIntents(context.Context) ([]ControlIntent, error)
	DeleteControlIntent(context.Context, string, string) error
}

// CleanupJournal extends managed restart with deployment-slot terminal work.
// Cleanup rows have their own capacity and retain the exact old tenure.
type CleanupJournal interface {
	ControlStore
	CleanupRecords(context.Context, ControlLease) (map[string]json.RawMessage, error)
	PutCleanupRecord(context.Context, ControlLease, string, json.RawMessage) error
}

type transitionIntentKey struct{}
type transitionIntent struct{ ID, Token string }

// WithTransitionIntent links Transfer to an already persisted operation. The
// store saves the allocated candidate before publishing any ownership effect.
func WithTransitionIntent(ctx context.Context, id, token string) context.Context {
	return context.WithValue(ctx, transitionIntentKey{}, transitionIntent{ID: id, Token: token})
}

// TransferPreparer splits Transfer into a part that grants nothing and the
// atomic ownership change, so a planned move can finish the first part before
// it pauses the caller. Preparing allocates the epoch, saves the candidate in a
// linked transition intent and indexes it. The source keeps its lease. A
// candidate that is settled before the transfer is fenced, and Transfer then
// allocates a new one.
type TransferPreparer interface {
	PrepareTransfer(ctx context.Context, from Lease, to OwnerID, ttl time.Duration) (Lease, error)
	// AbandonTransfer drops a candidate that no Transfer has used.
	AbandonTransfer(candidate Lease)
}

type preparedTransferKey struct{}

// WithPreparedTransfer makes Transfer commit a candidate from PrepareTransfer.
func WithPreparedTransfer(ctx context.Context, candidate Lease) context.Context {
	return context.WithValue(ctx, preparedTransferKey{}, candidate)
}

func preparedTransfer(ctx context.Context, from Lease, to OwnerID) (Lease, bool) {
	candidate, ok := ctx.Value(preparedTransferKey{}).(Lease)
	return candidate, ok && candidate.SessionID == from.SessionID && candidate.Worker == to
}

func validControl(holder string, ttl time.Duration) bool {
	return holder != "" && len(holder) <= 128 && ttl >= time.Millisecond && ttl <= 30*time.Second
}
func controlRecordValid(key string, data []byte) bool {
	return recordValid(key, data, maxControlKeyBytes)
}
func recordValid(key string, data []byte, keyLimit int) bool {
	return key != "" && len(key) <= keyLimit && len(data) <= MaxControlRecordBytes && (len(data) == 0 || json.Valid(data))
}
func (intent *ControlIntent) retainCreateReservation() {
	if intent.CreateReservation != "" {
		return
	}
	for _, l := range []*Lease{&intent.Lease, intent.TransferSource, intent.Candidate} {
		if l != nil && l.CreateReservation != "" {
			intent.CreateReservation = l.CreateReservation
			return
		}
	}
}

func intentBody(intent ControlIntent) ([]byte, error) {
	if intent.ID == "" || len(intent.ID) > 256 || intent.Token == "" || len(intent.Token) > 128 || intent.Kind == "" {
		return nil, errors.New("sessionstore: invalid control intent")
	}
	data, err := json.Marshal(intent)
	if err == nil && len(data) > MaxControlRecordBytes {
		err = ErrControlLimit
	}
	return data, err
}

func (m *Memory) ClaimControl(ctx context.Context, holder string, ttl time.Duration) (ControlLease, error) {
	if err := ctx.Err(); err != nil {
		return ControlLease{}, err
	}
	if !validControl(holder, ttl) {
		return ControlLease{}, errors.New("sessionstore: invalid control lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.usage.begin(now.UnixMilli(), m.windowMS.Load(), m.controlLease.Epoch == 0)
	if now.Before(m.controlLease.ExpiresAt) {
		if m.controlLease.Holder == holder {
			m.controlLease.ExpiresAt = now.Add(ttl)
			return m.controlLease, nil
		}
		return ControlLease{}, ErrLeaseHeld
	}
	m.controlLease = ControlLease{Holder: holder, Epoch: m.controlLease.Epoch + 1, ExpiresAt: now.Add(ttl)}
	return m.controlLease, nil
}
func (m *Memory) RenewControl(ctx context.Context, lease ControlLease, ttl time.Duration) (ControlLease, error) {
	if err := ctx.Err(); err != nil {
		return ControlLease{}, err
	}
	if !validControl(lease.Holder, ttl) {
		return ControlLease{}, errors.New("sessionstore: invalid control lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holdsControl(lease) {
		return ControlLease{}, ErrLeaseLost
	}
	m.controlLease.ExpiresAt = time.Now().Add(ttl)
	return m.controlLease, nil
}
func (m *Memory) holdsControl(lease ControlLease) bool {
	return lease.Holder != "" && m.controlLease.Holder == lease.Holder && m.controlLease.Epoch == lease.Epoch && time.Now().Before(m.controlLease.ExpiresAt)
}
func (m *Memory) ReleaseControl(ctx context.Context, lease ControlLease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holdsControl(lease) {
		return ErrLeaseLost
	}
	m.controlLease.Holder = ""
	m.controlLease.ExpiresAt = time.Time{}
	return nil
}
func (m *Memory) ControlRecords(ctx context.Context, lease ControlLease) (map[string]json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holdsControl(lease) {
		return nil, ErrLeaseLost
	}
	out := make(map[string]json.RawMessage, len(m.controlRecords)+len(m.createRecords))
	for k, v := range m.createRecords {
		out[k] = bytes.Clone(v)
	}
	for k, v := range m.controlRecords {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out, nil
}
func (m *Memory) CleanupRecords(ctx context.Context, lease ControlLease) (map[string]json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.holdsControl(lease) {
		return nil, ErrLeaseLost
	}
	out := make(map[string]json.RawMessage, len(m.cleanupRecords))
	for k, v := range m.cleanupRecords {
		out[k] = bytes.Clone(v)
	}
	return out, nil
}

func (m *Memory) PutControlRecord(ctx context.Context, lease ControlLease, key string, data json.RawMessage) error {
	if strings.HasPrefix(key, "create:") {
		return m.putRecord(ctx, lease, &m.createRecords, MaxCreateRecords, maxControlKeyBytes, key, data)
	}
	return m.putRecord(ctx, lease, &m.controlRecords, MaxControlRecords, maxControlKeyBytes, key, data)
}

func (m *Memory) PutCleanupRecord(ctx context.Context, lease ControlLease, key string, data json.RawMessage) error {
	return m.putRecord(ctx, lease, &m.cleanupRecords, MaxCleanupRecords, maxCleanupKeyBytes, key, data)
}

func (m *Memory) putRecord(ctx context.Context, lease ControlLease, records *map[string]json.RawMessage, limit, keyLimit int, key string, data json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !recordValid(key, data, keyLimit) {
		return ErrControlLimit
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holdsControl(lease) {
		return ErrLeaseLost
	}
	if _, exists := (*records)[key]; !exists && len(data) != 0 && len(*records) >= limit {
		return ErrControlLimit
	}
	if records == &m.createRecords {
		if err := m.changeMembership(key, membershipChange(ctx)); err != nil {
			return err
		}
	}
	if records == &m.cleanupRecords && len(data) != 0 {
		d, _ := ctx.Value(retiredMembershipKey{}).(retiredMembership)
		held := m.liveMembers[liveField(d.current)] == d.current.Worker.String() || m.liveMembers[liveField(d.previous)] == d.previous.Worker.String()
		if !held && (*records)[key] == nil && len(m.liveMembers)+len(m.cleanupRecords) >= MaxCleanupRecords {
			return ErrControlLimit
		}
		for _, l := range []Lease{d.current, d.previous} {
			if field := liveField(l); field != "" && m.liveMembers[field] == l.Worker.String() {
				m.usage.change(field, "")
				delete(m.liveMembers, field)
			}
		}
		if (*records)[key] != nil && d.current.Epoch != 0 && d.previous.Epoch == 0 {
			return nil
		}
	}
	if len(data) == 0 {
		delete(*records, key)
		if records == &m.createRecords {
			delete(m.createAnswers, key)
		}
		return nil
	}
	if *records == nil {
		*records = map[string]json.RawMessage{}
	}
	(*records)[key] = append(json.RawMessage(nil), data...)
	return nil
}
func (m *Memory) DeleteWorkerRegistration(ctx context.Context, lease ControlLease, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holdsControl(lease) {
		return ErrLeaseLost
	}
	delete(m.controlRecords, "worker:"+name)
	delete(m.controlRecords, "drain:"+name)
	return nil
}

func (m *Memory) PutControlIntent(ctx context.Context, intent ControlIntent) error {
	intent.retainCreateReservation()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := intentBody(intent); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.controlIntents == nil {
		m.controlIntents = map[string]ControlIntent{}
	}
	if old, ok := m.controlIntents[intent.ID]; ok && old.Token != intent.Token {
		return ErrLeaseHeld
	}
	if _, ok := m.controlIntents[intent.ID]; !ok && len(m.controlIntents) >= MaxControlIntents {
		return ErrControlLimit
	}
	if old, ok := m.controlIntents[intent.ID]; ok && intent.Candidate == nil {
		intent.Candidate = old.Candidate
	}
	m.controlIntents[intent.ID] = cloneControlIntent(intent)
	return nil
}
func cloneControlIntent(intent ControlIntent) ControlIntent {
	if intent.TransferSource != nil {
		from := *intent.TransferSource
		intent.TransferSource = &from
	}
	if intent.Candidate != nil {
		candidate := *intent.Candidate
		intent.Candidate = &candidate
	}
	return intent
}
func (m *Memory) ControlIntents(ctx context.Context) ([]ControlIntent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ControlIntent, 0, len(m.controlIntents))
	for _, v := range m.controlIntents {
		out = append(out, cloneControlIntent(v))
	}
	return out, nil
}
func (m *Memory) DeleteControlIntent(ctx context.Context, id, token string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.controlIntents[id]; ok && old.Token != token {
		return ErrLeaseLost
	}
	delete(m.controlIntents, id)
	return nil
}

// Memory transitions are synchronous under one lock: no command can arrive
// after a negative settlement. Advance its epoch to fence the candidate anyway.
func (m *Memory) Settle(ctx context.Context, candidate Lease) (Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if current, ok := m.leases[candidate.SessionID]; ok && same(current, candidate) && time.Now().Before(current.ExpiresAt) {
		return current, true, nil
	}
	m.epoch = max(m.epoch, candidate.Epoch)
	return Lease{}, false, nil
}

// CheckRouteAuthority checks the store clock on each route mutation. An
// embedded controller without a lease can operate only on a never-claimed store.
func (m *Memory) CheckRouteAuthority(ctx context.Context, epoch uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.controlLease.Epoch != epoch || epoch != 0 && !time.Now().Before(m.controlLease.ExpiresAt) {
		return ErrLeaseLost
	}
	return nil
}
