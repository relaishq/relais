//go:build turnspike

package callharness

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestTURNSpikeS0dDirectionalConsent(t *testing.T) {
	s := spikeAllocate(t, time.Hour, 10*time.Minute, nil)
	var mu sync.Mutex
	active := false
	own, caller := map[[12]byte]bool{}, map[[12]byte]bool{}
	var suppressed, answered int
	var lastAnswer time.Time
	filter := func(b []byte, peer netip.AddrPort, out bool, deliver func([]byte, netip.AddrPort)) {
		mu.Lock()
		drop := false
		if active && stun.IsMessage(b) {
			m := &stun.Message{Raw: b}
			if m.Decode() == nil {
				switch {
				case out && m.Type == stun.BindingRequest:
					own[m.TransactionID] = true
				case !out && m.Type == stun.BindingRequest:
					caller[m.TransactionID] = true
				case !out && m.Type == stun.BindingSuccess && own[m.TransactionID]:
					suppressed++
					drop = true
				case out && m.Type == stun.BindingSuccess && caller[m.TransactionID]:
					answered++
					lastAnswer = time.Now()
				}
			}
		}
		mu.Unlock()
		if !drop {
			deliver(b, peer)
		}
	}
	w, _ := spikeWorkerWith(t, s, sessionstore.NewMemory(), true, filter)
	h := spikeCaller(t, s, w.SignalingHandler())
	h.external.Status = func(context.Context) (controlplane.Status, error) { return controlplane.Status{}, nil }
	ctx, cancel := context.WithTimeout(t.Context(), 42*time.Second)
	defer cancel()
	call, e := h.Dial(ctx, CallOptions{Video: true})
	require.NoError(t, e)
	media, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- call.SendMedia(media, 40*time.Second) }()
	defer func() { stop(); <-done }()
	require.Eventually(t, func() bool { r := call.rec.report(); return r.Track("audio") != nil && r.Track("video") != nil }, time.Second, 10*time.Millisecond)
	mu.Lock()
	active = true
	mu.Unlock()
	lastOK := w.SpikeLastOutbound(call.SessionID())
	require.False(t, lastOK.IsZero())
	require.Eventually(t, func() bool { return w.SessionCount() == 0 }, 32*time.Second, 10*time.Millisecond)
	atEnd := s.capture.snapshot()[1]
	time.Sleep(time.Second)
	now := s.capture.snapshot()[1]
	require.Equal(t, atEnd.Audio, now.Audio)
	require.Equal(t, atEnd.Video, now.Video)
	s.capture.mu.Lock()
	lastMedia := s.capture.lastOutboundMedia
	s.capture.mu.Unlock()
	silenceAt := lastMedia.Sub(lastOK)
	mu.Lock()
	checks, drops, replies, last := len(own), suppressed, answered, lastAnswer
	mu.Unlock()
	require.GreaterOrEqual(t, checks, 4)
	require.Equal(t, checks, drops)
	require.Greater(t, replies, 10)
	require.Greater(t, last.Sub(lastOK), 26*time.Second)
	require.Greater(t, silenceAt, 29*time.Second)
	require.LessOrEqual(t, silenceAt, 30*time.Second)
	t.Logf("last TURN media after last worker consent %s; %d/%d worker responses suppressed, %d caller checks answered through +%s; media held at %d audio/%d video for another second", silenceAt, drops, checks, replies, last.Sub(lastOK), now.Audio, now.Video)
}
