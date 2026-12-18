package controlplane

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// #782: with one relay and no relay set, a static worker that returns after a
// takeover is not a placement target until the relay registry loop enrolls
// its new owner identity (relayPending). A drain issued in that window has no
// destination and gets 409 ErrNoTarget, although the worker's own /status row
// already looks live. Status exposes the window only through the pool counts.
func TestDrainBeforeReturnedWorkerRelayEnrollmentHasNoTarget(t *testing.T) {
	p, _, baseB, _ := setup(t)
	ctx := t.Context()
	b := &takeoverWorker{fakeWorker: baseB}
	p.workers["b"].worker = b
	p.BeginBootstrap(nil)
	rec := &ownerRecorder{}
	var registry RelayWorkerRegistry
	require.NoError(t, registry.Sync(ctx, p, rec))

	id, _, err := p.Create(ctx, "offer", "a")
	require.NoError(t, err)
	lease, err := p.store.Get(ctx, id)
	require.NoError(t, err)
	require.NoError(t, p.store.PutState(ctx, lease, takeoverSnapshot(t, id, 0)))

	// Worker a crashes; its restarted process announces a new instance.
	killed := time.Now()
	a := p.workers["a"]
	_, err = p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: a.addr, Instance: "restarted"})
	require.ErrorContains(t, err, "takeover in progress")
	require.True(t, p.recoverWorker(ctx, a, time.Now()))
	p.mu.Lock()
	a.observation.recoveryFinished(true)
	p.mu.Unlock()
	reply, err := p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: a.addr, Instance: "restarted"})
	require.NoError(t, err)
	_, err = p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: a.addr, Instance: "restarted", Token: reply.Token})
	require.NoError(t, err)

	status, err := p.Status(ctx)
	require.NoError(t, err)
	require.Len(t, status.Calls, 1)
	require.Equal(t, "b", status.Calls[0].Owner)
	require.EqualValues(t, 1, status.Calls[0].TakeoverCount)
	var returned WorkerStatus
	for _, w := range status.Workers {
		if w.Name == "a" {
			returned = w
		}
	}
	// Every per-worker field the partner lane reads says a is ready.
	require.False(t, returned.Draining || returned.Dead || returned.Recovering || returned.LivenessUnknown)
	require.True(t, returned.LastHeartbeat.After(killed))
	require.Nil(t, returned.Link)
	require.Empty(t, returned.RelayPairEpochs)
	// Only the pool sample shows that a cannot take a call yet.
	require.False(t, status.Pool.Stale)
	require.Equal(t, 1, status.Pool.Ready)
	require.Equal(t, 1, status.Pool.Pending)

	drain := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		p.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/workers/b/drain", nil))
		return w
	}
	refused := drain()
	require.Equal(t, http.StatusConflict, refused.Code)
	require.Contains(t, refused.Body.String(), ErrNoTarget.Error())

	// The registry loop's next tick enrolls a; the pool and drain agree.
	require.NoError(t, registry.Sync(ctx, p, rec))
	status, err = p.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, status.Pool.Ready, "b stays marked draining by the refused drain")
	require.Equal(t, 1, status.Pool.Draining)
	require.Zero(t, status.Pool.Pending)
	moved := drain()
	require.Equal(t, http.StatusOK, moved.Code, moved.Body.String())
	var result DrainResult
	require.NoError(t, json.NewDecoder(moved.Body).Decode(&result))
	require.Len(t, result.Moves, 1)
	require.Equal(t, "a", result.Moves[0].To)
}
