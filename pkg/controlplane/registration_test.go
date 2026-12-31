package controlplane

import (
	"bytes"
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/relaishq/relais/internal/workerlink"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

var fixtureCredential = workerauth.New()

func fixtureServer(name string, handler http.Handler) *httptest.Server {
	return httptest.NewServer(fixtureCredential.StatusHandler(name, handler))
}

func TestWorkerCredentialRotationRefusesOldAndUnknownCredentials(t *testing.T) {
	generate := func() workerauth.Credential {
		t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
		key, err := workerauth.Load()
		require.NoError(t, err)
		return key
	}
	previous, current, unknown := generate(), generate(), generate()
	for _, endpoint := range []struct{ method, path string }{{"POST", "link"}, {"GET", "status"}, {"POST", "heartbeat"}, {"POST", "mark-draining"}} {
		t.Run(endpoint.path, func(t *testing.T) {
			for _, controlKey := range []workerauth.Credential{previous, current} {
				p := New(nil, sessionstore.NewMemory())
				p.ConfigureWorkerRegistration(controlKey, true)
				links := p.ConfigureDialOut(nil, nil)
				defer links.Close()
				handler := links.Handler(p.ProcessHandler())
				for _, attempt := range []struct {
					name   string
					key    workerauth.Credential
					denied bool
				}{
					{"old", previous, controlKey == current}, {"unknown", unknown, true}, {"absent", workerauth.Credential{}, true}, {"current", controlKey, false},
				} {
					req := httptest.NewRequest(endpoint.method, "/private/workers/new-name/"+endpoint.path, nil)
					if attempt.key.Set() {
						attempt.key.Authorize(req, "new-name", nil)
					}
					rw := httptest.NewRecorder()
					handler.ServeHTTP(rw, req)
					require.Equal(t, attempt.denied, rw.Code == http.StatusForbidden, attempt.name)
				}
				require.Empty(t, p.workers)
				require.Nil(t, links.entry("new-name"), "no rejected request may allocate a link")
			}
		})
	}
}

func TestRegistrationPollRequiresFreshWorkerProof(t *testing.T) {
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	current, err := workerauth.Load()
	require.NoError(t, err)
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	revoked, err := workerauth.Load()
	require.NoError(t, err)
	status := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"inventory_known":true}`)) })
	for _, test := range []struct {
		name    string
		handler http.Handler
		ok      bool
	}{{"current", current.StatusHandler("w", status), true}, {"revoked", revoked.StatusHandler("w", status), false}, {"wrong-name", current.StatusHandler("other", status), false}, {"unsigned", status, false}} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(test.handler)
			defer server.Close()
			p := New(nil, sessionstore.NewMemory())
			p.ConfigureWorkerRegistration(current, true)
			_, err := p.remoteWorker(FixedWorker{Name: "w", URL: server.URL}).Status(t.Context())
			require.Equal(t, test.ok, err == nil)
		})
	}
}

func TestAuthenticatedWorkerRebuildUsesSavedNameAndFreshProof(t *testing.T) {
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	key, err := workerauth.Load()
	require.NoError(t, err)
	ctx := t.Context()
	store := sessionstore.NewMemory()
	address := netip.MustParseAddrPort("127.0.0.1:24133")
	status := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateapi.Write(w, mediaworker.WorkerStatus{Address: address, Instance: "running-process", InventoryKnown: true})
	})
	server := httptest.NewServer(key.StatusHandler("fresh", status))
	defer server.Close()
	announcement := HeartbeatRequest{HTTPPort: server.Listener.Addr().(*net.TCPAddr).AddrPort().Port(), Instance: "running-process", Address: address}
	newControl := func(credential workerauth.Credential) *Plane {
		p := New(&fakeRelay{}, store)
		p.ConfigureWorkerRegistration(credential, true)
		authorizeLongControl(t, p)
		p.SetRelayReady(true)
		return p
	}
	first := newControl(key)
	require.NoError(t, first.joinHTTPWorker(ctx, "fresh", "127.0.0.1:45678", announcement))
	saved, err := first.linkRecord(ctx, "fresh")
	require.NoError(t, err)
	require.True(t, saved.Dynamic)
	require.NoError(t, first.ReleaseControl(ctx))
	next := newControl(key)
	require.NoError(t, next.rebuild(ctx, nil))
	require.Equal(t, address, next.workers["fresh"].addr)
	require.False(t, next.workers["fresh"].observation.livenessUnknown)
	require.NoError(t, next.ReleaseControl(ctx))
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	rotatedKey, err := workerauth.Load()
	require.NoError(t, err)
	rotated := newControl(rotatedKey)
	require.NoError(t, rotated.rebuild(ctx, nil))
	require.True(t, rotated.workers["fresh"].observation.livenessUnknown)
	require.Error(t, rotated.joinHTTPWorker(ctx, "fresh", "127.0.0.1:45678", announcement))
	require.False(t, rotated.workers["fresh"].observation.knowledge().eligible)
}

func TestDiscoveryCompletesAfterAnnouncingHeartbeatTimesOut(t *testing.T) {
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	key, err := workerauth.Load()
	require.NoError(t, err)
	address := netip.MustParseAddrPort("127.0.0.1:24144")
	seen, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(key.StatusHandler("slow", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(seen)
		<-release
		privateapi.Write(w, mediaworker.WorkerStatus{Address: address, Instance: "running", InventoryKnown: true})
	})))
	defer server.Close()
	p := New(&fakeRelay{}, sessionstore.NewMemory())
	p.ConfigureWorkerRegistration(key, true)
	hb := HeartbeatRequest{Address: address, Instance: "running", HTTPPort: server.Listener.Addr().(*net.TCPAddr).AddrPort().Port()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.joinHTTPWorker(ctx, "slow", "127.0.0.1:45678", hb) }()
	<-seen
	cancel()
	// Another worker completes its admission while the first poll is blocked.
	fastAddr := netip.MustParseAddrPort("127.0.0.1:24145")
	fast := httptest.NewServer(key.StatusHandler("fast", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateapi.Write(w, mediaworker.WorkerStatus{Address: fastAddr, Instance: "fast", InventoryKnown: true})
	})))
	defer fast.Close()
	fastDone := make(chan error, 1)
	go func() {
		fastDone <- p.joinHTTPWorker(t.Context(), "fast", "127.0.0.1:45678", HeartbeatRequest{Address: fastAddr, Instance: "fast", HTTPPort: fast.Listener.Addr().(*net.TCPAddr).AddrPort().Port()})
	}()
	select {
	case err := <-fastDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		close(release)
		t.Fatal("fast registration blocked by another worker's poll")
	}
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, p.joinHTTPWorker(t.Context(), "slow", "127.0.0.1:45678", hb))
}

func TestWorkerRoutesRejectChangedBodies(t *testing.T) {
	p := New(nil, sessionstore.NewMemory())
	p.ConfigureWorkerRegistration(fixtureCredential, true)
	links := p.ConfigureDialOut(nil, nil)
	defer links.Close()
	handler := links.Handler(p.ProcessHandler())
	for _, route := range []string{"link", "heartbeat", "mark-draining"} {
		t.Run(route, func(t *testing.T) {
			var body bytes.Buffer
			if route == "link" {
				require.NoError(t, workerlink.WriteValue(&body, "hello", LinkHello{Instance: "changed", Sequence: 1, Contract: workerlink.ContractVersion, Status: mediaworker.WorkerStatus{InventoryKnown: true}}))
			} else {
				body.WriteString(`{"instance":"changed"}`)
			}
			r := httptest.NewRequest(http.MethodPost, "/private/workers/test/"+route, &body)
			r.ProtoMajor = 2
			fixtureCredential.Authorize(r, "test", []byte("different contents"))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			require.Equal(t, http.StatusForbidden, w.Code)
			require.Empty(t, p.workers)
			require.Nil(t, links.entry("test"))
		})
	}
}

func TestWorkerRoutesRequireConfiguredCredential(t *testing.T) {
	require.ErrorContains(t, (&DialOut{}).Run(t.Context()), "credential required")
	require.ErrorContains(t, (&RemoteHeartbeats{URL: "http://unused.invalid", Name: "a"}).Heartbeat(netip.AddrPort{}), "credential required")
	p, _, _, _ := setup(t)
	links := p.ConfigureDialOut([]string{"a"}, nil)
	defer links.Close()
	for _, route := range []string{"link", "heartbeat", "mark-draining", "status"} {
		method := http.MethodPost
		if route == "status" {
			method = http.MethodGet
		}
		req := httptest.NewRequest(method, "/private/workers/a/"+route, nil)
		fixtureCredential.Authorize(req, "a", nil)
		w := httptest.NewRecorder()
		links.Handler(p.ProcessHandler()).ServeHTTP(w, req)
		require.Equal(t, http.StatusForbidden, w.Code)
	}
	require.False(t, p.workers["a"].observation.draining)
	_, err := p.HTTPWorker("a", "http://unused.invalid", nil).Status(t.Context())
	require.ErrorContains(t, err, "credential required")
}

func TestRefusedDynamicHelloAllowsHTTPJoin(t *testing.T) {
	r := newAdmissionRig(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	r.p.ConfigureWorkerRegistration(fixtureCredential, true)
	_, err := r.openWorker(t, "new", "first", 1, 0, r.addr)
	require.Error(t, err)
	require.Nil(t, r.links.entry("new"))
	server := fixtureServer("new", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateapi.Write(w, mediaworker.WorkerStatus{Address: r.addr, Instance: "second", InventoryKnown: true})
	}))
	defer server.Close()
	hb := HeartbeatRequest{HTTPPort: server.Listener.Addr().(*net.TCPAddr).AddrPort().Port(), Address: r.addr, Instance: "second"}
	require.NoError(t, r.p.joinHTTPWorker(t.Context(), "new", "127.0.0.1:45678", hb))
	require.NotNil(t, r.p.workers["new"])
}

func TestRecoveredWorkerKeepsNameThroughRetirementGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		p := New(&fakeRelay{}, sessionstore.NewMemory())
		p.ConfigureWorkerRegistration(fixtureCredential, true)
		addr := netip.MustParseAddrPort("127.0.0.1:24131")
		require.NoError(t, p.Register("dynamic", addr, &fakeWorker{name: "dynamic"}))
		time.Sleep(time.Minute)
		require.NoError(t, p.Heartbeat(addr))
		w := p.workers["dynamic"]
		time.Sleep(400 * time.Millisecond)
		require.True(t, w.observation.detect(time.Now(), p.config.DeadAfter).newDeath)
		require.True(t, p.recoverWorker(ctx, w, time.Now()))
		w.observation.recoveryFinished(true)

		time.Sleep(2*time.Minute - 400*time.Millisecond - time.Nanosecond)
		p.retireDynamicWorkers(ctx)
		status, err := p.Status(ctx)
		require.NoError(t, err)
		require.Len(t, status.Workers, 1, "keep the name for two minutes after the last heartbeat")
		require.True(t, status.Workers[0].Dead)

		// A returning worker may still be completing its rejoin handshake.
		reply, err := p.remoteHeartbeat(ctx, "dynamic", HeartbeatRequest{Address: addr})
		require.NoError(t, err)
		require.NotEmpty(t, reply.Token)
		time.Sleep(2*time.Minute - time.Nanosecond)
		p.retireDynamicWorkers(ctx)
		require.Contains(t, p.workers, "dynamic", "the rejoin request starts a fresh grace period")

		time.Sleep(time.Nanosecond)
		p.retireDynamicWorkers(ctx)
		status, err = p.Status(ctx)
		require.NoError(t, err)
		require.Empty(t, status.Workers)
	})
}

type failingWorkerRemoval struct {
	*sessionstore.Memory
	fail bool
}

func (s *failingWorkerRemoval) DeleteWorkerRegistration(ctx context.Context, lease sessionstore.ControlLease, name string) error {
	if s.fail {
		return sessionstore.ErrTransient
	}
	return s.Memory.DeleteWorkerRegistration(ctx, lease, name)
}

func TestRetireDynamicWorkerFencesDeletionAndRebuild(t *testing.T) {
	ctx := t.Context()
	store := &failingWorkerRemoval{Memory: sessionstore.NewMemory()}
	newPlane := func() *Plane {
		p := New(&fakeRelay{}, store)
		p.ConfigureWorkerRegistration(fixtureCredential, true)
		authorizeLongControl(t, p)
		p.SetRelayReady(true)
		return p
	}
	p := newPlane()
	addr := netip.MustParseAddrPort("127.0.0.1:24131")
	require.NoError(t, p.register("fresh", addr, p.HTTPWorker("fresh", "http://127.0.0.1:24132", nil), testowner.ID("fresh").Instance, "", true))
	require.NoError(t, p.MarkDraining("fresh"))
	w := p.workers["fresh"]
	w.observation.recordHeartbeat(time.Now().Add(-p.config.RetirementGrace))
	expireObservedWorker(t, w)
	p.retireDynamicWorkers(ctx)
	require.Same(t, w, p.workers["fresh"], "takeover still running")
	require.True(t, p.recoverWorker(ctx, w, time.Now()))
	w.observation.recoveryFinished(true)
	lease, err := store.Claim(ctx, "held", p.ownerID(w), time.Minute)
	require.NoError(t, err)
	p.retireDynamicWorkers(ctx)
	require.Same(t, w, p.workers["fresh"], "lease still owned")
	require.NoError(t, store.Release(ctx, lease))
	store.fail = true
	p.retireDynamicWorkers(ctx)
	require.Same(t, w, p.workers["fresh"], "durable deletion failed")
	_, err = p.remoteHeartbeat(ctx, "fresh", HeartbeatRequest{Address: addr, Instance: "next"})
	require.Error(t, err, "an uncertain deletion must fence rejoin until resolved")
	record, err := p.linkRecord(ctx, w.name)
	require.NoError(t, err)
	require.NoError(t, p.registerObservedWorker(ctx, record, &record, w.worker.(*RemoteWorker), mediaworker.WorkerStatus{Address: addr, Instance: "next", InventoryKnown: true}, nil), "in-place rebuild must be able to reach the retirement retry")
	require.True(t, w.retiring)
	store.fail = false
	p.retireDynamicWorkers(ctx)
	status, err := p.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.Workers)
	records, err := p.linkRecords(ctx)
	require.NoError(t, err)
	require.NotContains(t, records, "worker:fresh")
	require.NotContains(t, records, "drain:fresh")
	require.NoError(t, p.ReleaseControl(ctx))
	next := newPlane()
	require.NoError(t, next.rebuild(ctx, nil))
	status, err = next.Status(ctx)
	require.NoError(t, err)
	require.Empty(t, status.Workers)
}

func TestDetectorRetiresOnlyDynamicLinks(t *testing.T) {
	r := newAdmissionRig(t, nil)
	r.p.config.RetirementGrace = time.Second
	r.p.ConfigureWorkerRegistration(fixtureCredential, true)
	r.p.BeginBootstrap([]string{"a"})
	r.p.SetRelayReady(true)
	authorizeLongControl(t, r.p)
	other := netip.AddrPortFrom(r.addr.Addr(), r.addr.Port()+1)
	for name, address := range map[string]netip.AddrPort{"a": r.addr, "dynamic": other} {
		stream, err := r.openWorker(t, name, "worker", 1, 0, address)
		require.NoError(t, err)
		peer := stream.run(statusHandler())
		peer.Close()
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.p.Run(ctx) }()
	t.Cleanup(func() { stop(); require.NoError(t, <-done) })
	require.Eventually(t, func() bool { return r.links.entry("dynamic") == nil }, 5*time.Second, 10*time.Millisecond)
	status, err := r.p.Status(t.Context())
	require.NoError(t, err)
	require.Len(t, status.Workers, 1)
	require.Equal(t, "a", status.Workers[0].Name)
	require.NotNil(t, r.links.entry("a"))
	records, err := r.p.linkRecords(t.Context())
	require.NoError(t, err)
	require.Contains(t, records, "worker:a")
	require.NotContains(t, records, "worker:dynamic")
}
