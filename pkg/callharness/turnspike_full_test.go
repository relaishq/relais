//go:build turnspike

package callharness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/sdp/v3"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Prebind the single test allocation so control can record its real slot at
// create, before the worker-generated ICE credentials are available.
type spikeReserved struct {
	turn.RelayAddressGeneratorStatic
	peer net.PacketConn
	used atomic.Bool
}

func (g *spikeReserved) AllocatePacketConn(cfg turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	if cfg.Network != "udp4" || !g.used.CompareAndSwap(false, true) {
		return nil, nil, fmt.Errorf("unexpected allocation %s", cfg.Network)
	}
	return g.peer, g.peer.LocalAddr(), nil
}
func spikeAttr(desc *sdp.SessionDescription, key string) string {
	v, _ := desc.MediaDescriptions[0].Attribute(key)
	return v
}

type fullTransport struct {
	agent           *ice.Agent
	worker          *mediaworker.Worker
	leg             *net.UDPConn
	legAddr, public netip.AddrPort
	url             *stun.URI
	wg              sync.WaitGroup
	closeAgent      func()
	checks          atomic.Int64
}

func (f *fullTransport) establish(ctx context.Context, rawOffer, rawAnswer string) (string, error) {
	var offer, answer sdp.SessionDescription
	if e := offer.UnmarshalString(rawOffer); e != nil {
		return "", e
	}
	if e := answer.UnmarshalString(rawAnswer); e != nil {
		return "", e
	}
	id, pwd := spikeAttr(&answer, "ice-ufrag"), spikeAttr(&answer, "ice-pwd")
	a, e := ice.NewAgentWithOptions(ice.WithLocalCredentials(id, pwd), ice.WithUrls([]*stun.URI{f.url}),
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}), ice.WithTURNTransportProtocols([]ice.NetworkType{ice.NetworkTypeUDP4}),
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeRelay}), ice.WithIncludeLoopback(), ice.WithIPFilter(net.IP.IsLoopback),
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled), ice.WithBindingRequestHandler(func(_ *stun.Message, _, r ice.Candidate, _ *ice.CandidatePair) bool {
			addr, e := netip.ParseAddr(r.Address())
			if e == nil && f.worker.SpikeFullICEPeer(id, f.legAddr, netip.AddrPortFrom(addr, uint16(r.Port())), false) {
				f.checks.Add(1)
			}
			return false
		}))
	if e != nil {
		return "", e
	}
	f.agent = a
	f.closeAgent = sync.OnceFunc(func() { _ = a.Close() })
	gathered := make(chan struct{})
	if e = a.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			close(gathered)
		}
	}); e != nil {
		return "", e
	}
	if e = a.GatherCandidates(); e != nil {
		return "", e
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	local, e := a.GetLocalCandidates()
	if e != nil || len(local) != 1 || local[0].Type() != ice.CandidateTypeRelay || local[0].Address() != f.public.Addr().String() || local[0].Port() != int(f.public.Port()) {
		return "", fmt.Errorf("relay gather: %v %v", local, e)
	}
	for _, attr := range offer.MediaDescriptions[0].Attributes {
		if attr.Key != "candidate" {
			continue
		}
		r, e := ice.UnmarshalCandidate(attr.Value)
		if e != nil {
			return "", e
		}
		if r.Address() != "127.0.0.1" {
			return "", fmt.Errorf("non-loopback remote candidate")
		}
		if e = a.AddRemoteCandidate(r); e != nil {
			return "", e
		}
	}
	conn, e := a.StartAccept(spikeAttr(&offer, "ice-ufrag"), spikeAttr(&offer, "ice-pwd"))
	if e != nil {
		return "", e
	}
	f.wg.Go(func() {
		if e := a.AwaitConnect(context.Background()); e != nil {
			return
		}
		peer := conn.RemoteAddr().(*net.UDPAddr).AddrPort()
		if !f.worker.SpikeFullICEPeer(id, f.legAddr, peer, true) {
			return
		}
		b := make([]byte, 65536)
		for {
			n, e := conn.Read(b)
			if e != nil {
				return
			}
			wire := append(relay.AppendHeader(nil, peer), b[:n]...)
			if _, e = f.leg.WriteToUDPAddrPort(wire, f.worker.LocalAddr()); e != nil {
				return
			}
		}
	})
	f.wg.Go(func() {
		b := make([]byte, 65536)
		for {
			n, src, e := f.leg.ReadFromUDPAddrPort(b)
			if e != nil {
				return
			}
			if src != f.worker.LocalAddr() {
				continue
			}
			_, raw, e := relay.ParseHeader(b[:n])
			if e != nil {
				continue
			}
			if _, e = conn.Write(raw); e != nil {
				return
			}
		}
	})
	var attrs []sdp.Attribute
	for _, attr := range answer.Attributes {
		if attr.Key != "ice-lite" {
			attrs = append(attrs, attr)
		}
	}
	answer.Attributes = attrs
	for i, attr := range answer.MediaDescriptions[0].Attributes {
		if attr.Key == "candidate" {
			answer.MediaDescriptions[0].Attributes[i].Value = local[0].Marshal()
		}
	}
	out, e := answer.Marshal()
	return string(out), e
}

// The full agent belongs to this worker. Control receives the native create
// reply (same lease and ID) with its final full-ICE answer on either link.
func (f *fullTransport) privateHandler() http.Handler {
	next := f.worker.PrivateHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sessions" {
			next.ServeHTTP(w, r)
			return
		}
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 100<<10))
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		for k, vs := range rec.Header() {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		if rec.Code != http.StatusOK {
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		var req mediaworker.CreateRequest
		var reply mediaworker.CreateReply
		if e = json.Unmarshal(raw, &req); e == nil {
			e = json.Unmarshal(rec.Body.Bytes(), &reply)
		}
		if e == nil {
			reply.Answer, e = f.establish(r.Context(), req.Offer, reply.Answer)
		}
		if e != nil {
			if reply.ID != "" {
				_ = f.worker.EndSession(reply.ID)
			}
			http.Error(w, e.Error(), 500)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	})
}
func spikePair(t *testing.T, c *Call, addr netip.AddrPort, kind string) {
	t.Helper()
	transport := c.pc.SCTP().Transport().ICETransport()
	p, e := transport.GetSelectedCandidatePair()
	require.NoError(t, e)
	require.NotNil(t, p)
	require.Equal(t, kind, p.Remote.Typ.String())
	require.Equal(t, addr.String(), c.selectedRemoteAddr())
	stats, ok := transport.GetSelectedCandidatePairStats()
	require.True(t, ok)
	require.True(t, stats.Nominated)
	require.Equal(t, "succeeded", string(stats.State))
}
func spikeFullWorker(t *testing.T, store sessionstore.Store, dialOut bool) (*fullTransport, *turn.Server, *spikeCapture) {
	t.Helper()
	listen := spikeUDP(t)
	peer := spikeUDP(t)
	cap := &spikeCapture{public: peer.LocalAddr()}
	gen := &spikeReserved{RelayAddressGeneratorStatic: turn.RelayAddressGeneratorStatic{RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1"}, peer: &spikeTap{peer, cap.observe}}
	const secret = "local-full-ice"
	srv, e := turn.NewServer(turn.ServerConfig{Realm: "local", AuthHandler: turn.LongTermTURNRESTAuthHandler(secret, nil), PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: listen, RelayAddressGenerator: gen, PermissionHandler: func(_ net.Addr, ip net.IP) bool { return ip.IsLoopback() }}}})
	require.NoError(t, e)
	t.Cleanup(func() { _ = srv.Close() })
	t.Cleanup(func() {
		if !gen.used.Load() {
			_ = peer.Close()
		}
	})
	u, e := stun.ParseURI("turn:" + listen.LocalAddr().String() + "?transport=udp")
	require.NoError(t, e)
	u.Username, u.Password, e = turn.GenerateLongTermTURNRESTCredentials(secret, "full", time.Hour)
	require.NoError(t, e)
	leg := spikeUDP(t)
	f := &fullTransport{leg: leg, legAddr: leg.LocalAddr().(*net.UDPAddr).AddrPort(), public: peer.LocalAddr().(*net.UDPAddr).AddrPort(), url: u}
	w, e := mediaworker.New(mediaworker.Config{Relay: &mediaworker.RelayConfig{DialOut: dialOut, Owners: store, Addr: f.legAddr, PublicAddr: f.public}})
	require.NoError(t, e)
	f.worker = w
	t.Cleanup(func() { _ = w.Close() })
	t.Cleanup(func() {
		_ = leg.Close()
		if f.closeAgent != nil {
			f.closeAgent()
		}
		f.wg.Wait()
	})
	return f, srv, cap
}
func TestTURNSpikeFullToLite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 86*time.Second)
	defer cancel()
	store := sessionstore.NewMemory()
	f, srv, cap := spikeFullWorker(t, store, false)
	w := f.worker
	// Use the original S0 control fixture only for this ICE comparison. The
	// independent command-link test exercises the native bootstrap boundary.
	lease, e := store.ClaimRelay(ctx, "turn", sessionstore.RelayProcess{Owner: "turn", PID: 1, Start: "spike", Host: "local", Namespace: "qa", Executable: "fixture"}, time.Hour)
	require.NoError(t, e)
	_, e = store.ActivateRelay(ctx, lease)
	require.NoError(t, e)
	cold := spikeColdSlot{relay.RelayStatus{Instance: "turn", Public: f.public, Private: f.legAddr, Continuity: &relay.ContinuityStatus{Epoch: lease.Epoch}}}
	p := controlplane.New(cold, store)
	workerAPI := httptest.NewServer(f.privateHandler())
	defer workerAPI.Close()
	require.NoError(t, p.Register("0", w.LocalAddr(), &controlplane.RemoteWorker{URL: workerAPI.URL, Client: workerAPI.Client()}))
	var r1 atomic.Pointer[relay.Relay]
	api := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if target := r1.Load(); target != nil {
			target.PrivateHandler().ServeHTTP(rw, r)
		} else {
			http.Error(rw, "absent", 503)
		}
	}))
	defer api.Close()
	remote := &controlplane.RemoteRelay{URL: api.URL, Client: api.Client()}
	require.NoError(t, p.ConfigureRelaySet(ctx, []controlplane.RelayBinding{{Slot: mediaworker.RelaySlot{ID: "turn"}, Relay: cold}, {Slot: mediaworker.RelaySlot{ID: "r1"}, Relay: remote}}))
	reg := controlplane.RelayWorkerRegistry{Slot: "turn"}
	require.NoError(t, reg.Sync(ctx, p, cold))
	httpServer := httptest.NewServer(p.Handler())
	defer httpServer.Close()
	h, e := Start(Options{External: &ExternalTopology{SignalingURL: httpServer.URL + "/calls", RelayAddr: f.public}})
	require.NoError(t, e)
	defer h.Close()
	call, e := h.Dial(ctx, CallOptions{Video: true, RelayChange: true, SRTPDiagnostics: true})
	require.NoError(t, e)
	initialLease, _, e := store.RelayOwner(ctx, call.SessionID())
	require.NoError(t, e)
	require.False(t, call.answer.ICELite)
	require.Len(t, call.answer.Candidates, 1)
	require.Contains(t, call.answer.Candidates[0], " typ relay")
	spikePair(t, call, f.public, "relay")
	fullStats, ok := f.agent.GetSelectedCandidatePairStats()
	require.True(t, ok)
	require.True(t, fullStats.Nominated)
	pc := call.pc
	media, stop := context.WithCancel(ctx)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(media, 80*time.Second) }()
	defer func() { stop(); <-sent }()
	time.Sleep(61 * time.Second)
	coldReport := call.rec.report()
	// The stock report closes its consent window only at hangup. Take a
	// read-only cut of the same matched transaction history before restart.
	call.rec.mu.Lock()
	since := call.rec.connectedAt
	end := time.Since(call.rec.start)
	last := since
	var gap time.Duration
	var successes uint64
	for _, sample := range call.rec.consent {
		if sample.at > since && sample.responses > successes {
			gap = max(gap, sample.at-last)
			last = sample.at
		}
		successes = sample.responses
	}
	call.rec.mu.Unlock()
	coldReport.Consent.ObservedFor = end - since
	coldReport.Consent.LongestWithoutResponse = max(gap, end-last)
	require.Greater(t, coldReport.Consent.ResponsesReceived, uint64(20))
	require.Positive(t, f.checks.Load())
	require.GreaterOrEqual(t, coldReport.Consent.ObservedFor, 60*time.Second)
	require.Less(t, coldReport.Consent.LongestWithoutResponse, 30*time.Second)
	for _, tr := range coldReport.Tracks {
		require.GreaterOrEqual(t, tr.LastArrival-tr.FirstArrival, 60*time.Second)
	}
	counts := cap.snapshot()
	for _, d := range counts {
		require.Positive(t, d.XOR)
		require.Zero(t, d.BadXOR)
		require.Zero(t, d.Plain)
		require.Zero(t, d.Unknown)
	}
	require.True(t, coldReport.SRTPDiagnostics.Ready)
	require.Positive(t, coldReport.Track("video").Video.KeyframesDecoded)
	t.Logf("cold=%s nominated=%t checks-to-worker=%d requests/responses=%d/%d longest=%s observed=%s audio=%d video=%d keyframes=%d gaps=%s/%s wire=%+v", call.selectedRemoteAddr(), fullStats.Nominated, f.checks.Load(), coldReport.Consent.RequestsSent, coldReport.Consent.ResponsesReceived, coldReport.Consent.LongestWithoutResponse, coldReport.Consent.ObservedFor, coldReport.Track("audio").Packets, coldReport.Track("video").Packets, coldReport.Track("video").Video.KeyframesDecoded, coldReport.Track("audio").MediaGap, coldReport.Track("video").MediaGap, counts)
	r := newHarnessRelay(t, store, "r1")
	r1.Store(r)
	l, e := store.GetRelay(ctx, "r1")
	require.NoError(t, e)
	enroll := &spikeR1Registry{RemoteRelay: remote, public: r.PublicAddr(), donor: w, r: r, epoch: l.Epoch}
	reg = controlplane.RelayWorkerRegistry{Slot: "r1"}
	require.NoError(t, reg.Sync(ctx, p, enroll))
	start := time.Since(call.rec.start)
	require.NoError(t, p.ChangeRelay(ctx, call.SessionID(), "r1"))
	elapsed := time.Since(call.rec.start) - start
	spikePair(t, call, r.PublicAddr(), "host")
	var old, next sdp.SessionDescription
	require.NoError(t, old.UnmarshalString(call.answer.SDP))
	require.NoError(t, next.UnmarshalString(call.pc.RemoteDescription().SDP))
	_, lite := next.Attribute("ice-lite")
	require.True(t, lite)
	require.NotEmpty(t, spikeAttr(&old, "fingerprint"))
	require.Equal(t, spikeAttr(&old, "fingerprint"), spikeAttr(&next, "fingerprint"))
	require.NotEqual(t, spikeAttr(&old, "ice-ufrag"), spikeAttr(&next, "ice-ufrag"))
	require.NotEqual(t, spikeAttr(&old, "ice-pwd"), spikeAttr(&next, "ice-pwd"))
	owner, at, e := store.RelayOwner(ctx, call.SessionID())
	require.NoError(t, e)
	require.Equal(t, initialLease.Epoch, owner.Epoch)
	require.Equal(t, initialLease.Worker, owner.Worker)
	require.Equal(t, "r1", at.Slot)
	require.EqualValues(t, 1, at.Generation)
	// After confirmation, test the rollback dependency in isolation. Pion
	// Restart removes the cold allocation even while the agent is still open.
	require.Equal(t, 1, srv.AllocationCount())
	require.NoError(t, f.agent.Restart("", ""))
	candidates, e := f.agent.GetLocalCandidates()
	require.NoError(t, e)
	require.Empty(t, candidates)
	require.Eventually(t, func() bool { return srv.AllocationCount() == 0 }, time.Second, 10*time.Millisecond)
	t.Log("cold agent Restart after R1 confirmation: 1 -> 0 allocations, 0 local candidates before agent close")
	f.closeAgent()
	spikeTrackProgress(t, call)
	spikeGaps(t, call, "full to lite", start)
	t.Logf("C confirm=%s same worker epoch=%d generation=%d", elapsed, owner.Epoch, at.Generation)
	require.Same(t, pc, call.pc)
	var states []string
	for _, s := range call.RelayDTLSStates() {
		states = append(states, s.State)
	}
	require.Equal(t, 1, strings.Count(strings.Join(states, " "), "connected"))
	decrypt, e := w.SessionDecryptFailures(call.SessionID())
	require.NoError(t, e)
	require.Zero(t, decrypt)
	stop()
	rep, e := call.Hangup(ctx)
	require.NoError(t, e)
	require.Zero(t, rep.DecryptionFailures.Total())
	require.Zero(t, rep.SRTPDiagnostics.Failures.Total())
	require.Zero(t, rep.Track("audio").UnmatchedPayloads)
	require.Zero(t, rep.Track("video").Video.UnmatchedFrames)
}
