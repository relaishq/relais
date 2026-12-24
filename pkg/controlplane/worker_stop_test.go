package controlplane

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/testowner"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// stopRig has one HTTP worker, whose status describes the process that runs now.
type stopRig struct {
	*testing.T
	p       *Plane
	handler http.Handler
	owner   sessionstore.OwnerID
	addr    netip.AddrPort
	status  mediaworker.WorkerStatus
	silent  bool
	delay   time.Duration
}

func newStopRig(t *testing.T) *stopRig {
	t.Helper()
	p, a, _, _ := setup(t)
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	authorizeLongControl(t, p)
	r := &stopRig{T: t, p: p, handler: p.ProcessHandler(), owner: a.OwnerID(), addr: a.addr, status: mediaworker.WorkerStatus{Instance: a.OwnerID().Instance}}
	server := fixtureServer("a", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if r.silent {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		time.Sleep(r.delay)
		privateapi.Write(w, r.status)
	}))
	t.Cleanup(server.Close)
	p.workers["a"].worker = p.HTTPWorker("a", server.URL, nil)
	return r
}

// post sends the drain or the mark. A worker of v0.5.0 signs only the mark. A
// control of v0.5.0 ignores the signature of the drain, so "unsigned" is also
// what that control sees from a new worker.
func (r *stopRig) post(path, signer string) {
	r.Helper()
	req := httptest.NewRequest(http.MethodPost, path, nil)
	if signer != "" {
		fixtureCredential.Authorize(req, signer, nil)
	}
	rw := httptest.NewRecorder()
	r.handler.ServeHTTP(rw, req)
	require.Less(r, rw.Code, 300, rw.Body.String())
}

// stop is the shutdown sequence of the current worker process.
func (r *stopRig) stop() {
	r.Helper()
	r.post("/private/workers/a/mark-draining", "a")
	r.status.Draining = true
	r.post("/workers/a/drain", "a")
}

func (r *stopRig) heartbeat(instance, token string) (HeartbeatReply, error) {
	return r.p.remoteHeartbeat(r.Context(), "a", HeartbeatRequest{Address: r.addr, Instance: instance, Token: token})
}

// join starts another process and completes its rejoin handshake.
func (r *stopRig) join(instance string) {
	r.Helper()
	r.status = mediaworker.WorkerStatus{Instance: instance}
	_, err := r.heartbeat(instance, "")
	require.ErrorContains(r, err, "takeover in progress")
	r.p.workers["a"].observation.recoveryFinished(true)
	r.acknowledge(instance)
}

func (r *stopRig) acknowledge(instance string) {
	r.Helper()
	reply, err := r.heartbeat(instance, "")
	require.NoError(r, err)
	_, err = r.heartbeat(instance, reply.Token)
	require.NoError(r, err)
	require.False(r, r.p.workers["a"].observation.dead)
}

// requireMark runs one maintenance pass and checks placement and the store.
func (r *stopRig) requireMark(marked, stored bool, why string) {
	r.Helper()
	r.p.returnStoppedWorkers(r.Context())
	w := r.p.workers["a"]
	if !w.observation.dead {
		picked, err := r.p.pick(r.Context(), "a", netip.AddrPort{})
		if marked {
			require.ErrorIs(r, err, ErrNoTarget, why)
		} else {
			require.NoError(r, err, why)
			r.p.unreserve(picked)
		}
	}
	require.Equal(r, marked, w.observation.knowledge().draining, why)
	records, err := r.p.linkRecords(r.Context())
	require.NoError(r, err)
	_, ok := records["drain:a"]
	require.Equal(r, stored, ok, why)
}

func TestOwnStopEndsWhenAnotherProcessJoins(t *testing.T) {
	r := newStopRig(t)
	r.stop()
	r.requireMark(true, false, "still stopping")
	r.join("next")
	r.requireMark(false, false, "returned")
	r.stop()
	r.join("third")
	r.requireMark(false, false, "returned again")
}

// The mark call has 100 ms. When it fails, only the signed drain marks.
func TestOwnStopWithOnlyOneOfItsCalls(t *testing.T) {
	for _, path := range []string{"/private/workers/a/mark-draining", "/workers/a/drain"} {
		t.Run(path, func(t *testing.T) {
			r := newStopRig(t)
			r.post(path, "a")
			r.requireMark(true, false, "stopping")
			r.join("next")
			r.requireMark(false, false, "returned")
		})
	}
}

func TestOwnStopKeepsTheMarkOfAProcessThatMayStillRun(t *testing.T) {
	r := newStopRig(t)
	own := r.owner.Instance
	r.post("/private/workers/a/mark-draining", "a")
	r.requireMark(true, false, "marked, but its status does not say so yet")
	// A network cut makes control declare it dead. The same process rejoins.
	expireObservedWorker(t, r.p.workers["a"])
	r.requireMark(true, false, "dead, recovery not settled")
	_, err := r.heartbeat(own, "")
	require.ErrorContains(t, err, "takeover in progress")
	r.p.workers["a"].observation.recoveryFinished(true)
	r.requireMark(true, false, "recovery settled, but no other process joined")
	r.acknowledge(own)
	r.requireMark(true, false, "the same process rejoined")
}

func TestOwnStopWaitsForRecoveryLeasesAndReservations(t *testing.T) {
	r := newStopRig(t)
	ctx := t.Context()
	r.stop()
	lease, err := r.p.store.Claim(ctx, "left-over", r.owner, time.Minute)
	require.NoError(t, err)
	r.status = mediaworker.WorkerStatus{Instance: "next"}
	_, err = r.heartbeat("next", "")
	require.ErrorContains(t, err, "takeover in progress")
	r.requireMark(true, false, "recovery not settled")
	r.p.workers["a"].observation.recoveryFinished(true)
	r.acknowledge("next")
	r.requireMark(true, false, "the old process still owns a lease")
	require.NoError(t, r.p.store.Release(ctx, lease))
	r.p.workers["a"].reserved = 1
	r.requireMark(true, false, "an assignment to the old process is open")
	r.p.workers["a"].reserved = 0
	r.silent = true
	r.requireMark(true, false, "the new process does not answer")
	r.silent = false
	r.delay = 300 * time.Millisecond // slower than a rebuild accepts, but discovery does
	r.requireMark(false, false, "settled")
}

// A planned move away from the worker stalls at its target while the worker
// stops and its next process joins. The old process has no lease then, but the
// move can still roll back and give it one.
func TestOwnStopWaitsForAnOpenMove(t *testing.T) {
	r := newStopRig(t)
	ctx := t.Context()
	source := r.p.workers["a"]
	r.p.config.WorkerCallCap = 2
	old := &fakeWorker{name: "a", store: r.p.store, addr: r.addr, running: map[string]bool{}}
	remote := source.worker
	source.worker = old
	id, _, err := r.p.Create(ctx, "offer", "a")
	require.NoError(t, err)
	target := r.p.workers["b"].worker.(*fakeWorker)
	target.resumeStarted, target.resumeGate, target.resumeError = make(chan struct{}), make(chan struct{}), true
	moved := make(chan error, 1)
	go func() { _, err := r.p.Move(ctx, id, "b"); moved <- err }()
	<-target.resumeStarted

	r.post("/private/workers/a/mark-draining", "a")
	r.p.mu.Lock()
	source.worker, old.resumeError = remote, true
	r.p.mu.Unlock()
	source.inventoryOnce.Do(func() { source.inventoryReader = recoveryInventoryReader(remote) })
	r.join("next")
	leases, err := r.p.store.ListByWorker(ctx, r.owner)
	require.NoError(t, err)
	require.Empty(t, leases, "the move already took the lease away")
	r.requireMark(true, false, "the move is open")
	close(target.resumeGate)
	require.Error(t, <-moved)
	leases, err = r.p.store.ListByWorker(ctx, r.owner)
	require.NoError(t, err)
	t.Logf("leases of the old process after the rollback: %d", len(leases))
	for _, lease := range leases {
		r.requireMark(true, false, "the rollback gave the old process a lease")
		require.NoError(t, r.p.store.Release(ctx, lease))
	}
	r.requireMark(false, false, "settled")
}

// A process that is told to stop before it joined marks its predecessor.
func TestOwnStopBeforeTheProcessJoined(t *testing.T) {
	r := newStopRig(t)
	r.stop()
	r.status = mediaworker.WorkerStatus{Instance: "short", Draining: true}
	_, err := r.heartbeat("short", "")
	require.ErrorContains(t, err, "takeover in progress")
	r.post("/private/workers/a/mark-draining", "a")
	r.p.workers["a"].observation.recoveryFinished(true)
	r.acknowledge("short")
	r.requireMark(true, false, "the joined process is stopping")
	r.status.Draining = false
	r.requireMark(true, false, "its mark now names itself")
	r.join("next")
	r.requireMark(false, false, "returned")
}

func TestOperatorDrainOutlivesAWorkersOwnStop(t *testing.T) {
	operator := func(r *stopRig) { r.post("/workers/a/drain", "") }
	for name, run := range map[string]func(*stopRig){
		"before":        func(r *stopRig) { operator(r); r.stop(); r.join("next") },
		"during":        func(r *stopRig) { r.stop(); operator(r); r.join("next") },
		"stopped":       func(r *stopRig) { r.stop(); expireObservedWorker(r.T, r.p.workers["a"]); operator(r); r.join("next") },
		"after":         func(r *stopRig) { r.stop(); r.join("next"); operator(r) },
		"public method": func(r *stopRig) { r.stop(); require.NoError(r, r.p.MarkDraining("a")); r.join("next") },
		"v0.5.0 worker": func(r *stopRig) { r.post("/private/workers/a/mark-draining", "a"); operator(r); r.join("next") },
		"wrong name":    func(r *stopRig) { r.post("/workers/a/drain", "b"); r.join("next") },
		"no known owner": func(r *stopRig) {
			r.p.workers["a"].instance = ""
			r.stop()
			r.p.workers["a"].instance = "a"
			r.join("next")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t)
			run(r)
			r.requireMark(true, true, "an operator's drain stays")
			r.join("third")
			r.requireMark(true, true, "through every restart")
			expireObservedWorker(t, r.p.workers["a"])
			r.p.workers["a"].observation.recoveryFinished(true)
			r.post("/private/workers/a/replace", "")
			r.requireMark(false, false, "until the operator ends it")
		})
	}
}

// A signature proves one request. A changed or repeated one is not a worker's.
func TestDrainWithRefusedSignatureIsAnOperatorDrain(t *testing.T) {
	for name, change := range map[string]func(*http.Request){
		"body":     func(req *http.Request) { req.Body = http.NoBody; req.Header.Set("X-Relais-Content-SHA256", "00") },
		"time":     func(req *http.Request) { req.Header.Set("X-Relais-Time", "1") },
		"unsigned": func(req *http.Request) { req.Header.Del("Authorization") },
		"repeated": nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t)
			req := httptest.NewRequest(http.MethodPost, "/workers/a/drain", nil)
			fixtureCredential.Authorize(req, "a", nil)
			if change != nil {
				change(req)
			} else {
				req.SetPathValue("name", "a")
				require.True(t, r.p.signedByWorker(req))
			}
			rw := httptest.NewRecorder()
			r.handler.ServeHTTP(rw, req)
			require.Equal(t, http.StatusOK, rw.Code, "a refused signature must not refuse the drain")
			r.join("next")
			r.requireMark(true, true, name)
		})
	}
	r := newStopRig(t)
	req := httptest.NewRequest(http.MethodPost, "/workers/a/drain", strings.NewReader("changed"))
	fixtureCredential.Authorize(req, "a", nil)
	r.handler.ServeHTTP(httptest.NewRecorder(), req)
	r.join("next")
	r.requireMark(true, true, "a body that was not signed")
}

// The own mark is only in memory. A restarted control learns it from the
// process: at rebuild, or before the first accepted contact when the process
// did not answer then.
func TestControlRestartLearnsAnOwnStop(t *testing.T) {
	own := testowner.ID("a").Instance
	addr := netip.MustParseAddrPort("127.0.0.1:24151")
	for _, dynamic := range []bool{false, true} {
		for _, test := range []struct {
			name             string
			silent, draining bool
			instance         string
		}{
			{"stopping", false, true, own},
			{"stopping, no answer at rebuild", true, true, own},
			{"came back", false, false, "next"},
			{"came back, no answer at rebuild", true, false, "next"},
		} {
			t.Run(map[bool]string{false: "fixed/", true: "registered/"}[dynamic]+test.name, func(t *testing.T) {
				ctx := t.Context()
				silent := test.silent
				worker := fixtureServer("a", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if silent {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					privateapi.Write(w, mediaworker.WorkerStatus{Address: addr, Instance: test.instance, InventoryKnown: true, Draining: test.draining})
				}))
				defer worker.Close()
				p := New(&fakeRelay{}, sessionstore.NewMemory())
				p.ConfigureWorkerRegistration(fixtureCredential, dynamic)
				authorizeLongControl(t, p)
				p.SetRelayReady(true)
				saved := FixedWorker{Name: "a", URL: worker.URL, Address: addr, Instance: own, Dynamic: dynamic}
				require.NoError(t, p.controlRecord(ctx, "worker:a", saved))
				var fixed []FixedWorker
				if !dynamic {
					fixed = []FixedWorker{{Name: "a", URL: worker.URL}}
				}
				require.NoError(t, p.rebuild(ctx, fixed))
				if !silent {
					require.Equal(t, test.draining, p.workers["a"].observation.knowledge().draining, "rebuild asks the process")
				}
				if silent && !dynamic {
					// The heartbeat can come before the next status request.
					_, _ = p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: addr, Instance: test.instance})
					_, err := p.pick(ctx, "a", netip.AddrPort{})
					require.ErrorIs(t, err, ErrNoTarget)
				}
				silent = false
				heartbeat := func(token string) HeartbeatReply {
					if dynamic {
						require.NoError(t, p.joinHTTPWorker(ctx, "a", "127.0.0.1:9", HeartbeatRequest{Address: addr, Instance: test.instance, HTTPPort: netip.MustParseAddrPort(worker.URL[len("http://"):]).Port()}))
					} else {
						require.NoError(t, p.discoverWorker(ctx, fixed[0], nil))
					}
					reply, err := p.remoteHeartbeat(ctx, "a", HeartbeatRequest{Address: addr, Instance: test.instance, Token: token})
					if err != nil {
						require.ErrorContains(t, err, "takeover in progress")
						p.workers["a"].observation.recoveryFinished(true)
					}
					return reply
				}
				heartbeat("")
				heartbeat(heartbeat("").Token)
				require.False(t, p.workers["a"].observation.dead)
				p.returnStoppedWorkers(ctx)
				records, err := p.linkRecords(ctx)
				require.NoError(t, err)
				require.NotContains(t, records, "drain:a")
				picked, err := p.pick(ctx, "a", netip.AddrPort{})
				if test.draining {
					require.ErrorIs(t, err, ErrNoTarget)
					return
				}
				require.NoError(t, err)
				p.unreserve(picked)
			})
		}
	}
}

// A dial-out worker that links to a restarted control says that it is
// stopping. Its next process has a new registration and takes calls.
func TestDialOutHelloCarriesAnOwnStop(t *testing.T) {
	r := newAdmissionRig(t, nil)
	authorizeLongControl(t, r.p)
	stream, err := r.openWorkerWithStatus(t, "a", 1, 0, r.addr, mediaworker.WorkerStatus{Instance: sessionstore.DialOutInstancePrefix + "A", InventoryKnown: true, Draining: true})
	require.NoError(t, err)
	stream.run(statusHandler())
	draining := func() bool {
		status, err := r.p.Status(t.Context())
		require.NoError(t, err)
		return status.Workers[0].Draining
	}
	require.True(t, draining())
	records, err := r.p.linkRecords(t.Context())
	require.NoError(t, err)
	require.NotContains(t, records, "drain:a")
	r.p.returnStoppedWorkers(t.Context())
	r.p.mu.Lock()
	w := r.p.workers["a"]
	r.p.mu.Unlock()
	require.NoError(t, r.p.clearRebind(t.Context(), w, true))
	require.True(t, draining(), "a confirmed address change does not end the stop")
	r.p.mu.Lock()
	expireObservedWorker(t, w)
	w.observation.recoveryFinished(true)
	cycle := w.observation.deathCycle
	r.p.mu.Unlock()
	_, err = r.open(t, "B", 1, cycle, r.addr)
	require.NoError(t, err)
	require.False(t, draining())
}
