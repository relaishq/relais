//go:build turnspike

package callharness

import (
	"context"
	"crypto/sha256"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type spikeHeld struct {
	peer    netip.AddrPort
	b       []byte
	deliver func([]byte, netip.AddrPort)
}

func spikeWatch(s *spikeTURN, queued []spikeHeld) {
	s.capture.mu.Lock()
	defer s.capture.mu.Unlock()
	s.capture.watch = map[[32]byte]int{}
	for _, q := range queued {
		s.capture.watch[sha256.Sum256(q.b[17:])] = 0
	}
}
func spikeMatches(s *spikeTURN) int {
	s.capture.mu.Lock()
	defer s.capture.mu.Unlock()
	var n int
	for _, v := range s.capture.watch {
		n += v
	}
	return n
}
func TestTURNSpikeS0dBridgeFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 27*time.Second)
	defer cancel()
	var active, block, drain atomic.Bool
	var backlog atomic.Int32
	blocked, unblock := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(unblock) })
	var firstBlocked sync.Once
	var mu sync.Mutex
	var held []spikeHeld
	filter := func(b []byte, p netip.AddrPort, out bool, deliver func([]byte, netip.AddrPort)) {
		rtp := out && len(b) > 29 && b[0] == 0xf1 && b[17]>>6 == 2 && !(b[18] >= 192 && b[18] <= 223)
		if rtp && block.Load() {
			firstBlocked.Do(func() { close(blocked) })
			<-unblock
		}
		if rtp && drain.Load() {
			backlog.Add(1)
			deliver(b, p)
			return
		}
		if active.Load() && rtp {
			mu.Lock()
			if len(held) < 12 {
				held = append(held, spikeHeld{p, append([]byte(nil), b...), deliver})
			}
			mu.Unlock()
			return
		}
		deliver(b, p)
	}
	store, s, w, p, target, r1api, slot := spikeChangeFixture(t, ctx, true, filter)
	defer resume()
	h := spikeCaller(t, s, p.Handler())
	call, e := h.Dial(ctx, CallOptions{Video: true, RelayChange: true, MediaProgress: true})
	require.NoError(t, e)
	media, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- call.SendMedia(media, 25*time.Second) }()
	defer func() { stop(); <-done }()
	require.Eventually(t, func() bool { r := call.rec.report(); return r.Track("audio") != nil && r.Track("video") != nil }, time.Second, 10*time.Millisecond)
	id := call.SessionID()
	key, e := w.SpikeCarrierID(id)
	require.NoError(t, e)
	r1 := newHarnessRelay(t, store, "r1")
	target.Store(r1)
	l, e := store.GetRelay(ctx, "r1")
	require.NoError(t, e)
	reg := controlplane.RelayWorkerRegistry{Slot: "r1"}
	require.NoError(t, reg.Sync(ctx, p, &spikeR1Registry{RemoteRelay: r1api, public: r1.PublicAddr(), donor: w, r: r1, epoch: l.Epoch}))
	active.Store(true)
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(held) == 12 }, time.Second, 5*time.Millisecond)
	mu.Lock()
	queued := append([]spikeHeld(nil), held...)
	mu.Unlock()
	positive := queued[0]
	spikeWatch(s, queued)
	other := netip.AddrPortFrom(positive.peer.Addr(), positive.peer.Port()^1)
	positive.deliver(positive.b, other)
	require.Never(t, func() bool { return spikeMatches(s) > 0 }, 60*time.Millisecond, 5*time.Millisecond)
	positive.deliver(positive.b, positive.peer)
	require.Eventually(t, func() bool { return spikeMatches(s) == 1 }, time.Second, 5*time.Millisecond)
	queued = queued[1:]
	spikeWatch(s, queued)
	block.Store(true)
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("bridge reader did not pause")
	}
	time.Sleep(150 * time.Millisecond)
	before := s.capture.snapshot()[1]
	require.NoError(t, p.ChangeRelay(ctx, id, "r1"))
	drain.Store(true)
	block.Store(false)
	resume()
	require.Eventually(t, func() bool { return backlog.Load() >= 4 }, time.Second, 5*time.Millisecond)
	for _, q := range queued {
		q.deliver(q.b, q.peer)
		require.NoError(t, w.SpikeReplayBridgeWire(q.peer, q.b))
	}
	active.Store(false)
	time.Sleep(100 * time.Millisecond)
	after := s.capture.snapshot()[1]
	drain.Store(false)
	drained := backlog.Load()
	require.Equal(t, before.Audio+before.Video, after.Audio+after.Video)
	require.Zero(t, spikeMatches(s))
	// Reactivate the original allocation with fresh credentials. Readdress
	// old bytes to the current caller tuple as well as the old tuple.
	granted, proof, e := store.RelayConfirmation(ctx, id)
	require.NoError(t, e)
	require.True(t, proof.Confirmed(granted))
	require.EqualValues(t, 1, granted.Generation)
	delayedRelease := func() error { return w.SpikeReleaseCarrier(ctx, key, granted.Generation, s.release) }
	require.NoError(t, p.ChangeRelay(ctx, id, slot))
	require.ErrorIs(t, delayedRelease(), sessionstore.ErrRelayConflict)
	require.Equal(t, 1, s.server.AllocationCount())
	spikePair(t, call, s.public, "relay")
	icePair, e := call.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	require.NoError(t, e)
	current := netip.AddrPortFrom(netip.MustParseAddr(icePair.Local.Address), icePair.Local.Port)
	for _, q := range queued {
		q.deliver(q.b, q.peer)
		require.NoError(t, w.SpikeReplayBridgeWire(current, q.b))
	}
	spikeTrackProgress(t, call)
	require.Zero(t, spikeMatches(s))
	require.NoError(t, p.ChangeRelay(ctx, id, "r1"))
	require.NoError(t, w.ConfigureRelays(ctx, mediaworker.RelaySetRequest{Cutoffs: map[string]uint64{slot: key.SlotEpoch}}))
	for _, q := range queued {
		q.deliver(q.b, q.peer)
		require.Error(t, w.SpikeReplayBridgeWire(q.peer, q.b))
	}
	require.Zero(t, spikeMatches(s))
	require.NoError(t, s.release())
	// Rebind the exact leg address for a different worker and allocation.
	sock, e := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(key.Slot.Leg))
	require.NoError(t, e)
	s2 := spikeAllocate(t, time.Hour, 10*time.Minute, nil)
	count := atomic.Int32{}
	w2, leg := spikeWorkerWith(t, s2, sessionstore.NewMemory(), true, func(b []byte, p netip.AddrPort, out bool, send func([]byte, netip.AddrPort)) {
		if out && len(b) > 17 && b[0] == 0xf1 && string(b[1:17]) == string(queued[0].b[1:17]) {
			count.Add(1)
		}
		send(b, p)
	}, sock)
	require.Equal(t, key.Slot.Leg, leg)
	spikeWatch(s2, queued)
	replacement := spikeCaller(t, s2, w2.SignalingHandler())
	replacement.external.Status = func(context.Context) (controlplane.Status, error) { return controlplane.Status{}, nil }
	call2, e := replacement.Dial(ctx, CallOptions{Video: true})
	require.NoError(t, e)
	media2, stop2 := context.WithCancel(ctx)
	done2 := make(chan error, 1)
	go func() { done2 <- call2.SendMedia(media2, 5*time.Second) }()
	defer func() { stop2(); <-done2 }()
	require.Eventually(t, func() bool {
		r := call2.rec.report()
		return r.Track("audio") != nil && r.Track("video") != nil
	}, 2*time.Second, 10*time.Millisecond)
	pair2, e := call2.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	require.NoError(t, e)
	require.NotNil(t, pair2)
	peer2 := netip.AddrPortFrom(netip.MustParseAddr(pair2.Local.Address), pair2.Local.Port)
	// Give even the obsolete peer a valid TURN permission.
	require.NoError(t, s2.client.CreatePermission(net.UDPAddrFromAddrPort(positive.peer)))
	for _, q := range queued {
		require.NoError(t, w2.SpikeReplayBridgeWire(q.peer, q.b))
		require.NoError(t, w2.SpikeReplayBridgeWire(peer2, q.b))
	}
	require.Eventually(t, func() bool { return count.Load() == int32(2*len(queued)) }, time.Second, 5*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	spikeTrackProgress(t, call2)
	require.Zero(t, spikeMatches(s2))
	stop2()
	_, e = call2.Hangup(ctx)
	require.NoError(t, e)
	t.Logf("positive control 1; held callbacks=%d, drained from paused reader=%d, old TURN media after switch=0, stale media after rollback/cutoff=0, reused same UDP leg received %d stale frames against both old and active peer; new call carried both tracks and sent 0 stale", len(queued), drained, count.Load())
	stop()
	_, e = call.Hangup(ctx)
	require.NoError(t, e)
}

// Force cutoff to race a send which has already acquired the bridge fence.
// A successful cutoff must wait for the final allocation write to return.
func TestTURNSpikeS0dCutoffQuiescence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	frame := make(chan spikeHeld, 1)
	_, s, w, p, _, _, slot := spikeChangeFixture(t, ctx, true, func(b []byte, peer netip.AddrPort, out bool, deliver func([]byte, netip.AddrPort)) {
		if out && len(b) > 29 && b[0] == 0xf1 && b[17]>>6 == 2 {
			select {
			case frame <- spikeHeld{peer, append([]byte(nil), b...), deliver}:
			default:
			}
		}
		deliver(b, peer)
	})
	h := spikeCaller(t, s, p.Handler())
	call, e := h.Dial(ctx, CallOptions{Video: true, RelayChange: true, MediaProgress: true})
	require.NoError(t, e)
	media, stop := context.WithCancel(ctx)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(media, 9*time.Second) }()
	defer func() { stop(); <-sent }()
	var q spikeHeld
	select {
	case q = <-frame:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	entered, proceed := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(proceed) })
	defer resume()
	sentAt := make(chan time.Time, 1)
	result := make(chan error, 1)
	go func() {
		result <- w.SpikeBridgeSend(q.peer, q.b, func(raw []byte) error {
			close(entered)
			<-proceed
			_, e := s.allocation.WriteTo(raw, net.UDPAddrFromAddrPort(q.peer))
			sentAt <- time.Now()
			return e
		})
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cut := make(chan error, 1)
	started := time.Now()
	go func() {
		cut <- w.ConfigureRelays(ctx, mediaworker.RelaySetRequest{Cutoffs: map[string]uint64{slot: 1}})
	}()
	select {
	case e := <-cut:
		t.Fatalf("cutoff acknowledged in-flight write: %v", e)
	case <-time.After(120 * time.Millisecond):
	}
	resume()
	require.NoError(t, <-result)
	require.NoError(t, <-cut)
	ack := time.Now()
	require.False(t, ack.Before(<-sentAt))
	require.ErrorIs(t, w.SpikeBridgeSend(q.peer, q.b, func([]byte) error { t.Fatal("post-cutoff send"); return nil }), mediaworker.ErrSpikeStalePacket)
	t.Logf("cutoff waited %s for in-flight allocation.WriteTo; subsequent callback rejected", ack.Sub(started))
}
