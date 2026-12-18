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
	"github.com/stretchr/testify/require"
)

func TestRelayReplenishFlagsRefuseOtherFaultModes(t *testing.T) {
	for _, name := range []string{"runs", "after", "bin", "redis", "redis-server", "verbose", "relay-replenish", "relay-standby", "relay-restart", "worker-restart", "relay-loss", "topology"} {
		flags := flag.NewFlagSet("replenish", flag.ContinueOnError)
		flags.String(name, "", "")
		require.NoError(t, flags.Parse([]string{"-" + name + "=test"}))
		err := validateRelayReplenishFlags(flags)
		if strings.Contains(" runs after bin redis redis-server verbose relay-replenish ", " "+name+" ") {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "relay-replenish cannot combine")
		}
	}
}

// Opt-in process drill (#669): one live call, two relay faults in a row.
// Restart=no (the policy before #669) leaves no standby for the second fault;
// Restart=on-failure restarts the fenced relay as a waiting standby, and the
// call survives both faults.
func TestRelayReplenishProcessDrill(t *testing.T) {
	if testing.Short() || os.Getenv("RELAIS_TEST_RELAY_REPLENISH") != "1" {
		t.Skip("set RELAIS_TEST_RELAY_REPLENISH=1 after make build, with dedicated test Redis")
	}
	addr := redistestenv.Address(t)
	require.NotEmpty(t, addr)
	bin, err := filepath.Abs("../../bin")
	require.NoError(t, err)
	for _, replenish := range []bool{false, true} {
		t.Run(fmt.Sprintf("replenish=%t", replenish), func(t *testing.T) {
			manager := &clusterprocess.Manager{}
			defer manager.Stop(false)
			ctx, stop := context.WithTimeout(context.Background(), 90*time.Second)
			defer stop()
			env := processEnv(strings.Repeat("00", 32), addr, "relais:replenish-test:"+strconv.FormatInt(time.Now().UnixNano(), 10)+":")
			r, err := relayReplenishTrial(ctx, manager, bin, t.TempDir(), env, 2*time.Second, 2*time.Second, replenish, false)
			if !replenish {
				require.ErrorIs(t, err, errSecondFaultUnsurvived)
				return
			}
			require.NoError(t, err)
			require.True(t, r.Pass, "%+v", r)
			require.Positive(t, r.RoutesRestored)
		})
	}
}
