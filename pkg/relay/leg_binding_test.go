package relay

import (
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"

	"github.com/stretchr/testify/require"
)

var dialOwner = sessionstore.OwnerID{Name: "alice", Instance: sessionstore.DialOutInstancePrefix + "instance"}

func TestRelayResolvesLeaseWorkerAsMediaDestination(t *testing.T) {
	store := sessionstore.NewMemory()
	r := &Relay{ctx: t.Context(), cfg: Config{Owners: store, OwnerLookupTimeout: time.Second}}
	addr := netip.MustParseAddrPort("192.0.2.9:17001")
	owner := sessionstore.OwnerID{Name: "inbound", Instance: "one"}
	require.NoError(t, r.RegisterOwner(owner, addr))
	lease, err := store.Claim(t.Context(), "call", owner, time.Minute)
	require.NoError(t, err)
	endpoint, epoch, err := r.owner(lease.SessionID)
	require.NoError(t, err)
	require.Equal(t, workerLeg{addr, owner}, endpoint)
	require.Equal(t, lease.Epoch, epoch)
}

func TestLegBindingNeedsControlConfirmation(t *testing.T) {
	r := &Relay{}
	token := "00112233445566778899aabbccddeeff"
	a := netip.MustParseAddrPort("192.0.2.1:17001")
	b := netip.MustParseAddrPort("192.0.2.1:17002")
	if r.observeLeg(token, a) {
		t.Fatal("unexpected token admitted")
	}
	if err := r.ExpectWorker(token, dialOwner); err != nil {
		t.Fatal(err)
	}
	if err := r.AddBoundWorker(a, token, dialOwner); err == nil {
		t.Fatal("token admitted before observed hello")
	}
	if !r.observeLeg(token, a) {
		t.Fatal("expected hello rejected")
	}
	if r.registered(a) {
		t.Fatal("hello admitted media without control")
	}
	if err := r.AddBoundWorker(b, token, dialOwner); err == nil {
		t.Fatal("wrong address admitted")
	}
	wrongOwner := sessionstore.OwnerID{Name: "other", Instance: dialOwner.Instance}
	require.Error(t, r.AddBoundWorker(a, token, wrongOwner))
	require.Error(t, r.RegisterOwner(dialOwner, a))
	if err := r.AddBoundWorker(a, token, dialOwner); err != nil {
		t.Fatal(err)
	}
	if !r.registered(a) {
		t.Fatal("confirmed address not admitted")
	}
	if !r.observeLeg(token, b) {
		t.Fatal("rebind not reported")
	}
	if err := r.AddBoundWorker(b, token, dialOwner); err == nil {
		t.Fatal("token moved the binding")
	}
	if r.registered(b) || !r.registered(a) {
		t.Fatal("NAT rebind changed allowlist")
	}
	r.bindings[token] = legBinding{expires: time.Now().Add(-time.Second)}
	if r.observeLeg(token, a) {
		t.Fatal("expired token accepted")
	}
}
func TestReconnectReplacesLegTokenWithoutLeakingCapacity(t *testing.T) {
	r := &Relay{}
	addr := netip.MustParseAddrPort("192.0.2.1:17001")
	for _, token := range []string{"00112233445566778899aabbccddeeff", "112233445566778899aabbccddeeff00"} {
		if err := r.ExpectWorker(token, dialOwner); err != nil {
			t.Fatal(err)
		}
		r.observeLeg(token, addr)
		if err := r.AddBoundWorker(addr, token, dialOwner); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.bindings) != 1 {
		t.Fatal("reconnect retained obsolete binding tokens")
	}
}

func TestRebindAuthorizesBarriersWithoutMovingMedia(t *testing.T) {
	r, err := New(Config{PublicAddr: "127.0.0.1:0", WorkerAddr: "127.0.0.1:0", Owners: sessionstore.NewMemory()})
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	old := netip.MustParseAddrPort("127.0.0.1:17001")
	next := netip.MustParseAddrPort("127.0.0.1:17002")
	token := "00112233445566778899aabbccddeeff"
	initial := "ffeeccdd445566778899aabbccddeeff"
	require.NoError(t, r.ExpectWorker(initial, dialOwner))
	require.True(t, r.observeLeg(initial, old))
	require.NoError(t, r.AddBoundWorker(old, initial, dialOwner))
	require.NoError(t, r.ExpectWorker(token, dialOwner))
	require.Error(t, r.PrepareRebind(old, next, token), "an unobserved endpoint must not get drain authority")
	require.True(t, r.observeLeg(token, next))
	require.Equal(t, old, r.barrierEndpoint(old), "UDP observations alone cannot change drain routing")
	require.NoError(t, r.PrepareRebind(old, next, token))
	require.NoError(t, r.AddBoundWorker(old, initial, dialOwner), "retry during drain")
	require.Equal(t, next, r.barrierEndpoint(old), "retry preserves the pending drain")
	require.Error(t, r.RegisterOwner(sessionstore.OwnerID{Name: "inbound", Instance: "other"}, next))
	require.True(t, r.registered(old))
	require.False(t, r.registered(next), "drain authorization must not permit media")
	require.NoError(t, r.RemoveOwner(t.Context(), dialOwner, old))
	require.Equal(t, old, r.barrierEndpoint(old))
}

func TestRebindFlapBackRestoresBarrierEndpoint(t *testing.T) {
	r := &Relay{}
	old := netip.MustParseAddrPort("192.0.2.1:17001")
	next := netip.MustParseAddrPort("192.0.2.1:17002")
	first, second := "00112233445566778899aabbccddeeff", "112233445566778899aabbccddeeff00"
	require.NoError(t, r.ExpectWorker(first, dialOwner))
	require.True(t, r.observeLeg(first, old))
	require.NoError(t, r.AddBoundWorker(old, first, dialOwner))
	require.True(t, r.observeLeg(first, next))
	require.NoError(t, r.PrepareRebind(old, next, first))
	require.NoError(t, r.ExpectWorker(second, dialOwner))
	require.True(t, r.observeLeg(second, old))
	require.NoError(t, r.AddBoundWorker(old, second, dialOwner))
	require.Equal(t, old, r.barrierEndpoint(old), "fresh binding at original address must cancel stale drain routing")
}

func TestFlapBackRevokesTokenBoundAtAbandonedAddress(t *testing.T) {
	r := &Relay{}
	old := netip.MustParseAddrPort("192.0.2.1:17001")
	next := netip.MustParseAddrPort("192.0.2.1:17002")
	first, abandoned, fresh := "00112233445566778899aabbccddeeff", "112233445566778899aabbccddeeff00", "2233445566778899aabbccddeeff0011"
	require.NoError(t, r.ExpectWorker(first, dialOwner))
	require.True(t, r.observeLeg(first, old))
	require.NoError(t, r.AddBoundWorker(old, first, dialOwner))
	require.NoError(t, r.ExpectWorker(abandoned, dialOwner))
	require.True(t, r.observeLeg(abandoned, next))
	require.NoError(t, r.PrepareRebind(old, next, abandoned))
	require.NoError(t, r.ExpectWorker(fresh, dialOwner))
	require.True(t, r.observeLeg(fresh, old))
	require.NoError(t, r.AddBoundWorker(old, fresh, dialOwner))
	require.False(t, r.observeLeg(abandoned, next), "cancelled drain token must not retain permanent leg authority")
	require.True(t, r.observeLeg(fresh, old))
	require.Equal(t, old, r.barrierEndpoint(old))
	require.False(t, r.registered(next))
}

func testLeg(addr netip.AddrPort) workerLeg { return workerLeg{addr, relayFixtureOwner(addr)} }
