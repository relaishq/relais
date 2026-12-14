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
	mu      sync.Mutex
	commits []carrierCommit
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
	api    *controlplane.RemoteRelay
	target atomic.Pointer[relay.Relay]
}

func newLateRelay(t *testing.T) *lateRelay {
	late := &lateRelay{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

func (f *carrierFixture) requireRelease(t *testing.T) {
	t.Helper()
	require.NoError(t, f.release())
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
	changeErr := f.plane.ChangeRelay(ctx, id, "r1")
	rolled := errors.Is(changeErr, controlplane.ErrRelayRolledBack)
	at, rec, err := f.store.RelayConfirmation(ctx, id)
	aborted := rolled || err == nil && (rec.Aborted() || rec.Attempt != nil && rec.Attempt.Generation > 1)
	logf("scenario=%s change elapsed=%v healthyFalseAbort=%t rolledBack=%t outcome=%v", scenario, time.Since(start), scenario == "healthy" && aborted, rolled, changeErr)
	if changeErr != nil && !rolled {
		return 0, changeErr
	}
	slot, generation := "r1", uint64(1)
	if scenario != "healthy" {
		slot, generation = "turn:cold", 2
	}
	if err != nil {
		return 0, err
	}
	f.store.mu.Lock()
	commits := slices.Clone(f.store.commits)
	f.store.mu.Unlock()
	for _, commit := range commits {
		logf("commit generation=%d slot=%s elapsed=%v", commit.Generation, commit.Slot, commit.at.Sub(start))
	}
	if len(commits) == 0 || (commits[0].Slot == "r1" && commits[0].Generation == 1) != (scenario != "drop-checks") {
		return 0, fmt.Errorf("unexpected R1 commit for %s", scenario)
	}
	if rolled != (generation == 2) || at.Slot != slot || at.Generation != generation || !rec.Confirmed(at) || rec.Mode != sessionstore.RelayConfirmDecode || len(rec.Attempt.Required) != 2 || !slices.Equal(rec.Attempt.Decoded, rec.Attempt.Required) {
		return 0, fmt.Errorf("missing durable both-MID A for %s g%d (slot=%s generation=%d)", slot, generation, at.Slot, at.Generation)
	}
	if !same(rolled) || f.server.AllocationCount() != 1 {
		return 0, errors.New("DTLS association or live TURN allocation changed")
	}
	if rolled {
		peer, consent := f.worker.SpikeConsent(id)
		if peer.Addr() != f.wire.peer.Addr() || consent.IsZero() {
			return 0, errors.New("rollback missing selected carrier pair and authenticated consent")
		}
	} else if err := f.release(); err != nil {
		return 0, err
	}
	logf("confirmed generation=%d slot=%s mode=%s decoded=%v sameDTLS=true", generation, slot, rec.Mode, rec.Attempt.Decoded)
	return generation, nil
}
