package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/stretchr/testify/require"
)

// localPortBase returns a base for start.sh whose fixed offsets are all free now.
// Another test process can hold any of them (#919).
func localPortBase(t *testing.T) int {
	for range 20 {
		addr, err := clusterprocess.FreeTCP()
		require.NoError(t, err)
		base := int(netip.MustParseAddrPort(addr).Port())
		free := func(network string, offset int) bool {
			var held io.Closer
			at := fmt.Sprintf("127.0.0.1:%d", base+offset)
			if network == "udp" {
				held, err = net.ListenPacket(network, at)
			} else {
				held, err = net.Listen(network, at)
			}
			return err == nil && held.Close() == nil
		}
		if !slices.ContainsFunc([]int{1, 2, 3, 4, 10, 43}, func(n int) bool { return !free("tcp", n) }) &&
			!slices.ContainsFunc([]int{11, 12, 80, 81, 82, 83}, func(n int) bool { return !free("udp", n) }) {
			return base
		}
	}
	t.Fatal("no free block of ports")
	return 0
}

// Exercise the shipped launcher and its HTTPS signaling endpoint together. Keep
// the guide's relative binary paths while building inside a private directory.
func TestLocalCustomAgentCall(t *testing.T) {
	if testing.Short() {
		t.Skip("local process topology")
	}
	if _, err := exec.LookPath("redis-server"); err != nil {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal(err)
		}
		t.Skip("local topology requires redis-server")
	}
	work := t.TempDir()
	bin := filepath.Join(work, "bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin+string(os.PathSeparator),
		"./cmd/relais-control", "./cmd/relais-relay", "./cmd/relais-signal", "./examples/delayed-loopback")
	build.Dir = root
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)

	for _, profile := range []string{"single-relay", "relay-set"} {
		t.Run(profile, func(t *testing.T) {
			state := t.TempDir()
			base := localPortBase(t)
			args := []string{"-bin", "bin", "-worker-bin", "bin/delayed-loopback", "-agent", "delayed-loopback/v1",
				"-state", state, "-redis-port", strconv.Itoa(base + 4)}
			if profile == "single-relay" {
				args = append([]string{"-single-relay"}, args...)
			}
			script := filepath.Join(root, "deploy", "local")
			start := exec.CommandContext(t.Context(), filepath.Join(script, "start.sh"), args...)
			start.Dir = work
			start.Env = append(os.Environ(), fmt.Sprintf("PORT_BASE=%d", base))
			out, err := start.CombinedOutput()
			require.NoError(t, err, "%s", out)
			t.Cleanup(func() {
				out, err := exec.Command(filepath.Join(script, "stop.sh"), "-state", state).CombinedOutput()
				require.NoError(t, err, "%s", out)
			})
			if profile == "single-relay" {
				pids, err := os.ReadFile(filepath.Join(state, "pids"))
				require.NoError(t, err)
				require.NotContains(t, string(pids), "relay-r2|")
			}

			endpoint := fmt.Sprintf("https://127.0.0.1:%d/calls", base+43)
			client, err := callerHTTPClient(endpoint, filepath.Join(state, "secrets", "signal.pem"), filepath.Join(state, "secrets", "signal.token"))
			require.NoError(t, err)
			defer client.CloseIdleConnections()
			h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
				SignalingURL: endpoint, HTTPClient: client, RelayAddr: netip.MustParseAddrPort(fmt.Sprintf("127.0.0.1:%d", base+80)),
			}})
			require.NoError(t, err)
			defer func() { require.NoError(t, h.Close()) }()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			call, err := h.Dial(ctx, callharness.CallOptions{Worker: -1})
			require.NoError(t, err)
			began := time.Now()
			require.NoError(t, call.SendMedia(ctx, 500*time.Millisecond))
			require.Eventually(t, func() bool {
				audio := call.RelaySnapshot().Track("audio")
				return audio != nil && audio.Packets >= 5
			}, 10*time.Second, 50*time.Millisecond)
			report, err := call.Hangup(ctx)
			require.NoError(t, err)
			audio := report.Track("audio")
			require.NotNil(t, audio)
			require.Zero(t, audio.UnmatchedPayloads, "decrypted Opus must match the caller's packets")
			require.GreaterOrEqual(t, report.StartedAt.Add(audio.FirstArrival).Sub(began), 2300*time.Millisecond,
				"playback must wait for the two-second recording window and 300 ms task delay")
		})
	}
}
