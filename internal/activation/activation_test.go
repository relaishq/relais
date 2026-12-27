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
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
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

func (unavailableStore) WakeState(context.Context) (string, bool, error) {
	return "", false, errors.New("store unavailable")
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

// committedStop stands for the primary after an idle commit; the store and
// process tests make the real one.
type committedStop struct {
	*sessionstore.Memory
	committed bool
}

func (s *committedStop) WakeState(ctx context.Context) (string, bool, error) {
	if s.committed {
		return "", true, nil
	}
	return s.Memory.WakeState(ctx)
}

// Only a start that the service manager refused, for the generation that is
// still desired, says the deployment cannot activate.
func TestWakeHealth(t *testing.T) {
	refusal := exec.Command("sh", "-c", "exit 5").Run()
	killed := exec.Command("sh", "-c", "kill -9 $$").Run()
	store := &committedStop{Memory: sessionstore.NewMemory()}
	var launch error
	launches := 0
	h := Handler(store, driverFunc(func(context.Context, string) error { launches++; return launch }))
	health := func(want string) {
		t.Helper()
		w := httptest.NewRecorder()
		before := launches
		h.ServeHTTP(w, httptest.NewRequest("GET", "/private/wake-health", nil))
		require.Equal(t, http.StatusOK, w.Code)
		require.JSONEq(t, `{"state":"`+want+`"}`, w.Body.String())
		require.Equal(t, before, launches, "health started a unit")
	}
	wake := func(result error) {
		t.Helper()
		launch = result
		body, err := json.Marshal(Request{Request: sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}, Deadline: time.Now().Add(10 * time.Second)})
		require.NoError(t, err)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/private/wake", bytes.NewReader(body)))
	}
	health(Unknown) // never woken: no committed stop to report
	generation, err := store.DesiredGeneration(t.Context())
	require.NoError(t, err)
	require.Empty(t, generation, "health reserved a wake")
	lostReply := exec.Command("sh", "-c", "exit 1").Run()
	for _, unknown := range []error{context.DeadlineExceeded, killed, lostReply} {
		wake(unknown)
		health(Unknown)
	}
	wake(refusal)
	health(CannotActivate)
	wake(context.DeadlineExceeded) // an unknown outcome does not clear a refusal
	health(CannotActivate)
	wake(nil)
	health(Unknown)
	wake(refusal)
	health(CannotActivate)

	// The committed stop retires the refused generation with it.
	store.committed = true
	health(IntentionallyIdle)

	w := httptest.NewRecorder()
	Handler(unavailableStore{}, driverFunc(nil)).ServeHTTP(w, httptest.NewRequest("GET", "/private/wake-health", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// A retired generation's slow start cannot replace the outcome of the start
// that followed it.
func TestLateLaunchKeepsNewerOutcome(t *testing.T) {
	refusal := exec.Command("sh", "-c", "exit 5").Run()
	for name, late := range map[string]error{"refused": refusal, "accepted": nil} {
		t.Run(name, func(t *testing.T) {
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			d := &launchRecord{Driver: driverFunc(func(_ context.Context, generation string) error {
				if generation == "older" {
					close(entered)
					<-release
					return late
				}
				return refusal
			})}
			go func() { defer close(done); _ = d.EnsureRunning(t.Context(), "older") }()
			<-entered
			require.Error(t, d.EnsureRunning(t.Context(), "newer"))
			close(release)
			<-done
			require.True(t, d.refusedStart("newer"))
			require.False(t, d.refusedStart("older"))
		})
	}
}

// slowWakeState counts concurrent reads and holds each until its probe ends.
type slowWakeState struct {
	unavailableStore
	reads, peak atomic.Int32
}

func (s *slowWakeState) WakeState(ctx context.Context) (string, bool, error) {
	s.peak.Store(max(s.peak.Load(), s.reads.Add(1)))
	defer s.reads.Add(-1)
	<-ctx.Done()
	return "", false, ctx.Err()
}

func TestWakeHealthUsesOneStoreRead(t *testing.T) {
	store := &slowWakeState{}
	h := Handler(store, driverFunc(nil))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	var probes sync.WaitGroup
	for range 32 {
		probes.Go(func() {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/private/wake-health", nil))
		})
	}
	probes.Wait()
	require.EqualValues(t, 1, store.peak.Load())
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
