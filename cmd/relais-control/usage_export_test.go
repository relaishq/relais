package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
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
		if err := exportUsage(ctx, s, childSink, false, &http.Client{Timeout: time.Second}); err != nil {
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
	counted := map[string]bool{}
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
		counted[id] = true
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
	require.Len(t, counted, 1)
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
	run := func(ctx context.Context) {
		runUsageOnWake(ctx, ready.Load, func(ctx context.Context) error {
			return exportUsage(ctx, s, server.URL, false, server.Client())
		})
	}
	go func() { defer close(exited); run(ctx) }()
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
	run(ctx) // Stopped control cannot initiate a retry.
	report, err := s.UsagePeak(t.Context(), false)
	require.NoError(t, err)
	require.Zero(t, report.Delivery.Acknowledged)
	require.EqualValues(t, 1, report.Delivery.OldestRetained)
}
