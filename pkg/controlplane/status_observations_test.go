package controlplane

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func readPrivateStatus(t *testing.T, p *Plane) Status {
	t.Helper()
	r := httptest.NewRecorder()
	p.Handler().ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/status", nil))
	require.Equal(t, http.StatusOK, r.Code)
	var status Status
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &status))
	return status
}

func TestStatusWithPartialRelayAdmission(t *testing.T) {
	store := sessionstore.NewMemory()
	relays := newAdmissionRelays(t, store)
	p := New(relays[0], store)
	configureAdmission(t, p, relays)
	registerAdmissionWorker(t, p, store, relays[0].slot)
	require.NoError(t, syncAdmission(t.Context(), p, relays[1]))
	one := readPrivateStatus(t, p)
	require.Len(t, one.Workers, 1)
	require.Equal(t, 1, one.Pool.Ready)
	require.NoError(t, syncAdmission(t.Context(), p, relays[0]))
	both := readPrivateStatus(t, p)
	require.Equal(t, 1, both.Pool.Ready)
	require.Equal(t, one.Workers[0].Name, both.Workers[0].Name)
	require.Equal(t, map[string]uint64{"r2": relays[1].lease.Epoch}, one.Workers[0].RelayPairEpochs)
	require.Equal(t, map[string]uint64{"r1": relays[0].lease.Epoch, "r2": relays[1].lease.Epoch}, both.Workers[0].RelayPairEpochs)
	p.mu.Lock()
	p.workers["w"].instance = "replacement"
	p.mu.Unlock()
	require.Empty(t, readPrivateStatus(t, p).Workers[0].RelayPairEpochs)
}

func TestStatusAfterDrainMove(t *testing.T) {
	p, _, _, _ := setup(t)
	id, _, err := p.Create(t.Context(), "offer", "a")
	require.NoError(t, err)
	before := readPrivateStatus(t, p).Calls[0]
	require.Equal(t, id, before.ID)
	require.Nil(t, before.LastMove)
	require.Nil(t, before.LastMoveStart)
	moves, err := p.Drain(t.Context(), "a")
	require.NoError(t, err)
	require.Len(t, moves, 1)
	move := moves[0]
	require.False(t, move.Start.IsZero())
	require.False(t, move.End.Before(move.Start))
	after := readPrivateStatus(t, p).Calls[0]
	require.Equal(t, id, after.ID)
	require.Equal(t, "b", after.Owner)
	require.Equal(t, before.Epoch+1, after.Epoch)
	require.Equal(t, "move", after.LastMoveKind)
	require.EqualValues(t, 1, after.MoveCount)
	require.Zero(t, after.TakeoverCount)
	require.NotNil(t, after.LastMove)
	require.NotNil(t, after.LastMoveStart)
	require.True(t, after.LastMoveStart.Equal(move.Start))
	require.False(t, after.LastMove.Before(move.Start))
	require.False(t, after.LastMove.After(move.End))
	_, err = p.Move(t.Context(), id, "a")
	require.Error(t, err)
	require.Equal(t, after, readPrivateStatus(t, p).Calls[0])
}

func TestStatusRetainsOriginalStartThroughPlannedRetry(t *testing.T) {
	p, _, _, _ := setup(t)
	id, _, err := p.Create(t.Context(), "offer", "a")
	require.NoError(t, err)
	base := p.store
	p.store = &retainedMoveStore{Store: base}
	move, err := p.Move(t.Context(), id, "b")
	require.Error(t, err)
	p.store = base
	require.Nil(t, readPrivateStatus(t, p).Calls[0].LastMoveStart)
	source := p.workers["a"]
	lease := pendingRecovery(p, source, id)
	require.NotNil(t, lease)
	p.recovery.recover(t.Context(), source, *lease, time.Now())
	after := readPrivateStatus(t, p).Calls[0]
	require.Equal(t, "move", after.LastMoveKind)
	require.NotNil(t, after.LastMoveStart)
	require.True(t, after.LastMoveStart.Equal(move.Start))
}

func TestStatusTakeoverClearsPreviousPlannedStart(t *testing.T) {
	p, a, _, _ := setup(t)
	id, _, err := p.Create(t.Context(), "offer", "a")
	require.NoError(t, err)
	_, err = p.Move(t.Context(), id, "b")
	require.NoError(t, err)
	require.NotNil(t, readPrivateStatus(t, p).Calls[0].LastMoveStart)
	p.workers["a"].worker = &takeoverWorker{fakeWorker: a}
	lease, err := p.store.Get(t.Context(), id)
	require.NoError(t, err)
	require.NoError(t, p.store.PutState(t.Context(), lease, takeoverSnapshot(t, id, 0)))
	source := p.workers["b"]
	expireObservedWorker(t, source)
	p.recovery.recover(t.Context(), source, lease, time.Now())
	after := readPrivateStatus(t, p).Calls[0]
	require.Equal(t, "takeover", after.LastMoveKind)
	require.Nil(t, after.LastMoveStart)
}
