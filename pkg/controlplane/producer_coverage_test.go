package controlplane

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestStoreProfileRefusesUncoveredProducers(t *testing.T) {
	p, a, _, r := setup(t)
	relay := &terminalTenureRelay{fakeRelay: r}
	p.SetRelay(relay)
	_, err := p.EnableStoreProfile(t.Context())
	require.ErrorContains(t, err, "managed restart")
	authorizeTestControl(t, p)
	p.workers["a"].worker = unkeyedRegistration{a}
	delete(p.workers, "b")
	_, err = p.EnableStoreProfile(t.Context())
	require.ErrorContains(t, err, "keyed create")
	p.workers["a"].worker = a
	_, err = p.EnableStoreProfile(t.Context())
	require.ErrorContains(t, err, "disable direct admission")
	delete(p.workers, "a")
	gate, err := p.EnableStoreProfile(t.Context())
	require.NoError(t, err)
	require.ErrorContains(t, p.Register("later", a.addr, unkeyedRegistration{a}), "keyed create")
	require.ErrorContains(t, p.Replace("later", a.addr, a), "disable direct admission")
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	srv := fixtureServer("fixed", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateapi.Write(w, a.StatusSnapshot())
	}))
	defer srv.Close()
	unavailable := fixtureServer("late", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	p.restart.ready.Store(false)
	err = p.rebuild(t.Context(), []FixedWorker{{Name: "late", URL: unavailable.URL}, {Name: "fixed", URL: srv.URL}})
	require.ErrorIs(t, err, errProducerCoverage)
	require.ErrorContains(t, err, `waiting for fixed worker "late"`)
	require.ErrorContains(t, err, "disable direct admission")
	select {
	case <-gate:
		t.Fatal("startup allowed an uncovered worker")
	default:
	}
	require.Empty(t, p.workers)
	require.Zero(t, a.next)
}

func TestStoreProfileWaitsForFixedWorkerOnCleanStart(t *testing.T) {
	status := mediaworker.WorkerStatus{Instance: "first", Address: netip.MustParseAddrPort("127.0.0.1:24133"), StoreProfile: true, InventoryKnown: true}
	worker := httptest.NewUnstartedServer(fixtureCredential.StatusHandler("fixed", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateapi.Write(w, status)
	})))
	t.Cleanup(worker.Close)
	p := New(&terminalTenureRelay{fakeRelay: &fakeRelay{}}, sessionstore.NewMemory())
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	require.NoError(t, p.EnableRestart())
	gate, err := p.EnableStoreProfile(t.Context())
	require.NoError(t, err)
	p.SetRelayReady(true)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = p.RunManaged(ctx, []FixedWorker{{Name: "fixed", URL: "http://" + worker.Listener.Addr().String()}})
	}()
	t.Cleanup(func() { stop(); <-done })
	// Leave the listener unserved through a complete status timeout.
	require.Eventually(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return strings.Contains(p.RebuildStatus().Error, "fixed")
		}
	}, 5*time.Second, 5*time.Millisecond)
	select {
	case <-done:
		t.Fatalf("control stopped before its first worker answered: %v", runErr)
	case <-gate:
		t.Fatal("control opened HTTP before verifying the worker")
	default:
	}
	worker.Start()
	select {
	case <-gate:
	case <-done:
		t.Fatalf("control stopped during worker startup: %v", runErr)
	case <-time.After(5 * time.Second):
		t.Fatal("control did not open HTTP after the covered worker answered")
	}
}

// With a cold carrier, control serves before its media host ever started. The
// host's worker takes no call until its first status proves coverage (#922).
func TestStoreProfileCarrierServesBeforeFixedWorker(t *testing.T) {
	ctx := t.Context()
	addr := netip.MustParseAddrPort("127.0.0.1:24133")
	var status atomic.Pointer[mediaworker.WorkerStatus]
	worker := fixtureServer("fixed", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if s := status.Load(); s != nil {
			privateapi.Write(w, *s)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(worker.Close)
	fixed := FixedWorker{Name: "fixed", URL: worker.URL}
	p := NewWithConfig(&terminalTenureRelay{fakeRelay: &fakeRelay{}}, sessionstore.NewMemory(), Config{CarrierCredentials: StaticCarrierCredentials{}, CarrierWorker: "function"})
	p.ConfigureWorkerRegistration(fixtureCredential, false)
	authorizeLongControl(t, p)
	p.restart.ready.Store(false)
	gate, err := p.EnableStoreProfile(ctx)
	require.NoError(t, err)
	p.SetRelayReady(true)
	require.NoError(t, p.rebuild(ctx, []FixedWorker{fixed}))
	select {
	case <-gate:
	default:
		t.Fatal("control waits for a worker on a stopped host")
	}
	p.restart.ready.Store(true)
	place := func() error {
		w, err := p.pickCapacity(ctx, "", nil, false, "")
		if err == nil {
			p.unreserve(w)
		}
		return err
	}
	require.ErrorIs(t, place(), ErrNoTarget)
	status.Store(&mediaworker.WorkerStatus{Instance: "first", Address: addr, InventoryKnown: true})
	require.ErrorIs(t, p.discoverWorker(ctx, fixed, nil), errProducerCoverage)
	require.ErrorIs(t, place(), ErrNoTarget)
	status.Store(&mediaworker.WorkerStatus{Instance: "first", Address: addr, InventoryKnown: true, StoreProfile: true})
	require.NoError(t, p.discoverWorker(ctx, fixed, nil))
	require.Equal(t, "first", p.workers["fixed"].instance)
	status.Store(&mediaworker.WorkerStatus{Instance: "second", Address: addr, InventoryKnown: true})
	require.ErrorIs(t, p.discoverWorker(ctx, fixed, nil), errProducerCoverage)
	require.Equal(t, "first", p.workers["fixed"].instance)
}

func TestStoreProfileManagedCreate(t *testing.T) {
	for _, mode := range []string{"inbound", "dial-out"} {
		t.Run(mode, func(t *testing.T) {
			forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
				ctx := t.Context()
				leg := netip.MustParseAddrPort("127.0.0.1:1")
				w, err := mediaworker.New(mediaworker.Config{Name: "a", StoreProfile: true, Relay: &mediaworker.RelayConfig{DialOut: mode == "dial-out", Addr: leg, PublicAddr: leg, Owners: store}})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, w.Close()) })
				fixed := FixedWorker{Name: "a", URL: "dial-out"}
				var rig *admissionRig
				var p *Plane
				if mode == "dial-out" {
					rig = newPipeAdmissionRig(t, noContentHandler(), store)
					p = rig.p
				} else {
					server := fixtureServer("a", w.PrivateHandler())
					defer server.Close()
					fixed.URL = server.URL
					p = New(&fakeRelay{}, store)
					p.ConfigureWorkerRegistration(fixtureCredential, false)
				}
				p.SetRelay(&terminalTenureRelay{fakeRelay: &fakeRelay{}})
				authorizeLongControl(t, p)
				_, err = p.EnableStoreProfile(ctx)
				require.NoError(t, err)
				if rig != nil {
					status := w.StatusSnapshot()
					legacy := status
					legacy.StoreProfile = false
					_, err = rig.openWorkerWithStatus(t, "a", 1, 0, w.LocalAddr(), legacy)
					require.Error(t, err)
					stream, err := rig.openWorkerWithStatus(t, "a", 2, 0, w.LocalAddr(), status)
					require.NoError(t, err)
					w.MarkLinkReady()
					stream.run(w.PrivateHandler())
					require.NoError(t, p.waitWorkerLink(ctx, w.LocalAddr()))
				}
				p.SetRelayReady(true)
				require.NoError(t, p.rebuild(ctx, []FixedWorker{fixed}))
				sdp, err := os.ReadFile("../callharness/testdata/chrome-offer.sdp")
				require.NoError(t, err)
				id, _, err := p.Create(ctx, string(sdp), "a")
				require.NoError(t, err)
				lease, err := store.Get(ctx, id)
				require.NoError(t, err)
				members, err := store.(sessionstore.MembershipJournal).LiveTenures(ctx, p.restart.guard.Load().lease)
				require.NoError(t, err)
				require.Len(t, members, 1)
				require.True(t, sameTenure(lease, members[0]))
				require.NoError(t, p.End(ctx, id))
			})
		})
	}
}

func TestStoreProfileRefusesUncoveredRestartWork(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		ctx := t.Context()
		p := New(&terminalTenureRelay{fakeRelay: &fakeRelay{}}, store)
		authorizeLongControl(t, p)
		gate, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		p.SetRelayReady(true)
		guard := p.restart.guard.Load().lease
		key := mediaworker.NewCreateKey()
		row := createIntent{Worker: "a", Binding: "digest", Instance: "a", Started: time.Now()}
		require.NoError(t, p.putControlRecord(ctx, guard, key, row))
		require.ErrorContains(t, p.rebuild(ctx, nil), "uncovered create")
		require.NoError(t, p.putControlRecord(ctx, guard, key, nil))
		lease, err := store.Claim(ctx, "legacy", row.ownerID(), time.Minute)
		require.NoError(t, err)
		p.rebuildCall(lease)
		require.ErrorContains(t, p.rebuild(ctx, nil), "no deployment reservation")
		select {
		case <-gate:
			t.Fatal("accepted an uncovered legacy call")
		default:
		}
		require.NoError(t, store.Release(ctx, lease))
		require.NoError(t, p.rebuild(ctx, nil))
		select {
		case <-gate:
		default:
			t.Fatal("refused the drained deployment")
		}
	})
}

func TestStoreProfileDynamicHTTPRegistration(t *testing.T) {
	ctx := t.Context()
	store := sessionstore.NewMemory()
	addr := netip.MustParseAddrPort("127.0.0.1:24133")
	status := mediaworker.WorkerStatus{Instance: "first", Address: addr, InventoryKnown: true}
	var observation atomic.Value
	observation.Store(status)
	srv := fixtureServer("dynamic", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateapi.Write(w, observation.Load().(mediaworker.WorkerStatus))
	}))
	t.Cleanup(srv.Close)
	newControl := func() *Plane {
		p := New(&terminalTenureRelay{fakeRelay: &fakeRelay{}}, store)
		p.ConfigureWorkerRegistration(fixtureCredential, true)
		authorizeLongControl(t, p)
		_, err := p.EnableStoreProfile(ctx)
		require.NoError(t, err)
		p.SetRelayReady(true)
		return p
	}
	p := newControl()
	require.NoError(t, p.rebuild(ctx, nil))
	hb := HeartbeatRequest{Address: addr, Instance: status.Instance, HTTPPort: srv.Listener.Addr().(*net.TCPAddr).AddrPort().Port()}
	require.ErrorIs(t, p.joinHTTPWorker(ctx, "dynamic", addr.String(), hb), errProducerCoverage)
	require.Empty(t, p.workers)
	status.StoreProfile = true
	observation.Store(status)
	require.NoError(t, p.joinHTTPWorker(ctx, "dynamic", addr.String(), hb))
	saved, err := p.linkRecord(ctx, "dynamic")
	require.NoError(t, err)
	require.True(t, saved.StoreProfile)
	status.Instance, hb.Instance, status.StoreProfile = "second", "second", false
	observation.Store(status)
	_, err = p.remoteHeartbeat(ctx, "dynamic", hb)
	require.ErrorIs(t, err, errProducerCoverage)
	require.Equal(t, "first", p.workers["dynamic"].instance)
	require.NoError(t, p.ReleaseControl(ctx))
	next := newControl()
	require.ErrorIs(t, next.rebuild(ctx, nil), errProducerCoverage)
	// A covered replacement cannot certify a different, never-verified instance.
	previous := saved
	previous.StoreProfile = false
	require.NoError(t, next.controlRecord(ctx, "worker:dynamic", previous))
	status.StoreProfile = true
	observation.Store(status)
	require.ErrorContains(t, next.rebuild(ctx, nil), "previous unverified instance")
	require.NoError(t, next.controlRecord(ctx, "worker:dynamic", saved))
	srv.Close()
	// The known old process remains a recovery target during an outage.
	require.NoError(t, next.rebuild(ctx, nil))
	require.True(t, next.workers["dynamic"].observation.livenessUnknown)
}
