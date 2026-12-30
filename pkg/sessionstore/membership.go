package sessionstore

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// MaxLiveRecords counts both dispatched reservations and admitted tenures.
const MaxLiveRecords = 4096

// MembershipJournal reads and replaces exact tenures in the deployment slot.
type MembershipJournal interface {
	// Expired-create settlement requires a complete index after its grace period.
	IndexGrace() time.Duration
	CreateRecoveryClaims(context.Context, OwnerID) ([]Lease, error)
	HasPendingCreate(context.Context, ControlLease, string) (bool, error)
	HasLiveTenure(context.Context, ControlLease, Lease) (bool, error)
	LiveTenures(context.Context, ControlLease) ([]Lease, error)
	ReplaceLiveTenure(context.Context, ControlLease, Lease, Lease) error
}

// The create journal has three writers (plain, wake and public). Carry the
// exact admission in their existing fenced decision, including its retry.
type createMembershipKey struct{}
type createMembership struct {
	reserve bool
	replace bool   // the caller compared the row that the reservation replaces
	carrier string // function worker of a cold carrier create
	admit   Lease
}

// WithMembershipReservation reserves one field in the create-journal write.
func WithMembershipReservation(ctx context.Context) context.Context {
	return context.WithValue(ctx, createMembershipKey{}, createMembership{reserve: true})
}

// WithMembershipAdmission promotes an outstanding reservation to its exact receipt.
func WithMembershipAdmission(ctx context.Context, l Lease) context.Context {
	return context.WithValue(ctx, createMembershipKey{}, createMembership{admit: l})
}

func membershipChange(ctx context.Context) createMembership {
	change, _ := ctx.Value(createMembershipKey{}).(createMembership)
	return change
}

func liveField(l Lease) string {
	if l.Epoch == 0 {
		return ""
	}
	return "live:" + strconv.FormatUint(l.Epoch, 10) + ":" + l.SessionID
}

func decodeMember(field, value string) (Lease, error) {
	epoch, id, ok := strings.Cut(strings.TrimPrefix(field, "live:"), ":")
	n, err := strconv.ParseUint(epoch, 10, 64)
	addr, addrErr := parseOwnerID(value)
	if !strings.HasPrefix(field, "live:") || !ok || id == "" || len(id) > maxControlKeyBytes || err != nil || n == 0 || addrErr != nil {
		return Lease{}, errors.New("sessionstore: invalid deployment live tenure")
	}
	return Lease{SessionID: id, Worker: addr, Epoch: n}, nil
}

// Caller holds m.mu. Consume a pending field only once. A delayed positive
// acknowledgement cannot recreate an already retired or moved tenure.
func (m *Memory) changeMembership(key string, change createMembership) error {
	pending := "pending:" + key
	if change.reserve {
		if _, exists := m.liveMembers[pending]; exists || !change.replace && m.createRecords[key] != nil {
			return ErrWakeConflict
		}
		if len(m.liveMembers) >= MaxLiveRecords || len(m.liveMembers)+len(m.cleanupRecords) >= MaxCleanupRecords {
			return ErrControlLimit
		}
		// A cold carrier uses no retired participant, unless its own worker is one.
		if m.dispatchFenced() && (change.carrier == "" || m.retiringWorkers[change.carrier]) {
			return ErrDispatchFenced
		}
		if m.liveMembers == nil {
			m.liveMembers = make(map[string]string)
		}
		m.admitIdleRequest()
		m.liveMembers[pending] = ""
		return nil
	}
	if _, exists := m.liveMembers[pending]; exists {
		if field := liveField(change.admit); field != "" {
			m.usage.change("", field)
			m.liveMembers[field] = change.admit.Worker.String()
		}
		delete(m.liveMembers, pending)
	}
	return nil
}

func (m *Memory) LiveTenures(ctx context.Context, lease ControlLease) ([]Lease, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !m.holdsControl(lease) {
		return nil, ErrLeaseLost
	}
	var rows []Lease
	for field, value := range m.liveMembers {
		if strings.HasPrefix(field, "pending:") {
			continue
		}
		member, err := decodeMember(field, value)
		if err != nil {
			return nil, err
		}
		rows = append(rows, member)
	}
	return rows, nil
}

func (m *Memory) ReplaceLiveTenure(ctx context.Context, lease ControlLease, from, to Lease) error {
	if !validReplacement(from, to) {
		return ErrLeaseLost
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.holdsControl(lease) {
		return ErrLeaseLost
	}
	if field := liveField(from); m.liveMembers[field] == from.Worker.String() {
		m.usage.change(field, liveField(to))
		m.liveMembers[liveField(to)] = to.Worker.String()
		delete(m.liveMembers, field)
	}
	return nil
}

func validReplacement(from, to Lease) bool {
	return from.SessionID != "" && from.SessionID == to.SessionID && from.Worker.IsValid() && to.Worker.IsValid() && from.Epoch != 0 && to.Epoch > from.Epoch
}

func (r *Redis) LiveTenures(ctx context.Context, lease ControlLease) ([]Lease, error) {
	reply, err := r.controlOperation(ctx, "members", lease, 0)
	if err != nil {
		return nil, err
	}
	if len(reply) != 2 {
		return nil, errors.New("sessionstore: invalid live tenure reply")
	}
	values, ok := reply[1].([]interface{})
	if !ok || len(values)%2 != 0 || len(values)/2 > MaxLiveRecords {
		return nil, ErrControlLimit
	}
	var rows []Lease
	for i := 0; i < len(values); i += 2 {
		field, ok := values[i].(string)
		value, vok := values[i+1].(string)
		if !ok || !vok {
			return nil, ErrControlLimit
		}
		if strings.HasPrefix(field, "pending:") {
			continue
		}
		member, err := decodeMember(field, value)
		if err != nil {
			return nil, err
		}
		rows = append(rows, member)
	}
	return rows, nil
}

func (r *Redis) ReplaceLiveTenure(ctx context.Context, lease ControlLease, from, to Lease) error {
	if !validReplacement(from, to) {
		return ErrLeaseLost
	}
	_, err := r.controlOperation(ctx, "replace_live", lease, 0, liveField(from), from.Worker.String(), liveField(to), to.Worker.String())
	return err
}

type retiredMembershipKey struct{}
type retiredMembership struct{ current, previous Lease }

// WithRetiredMembership removes the exact source fields in the cleanup-journal write.
func WithRetiredMembership(ctx context.Context, current Lease, previous *Lease) context.Context {
	d := retiredMembership{current: current}
	if previous != nil {
		d.previous = *previous
	}
	return context.WithValue(ctx, retiredMembershipKey{}, d)
}

func (m *Memory) HasLiveTenure(ctx context.Context, guard ControlLease, member Lease) (bool, error) {
	return m.hasMembership(ctx, guard, liveField(member), member.Worker.String())
}

func (m *Memory) HasPendingCreate(ctx context.Context, guard ControlLease, key string) (bool, error) {
	return m.hasMembership(ctx, guard, "pending:"+key, "")
}

func (m *Memory) hasMembership(ctx context.Context, guard ControlLease, field, value string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !m.holdsControl(guard) {
		return false, ErrLeaseLost
	}
	v, ok := m.liveMembers[field]
	return ok && v == value, nil
}

func (r *Redis) HasLiveTenure(ctx context.Context, guard ControlLease, member Lease) (bool, error) {
	return r.hasMembership(ctx, guard, liveField(member), member.Worker.String())
}

func (r *Redis) HasPendingCreate(ctx context.Context, guard ControlLease, key string) (bool, error) {
	return r.hasMembership(ctx, guard, "pending:"+key, "")
}

func (r *Redis) hasMembership(ctx context.Context, guard ControlLease, field, value string) (bool, error) {
	reply, err := r.controlOperation(ctx, "has_live", guard, 0, field, value)
	if err != nil {
		return false, err
	}
	if len(reply) != 2 {
		return false, errors.New("sessionstore: invalid membership comparison")
	}
	return reply[1] == int64(1), nil
}
