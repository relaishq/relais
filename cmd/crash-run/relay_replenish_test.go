//go:build !windows

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/stretchr/testify/require"
)

func TestRelayReplenishFlagsRefuseOtherFaultModes(t *testing.T) {
	for _, name := range []string{"runs", "after", "bin", "redis", "redis-server", "verbose", "relay-replenish", "relay-units", "relay-standby", "relay-restart", "worker-restart", "relay-loss", "topology"} {
		flags := flag.NewFlagSet("replenish", flag.ContinueOnError)
		flags.String(name, "", "")
		require.NoError(t, flags.Parse([]string{"-" + name + "=test"}))
		err := validateRelayReplenishFlags(flags)
		if strings.Contains(" runs after bin redis redis-server verbose relay-replenish relay-units ", " "+name+" ") {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "relay-replenish cannot combine")
		}
	}
}

func TestRelayUnitPolicyFollowsDeployedUnits(t *testing.T) {
	policy, err := readRelayUnitPolicy(filepath.Join("..", "..", "deploy", "aws", "units"))
	require.NoError(t, err)
	require.Equal(t, relayUnitPolicy{Restart: true, Delay: unitRestartDelay}, policy, "the deployed relay units must restart on failure (#669)")
	write := func(t *testing.T, relay, standby string) string {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "relais-relay.service"), []byte(relay), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "relais-relay-standby.service"), []byte(standby), 0600))
		return dir
	}
	reverted := "[Unit]\nDescription=x\n\n[Service]\nRestart=no\n"
	policy, err = readRelayUnitPolicy(write(t, reverted, reverted))
	require.NoError(t, err)
	require.Equal(t, relayUnitPolicy{}, policy)
	bare := "[Service]\nRestart=on-failure\nRestartSec=2\n"
	policy, err = readRelayUnitPolicy(write(t, bare, bare))
	require.NoError(t, err)
	require.Equal(t, relayUnitPolicy{Restart: true, Delay: 2 * time.Second}, policy)
	_, err = readRelayUnitPolicy(write(t, bare, reverted))
	require.ErrorContains(t, err, "different restart policies")
	always := "[Service]\nRestart=always\n"
	_, err = readRelayUnitPolicy(write(t, always, always))
	require.ErrorContains(t, err, "unsupported Restart=always")
}

// A gap longer than 1 s at either fault fails, including one that fell out of
// the caller's retained history before grading.
func TestRelayReplenishGradingCoversBothFaults(t *testing.T) {
	report, killed, until := restartedReport()
	old := relay.RelayStatus{Instance: "old", Stats: relay.Stats{WorkerPackets: 20}, Continuity: &relay.ContinuityStatus{Epoch: 1}}
	next := relay.RelayStatus{Instance: "new", Stats: relay.Stats{WorkerPackets: 30, RoutesRestored: 1}, Continuity: &relay.ContinuityStatus{Epoch: 3, ClaimAt: killed.Add(50 * time.Millisecond)}}
	grade := func(r *callharness.Report) bool {
		return measureRelayStandby(r, "127.0.0.1:9", killed, until, old, next, 60*time.Millisecond, 70*time.Millisecond).Pass
	}
	require.True(t, grade(report))
	steady := func() []time.Duration {
		var arrivals []time.Duration
		for at := 990 * time.Millisecond; at <= 4*time.Second; at += 20 * time.Millisecond {
			arrivals = append(arrivals, at)
		}
		return arrivals
	}
	cut := func(arrivals []time.Duration, from, to time.Duration) []time.Duration {
		var kept []time.Duration
		for _, at := range arrivals {
			if at < from || at >= to {
				kept = append(kept, at)
			}
		}
		return kept
	}
	until = report.StartedAt.Add(4 * time.Second)
	for name, arrivals := range map[string][]time.Duration{
		"first fault gap 1.2 s":  cut(steady(), 1100*time.Millisecond, 2300*time.Millisecond),
		"second fault gap 1.2 s": cut(steady(), 2500*time.Millisecond, 3700*time.Millisecond),
		// History pruned both faults: only the last 20 ms spacing is retained.
		"faults outside retained history": cut(steady(), 0, 3800*time.Millisecond),
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := restartedReport()
			for i := range r.Tracks {
				r.Tracks[i].Arrivals = arrivals
				r.Tracks[i].LastArrival = arrivals[len(arrivals)-1]
			}
			require.False(t, grade(r))
		})
	}
}

// Opt-in process drill (#669): one live call, two relay faults in a row, with
// equal fault spacing. Restart=no (the policy before #669) leaves no standby
// for the second fault; the deployed Restart=on-failure units restart the
// fenced relay as a waiting relay, and the call survives both faults.
func TestRelayReplenishProcessDrill(t *testing.T) {
	if testing.Short() || os.Getenv("RELAIS_TEST_RELAY_REPLENISH") != "1" {
		t.Skip("set RELAIS_TEST_RELAY_REPLENISH=1 after make build, with dedicated test Redis")
	}
	addr := redistestenv.Address(t)
	require.NotEmpty(t, addr)
	bin, err := filepath.Abs("../../bin")
	require.NoError(t, err)
	deployed, err := readRelayUnitPolicy(filepath.Join("..", "..", "deploy", "aws", "units"))
	require.NoError(t, err)
	// Without this, reverted units would run two negative controls and pass.
	require.True(t, deployed.Restart, "deployed relay units must restart a failed relay")
	for _, policy := range []relayUnitPolicy{{}, deployed} {
		t.Run(fmt.Sprintf("restart=%t", policy.Restart), func(t *testing.T) {
			manager := &clusterprocess.Manager{}
			defer manager.Stop(false)
			ctx, stop := context.WithTimeout(context.Background(), 90*time.Second)
			defer stop()
			env := processEnv(strings.Repeat("00", 32), addr, "relais:replenish-test:"+strconv.FormatInt(time.Now().UnixNano(), 10)+":")
			r, err := relayReplenishTrial(ctx, manager, bin, t.TempDir(), env, 2*time.Second, 2*time.Second, policy, false)
			if !policy.Restart {
				require.ErrorIs(t, err, errSecondFaultUnsurvived)
				return
			}
			require.NoError(t, err)
			require.True(t, r.Pass, "%+v", r)
			require.Positive(t, r.RoutesRestored)
		})
	}
}
