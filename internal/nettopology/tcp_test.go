package nettopology

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const tcpFixture = `Ip: Forwarding
Ip: 1
Tcp: RtoAlgorithm RetransSegs
Tcp: 1 7
TcpExt: TCPLossProbes TCPLossProbeRecovery TCPTimeouts TCPSynRetrans TCPFastRetrans TCPSpuriousRTOs
TcpExt: 3 2 1 4 5 6
`

func TestTCPCountersMissingMalformedAndUnrelatedSections(t *testing.T) {
	counters, missing, err := ParseTCPCounters(tcpFixture)
	require.NoError(t, err)
	require.Empty(t, missing)
	require.Equal(t, uint64(7), counters["TcpRetransSegs"])
	require.Equal(t, uint64(3), counters["TCPLossProbes"])
	counters, missing, err = ParseTCPCounters("Tcp: RetransSegs\nTcp: 0\n")
	require.NoError(t, err)
	require.Len(t, missing, 6)
	require.Equal(t, map[string]uint64{"TcpRetransSegs": 0}, counters)
	for _, raw := range []string{"Tcp: RetransSegs\n", "Tcp: RetransSegs\nTcp: -1\n", "Tcp: RetransSegs\nTcp: 1 2\n"} {
		_, _, err = ParseTCPCounters(raw)
		require.Error(t, err)
	}
}
func TestTCPReadsOwnedNamespacesAndDriverWithoutMutations(t *testing.T) {
	p, err := NewPlan(0, 123, "aabbccddee", 2)
	require.NoError(t, err)
	var commands []Command
	topology := &Topology{Plan: p, runner: func(_ context.Context, c Command) (string, error) {
		commands = append(commands, c)
		return tcpFixture, nil
	}}
	snapshots := topology.SnapshotTCP(context.Background())
	require.Len(t, snapshots, len(p.Roles)+2)
	for i, s := range snapshots {
		require.NoError(t, err)
		require.Empty(t, s.Error)
		require.Empty(t, s.Missing)
		require.Equal(t, uint64(7), s.Counters["TcpRetransSegs"])
		command := commands[i]
		require.Equal(t, []string{"cat", "/proc/net/snmp", "/proc/net/netstat"}, []string(command[len(command)-3:]))
		if s.Role == "driver" {
			require.Len(t, command, 3)
		} else {
			require.Equal(t, []string{"ip", "netns", "exec", s.Namespace}, []string(command[:4]))
		}
	}
	topology.runner = func(context.Context, Command) (string, error) { return "", errors.New("read failed") }
	for _, s := range topology.SnapshotTCP(context.Background()) {
		require.Contains(t, s.Error, "read failed")
		require.Empty(t, s.Counters)
	}
}
func TestPrivateRouteTuningScopeAndObservedSettings(t *testing.T) {
	p, err := NewPlan(0, 123, "aabbccddee", 2)
	require.NoError(t, err)
	var commands []Command
	topology := &Topology{Plan: p, runner: func(_ context.Context, c Command) (string, error) {
		commands = append(commands, c)
		return "rto_min lock 5ms quickack 1", nil
	}}
	settings, err := topology.TunePrivateRoutes(context.Background())
	require.NoError(t, err)
	require.Len(t, settings, 6)
	require.Len(t, commands, 12)
	for _, c := range commands {
		require.Equal(t, "ip", c[0])
		if c[1] != "-n" {
			continue
		}
		require.True(t, strings.HasPrefix(c[2], p.ID+"-"))
		require.NotEqual(t, p.Roles["caller"].Namespace, c[2])
		require.NotEqual(t, p.FabricNamespace, c[2])
		require.Equal(t, p.Datacentre.String(), c[5])
	}
	// lossy-dc's uncertainty proxy runs in the driver namespace (#765): its DC
	// route on the owned management veth is tuned and verified like the roles.
	dc := p.Datacentre.String()
	require.Contains(t, commands, Command{"ip", "route", "change", dc, "dev", p.ManagementHost, "src", p.Host.String(), "rto_min", "5ms", "quickack", "1"})
	require.Contains(t, commands, Command{"ip", "route", "show", dc, "dev", p.ManagementHost})
	var driverRoutes int
	for _, c := range commands {
		if c[1] != "-n" {
			driverRoutes++
		}
	}
	require.Equal(t, 2, driverRoutes, "no other driver-namespace route is changed or read")
	require.Equal(t, PrivateRoute{Role: "driver", Interface: p.ManagementHost, Prefix: dc, RtoMin: 5 * time.Millisecond, QuickACK: true, Observed: "rto_min lock 5ms quickack 1"}, settings[5])
	topology.runner = func(context.Context, Command) (string, error) { return "rto_min lock 200ms", nil }
	_, err = topology.TunePrivateRoutes(context.Background())
	require.ErrorContains(t, err, "not observed")
	topology.runner = func(_ context.Context, c Command) (string, error) {
		if c[1] != "-n" {
			return "10.0.0.0/24 proto kernel scope link", nil
		}
		return "rto_min lock 5ms quickack 1", nil
	}
	_, err = topology.TunePrivateRoutes(context.Background())
	require.ErrorContains(t, err, "not observed for driver")
}

func TestPrivateRouteObservationsDoNotChangeRoutes(t *testing.T) {
	p, err := NewPlan(0, 123, "aabbccddee", 2)
	require.NoError(t, err)
	var commands []Command
	topology := &Topology{Plan: p, runner: func(_ context.Context, c Command) (string, error) {
		commands = append(commands, c)
		require.Equal(t, "ip", c[0])
		args := c[1:]
		if c[1] == "-n" {
			require.NotEqual(t, p.Roles["caller"].Namespace, c[2])
			require.NotEqual(t, p.FabricNamespace, c[2])
			args = c[3:]
		}
		require.Equal(t, []string{"route", "show", p.Datacentre.String(), "dev"}, []string(args[:4]))
		return "connected private route without explicit TCP metrics", nil
	}}
	routes, err := topology.ObservePrivateRoutes(context.Background())
	require.NoError(t, err)
	require.Len(t, routes, 6)
	require.Contains(t, commands, Command{"ip", "route", "show", p.Datacentre.String(), "dev", p.ManagementHost})
	for _, route := range routes {
		require.Equal(t, "connected private route without explicit TCP metrics", route.Observed)
		require.Zero(t, route.RtoMin)
		require.False(t, route.QuickACK)
	}
	topology.runner = func(context.Context, Command) (string, error) { return "", errors.New("route read failed") }
	_, err = topology.ObservePrivateRoutes(context.Background())
	require.ErrorContains(t, err, "route read failed")
}
