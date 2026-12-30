package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// Accept local TURN operations, but discard peer packets before the socket so
// an eligible public candidate never sends a probe outside this fixture.
type coldTestRelay struct {
	turn.RelayAddressGeneratorStatic
	count atomic.Int32
}
type discardCarrierPeer struct{ net.PacketConn }

func (discardCarrierPeer) WriteTo(b []byte, _ net.Addr) (int, error) { return len(b), nil }
func (g *coldTestRelay) AllocatePacketConn(c turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	conn, addr, err := g.RelayAddressGeneratorStatic.AllocatePacketConn(c)
	if err != nil {
		return nil, nil, err
	}
	g.count.Add(1)
	return discardCarrierPeer{conn}, addr, nil
}

func eligibleColdInput(t *testing.T) CreateInput {
	t.Helper()
	data, err := os.ReadFile("../callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	offer := strings.Replace(string(data), "a=mid:0", "a=candidate:1 1 udp 100 8.8.8.8 31000 typ srflx\na=mid:0", 1)
	require.True(t, mediaworker.CarrierOfferEligible(offer))
	return CreateInput{Caller: "caller", Offer: offer, RelayChange: true, MediaProgress: true}
}

func localColdTURN(t *testing.T) (StaticCarrierCredentials, *turn.Server, *coldTestRelay) {
	t.Helper()
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	gen := &coldTestRelay{RelayAddressGeneratorStatic: turn.RelayAddressGeneratorStatic{RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1"}}
	const secret = "loopback-fixture"
	server, err := turn.NewServer(turn.ServerConfig{Realm: "fixture", AuthHandler: turn.LongTermTURNRESTAuthHandler(secret, nil), PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: socket, RelayAddressGenerator: gen}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	provider := StaticCarrierCredentials{Server: socket.LocalAddr().(*net.UDPAddr).AddrPort(), Secret: []byte(secret)}
	return provider, server, gen
}

type carrierTestStore interface {
	sessionstore.Store
	sessionstore.CarrierStore
	sessionstore.ControlStore
	sessionstore.WakeStore
	sessionstore.RelayConfirmations
}

func forCarrierStores(t *testing.T, run func(*testing.T, carrierTestStore)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) { run(t, sessionstore.NewMemory()) })
	t.Run("redis", func(t *testing.T) {
		addr := redistestenv.Address(t)
		if addr == "" {
			if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
				t.Fatal("dedicated Redis required")
			}
			t.Skip("no dedicated Redis")
		}
		store, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: addr, Prefix: "cold-carrier-test:" + rand.Text() + ":"}, make([]byte, 32))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		run(t, store)
	})
}

func TestColdCarrierLostRepliesAndLateEvents(t *testing.T) {
	forCarrierStores(t, coldCarrierLostReplies)
}
func coldCarrierLostReplies(t *testing.T, store carrierTestStore) {
	ctx := t.Context()
	provider, server, gen := localColdTURN(t)
	in := eligibleColdInput(t)
	key := mediaworker.NewCreateKey()
	wake, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &wake
	firstRequest, stop := context.WithCancel(ctx)
	defer stop()
	var starts []FunctionInvocation
	firstRig := newFunctionRig(t, store, provider, fakeFunctionInvoker(func(_ context.Context, in FunctionInvocation) error {
		starts = append(starts, in)
		if len(starts) == 1 {
			return ErrFunctionInvokeUnknown
		}
		stop() // the caller stops waiting before either process registers
		return nil
	}))
	first := firstRig.p
	_, err = first.publicCreate(firstRequest, key, in)
	require.ErrorIs(t, err, ErrNoTarget)
	require.Len(t, starts, 2)
	require.Equal(t, starts[0], starts[1])

	name := starts[0].Name
	addr := netip.MustParseAddrPort("127.0.0.1:1")
	worker, err := mediaworker.New(mediaworker.Config{Name: name, StoreProfile: true, FunctionStartedAt: starts[0].StartedAt, ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: addr, PublicAddr: addr, DialOut: true, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = worker.Close() })
	connect := func(rig *admissionRig, seq uint64, handler http.Handler) {
		stream, err := rig.openWorkerWithStatus(t, name, seq, 0, netip.AddrPort{}, worker.StatusSnapshot())
		require.NoError(t, err)
		stream.run(worker.LinkHandler(handler))
		worker.MarkLinkReady()
		require.Eventually(t, func() bool {
			rig.p.mu.Lock()
			defer rig.p.mu.Unlock()
			w := rig.p.workers[name]
			return w != nil && w.coldReady()
		}, time.Second, time.Millisecond)
		require.False(t, rig.p.AdmissionReady(), "ordinary warm admission still waits for the deployment relay")
	}
	h := worker.PrivateHandler()
	// Lose the first successful worker reply after the real TURN allocation.
	var drop atomic.Bool
	connect(firstRig, 1, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/sessions" && drop.CompareAndSwap(false, true) {
			inner := httptest.NewRecorder()
			h.ServeHTTP(inner, r)
			if inner.Code == 200 {
				http.Error(w, "reply lost", http.StatusBadGateway)
				return
			}
			w.WriteHeader(inner.Code)
			_, _ = w.Write(inner.Body.Bytes())
			return
		}
		h.ServeHTTP(w, r)
	}))
	_, err = first.publicCreate(ctx, key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	require.EqualValues(t, 1, gen.count.Load())
	require.Len(t, starts, 2, "the create retry used the running invocation")
	inv := worker.StatusSnapshot().Inventory
	require.Len(t, inv, 1)
	require.NotNil(t, inv[0].Carrier)
	require.False(t, inv[0].Carrier.AnswerCommitted)
	rec, _, err := store.Carrier(ctx, inv[0].ID)
	require.NoError(t, err)
	require.Equal(t, inv[0].Carrier.Nonce, rec.Nonce)
	records, err := store.ControlRecords(ctx, first.restart.guard.Load().lease)
	require.NoError(t, err)
	require.NotEmpty(t, records[key])
	require.NotContains(t, string(records[key]), string(provider.Secret))
	require.NotContains(t, string(records[key]), "password")
	first.BeginShutdown()
	require.NoError(t, store.ReleaseControl(ctx, first.restart.guard.Load().lease))
	nextRig := newFunctionRig(t, store, provider, fakeFunctionInvoker(func(context.Context, FunctionInvocation) error {
		t.Fatal("recovery invoked another function")
		return nil
	}))
	next := nextRig.p
	// The duplicate arrives first. Only the journal on the new control knows the winner.
	duplicate := mediaworker.WorkerStatus{Instance: sessionstore.DialOutInstancePrefix + "duplicate", InventoryKnown: true, StoreProfile: true, CarrierCapable: true, CarrierWorkerAge: time.Second}
	_, err = nextRig.openWorkerWithStatus(t, name, 1, 0, netip.AddrPort{}, duplicate)
	require.ErrorIs(t, err, errFunctionGone)
	require.NoError(t, next.rebuild(ctx, nil), "the function is not back yet")
	connect(nextRig, 2, h)
	require.NoError(t, next.rebuild(ctx, nil))
	require.Equal(t, rec.Owner, next.ownerID(next.workers[name]))
	require.False(t, next.workers[name].addr.IsValid(), "rebuild cannot enroll the worker status address as a relay route")
	answer, err := next.publicCreate(ctx, key, in)
	require.NoError(t, err)
	require.Equal(t, inv[0].ID, answer.ID)
	require.True(t, answer.RelayChange && answer.MediaProgress)
	require.Contains(t, answer.Answer, "typ relay")
	changed := in
	changed.ColdCarrierOff = true
	_, err = next.publicCreate(ctx, key, changed)
	require.ErrorIs(t, err, mediaworker.ErrCreateConflict)
	require.Eventually(t, func() bool { return worker.SessionCount() == 0 && server.AllocationCount() == 0 }, 8*time.Second, 20*time.Millisecond)
	late := httptest.NewRecorder()
	next.Handler().ServeHTTP(late, httptest.NewRequest("GET", "/calls/"+answer.ID+"/events", nil))
	require.Equal(t, 200, late.Code)
	require.Contains(t, late.Body.String(), "event: ended")
	require.Contains(t, late.Body.String(), sessionstore.ColdPathUnreachable)
	got, err := next.publicCreate(ctx, key, in)
	require.NoError(t, err)
	require.Equal(t, answer, got)
	require.EqualValues(t, 1, gen.count.Load())
}

// Use a real authenticated command link and local TURN; the allocation socket
// discards peer packets so discovery can never reach an external candidate.
func fixedCarrierAdmission(t *testing.T, store carrierTestStore, age time.Duration, wrap func(http.Handler) http.Handler) (*Plane, *mediaworker.Worker, *turn.Server) {
	t.Helper()
	provider, server, _ := localColdTURN(t)
	addr := netip.MustParseAddrPort("127.0.0.1:1")
	worker, err := mediaworker.New(mediaworker.Config{Name: "a", FunctionStartedAt: time.Now().Add(-age), ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: addr, PublicAddr: addr, DialOut: true, Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = worker.Close() })
	rig := newAdmissionRig(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }), store)
	p := rig.p
	p.config.CarrierCredentials, p.config.CarrierWorker = provider, "a"
	require.NoError(t, p.ConfigureRelaySet(t.Context(), []RelayBinding{{Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: rig.links.relay}}))
	authorizeLongControl(t, p)
	stream, err := rig.openWorkerWithStatus(t, "a", 1, 0, netip.AddrPort{}, worker.StatusSnapshot())
	require.NoError(t, err)
	handler := worker.PrivateHandler()
	if wrap != nil {
		handler = wrap(handler)
	}
	stream.run(worker.LinkHandler(handler))
	worker.MarkLinkReady()
	return p, worker, server
}

// leaveRetirementMarkers records an idle stop of relay slot r1 and one worker,
// then withdraws it. The returned function records that both came back.
func leaveRetirementMarkers(t *testing.T, p *Plane) func() {
	t.Helper()
	ctx := t.Context()
	guard := p.restart.guard.Load().lease
	idle, workers := p.store.(sessionstore.IdleStore), p.store.(sessionstore.WorkerIdleStore)
	relays, rejoin := p.store.(sessionstore.RelayIdleStore), p.store.(sessionstore.RelayRejoin)
	fences := p.store.(sessionstore.RelayRetirementStore)
	obs, err := idle.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	ok, err := idle.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
	require.NoError(t, err)
	require.True(t, ok)
	obs.Proposed = true
	record := json.RawMessage(`{"confirmed":true}`)
	require.NoError(t, workers.SwapWorkerIdle(ctx, guard, obs, "stopped", nil, record))
	proposal := sessionstore.RelayIdleProposal{Slot: "r1", Generation: obs.Generation, Sequence: obs.Sequence}
	require.NoError(t, relays.FreezeRelayIdle(ctx, guard, sessionstore.RelayIdleRoster{RelayIdleProposal: proposal, Members: []string{"old"}, Forwarder: "old", Epoch: 1}))
	require.NoError(t, relays.PrepareRelayIdleStop(ctx, guard, sessionstore.RelayIdleReceipt{RelayIdleProposal: proposal, Instance: "old", Epoch: 1}))
	require.NoError(t, idle.WithdrawIdle(ctx, guard, obs))
	return func() {
		gate, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		require.NoError(t, workers.SwapWorkerIdle(ctx, guard, gate, "stopped", record, nil))
		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "r1", gate.Generation, "old", "fresh"))
		all, err := fences.RelayRetirements(ctx)
		require.NoError(t, err)
		require.Len(t, all, 1)
		require.NoError(t, fences.ClearRelayRetirement(ctx, guard, gate, all[0]))
	}
}

// A function that never got a call, for example because its credential mint
// failed, stays connected. It must not hold up the relay for another call.
func TestUnusedFunctionAcceptsRelayCutoff(t *testing.T) {
	p, worker, _ := fixedCarrierAdmission(t, sessionstore.NewMemory(), time.Minute, nil)
	require.Zero(t, worker.SessionCount())
	require.NoError(t, p.loseRelay(t.Context(), "r1", 1))
	require.True(t, p.relaySet["r1"].cutoffDone)
}

// A cold call uses neither the stopped worker nor the stopped relay (#923).
func TestCarrierCreateAfterIdleStop(t *testing.T) {
	forCarrierStores(t, func(t *testing.T, store carrierTestStore) {
		ctx := t.Context()
		p, worker, server := fixedCarrierAdmission(t, store, time.Minute, nil)
		leaveRetirementMarkers(t, p)
		in := eligibleColdInput(t)
		in.ColdCarrierOff = true
		key := mediaworker.NewCreateKey()
		_, err := p.publicCreate(ctx, key, in)
		require.ErrorIs(t, err, sessionstore.ErrDispatchFenced)
		require.Zero(t, worker.SessionCount())

		in = eligibleColdInput(t)
		key = mediaworker.NewCreateKey()
		res, err := store.ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
		require.NoError(t, err)
		in.Wake = &res
		reply, err := p.publicCreate(ctx, key, in)
		require.NoError(t, err)
		require.True(t, sessionstore.IsCarrierCall(reply.ID))
		require.Equal(t, 1, server.AllocationCount())
	})
}

func TestCarrierDeadlineLostEndFencesRetainedAllocation(t *testing.T) {
	forCarrierStores(t, testCarrierDeadlineLostEnd)
}

func testCarrierDeadlineLostEnd(t *testing.T, store carrierTestStore) {
	ctx := t.Context()
	var lost atomic.Int32
	p, worker, server := fixedCarrierAdmission(t, store, time.Minute, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sessions/") {
				lost.Add(1)
				http.Error(w, "end not delivered", http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	in := eligibleColdInput(t)
	key := mediaworker.NewCreateKey()
	res, err := p.store.(sessionstore.WakeStore).ReserveWake(ctx, in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	reply, err := p.publicCreate(ctx, key, in)
	require.NoError(t, err)
	require.Equal(t, 1, server.AllocationCount())
	require.Equal(t, 1, worker.SessionCount())
	p.config.CarrierMaxLifetime = time.Minute // expire the admitted tenure on this pass
	require.Error(t, p.reconcileCarrier(ctx, reply.ID))
	require.EqualValues(t, 1, lost.Load())
	_, err = p.store.Get(ctx, reply.ID)
	require.ErrorIs(t, err, sessionstore.ErrEnded)
	// This is shorter than the four-second nomination watchdog. With the
	// end command dropped, only the lease-loss close can delete this allocation.
	require.Eventually(t, func() bool { return server.AllocationCount() == 0 && worker.SessionCount() == 0 }, 2*time.Second, 10*time.Millisecond)
}
