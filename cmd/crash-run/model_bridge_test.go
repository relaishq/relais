//go:build !windows

package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The driver's command line, in a child of the test binary.
func TestModelBridgeKeyHelper(t *testing.T) {
	args := os.Getenv("RELAIS_TEST_MODEL_BRIDGE_ARGS")
	if args == "" {
		return
	}
	os.Args = append([]string{"crash-run"}, strings.Fields(args)...)
	flag.CommandLine = flag.NewFlagSet("crash-run", flag.ExitOnError)
	if err := run(); err != nil {
		t.Fatal(err)
	}
}

// A model key in the driver's environment reaches no child process. Stand-in
// binaries record their environment; one run launches Redis, the other the
// relay, both workers and control.
func TestModelBridgeKeepsAnInheritedKeyFromChildren(t *testing.T) {
	const canary = "sk-canary-crash-run-41d7"
	bin, dumps := t.TempDir(), t.TempDir()
	script := `#!/bin/sh
env > "$RELAIS_TEST_DUMPS/$(basename "$0").$$"
case "$0" in *redis*|*control) exit 1;; esac
while [ $# -gt 0 ]; do
  case "$1" in -media) media=$2;; -leg) leg=$2;; -http) http=$2;; esac
  shift
done
echo "{\"http\":\"http://$http\",\"media\":\"$media\",\"leg\":\"$leg\",\"pid\":$$}"
exec sleep 60
`
	for _, name := range []string{"redis", "relais-relay", "relais-worker", "relais-control", "model-bridge", "ffmpeg"} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0700))
	}
	for _, store := range []string{"-redis-server=" + filepath.Join(bin, "redis"), "-redis=127.0.0.1:1"} { // no stand-in uses the store
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestModelBridgeKeyHelper$")
		// Not this process's environment: the stand-ins write theirs to disk.
		cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "RELAIS_TEST_DUMPS=" + dumps, "RELAIS_MODEL_API_KEY=" + canary, "RELAIS_MODEL_TURN_CREDENTIAL=" + canary, "RELAIS_MODEL_TURN_USERNAME=" + canary,
			"RELAIS_TEST_MODEL_BRIDGE_ARGS=-model-bridge -runs=1 -after=1s -bin=" + bin + " " + store}
		out, err := cmd.CombinedOutput()
		cancel()
		require.Error(t, err, "the last stand-in exits: %s", out)
	}
	launched := map[string]int{}
	entries, err := os.ReadDir(dumps)
	require.NoError(t, err)
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dumps, entry.Name()))
		require.NoError(t, err)
		name, _, _ := strings.Cut(entry.Name(), ".")
		launched[name]++
		require.Contains(t, string(data), "RELAIS_TEST_DUMPS=", "%s inherits the rest", name)
		require.NotContains(t, string(data), canary, "%s inherited the key", name)
		require.Equal(t, name == "model-bridge", strings.Contains(string(data), "RELAIS_MODEL_API_KEY="+modelBridgeKey), "only a worker gets the loopback key: %s", name)
	}
	require.Equal(t, map[string]int{"redis": 1, "relais-relay": 1, "model-bridge": 2, "relais-control": 1}, launched)
}

func TestModelBridgeKeepsGoing(t *testing.T) {
	// ticking counts 20 ms packets between from and to.
	ticking := func(from, to time.Duration) func() int {
		start := time.Now()
		return func() int { return int(max(0, min(time.Since(start), to)-from) / (20 * time.Millisecond)) }
	}
	const d, stall = time.Second, 300 * time.Millisecond
	for name, c := range map[string]struct {
		from, to time.Duration
		stops    bool
	}{
		"goes on":          {0, time.Hour, false},
		"never moves":      {time.Hour, time.Hour, true},
		"stops halfway":    {0, d / 2, true},
		"stops at the end": {0, d - 50*time.Millisecond, true},
	} {
		t.Run(name, func(t *testing.T) {
			err := keepsGoing(context.Background(), d, stall, map[string]func() int{"one": ticking(0, time.Hour), "two": ticking(c.from, c.to)})
			if c.stops {
				require.ErrorContains(t, err, "two stopped")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestOnlyCanceled(t *testing.T) {
	require.True(t, onlyCanceled(errors.Join(context.Canceled, context.Canceled)))
	require.False(t, onlyCanceled(errors.Join(errors.New("send audio"), context.Canceled)))
	require.False(t, onlyCanceled(nil))
}
