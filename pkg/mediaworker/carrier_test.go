package mediaworker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type carrierTestServer struct {
	turn.RelayAddressGeneratorStatic
	sends chan string
}

func (g *carrierTestServer) AllocatePacketConn(cfg turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	conn, addr, err := g.RelayAddressGeneratorStatic.AllocatePacketConn(cfg)
	if err != nil {
		return nil, nil, err
	}
	return &carrierTestTap{conn, g.sends}, addr, nil
}

type carrierTestTap struct {
	net.PacketConn
	sends chan string
}

func (c *carrierTestTap) WriteTo(p []byte, peer net.Addr) (int, error) {
	if c.sends != nil && !stun.IsMessage(p) {
		c.sends <- string(p)
	}
	return c.PacketConn.WriteTo(p, peer)
}

func localCarrierServer(t *testing.T, sends chan string) (CarrierConfig, *turn.Server) {
	t.Helper()
	return localCarrierServerOn(t, listenTestUDP(t), sends)
}

func localCarrierServerOn(t *testing.T, control net.PacketConn, sends chan string) (CarrierConfig, *turn.Server) {
	t.Helper()
	const key = "local-carrier-test"
	user, pwd, err := turn.GenerateLongTermTURNRESTCredentials(key, "worker", time.Hour)
	require.NoError(t, err)
	gen := &carrierTestServer{turn.RelayAddressGeneratorStatic{RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1"}, sends}
	server, err := turn.NewServer(turn.ServerConfig{Realm: "fixture", AuthHandler: turn.LongTermTURNRESTAuthHandler(key, nil),
		PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: control, RelayAddressGenerator: gen}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	return CarrierConfig{Server: udpAddrPort(control.LocalAddr()), Username: user, Password: pwd}, server
}

// deafConn drops every packet of the first ports that send to it.
type deafConn struct {
	net.PacketConn
	deaf  int
	mu    sync.Mutex
	ports []string
}

func (c *deafConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, from, err := c.PacketConn.ReadFrom(p)
		if err != nil || c.hears(from.String()) {
			return n, from, err
		}
	}
}

func (c *deafConn) hears(port string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Contains(c.ports, port) {
		c.ports = append(c.ports, port)
	}
	return slices.Index(c.ports, port) >= c.deaf
}

func (c *deafConn) seen() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.ports) }

// A TURN service can ignore one local port for good. The worker asks again from
// a new port. It does not repeat a request that the service refused.
func TestCarrierAllocationUsesNewPort(t *testing.T) {
	for _, tc := range []struct {
		name        string
		deaf, ports int
		password    string
		err         error
	}{
		{name: "first port answered", ports: 1},
		{name: "first port ignored", deaf: 1, ports: 2},
		{name: "two ports ignored", deaf: 2, ports: 3},
		{name: "silent server", deaf: 10, ports: 3, err: context.DeadlineExceeded},
		{name: "refused", ports: 1, password: "wrong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := &deafConn{PacketConn: listenTestUDP(t), deaf: tc.deaf}
			cfg, server := localCarrierServerOn(t, conn, nil)
			if tc.password != "" {
				cfg.Password = tc.password
			}
			ctx, cancel := context.WithTimeout(t.Context(), ownershipTimeout)
			defer cancel()
			b, err := allocateCarrier(ctx, cfg, netip.IPv4Unspecified(), carrierLoopback)
			require.Equal(t, tc.ports, conn.seen())
			if tc.err != nil || tc.password != "" {
				require.Error(t, err)
				require.Equal(t, tc.err != nil, errors.Is(err, context.DeadlineExceeded), "%v", err)
				require.Zero(t, server.AllocationCount())
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, server.AllocationCount())
			require.NoError(t, b.close())
		})
	}
}

func carrierTestWorker(t *testing.T) *Worker {
	t.Helper()
	return configuredCarrierTestWorker(t, Config{})
}

func configuredCarrierTestWorker(t *testing.T, cfg Config) *Worker {
	t.Helper()
	addr := udpAddrPort(listenTestUDP(t).LocalAddr())
	cfg.Name = "cold"
	cfg.Relay = &RelayConfig{Addr: addr, PublicAddr: addr, Owners: sessionstore.NewMemory(), DialOut: cfg.ListenAddr == "0.0.0.0:0" || cfg.ListenAddr == "[::]:0"}
	w, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func TestCarrierCandidatePermissionsAndChecklist(t *testing.T) {
	raw := testOffer(testOfferAttrs{audio: []string{
		"a=candidate:1 1 udp 100 8.8.8.8 31000 typ srflx",
		"a=candidate:2 1 udp 200 8.8.8.8 31001 typ host",
		"a=candidate:3 1 udp 150 8.8.8.8 31000 typ host",
		"a=candidate:4 1 udp 250 1.1.1.1 31002 typ relay",
		"a=candidate:5 1 udp 255 127.0.0.1 31003 typ host",
		"a=candidate:6 1 udp 255 192.0.2.1 31004 typ host",
		"a=candidate:7 1 udp 255 host.local 31005 typ host",
		"a=candidate:8 1 udp 255 2001:db8::1 31006 typ host",
	}})
	offer, err := parseOffer(raw)
	require.NoError(t, err)
	candidates := carrierCandidates(offer, publicCarrierIPv4)
	peers := permissionPeers(candidates)
	require.Len(t, peers, 2)
	require.Equal(t, "8.8.8.8", udpAddrPort(peers[0]).Addr().String())
	require.Equal(t, "1.1.1.1", udpAddrPort(peers[1]).Addr().String())
	var g carrierGeneration
	for _, c := range candidates {
		g.addOffer(c.addr, c.priority)
	}
	require.Len(t, g.pairs, 3)
	require.Equal(t, "1.1.1.1:31002", g.pairs[0].addr.String())
	require.Equal(t, "8.8.8.8:31001", g.pairs[1].addr.String())
	require.Equal(t, "8.8.8.8:31000", g.pairs[2].addr.String())
	require.EqualValues(t, 150, g.pairs[2].priority)
}

func TestCarrierPeerCapRefusesOfferBeforeAllocation(t *testing.T) {
	offer := func(peers int) string {
		var lines []string
		for i := range peers {
			// Each address has two ports: the cap counts addresses.
			for port := 31000; port < 31002; port++ {
				lines = append(lines, fmt.Sprintf("a=candidate:%d 1 udp 100 8.8.8.%d %d typ srflx", port, i+1, port))
			}
		}
		return testOffer(testOfferAttrs{audio: append(lines, "a=candidate:1 1 udp 100 10.0.0.1 31000 typ host")})
	}
	require.True(t, CarrierOfferEligible(offer(maxCarrierPeers)))
	require.False(t, CarrierOfferEligible(offer(maxCarrierPeers+1)))

	server := listenTestUDP(t)
	w := carrierTestWorker(t)
	_, _, _, err := w.CreateCarrierSession(t.Context(), offer(maxCarrierPeers+1), CarrierConfig{Server: udpAddrPort(server.LocalAddr()), Username: "user", Password: "password"})
	require.ErrorIs(t, err, ErrTooManyCarrierPeers)
	require.NoError(t, server.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	_, _, err = server.ReadFrom(make([]byte, 1500))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded) // the TURN server got no request
}

func TestCarrierNominationStartsAtCommitAndReleases(t *testing.T) {
	cfg, srv := localCarrierServer(t, nil)
	w := carrierTestWorker(t)
	raw := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
	_, _, _, err := w.CreateCarrierSession(t.Context(), raw, cfg)
	require.ErrorIs(t, err, ErrNoCarrierCandidate)
	require.Zero(t, srv.AllocationCount())
	ordinary, answer, err := w.CreateSession(t.Context(), raw)
	require.NoError(t, err)
	require.Contains(t, answer, "a=ice-lite")
	_, err = w.CommitCarrierAnswer(ordinary)
	require.ErrorIs(t, err, ErrRelayUnsupported)
	id, answer, lease, err := w.createCarrierSession(t.Context(), raw, cfg, netip.Addr.IsLoopback, carrierLoopback)
	require.NoError(t, err)
	require.Equal(t, id, lease.SessionID)
	require.NotContains(t, answer, "a=ice-lite")
	require.Contains(t, answer, "typ relay raddr 127.0.0.1 rport ")
	const budget = 250 * time.Millisecond
	time.Sleep(carrierNominationBudget + budget)
	require.Equal(t, 1, srv.AllocationCount())
	start := time.Now()
	result, err := w.commitCarrierAnswer(id, budget)
	require.NoError(t, err)
	retry, err := w.CommitCarrierAnswer(id)
	require.NoError(t, err)
	require.Same(t, result, retry)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var abandon *CarrierAbandon
	require.ErrorAs(t, result.Wait(ctx), &abandon)
	require.Equal(t, id, abandon.CallID)
	require.Equal(t, "cold_path_unreachable", abandon.Error())
	require.GreaterOrEqual(t, time.Since(start), budget)
	require.Nil(t, w.session(id))
	require.Eventually(t, func() bool { return srv.AllocationCount() == 0 }, time.Second, time.Millisecond)
	require.NotNil(t, w.session(ordinary))
}

func TestCarrierCutoffAtTURNOnReusedPort(t *testing.T) {
	sends := make(chan string, 64)
	cfg, srv := localCarrierServer(t, sends)
	w := carrierTestWorker(t)
	peer := udpAddrPort(listenTestUDP(t).LocalAddr())
	offer := testOffer(testOfferAttrs{audio: []string{fmt.Sprintf("a=candidate:1 1 udp 100 %s %d typ host", peer.Addr(), peer.Port())}})
	place := func(local netip.AddrPort) (*session, *carrierGeneration) {
		t.Helper()
		id, _, _, err := w.createCarrierSession(t.Context(), offer, cfg, netip.Addr.IsLoopback, local)
		require.NoError(t, err)
		s := w.session(id)
		value, ok := s.carrier.generations.Load(id)
		require.True(t, ok)
		g := value.(*carrierGeneration)
		// Seed nomination to isolate the datagram fence from ICE timing.
		s.mu.Lock()
		g.selected, s.state.ICE.RemoteAddr = peer, peer
		p := g.authenticatedPair(peer)
		p.valid, p.lastOK = true, time.Now()
		s.mu.Unlock()
		return s, g
	}
	write := func(leg netip.AddrPort, raw []byte) {
		t.Helper()
		_, err := w.sendVia(raw, peer, leg)
		require.NoError(t, err)
	}
	next := func(want string) {
		t.Helper()
		select {
		case actual := <-sends:
			require.Equal(t, want, actual)
		case <-time.After(3 * time.Second):
			t.Fatal("no data reached TURN's peer socket")
		}
	}
	old, g := place(carrierLoopback)
	leg := old.carrier.leg
	write(leg, g.frame(carrierMediaFrame, []byte("initial")))
	next("initial")
	stale := g.frame(carrierMediaFrame, []byte("retired generation"))
	require.NoError(t, w.EndSession(old.id))
	require.Eventually(t, func() bool { return srv.AllocationCount() == 0 }, time.Second, time.Millisecond)
	current, fresh := place(leg)
	require.Equal(t, leg, current.carrier.leg)
	for range 22 {
		write(leg, stale)
	}
	write(leg, fresh.frame(carrierMediaFrame, []byte("current generation")))
	next("current generation")
	require.NoError(t, w.Close())
	require.Eventually(t, func() bool { return srv.AllocationCount() == 0 }, time.Second, time.Millisecond)
	require.Empty(t, sends)
}

func TestCarrierShutdownInterruptsPendingAllocation(t *testing.T) {
	control := listenTestUDP(t)
	w := carrierTestWorker(t)
	offer := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
	cfg := CarrierConfig{Server: udpAddrPort(control.LocalAddr()), Username: "local", Password: "fixture"}
	placed := make(chan error, 1)
	go func() {
		_, _, _, err := w.createCarrierSession(t.Context(), offer, cfg, netip.Addr.IsLoopback, carrierLoopback)
		placed <- err
	}()
	buf := make([]byte, 1500)
	require.NoError(t, control.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err := control.ReadFrom(buf)
	require.NoError(t, err, "the local TURN socket must receive Allocate before shutdown")
	require.NoError(t, w.Close())
	select {
	case err := <-placed:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, ErrCarrierUnavailable)
	case <-time.After(3 * time.Second):
		t.Fatal("carrier placement outlived worker shutdown")
	}
}

func TestCarrierNominationReportsSessionEnd(t *testing.T) {
	for _, end := range []string{"hang-up", "worker shutdown"} {
		t.Run(end, func(t *testing.T) {
			cfg, srv := localCarrierServer(t, nil)
			w := carrierTestWorker(t)
			offer := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
			id, _, _, err := w.createCarrierSession(t.Context(), offer, cfg, netip.Addr.IsLoopback, carrierLoopback)
			require.NoError(t, err)
			n, err := w.CommitCarrierAnswer(id)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, n.Wait(ctx), context.Canceled)
			if end == "hang-up" {
				require.NoError(t, w.EndSession(id))
			} else {
				require.NoError(t, w.Close())
			}
			var ended *CarrierEnded
			require.ErrorAs(t, n.Wait(t.Context()), &ended)
			require.Equal(t, id, ended.CallID)
			require.Nil(t, w.session(id))
			require.Eventually(t, func() bool { return srv.AllocationCount() == 0 }, time.Second, time.Millisecond)
		})
	}
}

func TestCarrierUncommittedAnswerReleasesAllocation(t *testing.T) {
	cfg, srv := localCarrierServer(t, nil)
	w := configuredCarrierTestWorker(t, Config{ConnectTimeout: 150 * time.Millisecond})
	offer := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
	id, _, _, err := w.createCarrierSession(t.Context(), offer, cfg, netip.Addr.IsLoopback, carrierLoopback)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return w.session(id) == nil && srv.AllocationCount() == 0 }, 2*time.Second, 10*time.Millisecond)
	_, err = w.CommitCarrierAnswer(id)
	require.ErrorIs(t, err, ErrUnknownSession)
}

func TestCarrierCommitReplacesUncommittedDeadline(t *testing.T) {
	cfg, srv := localCarrierServer(t, nil)
	w := configuredCarrierTestWorker(t, Config{ConnectTimeout: 200 * time.Millisecond})
	offer := testOffer(testOfferAttrs{audio: []string{"a=candidate:1 1 udp 100 127.0.0.1 31234 typ host"}})
	id, _, _, err := w.createCarrierSession(t.Context(), offer, cfg, netip.Addr.IsLoopback, carrierLoopback)
	require.NoError(t, err)
	const budget = 500 * time.Millisecond
	start := time.Now()
	n, err := w.commitCarrierAnswer(id, budget)
	require.NoError(t, err)
	var abandon *CarrierAbandon
	require.ErrorAs(t, n.Wait(t.Context()), &abandon)
	require.Equal(t, id, abandon.CallID)
	require.GreaterOrEqual(t, time.Since(start), budget)
	require.Eventually(t, func() bool { return srv.AllocationCount() == 0 }, time.Second, time.Millisecond)
}

// LoopbackCarrierSignaling supplies the external Pion test with a local TURN
// server and the production per-call entry point. Only its peer policy differs.
func LoopbackCarrierSignaling(t *testing.T, bind string) (http.Handler, netip.AddrPort) {
	w := configuredCarrierTestWorker(t, Config{ListenAddr: bind})
	if w.cfg.Relay.DialOut {
		// The relay saw a translated port. Keep the fake NAT endpoint on this host.
		observed := udpAddrPort(listenTestUDP(t).LocalAddr())
		require.NoError(t, w.AdoptRelayAddress(observed))
		w.MarkLinkReady()
	}
	cfg, server := localCarrierServer(t, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /calls", func(rw http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, maxOfferSize))
		if err != nil {
			http.Error(rw, err.Error(), 400)
			return
		}
		id, answer, _, err := w.createCarrierSession(r.Context(), string(b), cfg, netip.Addr.IsLoopback, carrierLoopback)
		if err != nil {
			http.Error(rw, err.Error(), 500)
			return
		}
		if _, err = w.CommitCarrierAnswer(id); err != nil {
			http.Error(rw, err.Error(), 500)
			return
		}
		rw.Header().Set("Location", "/calls/"+id)
		rw.Header().Set("Content-Type", "application/sdp")
		rw.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(rw, answer)
	})
	mux.Handle("DELETE /calls/{id}", w.SignalingHandler())
	t.Cleanup(func() {
		require.Eventually(t, func() bool { return server.AllocationCount() == 0 }, time.Second, time.Millisecond)
	})
	return mux, w.MediaAddr()
}
