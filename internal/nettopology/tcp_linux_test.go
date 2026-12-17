//go:build linux

package nettopology

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLinuxProfilePrivateRouteTuningAndCounters(t *testing.T) {
	requireLinuxNamespaces(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	topology, err := Open(ctx, t.Logf)
	require.NoError(t, err)
	defer topology.Close()
	rootBefore, err := runCommand(ctx, Command{"ip", "-j", "route", "show", "table", "all"})
	require.NoError(t, err)
	callerCommand := Command{"ip", "-n", topology.Plan.Roles["caller"].Namespace, "-j", "route", "show", "table", "all"}
	callerBefore, err := runCommand(ctx, callerCommand)
	require.NoError(t, err)
	settings, err := topology.TunePrivateRoutes(ctx)
	require.NoError(t, err)
	require.Len(t, settings, 6)
	require.Equal(t, "driver", settings[5].Role)
	require.Equal(t, 5*time.Millisecond, settings[5].RtoMin)
	snapshots := topology.SnapshotTCP(ctx)
	require.Len(t, snapshots, 8)
	for _, s := range snapshots {
		require.Empty(t, s.Error)
		require.Empty(t, s.Missing)
		require.Len(t, s.Counters, len(TCPCounterNames))
	}
	rootAfter, err := runCommand(ctx, Command{"ip", "-j", "route", "show", "table", "all"})
	require.NoError(t, err)
	callerAfter, err := runCommand(ctx, callerCommand)
	require.NoError(t, err)
	// Only the driver's DC route on the owned management veth changes (#765).
	dc := topology.Plan.Datacentre.String()
	require.Equal(t, withoutRoute(t, rootBefore, dc), withoutRoute(t, rootAfter, dc))
	require.JSONEq(t, callerBefore, callerAfter)
	require.NoError(t, topology.Close())
	// Deleting the management veth removes the tuned driver route with it.
	leftover, err := runCommand(ctx, Command{"ip", "route", "show", dc})
	require.NoError(t, err)
	require.Empty(t, strings.TrimSpace(leftover))
}

// withoutRoute drops the table-main route to dst from `ip -j route` output.
func withoutRoute(t *testing.T, raw, dst string) []map[string]any {
	t.Helper()
	var routes, kept []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &routes))
	for _, route := range routes {
		if route["dst"] == dst && route["table"] == nil {
			continue
		}
		kept = append(kept, route)
	}
	require.Len(t, kept, len(routes)-1, "exactly one root route to %s", dst)
	return kept
}
