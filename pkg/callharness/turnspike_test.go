//go:build turnspike

package callharness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/stun/v4"
	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Tap the actual allocation's peer-facing socket, after TURN decapsulation.
type spikeTap struct {
	net.PacketConn
	observe func([]byte, net.Addr, bool)
}

func (c *spikeTap) ReadFrom(b []byte) (int, net.Addr, error) {
	n, a, e := c.PacketConn.ReadFrom(b)
	if e == nil {
		c.observe(b[:n], a, false)
	}
	return n, a, e
}
func (c *spikeTap) WriteTo(b []byte, a net.Addr) (int, error) {
	n, e := c.PacketConn.WriteTo(b, a)
	if e == nil {
		c.observe(b[:n], a, true)
	}
	return n, e
}

type spikeGenerator struct {
	turn.RelayAddressGeneratorStatic
	observe func([]byte, net.Addr, bool)
}

func (g *spikeGenerator) AllocatePacketConn(cfg turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	c, a, e := g.RelayAddressGeneratorStatic.AllocatePacketConn(cfg)
	if e != nil {
		return nil, nil, e
	}
	return &spikeTap{c, g.observe}, a, nil
}

type spikeCounts struct{ STUN, DTLS, Audio, Video, RTCP, Unknown, Plain, XOR, BadXOR int }
type spikeCapture struct {
	watch             map[[32]byte]int
	lastOutboundMedia time.Time
	public            net.Addr // expected XOR address on caller responses to a full agent
	mu                sync.Mutex
	dir               [2]spikeCounts // caller to server, server to caller
}

func (c *spikeCapture) snapshot() [2]spikeCounts { c.mu.Lock(); defer c.mu.Unlock(); return c.dir }
func (c *spikeCapture) observe(raw []byte, peer net.Addr, out bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := &c.dir[0]
	if out {
		d = &c.dir[1]
	}
	switch {
	case stun.IsMessage(raw):
		d.STUN++
		m := &stun.Message{Raw: raw}
		if m.Decode() == nil && m.Type == stun.BindingSuccess {
			var addr stun.XORMappedAddress
			expected := peer
			if !out {
				expected = c.public
			}
			if addr.GetFrom(m) == nil && expected != nil && addr.String() == expected.String() {
				d.XOR++
			} else {
				d.BadXOR++
			}
		}
	case len(raw) >= 13 && raw[0] >= 20 && raw[0] <= 25 && raw[1] == 0xfe:
		d.DTLS++
	case len(raw) >= 12 && raw[0]>>6 == 2:
		if raw[1] >= 192 && raw[1] <= 223 {
			d.RTCP++
			return
		}
		var header rtp.Header
		n, err := header.Unmarshal(raw)
		if err != nil {
			d.Unknown++
			return
		}
		if out {
			c.lastOutboundMedia = time.Now()
			if c.watch != nil {
				h := sha256.Sum256(raw)
				if _, ok := c.watch[h]; ok {
					c.watch[h]++
				}
			}
		}
		payload := raw[n:]
		switch header.PayloadType {
		case 111:
			d.Audio++
			if len(payload) >= 16 && bytes.Contains(callerAudio, payload[:16]) {
				d.Plain++
			}
		case 96:
			d.Video++
			var vp8 codecs.VP8Packet
			body, err := vp8.Unmarshal(payload)
			if err == nil && len(body) >= 16 && bytes.Contains(callerVideo, body[:16]) {
				d.Plain++
			}
		default:
			d.Unknown++
		}
	default:
		d.Unknown++
	}
}
func spikeUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	c, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, e)
	return c
}

type spikeTURN struct {
	client           *turn.Client
	server           *turn.Server
	allocation       net.PacketConn
	public           netip.AddrPort
	mapped           netip.AddrPort
	created, deleted *atomic.Int32
	release          func() error
	capture          *spikeCapture
}

func spikeAllocate(t *testing.T, credentialTTL, allocationTTL time.Duration, onControl func([]byte, net.Addr, bool)) *spikeTURN {
	t.Helper()
	sock := spikeUDP(t)
	mapped := make(chan netip.AddrPort, 1)
	listener := &spikeTap{sock, func(b []byte, peer net.Addr, out bool) {
		if onControl != nil {
			onControl(b, peer, out)
		}
		if out && stun.IsMessage(b) {
			m := &stun.Message{Raw: b}
			var addr stun.XORMappedAddress
			if m.Decode() == nil && m.Type.Method == stun.MethodAllocate && m.Type.Class == stun.ClassSuccessResponse && addr.GetFrom(m) == nil {
				select {
				case mapped <- (&net.UDPAddr{IP: addr.IP, Port: addr.Port}).AddrPort():
				default:
				}
			}
		}
	}}
	created, deleted := new(atomic.Int32), new(atomic.Int32)
	capture := new(spikeCapture)
	gen := &spikeGenerator{turn.RelayAddressGeneratorStatic{RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1"}, capture.observe}
	const secret = "throwaway-loopback-fixture"
	srv, e := turn.NewServer(turn.ServerConfig{Realm: "local", AuthHandler: turn.LongTermTURNRESTAuthHandler(secret, nil), AllocationLifetime: allocationTTL,
		EventHandler: turn.EventHandler{
			OnAllocationCreated: func(net.Addr, net.Addr, string, string, string, net.Addr, int) { created.Add(1) },
			OnAllocationDeleted: func(net.Addr, net.Addr, string, string, string) { deleted.Add(1) },
		},
		PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: listener, RelayAddressGenerator: gen, PermissionHandler: func(_ net.Addr, ip net.IP) bool { return ip.IsLoopback() }}}})
	require.NoError(t, e)
	t.Cleanup(func() { _ = srv.Close() })
	socket := spikeUDP(t)
	t.Cleanup(func() { _ = socket.Close() })
	user, pwd, e := turn.GenerateLongTermTURNRESTCredentials(secret, "worker", credentialTTL)
	require.NoError(t, e)
	c, e := turn.NewClient(&turn.ClientConfig{RequestedAddressFamily: turn.RequestedAddressFamilyIPv4, TURNServerAddr: sock.LocalAddr().String(), Conn: socket, Username: user, Password: pwd, Realm: "local"})
	require.NoError(t, e)
	t.Cleanup(c.Close)
	require.NoError(t, c.Listen())
	a, e := c.Allocate()
	require.NoError(t, e)
	t.Cleanup(func() { _ = a.Close() })
	var related netip.AddrPort
	select {
	case related = <-mapped:
		related = netip.AddrPortFrom(related.Addr().Unmap(), related.Port())
	case <-time.After(time.Second):
		t.Fatal("missing Allocate success XOR-MAPPED-ADDRESS")
	}
	capture.mu.Lock()
	capture.public = a.LocalAddr()
	capture.mu.Unlock()
	return &spikeTURN{c, srv, a, a.LocalAddr().(*net.UDPAddr).AddrPort(), related, created, deleted, nil, capture}
}

// This worker-side shim adapts the allocation to the existing private UDP leg.
// Only the local worker may send to it. The caller only sees the TURN address.
func spikeWorker(t *testing.T, s *spikeTURN, store sessionstore.Store, d1 ...bool) (*mediaworker.Worker, netip.AddrPort) {
	return spikeWorkerWith(t, s, store, len(d1) > 0 && d1[0], nil)
}

type spikeBridgeFilter func(raw []byte, peer netip.AddrPort, out bool, deliver func([]byte, netip.AddrPort))

func spikeWorkerWith(t *testing.T, s *spikeTURN, store sessionstore.Store, d1 bool, filter spikeBridgeFilter, reuse ...*net.UDPConn) (*mediaworker.Worker, netip.AddrPort) {
	t.Helper()
	var leg *net.UDPConn
	if len(reuse) > 0 {
		leg = reuse[0]
	} else {
		leg = spikeUDP(t)
	}
	legAddr := leg.LocalAddr().(*net.UDPAddr).AddrPort()
	cfg := mediaworker.Config{Relay: &mediaworker.RelayConfig{Addr: legAddr, PublicAddr: s.public, Owners: store}}
	if d1 {
		cfg = mediaworker.SpikeD1Config(cfg, s.mapped)
	}
	w, e := mediaworker.New(cfg)
	require.NoError(t, e)
	t.Cleanup(func() { _ = w.Close() })
	worker := w.LocalAddr()
	var wg sync.WaitGroup
	wg.Go(func() {
		b := make([]byte, 65536)
		for {
			n, peer, e := s.allocation.ReadFrom(b)
			if e != nil {
				return
			}
			deliver := func(raw []byte, dst netip.AddrPort) {
				wire := append(relay.AppendHeader(nil, dst), raw...)
				_, _ = leg.WriteToUDPAddrPort(wire, worker)
			}
			addr := peer.(*net.UDPAddr).AddrPort()
			if filter != nil {
				filter(b[:n], addr, false, deliver)
			} else {
				deliver(b[:n], addr)
			}
		}
	})
	wg.Go(func() {
		b := make([]byte, 65536)
		for {
			n, src, e := leg.ReadFromUDPAddrPort(b)
			if e != nil {
				return
			}
			if src != worker {
				continue
			}
			peer, raw, e := relay.ParseHeader(b[:n])
			if e != nil {
				continue
			}
			deliver := func(data []byte, dst netip.AddrPort) {
				send := func(payload []byte) error {
					_, err := s.allocation.WriteTo(payload, net.UDPAddrFromAddrPort(dst))
					return err
				}
				if d1 && !(len(data) >= 20 && data[0] <= 1 && stun.IsMessage(data)) {
					_ = w.SpikeBridgeSend(dst, data, send)
				} else {
					_ = send(data)
				}
			}
			if filter != nil {
				filter(raw, peer, true, deliver)
			} else {
				deliver(raw, peer)
			}
		}
	})
	s.release = sync.OnceValue(func() error {
		err := errors.Join(leg.Close(), s.allocation.Close())
		wg.Wait()
		return err
	})
	t.Cleanup(func() { _ = s.release() })
	return w, legAddr
}
func spikeSignaling(s *spikeTURN, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/calls" {
			raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
			if e == nil {
				e = mediaworker.SpikePermitOffer(s.client, string(raw), true)
			}
			if e != nil {
				http.Error(w, e.Error(), http.StatusUnprocessableEntity)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		next.ServeHTTP(w, r)
	})
}
func spikeCaller(t *testing.T, s *spikeTURN, handler http.Handler) *Harness {
	t.Helper()
	server := httptest.NewServer(spikeSignaling(s, handler))
	t.Cleanup(server.Close)
	h, e := Start(Options{External: &ExternalTopology{SignalingURL: server.URL + "/calls", RelayAddr: s.public}})
	require.NoError(t, e)
	t.Cleanup(func() { _ = h.Close() })
	return h
}
func TestTURNSpikePermissions(t *testing.T) {
	s := spikeAllocate(t, time.Hour, 10*time.Minute, nil)
	peer := spikeUDP(t)
	defer peer.Close()
	probe := []byte("S0 permission probe")
	send := func() { _, e := peer.WriteToUDPAddrPort(probe, s.public); require.NoError(t, e) }
	raw, e := os.ReadFile("testdata/chrome-offer.sdp")
	require.NoError(t, e)
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if !strings.HasPrefix(l, "a=candidate:") {
			lines = append(lines, l)
		}
	}
	none := strings.Join(lines, "\r\n")
	withCandidate := func(value string) string { return strings.Replace(none, "a=mid:0", "a=mid:0\r\na=candidate:"+value, 1) }
	host := withCandidate("1 1 udp 2130706431 127.0.0.1 12345 typ host")
	require.ErrorIs(t, mediaworker.SpikePermitOffer(s.client, none, true), mediaworker.ErrSpikeNoPeer)
	handler := spikeSignaling(s, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unusable offer reached session creation") }))
	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, httptest.NewRequest(http.MethodPost, "/calls", strings.NewReader(none)))
	require.Equal(t, http.StatusUnprocessableEntity, refused.Code)
	require.ErrorIs(t, mediaworker.SpikePermitOffer(s.client, withCandidate("1 1 udp 2130706431 caller.local 12345 typ host"), true), mediaworker.ErrSpikeNoPeer)
	require.ErrorIs(t, mediaworker.SpikePermitOffer(s.client, host, false), mediaworker.ErrSpikeNoPeer)
	send()
	buf := make([]byte, 128)
	require.NoError(t, s.allocation.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
	_, _, e = s.allocation.ReadFrom(buf)
	var timeout net.Error
	require.True(t, errors.As(e, &timeout) && timeout.Timeout())
	require.Equal(t, 1, s.capture.snapshot()[0].Unknown)
	require.NoError(t, mediaworker.SpikePermitOffer(s.client, host, true))
	send()
	require.NoError(t, s.allocation.SetReadDeadline(time.Now().Add(time.Second)))
	n, addr, e := s.allocation.ReadFrom(buf)
	require.NoError(t, e)
	require.Equal(t, peer.LocalAddr().String(), addr.String())
	require.Equal(t, probe, buf[:n])
	t.Log("empty/mDNS/strict host refused; peer probe seen at server, blocked for 300ms; loopback host permission admits same IP on different source port")
}
func TestTURNSpikeEcho(t *testing.T)      { spikeColdEcho(t, false) }
func TestTURNSpikeD1Consent(t *testing.T) { spikeColdEcho(t, true) }
func spikeColdEcho(t *testing.T, d1 bool) {
	s := spikeAllocate(t, time.Hour, 10*time.Minute, nil)
	w, _ := spikeWorker(t, s, sessionstore.NewMemory(), d1)
	h := spikeCaller(t, s, w.SignalingHandler())
	ctx, cancel := context.WithTimeout(t.Context(), 85*time.Second)
	defer cancel()
	// Standalone worker has no control-plane takeover history.
	h.external.Status = func(context.Context) (controlplane.Status, error) { return controlplane.Status{}, nil }
	call, e := h.Dial(ctx, CallOptions{Video: true, SRTPDiagnostics: true})
	require.NoError(t, e)
	require.Equal(t, s.public.String(), call.selectedRemoteAddr())
	kind := "host"
	if d1 {
		kind = "relay"
	}
	spikePair(t, call, s.public, kind)
	require.Equal(t, !d1, call.answer.ICELite)
	require.Len(t, call.answer.Candidates, 1)
	if d1 {
		require.Contains(t, call.answer.Candidates[0], "typ relay raddr "+s.mapped.Addr().Unmap().String()+" rport "+strconv.Itoa(int(s.mapped.Port())))
	} else {
		require.Len(t, call.answer.HostCandidates(), 1)
	}
	require.NoError(t, call.SendMedia(ctx, 61*time.Second))
	failures, e := w.SessionDecryptFailures(call.SessionID())
	require.NoError(t, e)
	require.Zero(t, failures)
	rep, e := call.Hangup(ctx)
	require.NoError(t, e)
	a, v := rep.Track("audio"), rep.Track("video")
	require.NotNil(t, a)
	require.NotNil(t, v)
	require.Positive(t, a.Packets)
	require.Positive(t, v.Video.KeyframesDecoded)
	require.Zero(t, a.UnmatchedPayloads)
	require.Zero(t, v.Video.UnmatchedFrames)
	require.Zero(t, rep.DecryptionFailures.Total())
	require.True(t, rep.SRTPDiagnostics.Ready)
	require.Positive(t, rep.SRTPDiagnostics.Packets)
	require.Zero(t, rep.SRTPDiagnostics.Failures.Total())
	require.GreaterOrEqual(t, rep.Consent.ObservedFor, 60*time.Second)
	require.Positive(t, rep.Consent.ResponsesAfter)
	require.Less(t, rep.Consent.LongestWithoutResponse, 30*time.Second)
	for _, track := range []*TrackReport{a, v} {
		require.GreaterOrEqual(t, track.LastArrival-track.FirstArrival, 60*time.Second)
	}
	counts := s.capture.snapshot()
	for _, d := range counts {
		require.Positive(t, d.STUN)
		require.Positive(t, d.DTLS)
		require.Positive(t, d.Audio)
		require.Positive(t, d.Video)
		require.Zero(t, d.Unknown)
		require.Zero(t, d.Plain)
	}
	require.Positive(t, counts[1].XOR)
	require.Zero(t, counts[1].BadXOR)
	if d1 {
		require.Greater(t, counts[0].XOR, 10)
		require.Zero(t, counts[0].BadXOR)
	}
	t.Logf("cold %s audio/video maximum gaps %s/%s", kind, a.MediaGap, v.MediaGap)
	t.Logf("audio=%d video=%d frames=%d decoded_keyframes=%d consent=%+v caller/worker/shadow_decrypt=0/%d/0 shadow_packets=%d peer_capture(in,out)=%+v", a.Packets, v.Packets, v.Video.Frames, v.Video.KeyframesDecoded, rep.Consent, failures, rep.SRTPDiagnostics.Packets, counts)
}

func TestTURNSpikePlaintextDetector(t *testing.T) {
	audio, e := newOpusSource(callerAudio)
	require.NoError(t, e)
	a, _, e := audio.next()
	require.NoError(t, e)
	video, e := newVP8Source(callerVideo)
	require.NoError(t, e)
	v, _, e := video.next()
	require.NoError(t, e)
	c := new(spikeCapture)
	for pt, payload := range map[uint8][]byte{111: a, 96: append([]byte{0x10}, v...)} {
		packet := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: pt}, Payload: payload}
		raw, e := packet.Marshal()
		require.NoError(t, e)
		c.observe(raw, nil, false)
	}
	require.Equal(t, 2, c.snapshot()[0].Plain)
}
