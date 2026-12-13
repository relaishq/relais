//go:build turnspike

package mediaworker

import (
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtcp"
	"github.com/pion/srtp/v3"
	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/internal/relaytrace"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Chrome can nominate before the carrier's outbound check succeeds. The
// response that completes that rollback must also deliver the switch PLI.
func TestTURNSpikeRollbackNominationSendsKeyframeRequest(t *testing.T) {
	leg := listenTestUDP(t)
	addr := leg.LocalAddr().(*net.UDPAddr).AddrPort()
	peer := netip.MustParseAddrPort("127.0.0.1:30113")
	w, err := New(SpikeD1Config(Config{Relay: &RelayConfig{Owners: sessionstore.NewMemory(), Addr: addr, PublicAddr: addr}}, addr, netip.Addr.IsLoopback))
	require.NoError(t, err)
	defer w.Close()
	id, _, err := w.CreateSession(t.Context(), testOffer(testOfferAttrs{}))
	require.NoError(t, err)
	s := w.session(id)
	c := w.cfg.carrier.(*d1Carrier)
	key, salt := make([]byte, 16), make([]byte, 12)
	out := testContext(t, key, salt, srtp.ProtectionProfileAeadAes128Gcm)
	receiver := testContext(t, key, salt, srtp.ProtectionProfileAeadAes128Gcm)
	request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	s.mu.Lock()
	value, _ := c.generations.Load(id)
	g := value.(*d1Generation)
	pending := g.creds
	pending.Relay = &RelaySlot{ID: "turn:cold", Leg: addr, Public: addr}
	s.pendingRestart = &pendingRestart{ice: pending, epoch: 1, switched: make(chan struct{}), aborted: make(chan struct{})}
	s.state.ICE.LocalUfrag = "prior-generation"
	s.state.Video.Anchored, s.state.Video.InboundSSRC = true, 1234
	s.srtpOut = out
	pair := g.authenticatedPair(peer)
	pair.wanted, pair.request = true, request
	pair.next = time.Now().Add(time.Minute) // inject the reply before retransmission
	c.transactions.Store(request.TransactionID, g)
	s.mu.Unlock()
	response := stun.MustBuild(stun.NewTransactionIDSetter(request.TransactionID), stun.BindingSuccess,
		&stun.XORMappedAddress{IP: addr.Addr().AsSlice(), Port: int(addr.Port())},
		stun.NewShortTermIntegrity(testCallerPwd), stun.Fingerprint)
	c.response(response, peer, addr)

	require.NoError(t, leg.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, receiveMTU)
	n, err := leg.Read(buf)
	require.NoError(t, err, "no switch PLI reached the carrier")
	to, wire, err := relay.ParseHeader(buf[:n])
	require.NoError(t, err)
	require.Equal(t, peer, to)
	require.NoError(t, w.SpikeBridgeSend(peer, wire, func(payload []byte) error {
		plain, err := receiver.DecryptRTCP(nil, payload, nil)
		require.NoError(t, err)
		var pli rtcp.PictureLossIndication
		require.NoError(t, pli.Unmarshal(plain))
		require.EqualValues(t, 1234, pli.MediaSSRC)
		return nil
	}))
}

func TestTURNSpikeD1Transactions(t *testing.T) {
	leg := listenTestUDP(t)
	addr := leg.LocalAddr().(*net.UDPAddr).AddrPort()
	w, e := New(SpikeD1Config(Config{Relay: &RelayConfig{Owners: sessionstore.NewMemory(), Addr: addr, PublicAddr: addr}}, addr, netip.Addr.IsLoopback))
	require.NoError(t, e)
	defer w.Close()
	// Timestamp the worker write. The test reader can be descheduled with
	// multiple datagrams already in its UDP receive queue.
	sends := make(chan time.Time, 4)
	stop := relaytrace.Observe(func(at time.Time, event, path string, _ []byte) {
		if event == "worker-leg-output" && path == addr.String() {
			select {
			case sends <- at:
			default:
			}
		}
	})
	defer stop()
	var attrs []string
	for i := 1; i <= 5; i++ {
		attrs = append(attrs, fmt.Sprintf("a=candidate:%d 1 udp %d 127.0.0.1 %d typ host", i, i, 30000+i))
	}
	id, answer, e := w.CreateSession(t.Context(), testOffer(testOfferAttrs{audio: attrs}))
	require.NoError(t, e)
	s := w.session(id)
	read := func() (netip.AddrPort, *stun.Message) {
		require.NoError(t, leg.SetReadDeadline(time.Now().Add(time.Second)))
		buf := make([]byte, 2048)
		n, _, e := leg.ReadFromUDP(buf)
		require.NoError(t, e)
		to, b, e := relay.ParseHeader(buf[:n])
		require.NoError(t, e)
		m := &stun.Message{Raw: b}
		require.NoError(t, m.Decode())
		return to, m
	}
	var last time.Time
	var minSpacing = time.Second
	var tie ice.AttrControlled
	for i := 5; i >= 2; i-- {
		to, m := read()
		now := <-sends
		if !last.IsZero() {
			minSpacing = min(now.Sub(last), minSpacing)
		}
		last = now
		require.EqualValues(t, 30000+i, to.Port())
		require.Equal(t, stun.BindingRequest, m.Type)
		require.NoError(t, tie.GetFrom(m))
		require.NoError(t, stun.NewShortTermIntegrity(testCallerPwd).Check(m))
	}
	require.Greater(t, minSpacing, 35*time.Millisecond)
	peer := netip.MustParseAddrPort("127.0.0.1:30100")
	pwd := answerPwd(t, answer)
	check := func(role stun.Setter, key string) *stun.Message {
		return stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername(id+":"+testCallerUfrag), ice.PriorityAttr(d1PeerPriority), role, stun.NewShortTermIntegrity(key), stun.Fingerprint)
	}
	conflict := check(ice.AttrControlled(^uint64(0)), pwd)
	w.handleSTUNVia(conflict.Raw, peer, addr)
	to, m := read()
	require.Equal(t, peer, to)
	require.Equal(t, conflict.TransactionID, m.TransactionID)
	var code stun.ErrorCodeAttribute
	require.NoError(t, code.GetFrom(m))
	require.Equal(t, stun.CodeRoleConflict, code.Code)
	require.NoError(t, stun.NewShortTermIntegrity(pwd).Check(m))
	w.handleSTUNVia(check(ice.AttrControlling(100), "wrong-secret").Raw, peer, addr)
	s.mu.Lock()
	gv, _ := w.cfg.carrier.(*d1Carrier).generations.Load(id)
	g := gv.(*d1Generation)
	for _, p := range g.pairs {
		require.NotEqual(t, peer, p.addr)
	}
	s.mu.Unlock()
	w.handleSTUNVia(check(ice.AttrControlling(100), pwd).Raw, peer, addr)
	to, m = read()
	require.Equal(t, peer, to)
	require.Equal(t, stun.BindingSuccess, m.Type)
	to, m = read()
	require.Equal(t, peer, to)
	require.NoError(t, tie.GetFrom(m))
	errReply := func(key string) *stun.Message {
		return stun.MustBuild(stun.NewTransactionIDSetter(m.TransactionID), stun.BindingError, stun.CodeRoleConflict, stun.NewShortTermIntegrity(key), stun.Fingerprint)
	}
	w.handleSTUNVia(errReply("wrong-secret").Raw, peer, addr)
	w.handleSTUNVia(errReply(testCallerPwd).Raw, peer, netip.MustParseAddrPort("127.0.0.1:30101"))
	w.handleSTUNVia(errReply(testCallerPwd).Raw, netip.MustParseAddrPort("127.0.0.1:30102"), addr)
	s.mu.Lock()
	require.Equal(t, ice.Controlled, g.role)
	s.mu.Unlock()
	w.handleSTUNVia(errReply(testCallerPwd).Raw, peer, addr)
	var controlling ice.AttrControlling
	for range 4 {
		to, m = read()
		require.NoError(t, controlling.GetFrom(m))
		if to == peer {
			break
		}
	}
	require.Equal(t, peer, to)
	require.NotEqual(t, uint64(tie), uint64(controlling))
	success := func(m *stun.Message) *stun.Message {
		return stun.MustBuild(stun.NewTransactionIDSetter(m.TransactionID), stun.BindingSuccess, &stun.XORMappedAddress{IP: addr.Addr().AsSlice(), Port: int(addr.Port())}, stun.NewShortTermIntegrity(testCallerPwd), stun.Fingerprint)
	}
	w.handleSTUNVia(success(m).Raw, peer, addr)
	to, m = read()
	require.Equal(t, peer, to)
	require.True(t, m.Contains(stun.AttrUseCandidate))
	w.handleSTUNVia(success(m).Raw, peer, addr)
	select {
	case <-s.nominated:
	case <-time.After(time.Second):
		t.Fatal("controlling role failed to nominate")
	}
	t.Logf("4 ordinary pairs by descending priority, minimum measured spacing %s; authenticated fifth tuple triggered; signed 487 issued/received; new controlling transaction nominated", minSpacing)
}

func TestTURNSpikeS0dEarlyNomination(t *testing.T) {
	leg := listenTestUDP(t)
	addr := leg.LocalAddr().(*net.UDPAddr).AddrPort()
	w, e := New(SpikeD1Config(Config{consentTimeout: 10 * time.Second, Relay: &RelayConfig{Owners: sessionstore.NewMemory(), Addr: addr, PublicAddr: addr}}, addr, netip.Addr.IsLoopback))
	require.NoError(t, e)
	defer w.Close()
	id, answer, e := w.CreateSession(t.Context(), testOffer(testOfferAttrs{}))
	require.NoError(t, e)
	s := w.session(id)
	peer := netip.MustParseAddrPort("127.0.0.1:30113") // no signaled tuple
	nom := stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername(id+":"+testCallerUfrag), ice.AttrControlling(9), ice.PriorityAttr(d1PeerPriority), ice.UseCandidate(), stun.NewShortTermIntegrity(answerPwd(t, answer)), stun.Fingerprint)
	w.handleSTUNVia(nom.Raw, peer, addr)
	read := func() *stun.Message {
		require.NoError(t, leg.SetReadDeadline(time.Now().Add(2*time.Second)))
		buf := make([]byte, 2048)
		n, e := leg.Read(buf)
		require.NoError(t, e)
		to, b, e := relay.ParseHeader(buf[:n])
		require.NoError(t, e)
		require.Equal(t, peer, to)
		m := &stun.Message{Raw: b}
		require.NoError(t, m.Decode())
		return m
	}
	require.Equal(t, stun.BindingSuccess, read().Type)
	req := read()
	start := time.Now()
	require.Equal(t, stun.BindingRequest, req.Type)
	retry := read()
	require.Equal(t, req.Raw, retry.Raw)
	elapsed := time.Since(start)
	response := func(tx [12]byte, key string, port int) *stun.Message {
		return stun.MustBuild(stun.NewTransactionIDSetter(tx), stun.BindingSuccess, &stun.XORMappedAddress{IP: addr.Addr().AsSlice(), Port: port}, stun.NewShortTermIntegrity(key), stun.Fingerprint)
	}
	valid := response(req.TransactionID, testCallerPwd, int(addr.Port()))
	other := netip.MustParseAddrPort("127.0.0.1:30114")
	w.handleSTUNVia(response(stun.NewTransactionID(), testCallerPwd, int(addr.Port())).Raw, peer, addr)
	w.handleSTUNVia(response(req.TransactionID, "wrong", int(addr.Port())).Raw, peer, addr)
	w.handleSTUNVia(response(req.TransactionID, testCallerPwd, 1).Raw, peer, addr)
	w.handleSTUNVia(valid.Raw, other, addr)
	w.handleSTUNVia(valid.Raw, peer, other)
	select {
	case <-s.nominated:
		t.Fatal("early nomination")
	default:
	}
	w.handleSTUNVia(valid.Raw, peer, addr)
	select {
	case <-s.nominated:
	case <-time.After(time.Second):
		t.Fatal("missing nomination after valid response")
	}
	// Schedule two probes now so the delayed first response arrives while
	// the second transaction is outstanding. Normal pacing is tested live.
	s.mu.Lock()
	value, _ := w.cfg.carrier.(*d1Carrier).generations.Load(id)
	g := value.(*d1Generation)
	pair := g.authenticatedPair(peer)
	expires := pair.lastOK.Add(w.cfg.consentTimeout)
	canSendBefore := g.maySend(peer, expires.Add(-time.Nanosecond))
	canSendAtExpiry := g.maySend(peer, expires)
	g.send(pair, time.Now())
	g.send(pair, time.Now())
	s.mu.Unlock()
	require.True(t, canSendBefore)
	require.False(t, canSendAtExpiry)
	first, second := read(), read()
	require.NotEqual(t, first.TransactionID, second.TransactionID)
	clock := func() time.Time { _, at := w.SpikeConsent(id); return at }
	oldClock := clock()
	reply := response(first.TransactionID, testCallerPwd, int(addr.Port()))
	w.handleSTUNVia(reply.Raw, other, addr)
	require.Equal(t, oldClock, clock())
	w.handleSTUNVia(reply.Raw, peer, addr)
	updated := clock()
	require.True(t, updated.After(oldClock))
	w.handleSTUNVia(reply.Raw, peer, addr)
	require.Equal(t, updated, clock())
	t.Logf("unsignaled tuple, early nomination deferred across same-ID retransmission %s and five mismatched responses", elapsed)
}
