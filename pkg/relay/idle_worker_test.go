package relay

import (
	"net/netip"
	"testing"

	"github.com/relaishq/relais/pkg/sessionstore"

	"github.com/stretchr/testify/require"
)

func TestIdleWorkerLegRemovalCannotRevokeSuccessor(t *testing.T) {
	r := startTestRelay(t, Config{}).relay
	addr := netip.MustParseAddrPort("192.0.2.1:1000")
	const old = "00112233445566778899aabbccddeeff"
	const fresh = "ffeeddccbbaa99887766554433221100"
	for _, entry := range []struct{ token, instance string }{{old, "old"}, {fresh, "fresh"}} {
		owner := sessionstore.OwnerID{Name: "name", Instance: sessionstore.DialOutInstancePrefix + entry.instance}
		if entry.token == fresh {
			require.NoError(t, r.RemoveOwner(t.Context(), r.endpointOwner(addr), addr))
		}
		require.NoError(t, r.ExpectWorker(entry.token, owner))
		require.True(t, r.observeLeg(entry.token, addr))
		require.NoError(t, r.AddBoundWorker(addr, entry.token, owner))
	}
	require.Error(t, r.workerRoute(t.Context(), deleteRoute, testRouteRequest(r, sessionstore.OwnerID{Name: "name", Instance: sessionstore.DialOutInstancePrefix + "old"}, addr)))
	require.True(t, r.registered(addr))
	require.False(t, r.observeLeg(old, addr))
	require.True(t, r.observeLeg(fresh, addr))
	require.NoError(t, r.workerRoute(t.Context(), deleteRoute, testRouteRequest(r, sessionstore.OwnerID{Name: "name", Instance: sessionstore.DialOutInstancePrefix + "fresh"}, addr)))
	require.False(t, r.registered(addr))
	require.False(t, r.observeLeg(fresh, addr))
	require.NoError(t, r.RegisterOwner(sessionstore.OwnerID{Name: "name", Instance: "retired"}, addr))
	require.NoError(t, r.RemoveOwner(t.Context(), r.endpointOwner(addr), addr))
	require.NoError(t, r.RegisterOwner(sessionstore.OwnerID{Name: "name", Instance: "replacement"}, addr))
	require.Error(t, r.workerRoute(t.Context(), deleteRoute, testRouteRequest(r, sessionstore.OwnerID{Name: "name", Instance: "retired"}, addr)))
	require.True(t, r.registered(addr), "a delayed removal cannot revoke the replacement static instance")
}
