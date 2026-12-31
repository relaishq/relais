//go:build turnspike

package nettopology

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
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

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/internal/privateapi"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Mirror the cold signaling handoff in the Chrome lane. Commit before the
// caller can receive the answer and start its checks.
func (f *carrierFixture) loopbackSignaling() http.Handler {
	handler := f.handler()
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
	for _, scenario := range []string{"healthy", "drop-checks", "drop-return", "delayed-answer", "late-nomination"} {
		t.Run(scenario, func(t *testing.T) { loopbackChange(t, scenario, mediaworker.Config{}) })
	}
}

// countingAgent is a version 1 agent. It echoes each packet and saves how many
// it got, and which instance the call started with.
type countingAgent struct{ packets, first uint64 }

func (a *countingAgent) Process(_ context.Context, in legacy.Input) (legacy.Output, error) {
	a.packets++
	return legacy.Output{Audio: in.Payload, Changed: true}, nil
}
func (a *countingAgent) Save(context.Context) (legacy.State, error) {
	return legacy.State{Version: 1, Bytes: binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, a.packets), a.first)}, nil
}
func (a *countingAgent) Restore(_ context.Context, state legacy.State) error {
	a.packets, a.first = binary.BigEndian.Uint64(state.Bytes), binary.BigEndian.Uint64(state.Bytes[8:])
	return nil
}
func (*countingAgent) Resume(context.Context, legacy.ResumeNotice) error { return nil }

// A custom version 1 agent starts on the carrier too, and its state goes with the
// call to the media host.
func TestTurnSpikeLegacyAgent(t *testing.T) {
	for name, split := range map[string]bool{"whole": false, "split": true} {
		t.Run(name, func(t *testing.T) {
			var instances atomic.Uint64
			loopbackChange(t, "healthy", mediaworker.Config{SplitCheckpoints: split,
				Agent: mediaworker.AgentConfig{Factory: func(string) legacy.Agent { return &countingAgent{first: instances.Add(1)} }}})
		})
	}
}

type dropR1Return struct {
	net.PacketConn
	late     *lateRelay
	dropped  atomic.Uint64
	restored atomic.Bool
}

func (c *dropR1Return) ReadFrom(buf []byte) (int, net.Addr, error) {
	for {
		n, from, err := c.PacketConn.ReadFrom(buf)
		target := c.late.target.Load()
		if err != nil || c.restored.Load() || n == 0 || buf[0]>>6 != 2 || target == nil || udpTuple(from) != target.PublicAddr() {
			return n, from, err
		}
		c.dropped.Add(1)
	}
}

func iceAttribute(raw, key string) string {
	for line := range strings.SplitSeq(raw, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "a="+key+":"); ok {
			return value
		}
	}
	return ""
}

func loopbackChange(t *testing.T, scenario string, cfg mediaworker.Config) {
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
	f := startCarrierWorker(t, &carrierStore{Memory: sessionstore.NewMemory()}, cfg, "", loop, loop, loop, udpTuple(caller.LocalAddr()), netip.Addr.IsLoopback, late.binding())
	require.NoError(t, f.plane.SpikeTurnBounds(3*time.Second, 5*time.Second, f.worker.SpikePendingCheck))
	handler := f.loopbackSignaling()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scenario == "late-nomination" && strings.HasSuffix(r.URL.Path, "/ice-restart") && r.URL.Query().Get("generation") == "1" {
			raw, e := io.ReadAll(r.Body)
			if e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			answer := httptest.NewRecorder()
			handler.ServeHTTP(answer, r)
			if answer.Code == 200 {
				// Exercise a real non-nominating check with this generation's
				// credentials and caller socket before Pion nominates R1.
				sdp := answer.Body.String()
				check := stun.MustBuild(stun.TransactionID, stun.BindingRequest,
					stun.NewUsername(iceAttribute(sdp, "ice-ufrag")+":"+iceAttribute(string(raw), "ice-ufrag")),
					ice.PriorityAttr(100), ice.AttrControl{Role: ice.Controlling, Tiebreaker: 1234},
					stun.NewShortTermIntegrity(iceAttribute(sdp, "ice-pwd")), stun.Fingerprint)
				_, e = caller.WriteTo(check.Raw, net.UDPAddrFromAddrPort(late.target.Load().PublicAddr()))
				if e != nil {
					http.Error(w, e.Error(), 500)
					return
				}
				time.Sleep(3250 * time.Millisecond)
			}
			for k, v := range answer.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(answer.Code)
			_, _ = w.Write(answer.Body.Bytes())
			return
		}
		if scenario == "delayed-answer" {
			if strings.HasSuffix(r.URL.Path, "/media-progress") {
				raw, e := io.ReadAll(r.Body)
				if e != nil {
					http.Error(w, e.Error(), 400)
					return
				}
				var report struct {
					Generation uint64 `json:"generation"`
				}
				if json.Unmarshal(raw, &report) == nil && report.Generation == 1 {
					http.Error(w, "missing A", 503)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(raw))
			}
			if strings.HasSuffix(r.URL.Path, "/ice-restart") && r.URL.Query().Get("generation") == "1" {
				answer := httptest.NewRecorder()
				handler.ServeHTTP(answer, r)
				time.Sleep(2200 * time.Millisecond)
				for k, v := range answer.Header() {
					w.Header()[k] = v
				}
				w.WriteHeader(answer.Code)
				_, _ = w.Write(answer.Body.Bytes())
				return
			}
		}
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
	baseline := call.RelaySnapshot()
	require.NoError(t, late.start(ctx, f, loop.String(), public))
	_, err = f.change(ctx, call.SessionID(), scenario, t.Logf)
	require.NoError(t, err)
	after := call.RelaySnapshot()
	for _, kind := range []string{"audio", "video"} {
		before, track := baseline.Track(kind), after.Track(kind)
		require.Greater(t, len(before.Arrivals), 2)
		var gaps []time.Duration
		for i := 1; i < len(before.Arrivals); i++ {
			gaps = append(gaps, before.Arrivals[i]-before.Arrivals[i-1])
		}
		slices.Sort(gaps)
		p95 := gaps[(len(gaps)*95+99)/100-1]
		var gap time.Duration
		for i := 1; i < len(track.Arrivals); i++ {
			if track.Arrivals[i] > before.LastArrival {
				gap = max(gap, track.Arrivals[i]-track.Arrivals[i-1])
			}
		}
		require.Positive(t, gap)
		t.Logf("gap track=%s baseline_p95_ms=%.3f change_max_ms=%.3f", kind, float64(p95)/1e6, float64(gap)/1e6)
	}
	if cut != nil {
		require.Positive(t, cut.dropped.Load())
	}
	if scenario == "drop-return" {
		cut.restored.Store(true)
		_, err = f.retryCarrier(ctx, call.SessionID())
		require.NoError(t, err)
	}
	if scenario == "healthy" {
		r := late.target.Load()
		cfg.Name, cfg.Relay = "media-host", &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: f.store}
		host, err := mediaworker.New(cfg)
		require.NoError(t, err)
		defer host.Close()
		var started legacy.State
		if cfg.Agent.Factory != nil {
			started, _, err = f.worker.SessionAgent(call.SessionID())
			require.NoError(t, err)
		}
		var refused atomic.Bool
		handler := host.PrivateHandler()
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/resume" && refused.CompareAndSwap(false, true) {
				privateapi.Error(w, agent.ErrIncompatibleAgent, map[string]error{"agent_incompatible": agent.ErrIncompatibleAgent})
				return
			}
			handler.ServeHTTP(w, r)
		}))
		defer api.Close()
		require.NoError(t, f.plane.Register("media-host", host.LocalAddr(), &controlplane.RemoteWorker{URL: api.URL, Client: api.Client()}))
		registry := controlplane.RelayWorkerRegistry{Slot: "r1"}
		require.NoError(t, registry.Sync(ctx, f.plane, late.api))
		late.failHold.Store(true)
		require.Error(t, f.plane.SpikeMoveReleasedCarrier(ctx, call.SessionID()))
		holds := late.holds.Load()
		require.Positive(t, holds)
		late.failHold.Store(false)
		require.NoError(t, f.plane.SpikeMoveReleasedCarrier(ctx, call.SessionID()))
		require.Equal(t, holds, late.holds.Load(), "a discovery tick during backoff must not hold the relay")
		require.Eventually(t, func() bool {
			_ = f.plane.SpikeMoveReleasedCarrier(ctx, call.SessionID()) // the host refuses this one
			return late.holds.Load() > holds
		}, 3*time.Second, 25*time.Millisecond)
		// The refused move gives the call back at a higher epoch, and is tried again.
		require.Eventually(t, func() bool {
			_ = f.plane.SpikeMoveReleasedCarrier(ctx, call.SessionID())
			lease, err := f.store.Get(ctx, call.SessionID())
			require.NoError(t, err)
			return lease.Worker == host.OwnerID()
		}, 8*time.Second, 25*time.Millisecond, "the refused call stayed on the function")
		require.True(t, refused.Load())
		moved := call.RelaySnapshot()
		require.Eventually(t, func() bool {
			now := call.RelaySnapshot()
			return now.Track("audio").Packets > moved.Track("audio").Packets && now.Track("video").Packets > moved.Track("video").Packets
		}, 2*time.Second, 20*time.Millisecond)
		if cfg.Agent.Factory != nil {
			state, progress, err := host.SessionAgent(call.SessionID())
			require.NoError(t, err)
			require.Greater(t, progress.Consumed, uint64(baseline.Track("audio").Packets))
			require.Equal(t, progress.Consumed, binary.BigEndian.Uint64(state.Bytes), "the agent lost packets that the call counted")
			require.Equal(t, started.Bytes[8:], state.Bytes[8:], "the host's agent does not have the function's state")
		}
	}
	if scenario == "drop-checks" || scenario == "delayed-answer" {
		// These calls finish on TURN. Mirror Chrome closing its PeerConnection
		// after rollback, so the worker receives the caller's DTLS close_notify.
		stop()
		<-done
		require.NoError(t, h.Close())
	}
	f.requireRelease(t, call.SessionID())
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
