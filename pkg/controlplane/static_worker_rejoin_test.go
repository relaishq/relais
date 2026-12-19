package controlplane

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func outageRelay(t *testing.T, store sessionstore.Store, slot, instance string, epoch uint64) (*relay.Relay, *RemoteRelay, *atomic.Bool) {
	t.Helper()
	server, err := relay.New(relay.Config{PublicAddr: "127.0.0.1:0", WorkerAddr: "127.0.0.1:0", Owners: store, SlotID: slot, InstanceID: instance, Continuity: &relay.ContinuityStatus{Epoch: epoch}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	var offline atomic.Bool
	handler := server.PrivateHandler()
	httpRelay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpRelay.Close)
	return server, &RemoteRelay{URL: httpRelay.URL}, &offline
}

func TestWorkerLifecycleDuringRelayOutage(t *testing.T) {
	for _, action := range []string{"retire", "static restart", "replace"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			p, worker, _, _ := setup(t)
			server, remote, offline := outageRelay(t, p.store, "", "original", 0)
			p.relay = remote
			var registry RelayWorkerRegistry
			require.NoError(t, registry.Sync(ctx, p, remote))
			old := p.workers["a"]
			offline.Store(true)
			old.observation.recordHeartbeat(time.Now().Add(-2 * p.config.RetirementGrace))
			expireObservedWorker(t, old)
			old.observation.recoveryFinished(true)
			switch action {
			case "retire":
				p.retireWorker(ctx, old)
				require.NotContains(t, p.workers, "a")
			case "static restart":
				reply, err := p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: worker.addr, Instance: "replacement"})
				require.NoError(t, err)
				_, err = p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: worker.addr, Instance: "replacement", Token: reply.Token})
				require.NoError(t, err)
				require.Equal(t, "replacement", p.ownerID(old).Instance)
			case "replace":
				replacement := &fakeWorker{name: "a", instance: "replacement"}
				require.NoError(t, p.Replace("a", worker.addr, replacement))
			}
			require.Error(t, registry.Sync(ctx, p, remote))
			offline.Store(false)
			require.NoError(t, registry.Sync(ctx, p, remote))
			wantWorkers := 2
			if action == "retire" {
				wantWorkers = 1
			}
			require.Equal(t, wantWorkers, server.Stats().Workers)
			require.Empty(t, p.routeRemovals)
			if action != "retire" {
				require.NoError(t, remote.RegisterOwner(ctx, p.ownerID(p.workers["a"]), worker.addr))
			}
		})
	}
}

func TestRetiredRoutesRecoverPerRelay(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	p := New(nil, store)
	bindings := relayTestSlots()
	var remotes []*RemoteRelay
	var servers []*relay.Relay
	var offline *atomic.Bool
	for i, b := range bindings {
		id := b.Slot.ID
		proc := sessionstore.RelayProcess{Owner: id, PID: i + 1, Start: "1", Host: "host", Namespace: "ns", Executable: "relay"}
		lease, err := store.ClaimRelay(ctx, id, proc, time.Minute)
		require.NoError(t, err)
		server, remote, down := outageRelay(t, store, id, id, lease.Epoch)
		bindings[i].Relay = remote
		bindings[i].Slot.Leg, bindings[i].Slot.Public = server.WorkerAddr(), server.PublicAddr()
		servers, remotes = append(servers, server), append(remotes, remote)
		offline = down
	}
	require.NoError(t, p.ConfigureRelaySet(ctx, bindings))
	addr := netip.MustParseAddrPort("127.0.0.1:17001")
	worker := &relayProtocolWorker{fakeWorker: &fakeWorker{name: "a", addr: addr}}
	require.NoError(t, p.Register("a", addr, worker))
	registries := []RelayWorkerRegistry{{Slot: bindings[0].Slot.ID}, {Slot: bindings[1].Slot.ID}}
	for i := range registries {
		require.NoError(t, registries[i].Sync(ctx, p, remotes[i]))
	}
	offline.Store(true)
	old := p.workers["a"]
	expireObservedWorker(t, old)
	old.observation.recoveryFinished(true)
	next := &relayProtocolWorker{fakeWorker: &fakeWorker{name: "a", instance: "next", addr: addr}}
	require.NoError(t, p.Replace("a", addr, next))
	require.Error(t, registries[1].Sync(ctx, p, remotes[1]))
	require.NoError(t, registries[0].Sync(ctx, p, remotes[0]))
	require.NoError(t, remotes[0].RegisterOwner(ctx, next.OwnerID(), addr))
	require.True(t, p.workerRelayReadyLocked(p.workers["a"]))
	require.Len(t, p.routeRemovals, 1)
	offline.Store(false)
	require.NoError(t, registries[1].Sync(ctx, p, remotes[1]))
	require.NoError(t, remotes[1].RegisterOwner(ctx, next.OwnerID(), addr))
	require.Empty(t, p.routeRemovals)
	for _, server := range servers {
		require.Equal(t, 1, server.Stats().Workers)
	}
}

func TestDeferredRouteRemovalSurvivesControlRestart(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("relay_restarted=%t", restarted), func(t *testing.T) {
			ctx := t.Context()
			store := sessionstore.NewMemory()
			server, remote, offline := outageRelay(t, store, "", "original", 0)
			p := New(remote, store)
			authorizeLongControl(t, p)
			addr := netip.MustParseAddrPort("127.0.0.1:17001")
			owner := sessionstore.OwnerID{Name: "a", Instance: "old"}
			require.NoError(t, p.RegisterInboundRoute(ctx, remote, owner, addr))
			var registry RelayWorkerRegistry
			require.NoError(t, registry.Sync(ctx, p, remote))
			offline.Store(true)
			require.NoError(t, p.removeOwnerRoutes(ctx, owner, addr, false))
			require.NoError(t, p.ReleaseControl(ctx))
			offline.Store(false)
			if restarted {
				server, remote, _ = outageRelay(t, store, "", "replacement", 0)
			}
			next := New(remote, store)
			authorizeLongControl(t, next)
			next.SetRelayReady(true)
			require.NoError(t, next.rebuild(ctx, nil))
			require.Len(t, next.routeRemovals, 1)
			registry = RelayWorkerRegistry{}
			require.NoError(t, registry.Sync(ctx, next, remote))
			require.Empty(t, next.routeRemovals)
			require.Zero(t, server.Stats().Workers)
			status, err := remote.Status(ctx)
			require.NoError(t, err)
			if restarted {
				require.Zero(t, status.RouteRevision, "old removal never reaches the replacement relay")
			}
			records, err := store.ControlRecords(ctx, next.restart.guard.Load().lease)
			require.NoError(t, err)
			for key := range records {
				require.False(t, strings.HasPrefix(key, "route-removal:"))
			}
		})
	}
}

func TestRetireRouteWhenControlJournalFull(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	server, remote, _ := outageRelay(t, store, "", "original", 0)
	p := New(remote, store)
	authorizeLongControl(t, p)
	addr := netip.MustParseAddrPort("127.0.0.1:17001")
	owner := sessionstore.OwnerID{Name: "a", Instance: "old"}
	require.NoError(t, p.RegisterInboundRoute(ctx, remote, owner, addr))
	guard := p.restart.guard.Load().lease
	for i := range sessionstore.MaxControlRecords {
		require.NoError(t, p.putControlRecord(ctx, guard, fmt.Sprintf("occupied:%d", i), true))
	}
	require.NoError(t, p.removeOwnerRoutes(ctx, owner, addr, false))
	require.Zero(t, server.Stats().Workers)
	require.Empty(t, p.routeRemovals)
}
