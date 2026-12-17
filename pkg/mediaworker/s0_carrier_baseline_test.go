package mediaworker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/iceufrag"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// S0 baseline fixtures for the carrier (ADR 0020 section 2, issue #170 slice
// S0.5), recorded before the carrier guard moved from carrierICE to the owned
// unit. A real TURN allocation uses real sockets and time, so these record
// outcomes and normalized store calls, not bytes: session IDs, the allocation
// nonce and ports are replaced by stable labels.

// s0CarrierStore records the worker's carrier-relevant store calls: the
// claim it chooses, the relay assignment it writes and each carrier CAS.
// Test steps call the embedded Memory directly, so they are not recorded.
type s0CarrierStore struct {
	*sessionstore.Memory
	mu    sync.Mutex
	owner sessionstore.OwnerID
	ids   map[string]string
	calls []string
}

func (s *s0CarrierStore) label(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = make(map[string]string)
	}
	name, ok := s.ids[id]
	if !ok {
		name = fmt.Sprintf("<call%d len=%d turn=%v>", len(s.ids)+1, len(id), strings.HasPrefix(id, "turn"))
		s.ids[id] = name
	}
	return name
}

// normalize replaces the random and port-dependent parts of a value's text.
func (s *s0CarrierStore) normalize(text string) string {
	s.mu.Lock()
	ids := make(map[string]string, len(s.ids))
	for id, name := range s.ids {
		ids[id] = name
	}
	s.mu.Unlock()
	for id, name := range ids {
		text = strings.ReplaceAll(text, id, name)
	}
	return text
}

func (s *s0CarrierStore) record(format string, args ...any) {
	line := s.normalize(fmt.Sprintf(format, args...))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, line)
}

func (s *s0CarrierStore) sequence() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []byte(strings.Join(s.calls, "\n") + "\n")
}

// carrierRecord is a CarrierRecord without its nonce, ports and owner instance.
func (s *s0CarrierStore) carrierRecord(rec sessionstore.CarrierRecord) string {
	type allocation struct {
		NonceLen        int
		Public, Private netip.Addr
		Ports           bool
		SlotEpoch       uint64
	}
	out := struct {
		Allocation   allocation
		CallID       string
		OwnerMatches bool
		Epoch        uint64
		Slot         string
		Generation   uint64
		AttemptEpoch uint64
		Release      string
		ReleaseAfter bool
		End          string
	}{
		Allocation: allocation{NonceLen: len(rec.Nonce), Public: rec.Public.Addr(), Private: rec.Private.Addr(),
			Ports: rec.Public.Port() != 0 && rec.Private.Port() != 0, SlotEpoch: rec.SlotEpoch},
		CallID: s.label(rec.CallID), OwnerMatches: rec.Owner == s.owner, Epoch: rec.Epoch, Slot: rec.Slot,
		Generation: rec.Generation, AttemptEpoch: rec.AttemptEpoch, Release: rec.Release, ReleaseAfter: rec.ReleaseAfter != 0, End: rec.End,
	}
	data, err := json.Marshal(out)
	if err != nil {
		return "err=" + err.Error()
	}
	return s.normalize(string(data))
}

func (s *s0CarrierStore) Claim(ctx context.Context, id string, worker sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	l, err := s.Memory.Claim(ctx, id, worker, ttl)
	s.record("claim %s epoch=%d %s", s.label(id), l.Epoch, s0Outcome(err))
	return l, err
}

func (s *s0CarrierStore) ClaimCarrier(ctx context.Context, guard sessionstore.ControlLease, id string, owner sessionstore.OwnerID, ttl time.Duration, a sessionstore.CarrierAllocation) (sessionstore.Lease, error) {
	l, err := s.Memory.ClaimCarrier(ctx, guard, id, owner, ttl, a)
	s.record("claim-carrier %s guard=%s/%d epoch=%d nonce_len=%d slot_epoch=%d %s", s.label(id), guard.Holder, guard.Epoch, l.Epoch, len(a.Nonce), a.SlotEpoch, s0Outcome(err))
	return l, err
}

func (s *s0CarrierStore) CASRelay(ctx context.Context, lease sessionstore.Lease, from, to sessionstore.RelayAssignment) error {
	err := s.Memory.CASRelay(ctx, lease, from, to)
	s.record("cas-relay %s epoch=%d from=%+v to=%+v %s", s.label(lease.SessionID), lease.Epoch, from, to, s0Outcome(err))
	return err
}

func (s *s0CarrierStore) CASCarrier(ctx context.Context, guard sessionstore.ControlLease, at, next sessionstore.RelayAssignment, from, to sessionstore.CarrierRecord) error {
	err := s.Memory.CASCarrier(ctx, guard, at, next, from, to)
	s.record("cas-carrier guard=%s/%d at=%+v next=%+v to=%s %s", guard.Holder, guard.Epoch, at, next, s.carrierRecord(to), s0Outcome(err))
	return err
}

// TestS0BaselineCarrier pins what the carrier guard decides on a real TURN
// allocation: an unguarded carrier keeps a plain ID, claims an ordinary
// lease and writes its relay assignment; a guarded (held) carrier gets a
// "turn" ID, claims through the carrier record, reports inventory, refuses
// export until release, and acknowledges an exact release intent.
func TestS0BaselineCarrier(t *testing.T) {
	ctx := t.Context()
	cfg, server := localCarrierServer(t, nil)
	addr := udpAddrPort(listenTestUDP(t).LocalAddr())
	store := &s0CarrierStore{Memory: sessionstore.NewMemory()}
	w, err := New(Config{Name: "cold", Relay: &RelayConfig{Addr: addr, PublicAddr: addr, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	store.owner = w.OwnerID()
	raw := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
	inventory := func(id string) {
		t.Helper()
		s := w.session(id)
		s.mu.Lock()
		inv := s.carrierInventoryLocked()
		s.mu.Unlock()
		if inv == nil {
			store.record("inventory %s none", store.label(id))
			return
		}
		rec, _, err := store.Carrier(ctx, id)
		require.NoError(t, err)
		store.record("inventory %s allocation_matches=%v generation=%d nominated=%v released=%v committed=%v",
			store.label(id), inv.CarrierAllocation == rec.CarrierAllocation, inv.Generation, inv.Nominated, inv.Released, inv.AnswerCommitted)
	}
	export := func(id string) {
		t.Helper()
		_, _, err := w.session(id).export()
		store.record("export %s %s", store.label(id), s0Outcome(err))
	}

	store.record("create unguarded")
	plain, _, _, err := w.createCarrierSession(ctx, raw, cfg, netip.Addr.IsLoopback, carrierLoopback)
	require.NoError(t, err)
	store.label(plain)
	inventory(plain)
	export(plain)

	guard, err := store.ClaimControl(ctx, "control", 30*time.Second)
	require.NoError(t, err)
	store.record("create guarded")
	id, _, lease, err := w.createAuthorizedCarrier(ctx, raw, cfg, netip.Addr.IsLoopback, carrierLoopback, guard)
	require.NoError(t, err)
	store.label(id)
	store.record("lease %s epoch=%d", store.label(lease.SessionID), lease.Epoch)
	rec, at, err := store.Carrier(ctx, id)
	require.NoError(t, err)
	store.record("record %s at=%+v", store.carrierRecord(rec), at)
	inventory(id)
	export(id)

	// Move the call to an ordinary slot, then ask the worker to release.
	s := w.session(id)
	pending := at
	pending.Pending = "r1"
	next := rec
	next.Generation = at.Generation + 1
	require.NoError(t, store.Memory.CASCarrier(ctx, guard, at, pending, rec, next))
	at = sessionstore.RelayAssignment{Slot: "r1", Generation: next.Generation}
	require.NoError(t, store.CommitRelay(ctx, lease, pending, at))
	rec = next
	s.mu.Lock()
	s.state.ICE.LocalUfrag = iceufrag.Format(id, at.Generation)
	s.state.ICE.Relay = &RelaySlot{ID: "r1", Leg: w.LocalAddr(), Public: w.LocalAddr()}
	s.mu.Unlock()
	inventory(id)
	intent := rec
	intent.Release = sessionstore.CarrierReleasing
	intent.ReleaseAfter = time.Now().Add(-time.Millisecond).UnixMilli()
	require.NoError(t, store.Memory.CASCarrier(ctx, guard, at, at, rec, intent))
	store.record("release")
	ack, err := w.ReleaseCarrier(ctx, CarrierCommand{Guard: guard, Record: intent})
	require.NoError(t, err)
	store.record("release ack_matches=%v", ack == intent)
	inventory(id)
	export(id)
	require.Eventually(t, func() bool { return server.AllocationCount() == 1 }, time.Second, time.Millisecond)
	s0Golden(t, "carrier-calls.txt", store.sequence())
}

// TestS0BaselinePendingRestartExport pins the refusal of a planned-move
// export while a relay restart is pending, and the store calls around it.
func TestS0BaselinePendingRestartExport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s0Random(t)
		store := s0NewStore()
		w := s0Worker(t, store, false)
		var lease sessionstore.Lease
		id := s0Resume(t, w, store, s0Seed(t, true), &lease)
		s := w.session(id)
		s.mu.Lock()
		pendingICE := s.state.ICE
		pendingICE.LocalUfrag = iceufrag.Format(id, 2)
		s.pendingRestart = &pendingRestart{ice: pendingICE, switched: make(chan struct{}), aborted: make(chan struct{})}
		s.mu.Unlock()
		store.record("export pending")
		var err error
		s0Quiet(w, func() { _, err = w.ExportSession(id) })
		store.record("export %s", s0Outcome(err))
		require.ErrorIs(t, err, ErrExportIncompatible)
		s.mu.Lock()
		paused := s.unit.agent != nil && s.unit.agent.paused
		s.mu.Unlock()
		store.record("live=%v agent_paused=%v", s.ctx.Err() == nil, paused)
		s0Golden(t, "pending-restart-export.txt", store.sequence())
	})
}
