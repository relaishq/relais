package mediaworker

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestWorkerStatusObservesInstalledTenuresAndDrain(t *testing.T) {
	owner := testowner.ID("inventory")
	worker := &Worker{sessions: map[string]*session{}}
	// The accessor is independent of transport, agent state, and the store.
	for _, id := range []string{"live", "fenced"} {
		worker.sessions[id] = &session{id: id, unit: ownedUnit{lease: sessionstore.Lease{SessionID: id, Worker: owner, Epoch: 1<<54 + 7}}}
	}
	worker.sessions["fenced"].fenced.Store(true)
	worker.BeginDrain()
	draining, inventory, truncated := worker.installedSessions()
	require.True(t, draining)
	require.False(t, truncated)
	require.Equal(t, []InstalledSession{{ID: "live", Owner: owner, Epoch: 1<<54 + 7}}, inventory)
	// Marshal/unmarshal preserves uint64 tenure precision and keeps the existing
	// session count meaning (all registered sessions, even a fencing race).
	response := httptest.NewRecorder()
	worker.PrivateHandler().ServeHTTP(response, httptest.NewRequest("GET", "/status", nil))
	require.Equal(t, 200, response.Code)
	var status WorkerStatus
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
	require.True(t, status.InventoryKnown)
	require.True(t, status.Draining)
	require.Equal(t, 2, status.Sessions)
	require.Equal(t, inventory, status.Inventory)
}
func TestWorkerStatusInventoryIsBounded(t *testing.T) {
	worker := &Worker{sessions: map[string]*session{}}
	for i := range SessionInventoryLimit + 1 {
		id := fmt.Sprint(i)
		worker.sessions[id] = &session{id: id}
	}
	_, inventory, truncated := worker.installedSessions()
	require.True(t, truncated)
	require.Len(t, inventory, SessionInventoryLimit)
}

func TestWorkerStatusInstanceChangesAtSameAddress(t *testing.T) {
	first, err := New(Config{ListenAddr: "127.0.0.1:0"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	before := first.StatusSnapshot()
	require.NotEmpty(t, before.Instance)
	require.Equal(t, before.Instance, first.StatusSnapshot().Instance)
	require.NoError(t, first.Close())
	second, err := New(Config{ListenAddr: before.Address.String()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	response := httptest.NewRecorder()
	second.PrivateHandler().ServeHTTP(response, httptest.NewRequest("GET", "/status", nil))
	var after WorkerStatus
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &after))
	require.Equal(t, before.Address, after.Address)
	require.NotEmpty(t, after.Instance)
	require.NotEqual(t, before.Instance, after.Instance)
	require.Equal(t, second.StatusSnapshot().Instance, after.Instance)
}
