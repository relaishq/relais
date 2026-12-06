package activation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type unavailableStore struct{}

func (unavailableStore) CreateRecorded(context.Context, string) (bool, error) {
	return false, errors.New("store unavailable")
}

func (unavailableStore) AbandonWake(context.Context, sessionstore.WakeReservation) error {
	panic("no reservation")
}

func (unavailableStore) ReserveWake(context.Context, sessionstore.WakeRequest, time.Duration) (sessionstore.WakeReservation, error) {
	return sessionstore.WakeReservation{}, errors.New("private store error with test-secret")
}

func TestActivationFailureLogs(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("RELAIS_REDIS_PASSWORD", "test-secret")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte(`#!/bin/sh
echo "unit unavailable" >&2
echo "${RELAIS_REDIS_PASSWORD:-}" >&2
exit 5
`), 0700))
	for _, tc := range []struct {
		store Reserver
		want  string
	}{
		{unavailableStore{}, "activation wake store reservation failed"},
		{sessionstore.NewMemory(), `activation driver failed: exit_status=5 stderr="unit unavailable\n\n"`},
	} {
		logs.Reset()
		body, err := json.Marshal(Request{Request: sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}, Deadline: time.Now().Add(10 * time.Second)})
		require.NoError(t, err)
		w := httptest.NewRecorder()
		Handler(tc.store, LocalDriver{}).ServeHTTP(w, httptest.NewRequest("POST", "/private/wake", bytes.NewReader(body)))
		require.GreaterOrEqual(t, w.Code, http.StatusBadRequest)
		require.Contains(t, logs.String(), tc.want)
		require.NotContains(t, logs.String(), "test-secret")
	}
}
