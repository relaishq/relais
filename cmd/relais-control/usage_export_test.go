package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// The child runs the exporter with its own Redis connection and exits on an
// ambiguous send. A successor has only the stored prefix and the same sink.
func TestUsageExportReplaysLostAcknowledgementOnNextWake(t *testing.T) {
	ctx := t.Context()
	addr := standaloneRestartRedis(t)
	childSink := os.Getenv("RELAIS_TEST_USAGE_CHILD_SINK")
	prefix := "export-replay:" + rand.Text() + ":"
	if childSink != "" {
		prefix = os.Getenv("RELAIS_TEST_USAGE_CHILD_PREFIX")
	}
	s, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	if childSink != "" {
		if _, err := exportUsage(ctx, s, childSink, false, &http.Client{Timeout: time.Second}); err != nil {
			os.Exit(43)
		}
		return
	}
	require.NoError(t, s.ConfigureUsage(time.Hour))
	g, err := s.ClaimControl(ctx, "control", 10*time.Second)
	require.NoError(t, err)
	require.NoError(t, s.PutControlRecord(sessionstore.WithMembershipReservation(ctx), g, "create:first", json.RawMessage("{}")))
	require.NoError(t, s.PutControlRecord(sessionstore.WithMembershipAdmission(ctx, sessionstore.Lease{SessionID: "call", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:8080")}), g, "create:first", nil))

	var mu sync.Mutex
	var attempts []string
	seen := map[string]bool{}
	var accepted int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch sessionstore.UsageBatch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error(err)
			return
		}
		if len(batch.Events) != 1 || batch.Durability != "unverified" {
			t.Errorf("unexpected batch %+v", batch)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		id := batch.Events[0].Event
		if !seen[id] {
			seen[id] = true
			accepted++
		}
		attempts = append(attempts, id)
		if len(attempts) == 1 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	wake := func() error {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUsageExportReplaysLostAcknowledgementOnNextWake$")
		cmd.Env = append(os.Environ(), "RELAIS_TEST_USAGE_CHILD_SINK="+server.URL, "RELAIS_TEST_USAGE_CHILD_PREFIX="+prefix)
		data, err := cmd.CombinedOutput()
		if len(data) > 0 {
			t.Logf("export process: %s", data)
		}
		return err
	}
	var crashed *exec.ExitError
	require.ErrorAs(t, wake(), &crashed)
	require.Equal(t, 43, crashed.ExitCode())
	report, err := s.UsagePeak(ctx, false)
	require.NoError(t, err)
	require.Zero(t, report.Delivery.Acknowledged)
	require.NoError(t, wake())
	report, err = s.UsagePeak(ctx, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, report.Delivery.Acknowledged)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, attempts, 2)
	require.NotEmpty(t, attempts[0])
	require.Equal(t, attempts[0], attempts[1])
	require.Equal(t, 1, accepted)
}

func TestUsageExporterWaitsForAdmissionAndCancelsOnExit(t *testing.T) {
	s := sessionstore.NewMemory()
	require.NoError(t, s.ConfigureUsage(time.Hour))
	ctx := t.Context()
	g, err := s.ClaimControl(ctx, "prior", time.Second)
	require.NoError(t, err)
	require.NoError(t, s.PutControlRecord(sessionstore.WithMembershipReservation(ctx), g, "create:first", json.RawMessage("{}")))
	member := sessionstore.Lease{SessionID: "first", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:8080")}
	require.NoError(t, s.PutControlRecord(sessionstore.WithMembershipAdmission(ctx, member), g, "create:first", nil))
	require.NoError(t, s.ReleaseControl(ctx, g))

	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b sessionstore.UsageBatch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
			return
		}
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // cancel the request before closing the test server on failure
	var ready atomic.Bool
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		runUsageOnWake(ctx, ready.Load, func(ctx context.Context) (bool, error) {
			return exportUsage(ctx, s, server.URL, false, server.Client())
		})
	}()
	select {
	case <-started:
		t.Fatal("export before admission opened")
	case <-time.After(150 * time.Millisecond):
	}
	ready.Store(true)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("ready wake never exported")
	}
	cancel()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("pending delivery held shutdown")
	}
	// Retry timers live in the control process and have no activation path.
	report, err := s.UsagePeak(t.Context(), false)
	require.NoError(t, err)
	require.Zero(t, report.Delivery.Acknowledged)
	require.EqualValues(t, 1, report.Delivery.OldestRetained)
}

func TestUsageExporterDrainsBacklogWhileAwake(t *testing.T) {
	s := sessionstore.NewMemory()
	ctx := t.Context()
	require.NoError(t, s.ConfigureUsage(time.Hour))
	g, err := s.ClaimControl(ctx, "control", 10*time.Second)
	require.NoError(t, err)
	member := sessionstore.Lease{SessionID: "call", Worker: netip.MustParseAddrPort("127.0.0.1:8080")}
	for range 129 {
		member.Epoch++
		require.NoError(t, s.PutControlRecord(sessionstore.WithMembershipReservation(ctx), g, "create:fill", json.RawMessage("{}")))
		require.NoError(t, s.PutControlRecord(sessionstore.WithMembershipAdmission(ctx, member), g, "create:fill", nil))
		require.NoError(t, s.PutCleanupRecord(sessionstore.WithRetiredMembership(ctx, member, nil), g, "cleanup:fill", json.RawMessage("{}")))
		require.NoError(t, s.PutCleanupRecord(ctx, g, "cleanup:fill", nil))
	}
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var cursors []int64
	runUsageOnWake(ctx, func() bool { return true }, func(ctx context.Context) (bool, error) {
		full, err := exportUsage(ctx, s, sink.URL, false, sink.Client())
		require.NoError(t, err)
		report, err := s.UsagePeak(ctx, false)
		require.NoError(t, err)
		cursors = append(cursors, report.Delivery.Acknowledged)
		if report.Delivery.Acknowledged == 258 {
			cancel()
		}
		return full, nil
	})
	require.Equal(t, []int64{256, 258}, cursors)
}

func TestValidateUsageSink(t *testing.T) {
	for _, tc := range []struct {
		url   string
		valid bool
	}{
		{"https://receiver.example/usage", true},
		{"http://127.0.0.2:8090/usage", true},
		{"http://[::1]/", true},
		{"http://LOCALHOST/usage", true},
		{"http://receiver.example/usage", false},
		{"http://192.0.2.1/usage", false},
		{"http://localhost.example/usage", false},
		{"https://receiver.example/usage?q=a", false},
		{"https://receiver.example/usage?", false},
		{"https://receiver.example/usage#fragment", false},
		{"https://receiver.example/usage#", false},
		{"https://user@receiver.example/usage", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			err := validateUsageSink(tc.url, true)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestUsageExportRequiresNoContent(t *testing.T) {
	s := sessionstore.NewMemory()
	ctx := t.Context()
	require.NoError(t, s.ConfigureUsage(time.Hour))
	g, err := s.ClaimControl(ctx, "prior", 10*time.Second)
	require.NoError(t, err)
	member := sessionstore.Lease{SessionID: "call", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:8080")}
	require.NoError(t, s.PutControlRecord(sessionstore.WithMembershipReservation(ctx), g, "create:first", json.RawMessage("{}")))
	require.NoError(t, s.PutControlRecord(sessionstore.WithMembershipAdmission(ctx, member), g, "create:first", nil))
	for _, status := range []int{http.StatusOK, http.StatusFound, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/accepted" {
					t.Error("followed a usage redirect")
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Location", "/accepted")
				w.WriteHeader(status)
			}))
			defer server.Close()
			full, err := exportUsage(ctx, s, server.URL, false, newUsageClient())
			require.ErrorContains(t, err, strconv.Itoa(status))
			require.False(t, full)
			report, err := s.UsagePeak(ctx, false)
			require.NoError(t, err)
			require.Zero(t, report.Delivery.Acknowledged)
		})
	}
}

func TestUsageExporterRechecksAdmissionAndRetriesWhileAwake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var ready atomic.Bool
		var calls atomic.Int32
		ready.Store(true)
		go runUsageOnWake(ctx, ready.Load, func(context.Context) (bool, error) {
			if calls.Add(1) == 1 {
				return false, errors.New("sink unavailable")
			}
			return false, nil
		})
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load())
		time.Sleep(usagePassInterval - time.Millisecond)
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load(), "a failed pass must wait before retrying")
		ready.Store(false)
		time.Sleep(time.Second)
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load(), "admission closed before the retry")
		ready.Store(true)
		time.Sleep(time.Second)
		synctest.Wait()
		require.EqualValues(t, 2, calls.Load())
		time.Sleep(usagePassInterval)
		synctest.Wait()
		require.EqualValues(t, 3, calls.Load(), "a short successful pass still schedules a later pass")
	})
}
