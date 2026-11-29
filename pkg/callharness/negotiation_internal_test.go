package callharness

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
)

func TestRecorderDelayedInitialNegotiationNeeded(t *testing.T) {
	var settings webrtc.SettingEngine
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(net.IP.IsLoopback)
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	api := webrtc.NewAPI(webrtc.WithSettingEngine(settings))
	caller, err := api.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, caller.Close()) })
	answerer, err := api.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, answerer.Close()) })

	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("Pion callback did not arrive")
		}
	}
	rec := newRecorder()
	initial, release, recorded := make(chan struct{}), make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	caller.OnNegotiationNeeded(func() {
		close(initial)
		<-release
		rec.negotiationNeeded()
		close(recorded)
	})
	_, err = caller.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	require.NoError(t, err)
	wait(initial)
	offer, err := caller.CreateOffer(nil)
	require.NoError(t, err)
	callerGathered := webrtc.GatheringCompletePromise(caller)
	require.NoError(t, caller.SetLocalDescription(offer))
	wait(callerGathered)
	require.NoError(t, answerer.SetRemoteDescription(*caller.LocalDescription()))
	answer, err := answerer.CreateAnswer(nil)
	require.NoError(t, err)
	answererGathered := webrtc.GatheringCompletePromise(answerer)
	require.NoError(t, answerer.SetLocalDescription(answer))
	wait(answererGathered)
	require.NoError(t, caller.SetRemoteDescription(*answerer.LocalDescription()))
	rec.markNegotiated(caller)

	resume()
	wait(recorded)
	require.Zero(t, rec.report().Renegotiations, "initial track callback delivered after the answer")

	later := make(chan struct{})
	caller.OnNegotiationNeeded(func() {
		rec.negotiationNeeded()
		close(later)
	})
	_, err = caller.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	require.NoError(t, err)
	wait(later)
	require.Equal(t, 1, rec.report().Renegotiations, "adding another track genuinely needs negotiation")

	offer, err = caller.CreateOffer(nil)
	require.NoError(t, err)
	require.NoError(t, caller.SetLocalDescription(offer))
	require.Eventually(t, func() bool { return rec.report().Renegotiations == 2 }, 5*time.Second, time.Millisecond,
		"the second local offer must also reach the signaling-state observer")
}
