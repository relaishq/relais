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
		{unavailableStore{}, "activation wake store reservation failed: kind=other"},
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

type driverFunc func(context.Context, string) error

func (f driverFunc) EnsureRunning(ctx context.Context, generation string) error {
	return f(ctx, generation)
}

// A reported launch failure frees the receipt while its generation remains supervised.
func TestFailedLaunchAbandonsReservationAndRetainsGeneration(t *testing.T) {
	store := sessionstore.NewMemory()
	req := Request{Request: sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}, Deadline: time.Now().Add(10 * time.Second)}
	body, err := json.Marshal(req)
	require.NoError(t, err)
	var requested string
	w := httptest.NewRecorder()
	Handler(store, driverFunc(func(_ context.Context, generation string) error {
		requested = generation
		return errors.New("launcher unavailable")
	})).ServeHTTP(w, httptest.NewRequest("POST", "/private/wake", bytes.NewReader(body)))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.NotEmpty(t, requested)
	lease, err := store.ClaimControl(t.Context(), "successor", time.Second)
	require.NoError(t, err)
	rows, err := store.PendingWakes(t.Context(), lease)
	require.NoError(t, err)
	require.Empty(t, rows)
	generation, err := store.DesiredGeneration(t.Context())
	require.NoError(t, err)
	require.Equal(t, requested, generation)
}

func TestLocalDriverDuringPartialStop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	// Stand in for a manager that already has this generation's control running.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$0.calls"
`), 0700))
	for range 2 {
		require.NoError(t, (LocalDriver{}).EnsureRunning(t.Context(), "current"))
	}
	calls, err := os.ReadFile(filepath.Join(dir, "systemctl.calls"))
	require.NoError(t, err)
	const start = "start --no-block --no-ask-password -- relais-control@current.service\n"
	require.Equal(t, start+start, string(calls))
}

func TestWorkerUnitStartsOnlyForOpenGeneration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	logPath := filepath.Join(dir, "systemctl.calls")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$0.calls\"\n"), 0700))
	generation := "older"
	driver, err := NewLocalDriver([]string{"a", "b"}, []string{"r"}, func(context.Context) (string, error) { return generation, nil })
	require.NoError(t, err)
	const control = "start --no-block --no-ask-password -- relais-control@desired.service\n"
	for _, gate := range []string{"older", "", "desired"} {
		generation = gate
		require.NoError(t, driver.EnsureRunning(t.Context(), "desired"))
	}
	got, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, control+control+control+"start --no-block --no-ask-password -- relais-relay@r.service relais-worker@a.service relais-worker@b.service\n", string(got))
	for _, bad := range []string{"", "../../unit", "*", "bad@worker", "--now"} {
		_, err := NewLocalDriver([]string{bad}, nil, nil)
		require.Error(t, err)
		_, err = NewLocalDriver(nil, []string{bad}, nil)
		require.Error(t, err)
	}
}
