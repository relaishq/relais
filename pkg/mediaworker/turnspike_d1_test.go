//go:build turnspike

package mediaworker

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtcp"
	"github.com/pion/srtp/v3"
	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/internal/iceufrag"
	"github.com/relaishq/relais/internal/relaytrace"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestTURNSpikeRestartCandidateOrder(t *testing.T) {
	leg := listenTestUDP(t)
	addr := leg.LocalAddr().(*net.UDPAddr).AddrPort()
	w, err := New(SpikeD1Config(Config{Name: "worker", Relay: &RelayConfig{Owners: sessionstore.NewMemory(), Addr: addr, PublicAddr: addr}}, addr, netip.Addr.IsLoopback))
	require.NoError(t, err)
	defer w.Close()
	raw := testOffer(testOfferAttrs{})
	id, coldAnswer, err := w.CreateSession(t.Context(), raw)
	require.NoError(t, err)
	offer, err := parseOffer(raw)
	require.NoError(t, err)
	s := w.session(id)
	params := s.answerParams()
	s.mu.Lock()
	defer s.mu.Unlock()
	answerAt := func(public netip.AddrPort, generation uint64) string {
		t.Helper()
		ufrag := iceufrag.Format(id, generation)
		params.candidate, params.iceUfrag = public, ufrag
		answer, err := buildAnswer(offer, params)
		require.NoError(t, err)
		p := &pendingRestart{from: sessionstore.RelayAssignment{Generation: generation - 1}, ice: iceState{LocalUfrag: ufrag, Relay: &RelaySlot{Leg: public, Public: public}}, epoch: 1}
		s.pendingRestart = p
		return w.cfg.carrier.answerLocked(s, &p.ice, carrierCandidates(offer, netip.Addr.IsLoopback), answer)
	}
	candidate := func(answer string) ice.Candidate {
		t.Helper()
		_, suffix, found := strings.Cut(answer, "a=candidate:")
		require.True(t, found)
		line, _, _ := strings.Cut(suffix, "\r\n")
		c, err := ice.UnmarshalCandidate(line)
		require.NoError(t, err)
		return c
	}
	cold := candidate(coldAnswer)
	r1 := candidate(answerAt(netip.MustParseAddrPort("192.0.2.12:45486"), 1))
	rollback := candidate(answerAt(addr, 2))
	// Keep the three C0b priorities qualified in Chrome.
	require.EqualValues(t, 0x00ffffff, cold.Priority())
	require.EqualValues(t, 0x01ffffff, r1.Priority())
	require.EqualValues(t, 0x02ffffff, rollback.Priority())
	require.Equal(t, ice.CandidateTypeRelay, rollback.Type())
	require.Equal(t, cold.Address(), rollback.Address())
	require.Equal(t, cold.Port(), rollback.Port())
	require.Greater(t, r1.Priority(), cold.Priority())
	require.Greater(t, rollback.Priority(), r1.Priority(), "new carrier pair must outrank retained R1 on the same Chrome socket")
	retry := candidate(answerAt(netip.MustParseAddrPort("192.0.2.12:45486"), 3))
	require.Greater(t, retry.Priority(), rollback.Priority(), "R1 retry must outrank the retained rollback candidate")
	require.Equal(t, r1.Foundation(), retry.Foundation())
	require.Equal(t, cold.Foundation(), rollback.Foundation())
	require.NotEqual(t, r1.Foundation(), rollback.Foundation())
}

// A restart offer can name a policy-eligible IP for which this allocation
// never obtained a permission. Neither an ordinary check nor an authenticated
// inbound check may turn that candidate into a permitted peer.
func TestTURNSpikeRollbackRetainsOnlyGrantedPeerIPs(t *testing.T) {
	cfg, _ := localCarrierServer(t, nil)
	w := carrierTestWorker(t)
	offer := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31001 typ host"}})
	id, _, _, err := w.createCarrierSession(t.Context(), offer, cfg, netip.Addr.IsLoopback, carrierLoopback)
	require.NoError(t, err)
	s := w.session(id)
	known := netip.MustParseAddrPort("127.0.0.1:31002")
	other := netip.MustParseAddrPort("127.0.0.2:31003")
	s.mu.Lock()
	creds := s.state.ICE
	creds.LocalUfrag = id + "+2"
	s.pendingRestart = &pendingRestart{ice: creds, epoch: 1}
	s.carrier.answerLocked(s, &creds, []carrierCandidate{{addr: other, priority: 100}}, "")
	v, _ := s.carrier.generations.Load(creds.LocalUfrag)
	g := v.(*carrierGeneration)
	pairs := len(g.pairs)
	_, allowKnown := (carrierDatagram{g: g, peer: known, check: true}).authorized(time.Now())
	_, allowOther := (carrierDatagram{g: g, peer: other, check: true}).authorized(time.Now())
	s.mu.Unlock()
	require.Zero(t, pairs)
	require.True(t, allowKnown)
	require.False(t, allowOther)
	check := stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername(creds.LocalUfrag+":"+creds.RemoteUfrag),
		ice.AttrControlling(1), ice.PriorityAttr(carrierPeerPriority), stun.NewShortTermIntegrity(creds.LocalPwd), stun.Fingerprint)
	require.ErrorIs(t, s.answerBindingRequest(check, creds.LocalUfrag, creds.RemoteUfrag, other, s.carrier.leg), errWrongUfrag)
	require.NoError(t, s.answerBindingRequest(check, creds.LocalUfrag, creds.RemoteUfrag, known, s.carrier.leg))
}

func pendingCarrierGeneration(t *testing.T) (*carrierGeneration, *net.UDPConn) {
	t.Helper()
	leg := listenTestUDP(t)
	addr := leg.LocalAddr().(*net.UDPAddr).AddrPort()
	w, err := New(SpikeD1Config(Config{Name: "worker", Relay: &RelayConfig{Owners: sessionstore.NewMemory(), Addr: addr, PublicAddr: addr}}, addr, netip.Addr.IsLoopback))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	id, _, err := w.CreateSession(t.Context(), testOffer(testOfferAttrs{}))
	require.NoError(t, err)
	s := w.session(id)
	c := w.cfg.carrier
	s.mu.Lock()
	defer s.mu.Unlock()
	value, _ := c.generations.Load(id)
	g := value.(*carrierGeneration)
	pending := g.creds
	pending.Relay = &RelaySlot{ID: "turn:cold", Leg: addr, Public: addr}
	s.pendingRestart = &pendingRestart{ice: pending, epoch: 1, switched: make(chan struct{}), aborted: make(chan struct{})}
	s.state.ICE.LocalUfrag = "prior-generation"
	return g, leg
}

func TestTURNSpikePendingConsentDoesNotResetSessionTimer(t *testing.T) {
	g, _ := pendingCarrierGeneration(t)
	s := g.s
	peer := netip.MustParseAddrPort("127.0.0.1:30113")
	reply := stun.MustBuild(stun.TransactionID, stun.BindingSuccess,
		&stun.XORMappedAddress{IP: g.public.Addr().AsSlice(), Port: int(g.public.Port())},
		stun.NewShortTermIntegrity(g.creds.RemotePwd), stun.Fingerprint)
	s.mu.Lock()
	sent := time.Now()
	pair := g.authenticatedPair(peer)
	pair.valid, pair.lastOK = true, sent.Add(-time.Second)
	g.selected = peer
	g.consents[reply.TransactionID] = carrierConsentRequest{peer: peer, sentAt: sent}
	g.carrier.transactions.Store(reply.TransactionID, g)
	s.consent.Stop()
	s.mu.Unlock()

	g.carrier.response(reply, peer, g.carrier.leg)
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Equal(t, sent, pair.lastOK, "the pending pair accepted the reply")
	require.False(t, s.consent.Stop(), "the pending reply armed the current generation's timer")
}

func TestTURNSpikePendingCarrierReceiveRequiresNomination(t *testing.T) {
	g, _ := pendingCarrierGeneration(t)
	s := g.s
	peer := netip.MustParseAddrPort("127.0.0.1:30113")
	// Model a successful outbound connectivity check (valid, not nominated).
	s.mu.Lock()
	pair := g.authenticatedPair(peer)
	pair.valid, pair.lastOK = true, time.Now()
	s.mu.Unlock()
	check := func(nominate bool) {
		t.Helper()
		attrs := []stun.Setter{stun.TransactionID, stun.BindingRequest, stun.NewUsername(g.creds.LocalUfrag + ":" + g.creds.RemoteUfrag),
			ice.AttrControlling(9), ice.PriorityAttr(carrierPeerPriority)}
		if nominate {
			attrs = append(attrs, ice.UseCandidate())
		}
		msg := stun.MustBuild(append(attrs, stun.NewShortTermIntegrity(g.creds.LocalPwd), stun.Fingerprint)...)
		require.NoError(t, s.answerBindingRequest(msg, g.creds.LocalUfrag, g.creds.RemoteUfrag, peer, g.carrier.leg))
	}
	state := func() (netip.AddrPort, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.pendingRestart.receive, s.state.ICE.LocalUfrag
	}
	check(false)
	received, current := state()
	require.False(t, received.IsValid(), "ordinary check granted pending receive permission")
	require.NotEqual(t, g.creds.LocalUfrag, current)
	check(true)
	received, current = state()
	require.Equal(t, peer, received)
	require.Equal(t, g.creds.LocalUfrag, current)
}

// Chrome can nominate before the carrier's outbound check succeeds. The
// response that completes that rollback must also deliver the switch PLI.
func TestTURNSpikeRollbackNominationSendsKeyframeRequest(t *testing.T) {
	g, leg := pendingCarrierGeneration(t)
	s, c := g.s, g.carrier
	peer := netip.MustParseAddrPort("127.0.0.1:30113")
	addr := c.leg
	key, salt := make([]byte, 16), make([]byte, 12)
	out := testContext(t, key, salt, srtp.ProtectionProfileAeadAes128Gcm)
	receiver := testContext(t, key, salt, srtp.ProtectionProfileAeadAes128Gcm)
	request := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	s.mu.Lock()
	s.state.Video.Anchored, s.state.Video.InboundSSRC = true, 1234
	s.srtpOut = out
	pair := g.authenticatedPair(peer)
	pair.wanted, pair.request, pair.requestSent = true, request, time.Now()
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
	require.NoError(t, s.worker.SpikeBridgeSend(peer, wire, func(payload []byte) error {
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
	w, e := New(SpikeD1Config(Config{Name: "worker", Relay: &RelayConfig{Owners: sessionstore.NewMemory(), Addr: addr, PublicAddr: addr}}, addr, netip.Addr.IsLoopback))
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
		return stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername(id+":"+testCallerUfrag), ice.PriorityAttr(carrierPeerPriority), role, stun.NewShortTermIntegrity(key), stun.Fingerprint)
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
	gv, _ := w.cfg.carrier.generations.Load(id)
	g := gv.(*carrierGeneration)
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
	w, e := New(SpikeD1Config(Config{Name: "worker", consentTimeout: 10 * time.Second, Relay: &RelayConfig{Owners: sessionstore.NewMemory(), Addr: addr, PublicAddr: addr}}, addr, netip.Addr.IsLoopback))
	require.NoError(t, e)
	defer w.Close()
	id, answer, e := w.CreateSession(t.Context(), testOffer(testOfferAttrs{}))
	require.NoError(t, e)
	s := w.session(id)
	peer := netip.MustParseAddrPort("127.0.0.1:30113") // no signaled tuple
	nom := stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername(id+":"+testCallerUfrag), ice.AttrControlling(9), ice.PriorityAttr(carrierPeerPriority), ice.UseCandidate(), stun.NewShortTermIntegrity(answerPwd(t, answer)), stun.Fingerprint)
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
	// Deliver responses to two outstanding probes in reverse send order.
	// Normal probe pacing is tested on the live carrier.
	s.mu.Lock()
	value, _ := w.cfg.carrier.generations.Load(id)
	g := value.(*carrierGeneration)
	pair := g.authenticatedPair(peer)
	expires := pair.lastOK.Add(w.cfg.consentTimeout)
	canSendBefore := g.maySend(peer, expires.Add(-time.Nanosecond))
	canSendAtExpiry := g.maySend(peer, expires)
	firstSent := time.Now()
	g.send(pair, firstSent)
	secondSent := time.Now()
	g.send(pair, secondSent)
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
	require.False(t, oldClock.After(start), "connectivity consent must date from the first send of the retransmitted transaction")
	w.handleSTUNVia(response(second.TransactionID, testCallerPwd, int(addr.Port())).Raw, peer, addr)
	updated := clock()
	require.Equal(t, secondSent, updated)
	w.handleSTUNVia(reply.Raw, peer, addr)
	require.Equal(t, updated, clock(), "an older outstanding probe cannot rewind consent")
	w.handleSTUNVia(reply.Raw, peer, addr)
	require.Equal(t, updated, clock(), "replay cannot extend consent")
	t.Logf("unsignaled tuple, early nomination deferred across same-ID retransmission %s and five mismatched responses", elapsed)
}

func TestTURNSpikeQueuedFrameRequiresLiveOutboundConsent(t *testing.T) {
	leg := listenTestUDP(t)
	addr := leg.LocalAddr().(*net.UDPAddr).AddrPort()
	w, err := New(SpikeD1Config(Config{Name: "worker", Relay: &RelayConfig{Owners: sessionstore.NewMemory(), Addr: addr, PublicAddr: addr}}, addr, netip.Addr.IsLoopback))
	require.NoError(t, err)
	defer w.Close()
	peer := netip.MustParseAddrPort("127.0.0.1:30113")
	receiver := listenTestUDP(t)
	transport := &carrierTransport{UDPConn: listenTestUDP(t)}
	channelData := []byte{0x40, 0, 0, 1, 'm'}
	indication := stun.MustBuild(stun.TransactionID, stun.NewType(stun.MethodSend, stun.ClassIndication),
		stun.RawAttribute{Type: stun.AttrData, Value: []byte("media")})
	xorPeer := stun.XORMappedAddress{IP: peer.Addr().AsSlice(), Port: int(peer.Port())}
	require.NoError(t, xorPeer.AddToAs(indication, stun.AttrXORPeerAddress))
	packets := [][]byte{channelData, indication.Raw}
	for _, cutoff := range []string{"consent expired", "session ended"} {
		t.Run(cutoff, func(t *testing.T) {
			id, _, err := w.CreateSession(t.Context(), testOffer(testOfferAttrs{}))
			require.NoError(t, err)
			s := w.session(id)
			s.mu.Lock()
			value, _ := s.carrier.generations.Load(id)
			g := value.(*carrierGeneration)
			p := g.authenticatedPair(peer)
			p.valid, p.lastOK = true, time.Now()
			g.selected, s.state.ICE.RemoteAddr = peer, peer
			wire, err := s.carrier.frameLocked(s, peer, []byte("media"))
			s.mu.Unlock()
			require.NoError(t, err)
			frame, ok := s.carrier.decodeFrame(peer, wire)
			require.True(t, ok)
			// Pion has accepted the frame but may wait for permission before
			// it calls the transport. Exercise that final write for both encodings.
			transport.current.Store(&frame)
			for _, packet := range packets {
				n, err := transport.WriteTo(packet, receiver.LocalAddr())
				require.NoError(t, err)
				require.Equal(t, len(packet), n)
				buf := make([]byte, 128)
				require.NoError(t, receiver.SetReadDeadline(time.Now().Add(time.Second)))
				n, err = receiver.Read(buf)
				require.NoError(t, err)
				require.Equal(t, packet, buf[:n])
			}
			if cutoff == "consent expired" {
				s.mu.Lock()
				p.lastOK = time.Now().Add(-defaultConsentTimeout)
				s.mu.Unlock()
			} else {
				require.NoError(t, w.EndSession(id))
			}
			for _, packet := range packets {
				n, err := transport.WriteTo(packet, receiver.LocalAddr())
				require.ErrorIs(t, err, errStaleCarrierPacket)
				require.Zero(t, n)
			}
			require.NoError(t, receiver.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
			_, err = receiver.Read(make([]byte, 128))
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		})
	}
}
