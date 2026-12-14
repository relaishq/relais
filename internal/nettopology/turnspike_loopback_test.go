//go:build turnspike

package nettopology

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

// Mirror the cold signaling handoff in the Chrome lane. Commit before the
// caller can receive the answer and start its checks.
func (f *carrierFixture) loopbackSignaling() http.Handler {
	handler := f.plane.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/calls" {
			handler.ServeHTTP(w, r)
			return
		}
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, r)
		if answer.Code == http.StatusCreated {
			id := strings.TrimPrefix(answer.Header().Get("Location"), "/calls/")
			if _, err := f.worker.CommitCarrierAnswer(id); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		for k, values := range answer.Header() {
			w.Header()[k] = values
		}
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
	})
}

// The caller really sends from a different port than it advertises. This
// exercises TURN permissions, peer-reflexive nomination, and the same wire
// observers on a Mac. Only the namespace lane changes ports in the kernel.
func TestTurnSpikeLoopbackCarrier(t *testing.T) {
	loop := netip.MustParseAddrPort("127.0.0.1:0")
	caller, err := carrierUDP("", loop)
	require.NoError(t, err)
	defer caller.Close()
	stale, err := carrierUDP("", loop)
	require.NoError(t, err)
	defer stale.Close()
	peer := udpTuple(caller.LocalAddr())
	f := startCarrier(t, "", loop, loop, loop, peer, netip.Addr.IsLoopback)
	handler := f.loopbackSignaling()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/calls" {
			b, e := io.ReadAll(r.Body)
			if e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			lines := strings.Split(string(b), "\r\n")
			for i, line := range lines {
				if strings.HasPrefix(line, "a=candidate:") {
					parts := strings.Fields(line)
					parts[5] = strings.Split(stale.LocalAddr().String(), ":")[1]
					lines[i] = strings.Join(parts, " ")
				}
			}
			sdp := strings.Join(lines, "\r\n")
			_, e = mediaworker.SpikeOfferPeers(sdp, netip.Addr.IsLoopback)
			if e != nil {
				http.Error(w, e.Error(), 422)
				return
			}
			r.Body = io.NopCloser(bytes.NewBufferString(sdp))
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: server.URL + "/calls", RelayAddr: f.public, CallerSocket: func() (net.PacketConn, error) { return caller, nil }}})
	require.NoError(t, err)
	defer h.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{Worker: -1, Video: true, RelayChange: true, MediaProgress: true})
	require.NoError(t, err)
	require.NoError(t, call.SendMedia(ctx, 2*time.Second))
	selected, clock := f.worker.SpikeConsent(call.SessionID())
	require.Equal(t, peer, selected)
	require.False(t, clock.IsZero())
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.Positive(t, report.Track("audio").Packets)
	require.Positive(t, report.Track("video").Video.KeyframesDecoded)
	f.wire.mu.Lock()
	defer f.wire.mu.Unlock()
	t.Logf("TURN peer=%s trace=%+v", peer, f.wire.trace)
	f.wire.trace.requireTransition(t)
	require.Positive(t, f.wire.peerChecks)
	f.cut.mu.Lock()
	defer f.cut.mu.Unlock()
	require.Equal(t, peer, f.cut.bridgePeer)
	t.Logf("worker peer=%s offered=%s", peer, stale.LocalAddr())
}

func TestTurnSpikeNominationExpiry(t *testing.T) {
	loop := netip.MustParseAddrPort("127.0.0.1:0")
	f := startCarrier(t, "", loop, loop, loop, netip.AddrPort{}, netip.Addr.IsLoopback)
	raw, err := os.ReadFile("../../pkg/callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	offer := strings.Replace(strings.ReplaceAll(string(raw), "\r\n", "\n"), "a=mid:0", "a=mid:0\na=candidate:1 1 udp 100 127.0.0.1 30117 typ host", 1)
	id, _, err := f.worker.CreateSession(t.Context(), offer)
	require.NoError(t, err)
	result, err := f.worker.CommitCarrierAnswer(id)
	require.NoError(t, err)
	var abandon *mediaworker.CarrierAbandon
	require.ErrorAs(t, result.Wait(t.Context()), &abandon)
	require.Equal(t, id, abandon.CallID)
	require.Eventually(t, func() bool { return f.server.AllocationCount() == 0 && f.worker.SessionCount() == 0 }, time.Second, time.Millisecond)
}

func TestTurnSpikeLateRelay(t *testing.T) {
	for _, scenario := range []string{"healthy", "drop-checks", "drop-return"} {
		t.Run(scenario, func(t *testing.T) { loopbackChange(t, scenario) })
	}
}

type dropR1Return struct {
	net.PacketConn
	late    *lateRelay
	dropped atomic.Uint64
}

func (c *dropR1Return) ReadFrom(buf []byte) (int, net.Addr, error) {
	for {
		n, from, err := c.PacketConn.ReadFrom(buf)
		target := c.late.target.Load()
		if err != nil || n == 0 || buf[0]>>6 != 2 || target == nil || udpTuple(from) != target.PublicAddr() {
			return n, from, err
		}
		c.dropped.Add(1)
	}
}

func loopbackChange(t *testing.T, scenario string) {
	loop := netip.MustParseAddrPort("127.0.0.1:0")
	caller, err := carrierUDP("", loop)
	require.NoError(t, err)
	defer caller.Close()
	late := newLateRelay(t)
	var cut *dropR1Return
	if scenario == "drop-return" {
		cut = &dropR1Return{PacketConn: caller, late: late}
		caller = cut
	}
	f := startCarrier(t, "", loop, loop, loop, udpTuple(caller.LocalAddr()), netip.Addr.IsLoopback, late.binding())
	require.NoError(t, f.plane.SpikeTurnBounds(3*time.Second, 5*time.Second, f.worker.SpikePendingCheck))
	handler := f.loopbackSignaling()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/ice-restart") && r.URL.Query().Get("generation") == "2" {
			// Chrome can post a restart without a candidate on the bundled
			// transport. Rollback must rediscover the caller on the retained allocation.
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lines := strings.Split(string(raw), "\r\n")
			lines = slices.DeleteFunc(lines, func(line string) bool { return strings.HasPrefix(line, "a=candidate:") })
			r.Body = io.NopCloser(strings.NewReader(strings.Join(lines, "\r\n")))
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: server.URL + "/calls", RelayAddr: f.public, CallerSocket: func() (net.PacketConn, error) { return caller, nil }}})
	require.NoError(t, err)
	defer h.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{Worker: -1, Video: true, RelayChange: true, MediaProgress: true})
	require.NoError(t, err)
	require.NoError(t, call.SendMedia(ctx, time.Second))
	media, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = call.SendMedia(media, 25*time.Second) }()
	defer func() { stop(); <-done }()
	var public netip.AddrPort
	if scenario == "drop-checks" {
		sink, err := carrierUDP("", loop)
		require.NoError(t, err)
		defer sink.Close()
		public = udpTuple(sink.LocalAddr())
	}
	require.NoError(t, late.start(ctx, f, loop.String(), public))
	_, err = f.change(ctx, call.SessionID(), scenario, t.Logf)
	require.NoError(t, err)
	if cut != nil {
		require.Positive(t, cut.dropped.Load())
	}
	f.requireRelease(t)
}

func homeIP(ip netip.Addr) bool { return ip == netip.MustParseAddr("192.0.2.2") }

func TestTurnSpikeOfferEligibility(t *testing.T) {
	raw, err := os.ReadFile("../../pkg/callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if !strings.HasPrefix(line, "a=candidate:") {
			lines = append(lines, line)
		}
	}
	for _, c := range []struct {
		candidate       string
		public, fixture bool
	}{
		{"1 1 udp 100 host.local 31000 typ host", false, false},
		{"1 1 tcp 100 192.0.2.2 31000 typ host tcptype active", false, false},
		{"1 1 udp 100 10.89.1.2 31000 typ host", false, false},
		{"1 1 udp 100 8.8.8.8 31000 typ srflx", true, false},
		{"1 1 udp 100 192.0.2.2 31000 typ srflx", false, true},
		{"1 1 udp 100 198.51.100.2 31000 typ srflx", false, false},
	} {
		offer := strings.Replace(strings.Join(lines, "\r\n"), "a=mid:0", "a=mid:0\r\na=candidate:"+c.candidate, 1)
		for _, policy := range []struct {
			allow func(netip.Addr) bool
			want  bool
		}{{mediaworker.SpikePublicIPv4, c.public}, {homeIP, c.fixture}} {
			_, e := mediaworker.SpikeOfferPeers(offer, policy.allow)
			require.Equal(t, policy.want, e == nil, c.candidate)
			if !policy.want {
				require.ErrorIs(t, e, mediaworker.ErrSpikeNoPeer)
			}
		}
	}
}

// Suppress only successes to worker transactions. Keep sending media and
// answering caller checks until the peer-side TURN tap observes the cutoff.
func TestTurnSpikeDirectionalConsentStopsMediaAtTURN(t *testing.T) {
	if testing.Short() {
		t.Skip("real 30-second consent deadline")
	}
	loop := netip.MustParseAddrPort("127.0.0.1:0")
	caller, err := carrierUDP("", loop)
	require.NoError(t, err)
	defer caller.Close()
	peer := udpTuple(caller.LocalAddr())
	f := startCarrier(t, "", loop, loop, loop, peer, netip.Addr.IsLoopback)
	server := httptest.NewServer(f.loopbackSignaling())
	defer server.Close()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: server.URL + "/calls", RelayAddr: f.public, CallerSocket: func() (net.PacketConn, error) { return caller, nil },
	}})
	require.NoError(t, err)
	defer h.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{Worker: -1, Video: true, RelayChange: true, MediaProgress: true})
	require.NoError(t, err)
	require.NoError(t, call.SendMedia(ctx, time.Second))
	f.cut.mu.Lock()
	f.cut.active = true
	f.cut.mu.Unlock()
	selected, lastOK := f.worker.SpikeConsent(call.SessionID())
	require.Equal(t, peer, selected)
	require.False(t, lastOK.IsZero())
	_ = call.SendMedia(ctx, 32*time.Second)
	require.Eventually(t, func() bool { return f.worker.SessionCount() == 0 && f.server.AllocationCount() == 0 }, 3*time.Second, 10*time.Millisecond)
	f.cut.mu.Lock()
	drops, answers := f.cut.dropped, f.cut.answered
	f.cut.mu.Unlock()
	require.Positive(t, drops)
	require.Positive(t, answers)
	f.wire.mu.Lock()
	lastMedia := f.wire.lastMedia
	f.wire.mu.Unlock()
	require.Greater(t, lastMedia.Sub(lastOK), 27*time.Second)
	require.LessOrEqual(t, lastMedia.Sub(lastOK), 31*time.Second)
	t.Logf("last media at TURN %v after outbound consent, %d successes dropped, %d caller checks answered", lastMedia.Sub(lastOK), drops, answers)
}
