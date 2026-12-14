package controlplane

import (
	"context"
	"net/netip"
	"testing"

	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type ownerRecorder struct{ owners []sessionstore.OwnerID }

func (r *ownerRecorder) RegisterOwner(_ context.Context, o sessionstore.OwnerID, _ netip.AddrPort) error {
	r.owners = append(r.owners, o)
	return nil
}
func (r *ownerRecorder) Status(context.Context) (relay.RelayStatus, error) {
	return relay.RelayStatus{Instance: "same"}, nil
}

func TestStaticRestartReEnrollsNewOwner(t *testing.T) {
	plane, a, _, _ := setup(t)
	ctx := t.Context()
	plane.BeginBootstrap(nil)
	rec := &ownerRecorder{}
	var registry RelayWorkerRegistry
	require.NoError(t, registry.Sync(ctx, plane, rec))
	before := plane.ownerID(plane.workers["a"])
	// Same address, new process instance.
	_, err := plane.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: a.addr, Instance: "restarted"})
	require.ErrorContains(t, err, "takeover in progress")
	plane.mu.Lock()
	plane.workers["a"].observation.recoveryFinished(true)
	plane.mu.Unlock()
	reply, err := plane.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: a.addr, Instance: "restarted"})
	require.NoError(t, err)
	require.NotEmpty(t, reply.Token)
	_, err = plane.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: a.addr, Instance: "restarted", Token: reply.Token})
	require.NoError(t, err)
	after := plane.ownerID(plane.workers["a"])
	require.NotEqual(t, before, after)
	require.False(t, plane.workers["a"].observation.knowledge().eligible, "replacement awaits relay enrollment")
	rec.owners = nil
	require.NoError(t, registry.Sync(ctx, plane, rec))
	require.NoError(t, registry.Sync(ctx, plane, rec))
	require.Equal(t, []sessionstore.OwnerID{after}, rec.owners)
	require.True(t, plane.workers["a"].observation.knowledge().eligible)
}
