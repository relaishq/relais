package controlplane

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestReservedHTTPLostBeginStaysPending(t *testing.T) {
	store := &lostWakeAckStore{Memory: sessionstore.NewMemory(), loseBegin: true}
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	h := p.Handler()
	key := mediaworker.NewCreateKey()
	for range 2 {
		res, err := store.ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
		require.NoError(t, err)
		in.Wake = &res
		b, err := json.Marshal(ReservedCall{Input: in, Deadline: time.Now().Add(10 * time.Second)})
		require.NoError(t, err)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, httptest.NewRequest(http.MethodPost, "/private/reserved-calls", bytes.NewReader(b)))
		require.Equal(t, http.StatusConflict, out.Code)
		var failure privateapi.Failure
		require.NoError(t, json.Unmarshal(out.Body.Bytes(), &failure))
		require.Equal(t, "create_pending", failure.Code)
		require.Zero(t, w.calls)
	}
	rows, err := store.PendingWakes(t.Context(), p.restart.guard.Load().lease)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Dispatched)
}

func TestWakeAdmissionChecksCurrentControlAndRelay(t *testing.T) {
	store := sessionstore.NewMemory()
	w, _ := newWakeCreateWorker(t, store)
	winner := controlForWakeTest(t, store, w)
	winner.BeginBootstrap([]string{"a"})
	status := func(p *Plane) int {
		out := httptest.NewRecorder()
		p.Handler().ServeHTTP(out, httptest.NewRequest("HEAD", "/private/admission", nil))
		return out.Code
	}
	require.Equal(t, 503, status(winner), "rebuilding the relay allowlist")
	winner.SetRelayReady(true)
	require.Equal(t, 204, status(winner))
	loser := New(&fakeRelay{}, store)
	require.NoError(t, loser.register("a", w.LocalAddr(), w, w.StatusSnapshot().Instance, "", true))
	require.NoError(t, loser.EnableRestart())
	_, err := store.ClaimControl(t.Context(), "second", 10*time.Second)
	require.Error(t, err)
	require.Equal(t, 503, status(loser))
	winner.BeginShutdown()
	require.Equal(t, 503, status(winner))
}

func TestWakeAnswerRestoresNegotiatedModeAfterOwnerChange(t *testing.T) {
	store := sessionstore.NewMemory()
	p, a, _, id := relayFailurePlane(t, store, sessionstore.RelayConfirmDecode)
	authorizeLongControl(t, p)
	c, err := p.lookup(id)
	require.NoError(t, err)
	c.relayMode = "" // a rebuilt controller must read the durable decision
	p.workers["a"].worker = &oldRelayWorker{fakeWorker: a.fakeWorker, inner: a}
	mode, err := p.reservedMode(t.Context(), CreateInput{RelayChange: true, MediaProgress: true, Wake: &sessionstore.WakeReservation{RequestID: mediaworker.NewCreateKey()}}, id)
	require.NoError(t, err)
	require.Equal(t, sessionstore.RelayConfirmDecode, mode)
	_, err = store.Get(t.Context(), id)
	require.NoError(t, err, "a replay must not end an already negotiated call")
}
