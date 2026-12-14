package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func workerRequestStatus(t *testing.T, r *Relay, method, path string, body WorkerRouteRequest) int {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	r.PrivateHandler().ServeHTTP(response, httptest.NewRequest(method, path, bytes.NewReader(data)))
	return response.Code
}

func (r *Relay) registered(worker netip.AddrPort) bool {
	r.registryMu.RLock()
	defer r.registryMu.RUnlock()
	_, ok := r.endpointOwners[worker]

	return ok
}

func testRouteRequest(r *Relay, owner sessionstore.OwnerID, addr netip.AddrPort) WorkerRouteRequest {
	return WorkerRouteRequest{Owner: owner, Address: addr, Fence: RelayStatus{Instance: r.instance, Continuity: r.cfg.Continuity, RouteRevision: r.routeRevision.Load()}.RouteFence(0)}
}

func TestOwnerRouteEnrollment(t *testing.T) {
	for _, rule := range []string{"retry", "duplicate tuple", "duplicate owner", "stale install", "stale delete", "static tokenless"} {
		t.Run(rule, func(t *testing.T) {
			sys := startTestRelay(t, Config{Continuity: &ContinuityStatus{Epoch: 3}})
			r := sys.relay
			worker := &testWorker{conn: listenLoopback(t)}
			addr := worker.addr()
			first := testRouteRequest(r, sessionstore.OwnerID{Name: "a", Instance: "one"}, addr)
			post := func(req WorkerRouteRequest) int {
				return workerRequestStatus(t, r, http.MethodPost, "/workers/inbound", req)
			}
			del := func(req WorkerRouteRequest) int { return workerRequestStatus(t, r, http.MethodDelete, "/workers", req) }
			require.Equal(t, 204, post(first))
			installed := testRouteRequest(r, first.Owner, addr)
			other := installed
			switch rule {
			case "retry":
				_, err := sys.cfg.Owners.(sessionstore.Store).Claim(t.Context(), sessionA, first.Owner, time.Minute)
				require.NoError(t, err)
				caller := newTestCaller(t)
				sys.connect(t, caller, worker, sessionA)
				before, ok := r.flows.forwardRoute(caller.addr())
				require.True(t, ok)
				require.Equal(t, 204, post(first))
				require.Equal(t, installed.Fence.Revision, r.routeRevision.Load())
				after, ok := r.flows.forwardRoute(caller.addr())
				require.True(t, ok)
				require.Equal(t, before, after)
				caller.send(t, media, r.PublicAddr())
				worker.expect(t, caller.addr(), media)
				require.Equal(t, 204, del(installed))
				deleted := r.routeRevision.Load()
				require.Equal(t, 204, del(installed))
				require.Equal(t, deleted, r.routeRevision.Load())
			case "duplicate tuple":
				other.Owner.Name = "other"
				require.Equal(t, 409, post(other))
				require.False(t, r.ownerEndpoint(other.Owner).IsValid())
			case "duplicate owner":
				other.Address = netip.MustParseAddrPort("192.0.2.8:4568")
				require.Equal(t, 409, post(other))
				require.False(t, r.registered(other.Address))
			case "stale install":
				other.Fence.RelayEpoch--
				require.Equal(t, 409, post(other))
				require.Equal(t, 204, del(installed))
				require.Equal(t, 409, post(first))
				require.False(t, r.registered(addr))
			case "stale delete":
				require.Equal(t, 409, del(first), "delete predates installation")
				other.Address = netip.MustParseAddrPort("192.0.2.8:4568")
				require.Equal(t, 409, del(other))
				other = installed
				other.Owner.Name = "wrong"
				require.Equal(t, 409, del(other))
				other = installed
				other.Owner.Instance = "dead"
				require.Equal(t, 409, del(other))
				require.Equal(t, 204, del(installed))
				require.Equal(t, 204, post(testRouteRequest(r, first.Owner, addr)))
				require.Equal(t, 409, post(first), "superseded install is stale even after same-owner re-enrollment")
				require.Equal(t, 409, del(installed))
				require.Equal(t, addr, r.ownerEndpoint(first.Owner))
			case "static tokenless":
				require.Equal(t, 204, del(installed))
				other = testRouteRequest(r, first.Owner, addr)
				require.Equal(t, 409, workerRequestStatus(t, r, http.MethodPost, "/workers", other))
				other.Owner = dialOwner
				require.Equal(t, 409, post(other))
				require.False(t, r.registered(addr))
			}
		})
	}
}

func TestOwnerRouteDeleteBeforeInstall(t *testing.T) {
	r := startTestRelay(t, Config{}).relay
	addr := netip.MustParseAddrPort("192.0.2.8:4567")
	req := testRouteRequest(r, dialOwner, addr)
	req.Token = "00112233445566778899aabbccddeeff"
	require.Equal(t, 204, workerRequestStatus(t, r, http.MethodPost, "/workers/expect", req))
	require.True(t, r.observeLeg(req.Token, addr))
	revoke := req
	revoke.Token = ""
	require.Equal(t, 204, workerRequestStatus(t, r, http.MethodDelete, "/workers", revoke))
	require.Equal(t, 409, workerRequestStatus(t, r, http.MethodPost, "/workers", req))
	req.Fence = testRouteRequest(r, dialOwner, addr).Fence
	require.Equal(t, 409, workerRequestStatus(t, r, http.MethodPost, "/workers", req))
	req.Token = "112233445566778899aabbccddeeff00"
	require.Equal(t, 204, workerRequestStatus(t, r, http.MethodPost, "/workers/expect", req))
	require.True(t, r.observeLeg(req.Token, addr))
	require.Equal(t, 204, workerRequestStatus(t, r, http.MethodDelete, "/workers", revoke))
	require.Equal(t, 204, workerRequestStatus(t, r, http.MethodPost, "/workers", req))
}

func TestOwnerRouteControlEpochChange(t *testing.T) {
	store := sessionstore.NewMemory()
	r := startTestRelay(t, Config{Owners: store}).relay
	old, err := store.ClaimControl(t.Context(), "one", 10*time.Second)
	require.NoError(t, err)
	req := testRouteRequest(r, dialOwner, netip.MustParseAddrPort("192.0.2.8:4567"))
	req.Token = "00112233445566778899aabbccddeeff"
	req.Fence.ControlEpoch = old.Epoch
	require.Equal(t, 204, workerRequestStatus(t, r, http.MethodPost, "/workers/expect", req))
	require.True(t, r.observeLeg(req.Token, req.Address))
	require.NoError(t, store.ReleaseControl(t.Context(), old))
	next, err := store.ClaimControl(t.Context(), "two", 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, 409, workerRequestStatus(t, r, http.MethodPost, "/workers", req))
	req.Fence.ControlEpoch = next.Epoch
	require.Equal(t, 409, workerRequestStatus(t, r, http.MethodPost, "/workers", req), "new authority needs fresh token evidence")
	req.Token = "112233445566778899aabbccddeeff00"
	require.Equal(t, 204, workerRequestStatus(t, r, http.MethodPost, "/workers/expect", req))
	require.True(t, r.observeLeg(req.Token, req.Address))
	require.Equal(t, 204, workerRequestStatus(t, r, http.MethodPost, "/workers", req))
	req.Fence.ControlEpoch = old.Epoch
	require.Equal(t, 409, workerRequestStatus(t, r, http.MethodDelete, "/workers", req))
	require.Equal(t, req.Address, r.ownerEndpoint(req.Owner))
}

func TestOwnerRouteRestartEvidence(t *testing.T) {
	store := sessionstore.NewMemory()
	caller := newTestCaller(t)
	worker := &testWorker{conn: listenLoopback(t)}
	addr := worker.addr()
	old := startTestRelay(t, Config{Owners: store}).relay
	body := testRouteRequest(old, sessionstore.OwnerID{Name: "a", Instance: "one"}, addr)
	require.Equal(t, http.StatusNoContent, workerRequestStatus(t, old, http.MethodPost, "/workers/inbound", body))
	lease, err := store.Claim(t.Context(), "call", body.Owner, time.Minute)
	require.NoError(t, err)
	now := time.Now()
	record := sessionstore.Route{SessionID: lease.SessionID, Generation: lease.Epoch, Caller: caller.addr(), ConfirmedAt: now, LastAuthenticated: now, ExpiresAt: now.Add(time.Minute)}
	require.NoError(t, store.PutRoute(t.Context(), record, false))
	next := startTestRelay(t, Config{Owners: store, Routes: store}).relay
	require.Zero(t, next.Stats().RoutesRestored)
	require.Equal(t, 409, workerRequestStatus(t, next, http.MethodPost, "/workers/inbound", body))
	require.False(t, next.registered(addr))
	_, ok := next.flows.forwardRoute(record.Caller)
	require.False(t, ok)
	caller.send(t, media, next.PublicAddr())
	worker.expectNothing(t)
	worker.sendTo(t, caller.addr(), dtlsReply, next.WorkerAddr())
	caller.expectNothing(t)
	body = testRouteRequest(next, body.Owner, addr)
	require.Equal(t, http.StatusNoContent, workerRequestStatus(t, next, http.MethodPost, "/workers/inbound", body))
	require.Eventually(t, func() bool { return next.Stats().RoutesRestored == 1 }, time.Second, time.Millisecond)
	caller.send(t, media, next.PublicAddr())
	worker.expect(t, caller.addr(), media)
	worker.sendTo(t, caller.addr(), dtlsReply, next.WorkerAddr())
	caller.expect(t, next.PublicAddr(), dtlsReply)
}

// Reusing the socket does not transfer a confirmed caller, pending replay,
// or queued ciphertext to the new process. A fenced move can transfer them.
func TestOwnerRouteReuseFencesMediaAndReplay(t *testing.T) {
	sys := startTestRelay(t, Config{Buffer: &BufferConfig{}, HoldTimeout: time.Minute})
	r := sys.relay
	worker := sys.worker(t, sessionA)
	caller := newTestCaller(t)
	sys.connect(t, caller, worker, sessionA)
	packet := bufferRTP(t, 42, 11)
	caller.send(t, packet, r.PublicAddr())
	worker.expect(t, caller.addr(), packet)
	old := relayFixtureOwner(worker.addr())
	_, err := r.BeginReplay(t.Context(), sessionA, worker.addr(), map[uint32]uint64{42: 10})
	require.NoError(t, err)
	require.NoError(t, r.workerRoute(t.Context(), deleteRoute, testRouteRequest(r, old, worker.addr())))
	next := sessionstore.OwnerID{Name: old.Name, Instance: "replacement"}
	require.NoError(t, r.workerRoute(t.Context(), installInboundRoute, testRouteRequest(r, next, worker.addr())))
	worker.sendTo(t, caller.addr(), dtlsReply, r.WorkerAddr())
	caller.expectNothing(t)
	_, err = r.ReplaySession(t.Context(), sessionA, worker.addr())
	require.Error(t, err)
	_, err = r.ReleaseSession(sessionA, worker.addr())
	require.ErrorIs(t, err, errStaleRoute)
	worker.expectNothing(t)
	store := sys.cfg.Owners.(sessionstore.Store)
	lease, err := store.Get(t.Context(), sessionA)
	require.NoError(t, err)
	lease, err = store.Transfer(t.Context(), lease, next, time.Minute)
	require.NoError(t, err)
	// Control can know a worker's address on another relay. The receiving
	// relay resolves the lease owner to its own enrolled tuple.
	command := RouteRequest{Repair: true, Epoch: lease.Epoch, ToOwner: next, To: netip.MustParseAddrPort("192.0.2.8:4567")}
	body, err := json.Marshal(command)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	r.PrivateHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/sessions/"+sessionA+"/move", bytes.NewReader(body)))
	require.Equal(t, http.StatusNoContent, response.Code)
	_, err = r.ReplaySession(t.Context(), sessionA, worker.addr())
	require.NoError(t, err)
	worker.expect(t, caller.addr(), packet)
	worker.sendTo(t, caller.addr(), dtlsReply, r.WorkerAddr())
	caller.expect(t, r.PublicAddr(), dtlsReply)
}

func TestOwnerRouteReuseFencesLiveFlow(t *testing.T) {
	sys := startTestRelay(t, Config{})
	worker := sys.worker(t, sessionA)
	caller := newTestCaller(t)
	sys.connect(t, caller, worker, sessionA)
	r := sys.relay
	old := relayFixtureOwner(worker.addr())
	require.NoError(t, r.workerRoute(t.Context(), deleteRoute, testRouteRequest(r, old, worker.addr())))
	require.NoError(t, r.RegisterOwner(sessionstore.OwnerID{Name: old.Name, Instance: "next"}, worker.addr()))
	require.ErrorIs(t, r.HoldSession(t.Context(), sessionA, worker.addr()), errStaleRoute)
	caller.send(t, media, r.PublicAddr())
	worker.expectNothing(t)
	worker.sendTo(t, caller.addr(), dtlsReply, r.WorkerAddr())
	caller.expectNothing(t)
}
