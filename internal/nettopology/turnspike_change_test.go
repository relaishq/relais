//go:build turnspike

package nettopology

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type carrierCommit struct {
	sessionstore.RelayAssignment
	at time.Time
}

type carrierStore struct {
	*sessionstore.Memory
	mu             sync.Mutex
	commits        []carrierCommit
	attempts       []sessionstore.CarrierRecord
	rollbackStaged time.Time
	rollbackA      time.Time
	r1ABound       time.Time
}

func (s *carrierStore) CASCarrier(ctx context.Context, guard sessionstore.ControlLease, at, next sessionstore.RelayAssignment, from, to sessionstore.CarrierRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Memory.CASCarrier(ctx, guard, at, next, from, to); err != nil {
		return err
	}
	if at.Pending == "" && next.Pending != "" {
		s.attempts = append(s.attempts, to)
		if next.Pending == to.Slot && to.Generation == 2 {
			s.rollbackStaged = time.Now()
		}
	}
	return nil
}
func (s *carrierStore) CASRelayConfirmation(ctx context.Context, id string, at sessionstore.RelayAssignment, from, to sessionstore.RelayConfirmation, earliest, latest time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Memory.CASRelayConfirmation(ctx, id, at, from, to, earliest, latest); err != nil {
		return err
	}
	if a := to.Attempt; a != nil && a.Generation == 1 && a.Phase == sessionstore.RelayPhaseSwitched {
		s.r1ABound = a.StoreBound
	}
	if at.Generation == 2 && at.Slot == "turn:"+id && to.Confirmed(at) && s.rollbackA.IsZero() {
		s.rollbackA = time.Now()
	}
	return nil
}

func (s *carrierStore) CommitRelay(ctx context.Context, lease sessionstore.Lease, from, to sessionstore.RelayAssignment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Memory.CommitRelay(ctx, lease, from, to); err != nil {
		return err
	}
	s.commits = append(s.commits, carrierCommit{to, time.Now()})
	return nil
}

type lateRelay struct {
	failHold atomic.Bool
	holds    atomic.Uint32
	api      *controlplane.RemoteRelay
	target   atomic.Pointer[relay.Relay]
}

func newLateRelay(t *testing.T) *lateRelay {
	late := &lateRelay{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/hold") {
			late.holds.Add(1)
			if late.failHold.Load() {
				http.Error(w, "hold unavailable", 503)
				return
			}
		}
		if target := late.target.Load(); target != nil {
			target.PrivateHandler().ServeHTTP(w, r)
			return
		}
		http.Error(w, "R1 asleep", http.StatusServiceUnavailable)
	}))
	t.Cleanup(func() {
		api.Close()
		if target := late.target.Load(); target != nil {
			_ = target.Close()
		}
	})
	late.api = &controlplane.RemoteRelay{URL: api.URL, Client: api.Client()}
	return late
}

func (r *lateRelay) binding() controlplane.RelayBinding {
	return controlplane.RelayBinding{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: r.api}
}

func (f *carrierFixture) requireRelease(t *testing.T, id string) {
	t.Helper()
	rec, at, err := f.store.Carrier(t.Context(), id)
	require.NoError(t, err)
	if rec.Release != sessionstore.CarrierReleased {
		require.Equal(t, rec.Slot, at.Slot)
		// The caller closed the DTLS association after confirming rollback.
		// Require its owner's hangup receipt before counting the TURN delete.
		require.Eventually(t, func() bool {
			ended, err := f.store.Get(t.Context(), id)
			return errors.Is(err, sessionstore.ErrEnded) && ended.Worker == rec.Owner && ended.Epoch == rec.Epoch
		}, 2*time.Second, 10*time.Millisecond)
	}
	require.Eventually(t, func() bool {
		f.wire.mu.Lock()
		defer f.wire.mu.Unlock()
		return f.wire.deletes > 0
	}, 2*time.Second, 10*time.Millisecond)
	f.wire.mu.Lock()
	defer f.wire.mu.Unlock()
	require.Equal(t, 1, f.wire.creates)
	require.Equal(t, 1, f.wire.deletes)
	require.Zero(t, f.server.AllocationCount())
	t.Log("TURN creates=1 deletes=1")
}

func (r *lateRelay) start(ctx context.Context, f *carrierFixture, bind string, public netip.AddrPort) error {
	lease, err := f.store.ClaimRelay(ctx, "r1", sessionstore.RelayProcess{Owner: "r1", PID: 1, Start: "fixture", Host: "local", Namespace: "fixture", Executable: "fixture"}, time.Hour)
	if err != nil {
		return err
	}
	if _, err = f.store.ActivateRelay(ctx, lease); err != nil {
		return err
	}
	target, err := relay.New(relay.Config{Owners: f.store, SlotID: "r1", InstanceID: "r1", PublicAddr: bind, AdvertiseAddr: public, Continuity: &relay.ContinuityStatus{Epoch: lease.Epoch}})
	if err != nil {
		return err
	}
	r.target.Store(target)
	registry := controlplane.RelayWorkerRegistry{Slot: "r1"}
	return registry.Sync(ctx, f.plane, r.api)
}

func (f *carrierFixture) change(ctx context.Context, id, scenario string, logf func(string, ...any)) (uint64, error) {
	same, err := f.worker.SpikeSameAssociation(id)
	if err != nil {
		return 0, err
	}
	if !same(true) {
		return 0, errors.New("initial generation missing controlled TURN nomination")
	}
	start := time.Now()
	wantRollback := scenario != "healthy" && scenario != "late-nomination"
	slot, generation := "r1", uint64(1)
	if wantRollback {
		slot, generation = "turn:"+id, 2
	}
	var rec sessionstore.RelayConfirmation
	var at sessionstore.RelayAssignment
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := f.plane.SpikeReconcileCarrier(ctx, id); err != nil {
			return 0, err
		}
		at, rec, err = f.store.RelayConfirmation(ctx, id)
		if err != nil {
			return 0, err
		}
		r, _, err := f.store.Carrier(ctx, id)
		if err != nil {
			return 0, err
		}
		if r.End != "" {
			return 0, fmt.Errorf("carrier ended: %s", r.End)
		}
		if at.Generation == generation && at.Slot == slot && rec.Confirmed(at) && (wantRollback || r.Release == sessionstore.CarrierReleased) {
			break
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("carrier generation %d slot %s pending %s attempt %+v: %w", at.Generation, at.Slot, at.Pending, rec.Attempt, ctx.Err())
		case <-tick.C:
		}
	}
	logf("scenario=%s change elapsed=%v rollback=%v", scenario, time.Since(start), wantRollback)
	trace := f.store.(*carrierStore)
	trace.mu.Lock()
	commits := slices.Clone(trace.commits)
	attempts := slices.Clone(trace.attempts)
	r1ABound := trace.r1ABound
	rollbackStaged := trace.rollbackStaged
	trace.mu.Unlock()
	for _, commit := range commits {
		logf("commit generation=%d slot=%s elapsed=%v", commit.Generation, commit.Slot, commit.at.Sub(start))
	}
	if len(attempts) == 0 || attempts[0].PreSwitchBy <= 0 || attempts[0].OuterBy < attempts[0].PreSwitchBy {
		return 0, errors.New("missing persisted TURN-origin bounds")
	}
	if scenario == "delayed-answer" || scenario == "drop-return" {
		outer := time.UnixMilli(attempts[0].OuterBy)
		if rollbackStaged.IsZero() || rollbackStaged.After(outer.Add(250*time.Millisecond)) {
			return 0, fmt.Errorf("rollback staged %v after TURN outer deadline, allowed one discovery tick", rollbackStaged.Sub(outer))
		}
	}
	if scenario == "late-nomination" && (len(commits) == 0 || commits[0].at.UnixMilli() < attempts[0].PreSwitchBy || commits[0].at.UnixMilli() > attempts[0].OuterBy) {
		return 0, errors.New("nomination did not commit between the saved pre-switch and outer bounds")
	}
	if scenario == "delayed-answer" && (r1ABound.IsZero() || r1ABound.UnixMilli() != attempts[0].OuterBy) {
		return 0, fmt.Errorf("delayed R1 commit saved A bound %v, outer deadline %d", r1ABound, attempts[0].OuterBy)
	}
	if scenario == "drop-return" && (r1ABound.IsZero() || r1ABound.UnixMilli() > attempts[0].OuterBy) {
		return 0, fmt.Errorf("missing or extended R1 A bound %v", r1ABound)
	}
	if wantRollback && (len(attempts) != 2 || attempts[1].OuterBy > attempts[0].OuterBy+15000 || rec.Episode == nil || rec.Episode.Outcome != sessionstore.RelayEpisodeCompleted) {
		return 0, errors.New("rollback did not complete one bounded recovery episode")
	}
	if len(commits) == 0 || (commits[0].Slot == "r1" && commits[0].Generation == 1) != (scenario != "drop-checks") {
		return 0, fmt.Errorf("unexpected R1 commit for %s", scenario)
	}
	if at.Slot != slot || at.Generation != generation || !rec.Confirmed(at) || rec.Mode != sessionstore.RelayConfirmDecode || len(rec.Attempt.Required) != 2 || !slices.Equal(rec.Attempt.Decoded, rec.Attempt.Required) {
		return 0, fmt.Errorf("missing durable both-MID A for %s g%d (slot=%s generation=%d)", slot, generation, at.Slot, at.Generation)
	}
	if !same(wantRollback) || wantRollback && f.server.AllocationCount() != 1 {
		return 0, errors.New("DTLS association or live TURN allocation changed")
	}
	if wantRollback {
		peer, consent := f.worker.SpikeConsent(id)
		if peer.Addr() != f.wire.peer.Addr() || consent.IsZero() {
			return 0, errors.New("rollback missing selected carrier pair and authenticated consent")
		}
	}
	logf("confirmed generation=%d slot=%s mode=%s decoded=%v sameDTLS=true", generation, slot, rec.Mode, rec.Attempt.Decoded)
	return generation, nil
}

// After the caller confirmed rollback on the original allocation, a repaired
// R1 must win the next generation and keep both MIDs on the same connection.
func (f *carrierFixture) retryCarrier(ctx context.Context, id string) (uint64, error) {
	same, err := f.worker.SpikeSameAssociation(id)
	if err != nil {
		return 0, err
	}
	trace := f.store.(*carrierStore)
	trace.mu.Lock()
	healthy := trace.rollbackA
	trace.mu.Unlock()
	if healthy.IsZero() || !same(true) {
		return 0, errors.New("retry started before a healthy confirmed rollback")
	}
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := f.plane.SpikeReconcileCarrier(ctx, id); err != nil {
			return 0, err
		}
		rec, at, err := f.store.Carrier(ctx, id)
		if err != nil {
			return 0, err
		}
		if (at.Pending == "r1" || at.Generation == 3) && time.Since(healthy) < time.Second {
			return 0, errors.New("retry before carrier backoff")
		}
		if rec.End != "" || rec.Generation > 3 {
			return 0, fmt.Errorf("R1 retry failed: generation=%d end=%s", rec.Generation, rec.End)
		}
		if rec.Release == sessionstore.CarrierReleased {
			a, proof, err := f.store.RelayConfirmation(ctx, id)
			if err != nil {
				return 0, err
			}
			if a != at || at.Generation != 3 || at.Slot != "r1" || !proof.Confirmed(at) || len(proof.Attempt.Required) != 2 || !slices.Equal(proof.Attempt.Required, proof.Attempt.Decoded) || !same(false) {
				return 0, errors.New("R1 retry missing commit, both decoded MIDs or original DTLS association")
			}
			return at.Generation, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-tick.C:
		}
	}
}
