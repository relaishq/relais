package sessionstore

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// PublicCreateStore decides the final signaling result under the control lease.
// The expected journal bytes order success against a decision to end the call.
// Only a terminal decision releases the dispatched wake. SDP is kept separately
// from the bounded metadata that control scans during recovery.
type PublicCreateStore interface {
	WakeCreateStore
	QueueRetirementWake(context.Context, ControlLease, WakeRequest, WakeReservation, time.Duration) error
	CreateRecord(ctx context.Context, lease ControlLease, key, binding string, carrier bool) (json.RawMessage, *WakeReservation, error)
	AdvancePublicCreate(ctx context.Context, lease ControlLease, res WakeReservation, prior, next json.RawMessage, final bool, answer string, expiry time.Time) error
	PublicCreateAnswer(ctx context.Context, lease ControlLease, key string) (string, error)
}

// CreateRecord reads one journal entry and its optional cold reservation under
// the same lease. A warm first admission has neither. A participant retirement
// refuses a new create, except one with a live cold reservation that control
// may place on a carrier. BeginWakeCreate decides that placement.
func (m *Memory) CreateRecord(ctx context.Context, lease ControlLease, key, binding string, carrier bool) (json.RawMessage, *WakeReservation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !m.holdsControl(lease) {
		return nil, nil, ErrLeaseLost
	}
	var wake *WakeReservation
	if row, ok := m.wakes[key]; ok && (row.Dispatched || time.Now().Before(row.expires)) {
		if binding != "" && hex.EncodeToString(row.digest[:]) != binding {
			return nil, nil, ErrWakeConflict
		}
		res := row.WakeReservation
		wake = &res
	}
	if binding != "" && m.createRecords[key] == nil && m.dispatchFenced() && (!carrier || wake == nil) {
		return nil, nil, ErrDispatchFenced
	}
	return bytes.Clone(m.createRecords[key]), wake, nil
}

func (r *Redis) CreateRecord(ctx context.Context, lease ControlLease, key, binding string, carrier bool) (json.RawMessage, *WakeReservation, error) {
	reply, err := r.wakeOperation(ctx, "create_record", lease, key, binding, carrier)
	if err != nil {
		return nil, nil, err
	}
	if len(reply) != 2 {
		return nil, nil, errors.New("sessionstore: invalid create record")
	}
	var wake *WakeReservation
	if reply[1] != "" {
		if err := json.Unmarshal([]byte(reply[1]), &wake); err != nil {
			return nil, nil, err
		}
	}
	return json.RawMessage(reply[0]), wake, nil
}

const MaxPublicAnswerBytes = 64 << 10

type publicAnswer struct {
	sealed []byte
	expiry time.Time
}

func (r *Redis) sealCreateAnswer(key, answer string) ([]byte, error) {
	if len(answer) > MaxPublicAnswerBytes {
		return nil, ErrControlLimit
	}
	if answer == "" {
		return nil, nil
	}
	return r.sealState("public-create/"+key, "answer", []byte{1, r.activeKey}, []byte(answer))
}

func (r *Redis) openCreateAnswer(key string, blob []byte) (string, error) {
	answer, err := r.openLegacyState("public-create/"+key, blob, "answer")
	return string(answer), err
}

func (m *Memory) AdvancePublicCreate(ctx context.Context, lease ControlLease, res WakeReservation, prior, next json.RawMessage, final bool, answer string, expiry time.Time) error {
	if !validWakeRecord(res.RequestID, next) {
		return ErrControlLimit
	}
	blob, err := m.componentCrypto.sealCreateAnswer(res.RequestID, answer)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.holdsControl(lease) {
		return ErrLeaseLost
	}
	row := m.wakes[res.RequestID]
	warm := res.Generation == "" && res.Attempt == ""
	if !warm && (row.Attempt != res.Attempt || row.Generation != res.Generation) {
		return ErrWakeExpired
	}
	stored := m.createRecords[res.RequestID]
	if stored == nil || !bytes.Equal(stored, prior) || !warm && !row.Dispatched {
		return ErrWakeConflict
	}
	if blob != nil {
		if !time.Now().Before(expiry) {
			return ErrWakeExpired
		}
		if m.createAnswers == nil {
			m.createAnswers = make(map[string]publicAnswer)
		}
		m.createAnswers[res.RequestID] = publicAnswer{blob, expiry}
	}
	if final || membershipChange(ctx).admit.Epoch != 0 {
		if err := m.changeMembership(res.RequestID, membershipChange(ctx)); err != nil {
			return err
		}
	}
	m.createRecords[res.RequestID] = bytes.Clone(next)
	if final && !warm {
		delete(m.wakes, res.RequestID)
	}
	return nil
}

func (m *Memory) PublicCreateAnswer(ctx context.Context, lease ControlLease, key string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !m.holdsControl(lease) {
		return "", ErrLeaseLost
	}
	stored := m.createAnswers[key]
	if !time.Now().Before(stored.expiry) {
		return "", ErrWakeExpired
	}
	return m.componentCrypto.openCreateAnswer(key, stored.sealed)
}

func (r *Redis) AdvancePublicCreate(ctx context.Context, lease ControlLease, res WakeReservation, prior, next json.RawMessage, final bool, answer string, expiry time.Time) error {
	if !validWakeRecord(res.RequestID, next) {
		return ErrControlLimit
	}
	blob, err := r.sealCreateAnswer(res.RequestID, answer)
	if err != nil {
		return err
	}
	_, err = r.wakeOperation(ctx, "public_create", lease, res.RequestID, res.Generation, res.Attempt, string(prior), string(next), final, blob, expiry.UnixMilli(), liveField(membershipChange(ctx).admit), membershipChange(ctx).admit.Worker.String())
	return err
}

func (r *Redis) PublicCreateAnswer(ctx context.Context, lease ControlLease, key string) (string, error) {
	reply, err := r.wakeOperation(ctx, "public_answer", lease, key)
	if err != nil {
		return "", err
	}
	if len(reply) != 1 {
		return "", ErrWakeExpired
	}
	return r.openCreateAnswer(key, []byte(reply[0]))
}
