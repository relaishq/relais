//go:build !windows

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/stretchr/testify/require"
)

// A process that ends without being replaced is evidence, not noise.
func TestPairTopologyReportsUnexpectedExits(t *testing.T) {
	dir := t.TempDir()
	start := func(name string, args ...string) *pairProc {
		c, err := clusterprocess.Start(dir, name, nil, args...)
		require.NoError(t, err)
		t.Cleanup(c.Stop)
		return &pairProc{Name: name, Release: &pairRelease{Version: "0.3.0"}, Child: c}
	}
	live := func(name string) *pairProc { return start(name, "/bin/sleep", "30") }
	topology := &pairTopology{workers: [2]*pairProc{live("worker-0"), live("worker-1")}, relay: live("relay-1"), standby: live("relay-2"), control: live("control"), signal: start("signal", "/bin/sh", "-c", "exit 3")}
	store := live("redis").Child
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-topology.signal.Child.Done():
	case <-ctx.Done():
		t.Fatal("signal stand-in did not exit")
	}
	require.Equal(t, []string{"signal (0.3.0, process exited with status 3)"}, topology.unexpectedExits(store))
}

// Every way a target process can fail to start reaches the automatic return
// as a pairStartFailure: a binary that cannot launch, a worker that exits
// before readiness and a standby that exits before STANDBY_WAIT. Each carries
// the process to stop, if one started.
func TestPairStartFailuresAreTyped(t *testing.T) {
	dir := t.TempDir()
	exits := &pairRelease{Version: "0.3.1", Dir: filepath.Join(dir, "exits")}
	require.NoError(t, os.MkdirAll(exits.Dir, 0700))
	for _, name := range []string{"relais-worker", "relais-relay"} {
		require.NoError(t, os.WriteFile(exits.binary(name), []byte("#!/bin/sh\nexit 2\n"), 0700))
	}
	missing := &pairRelease{Version: "0.3.1", Dir: filepath.Join(dir, "missing")}
	manager := &clusterprocess.Manager{}
	t.Cleanup(func() { manager.Stop(true) })
	topology, err := newPairTopology(manager, dir, nil, "token", 2, 0)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for name, tc := range map[string]struct {
		start       func() error
		participant string
		role        string
		started     bool
	}{
		"launch":  {func() error { _, err := topology.startWorker(ctx, missing, 1); return err }, "worker-1", "worker", false},
		"worker":  {func() error { _, err := topology.startWorker(ctx, exits, 1); return err }, "worker-1", "worker", true},
		"standby": {func() error { return topology.startStandby(ctx, exits) }, "", "relay", true},
	} {
		t.Run(name, func(t *testing.T) {
			var failed *pairStartFailure
			require.True(t, errors.As(tc.start(), &failed))
			if tc.participant != "" {
				require.Equal(t, tc.participant, failed.Participant)
			}
			require.Equal(t, tc.role, failed.Role)
			require.False(t, failed.Active)
			require.Equal(t, tc.started, failed.Stop != nil, "a started process is stopped before its slot is reused")
			require.False(t, failed.Injected, "a real failure is never taken for the drill's fault")
		})
	}
	require.Nil(t, topology.standby, "a failed standby is never staged")

	// A fault that never fired cannot vouch for a failure: worker-1-registered
	// fires only after registration, so an earlier exit is a real failure.
	topology.fault, topology.faultRelease = "worker-1-registered", exits
	_, err = topology.startWorker(ctx, exits, 1)
	var failed *pairStartFailure
	require.True(t, errors.As(err, &failed))
	require.False(t, failed.Injected)
	// The exit fault is recorded on the process that received the flag.
	topology.fault = "worker-1"
	_, err = topology.startWorker(ctx, exits, 1)
	require.True(t, errors.As(err, &failed))
	require.True(t, failed.Injected)
	require.Empty(t, topology.fault, "the fault fires once")
}

// Control refuses /replace with 409 until its recovery of the dead worker has
// finished, which a store error can postpone past the settled status. The
// drill retries 409 for a bounded time and nothing else.
func TestPairReplaceSlotRetriesOnlyConflict(t *testing.T) {
	var calls atomic.Int32
	codes := []int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/private/workers/1/replace", r.URL.Path)
		n := int(calls.Add(1)) - 1
		code := codes[len(codes)-1]
		if n < len(codes) {
			code = codes[n]
		}
		if code != http.StatusOK {
			http.Error(w, "drain reset requires a recovered dead worker", code)
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	topology := &pairTopology{controlAddr: strings.TrimPrefix(server.URL, "http://")}
	ctx := context.Background()

	calls.Store(0)
	codes = []int{http.StatusConflict, http.StatusConflict, http.StatusOK}
	require.NoError(t, topology.replaceSlot(ctx, "1", 5*time.Second))
	require.EqualValues(t, 3, calls.Load())

	calls.Store(0)
	codes = []int{http.StatusConflict}
	err := topology.replaceSlot(ctx, "1", 300*time.Millisecond)
	var status *pairHTTPError
	require.True(t, errors.As(err, &status))
	require.Equal(t, http.StatusConflict, status.Code)
	require.Greater(t, calls.Load(), int32(1))

	calls.Store(0)
	codes = []int{http.StatusNotFound}
	require.Error(t, topology.replaceSlot(ctx, "1", 5*time.Second))
	require.EqualValues(t, 1, calls.Load(), "only a conflict is retried")
}
