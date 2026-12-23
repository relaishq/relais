package callharness

// ADR 0021 slice 4: a caller's H.264 reaches the model, and each new model
// session starts from a keyframe of its own.

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/stretchr/testify/require"
)

func startVideoCall(t *testing.T, ctx context.Context, opts gptlivefake.Options, workers int) (modelRig, *gptlivefake.Server, *Call) {
	t.Helper()
	opts.Key = modelTestKey
	fake, err := gptlivefake.New(opts)
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	r := startModelRig(t, gptAdapter(t, fake.URL), modelRigConfig{workers: workers, renew: 200 * time.Millisecond, video: true})
	call, err := r.h.Dial(ctx, CallOptions{RecordAudioHashes: true, H264Video: true})
	require.NoError(t, err)
	media, stop := context.WithCancel(ctx)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(media, time.Hour) }()
	t.Cleanup(func() { // before the harness closes
		stop()
		require.ErrorIs(t, <-sent, context.Canceled)
	})
	return r, fake, call
}

// modelVideo waits until the create'th model session has n video packets and
// checks all it has: whole fixture payloads, decodable from the first one,
// on one SSRC.
func modelVideo(t *testing.T, fake *gptlivefake.Server, create, n int) []realtime.Packet {
	t.Helper()
	waitFor(t, 15*time.Second, "caller video at the model", func() bool { return len(fake.Video(create)) >= n })
	fixture := map[[32]byte]bool{}
	for _, p := range realtimetest.H264Packets(realtimetest.H264Units(callerH264), 0) {
		fixture[sha256.Sum256(p.Payload)] = true
	}
	var packets []realtime.Packet
	for _, p := range fake.Video(create) {
		require.Equal(t, fake.Video(create)[0].SSRC, p.SSRC)
		require.True(t, fixture[sha256.Sum256(p.Packet.Payload)], "a payload the caller never sent")
		packets = append(packets, p.Packet)
	}
	require.Empty(t, realtimetest.H264Problems(packets))
	return packets
}

func callerKeyframeRequests(c *Call) int {
	c.rec.mu.Lock()
	defer c.rec.mu.Unlock()
	return int(c.rec.sentVideo.KeyframeRequests)
}

func keyframesIn(packets []realtime.Packet) (n int) {
	for _, p := range packets {
		if p.Payload[0]&0x1f == 24 { // the fixture's only STAP-A is SPS and PPS
			n++
		}
	}
	return n
}

// The caller's H.264 reaches the model, a model PLI brings a new keyframe,
// and the caller gets no video back.
func TestModelBridgeVideoRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, fake, call := startVideoCall(t, ctx, gptlivefake.Options{}, 1)
	before := modelVideo(t, fake, 1, 60)
	require.Equal(t, 1, keyframesIn(before))
	require.Equal(t, "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", fake.Creates()[0].Video)
	asked := callerKeyframeRequests(call)
	require.NoError(t, fake.RequestKeyframe(1))
	waitFor(t, 10*time.Second, "a second keyframe at the model", func() bool { return keyframesIn(modelVideo(t, fake, 1, 0)) >= 2 })
	require.Greater(t, callerKeyframeRequests(call), asked, "the request reached the caller")
	packets := modelVideo(t, fake, 1, 0)
	second := 1 + slices.IndexFunc(packets[1:], func(p realtime.Packet) bool { return p.Payload[0]&0x1f == 24 })
	fixture := len(realtimetest.H264Packets(realtimetest.H264Units(callerH264), 0))
	require.Less(t, int(uint16(packets[second].Seq)-uint16(packets[0].Seq)), fixture, "the keyframe answers the request: the file had not ended")
	require.NotEmpty(t, fake.Received(), "audio goes on beside it")
	call.rec.mu.Lock()
	defer call.rec.mu.Unlock()
	for _, track := range call.rec.tracks {
		require.Nil(t, track.video, "the caller got video back")
	}
}

// rejectVideo turns the answer's video profile into another one.
func rejectVideo(sdp string) string { return strings.ReplaceAll(sdp, "42e01f", "64001f") }

// A model whose answer takes no video keeps its audio.
func TestModelBridgeVideoRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r, fake, call := startVideoCall(t, ctx, gptlivefake.Options{EditAnswer: rejectVideo}, 1)
	waitFor(t, 15*time.Second, "caller audio at the model", func() bool { return len(fake.Received()) >= 100 })
	require.Empty(t, fake.Video(1))
	require.Equal(t, "video_rejected", r.status(t, call).Warning)
	call.rec.mu.Lock()
	defer call.rec.mu.Unlock()
	require.Zero(t, call.rec.sentVideo.KeyframeRequests, "no keyframe is asked for nothing")
}

// After a planned move and after a takeover, the new owner's model session
// starts from a new keyframe. The move payload carries no video.
func TestModelBridgeVideoNewOwner(t *testing.T) {
	for name, move := range map[string]func(*testing.T, modelRig, *Call){
		"planned move": func(t *testing.T, _ modelRig, call *Call) { require.NoError(t, call.Handover(HandoverOptions{To: 1})) },
		"takeover":     func(t *testing.T, r modelRig, _ *Call) { require.NoError(t, r.h.Kill(0)) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			r, fake, call := startVideoCall(t, ctx, gptlivefake.Options{}, 2)
			modelVideo(t, fake, 1, 60)
			heard := len(fake.Received())
			move(t, r, call)
			waitFor(t, 20*time.Second, "the new owner's model session", func() bool { return len(fake.Creates()) == 2 })
			after := modelVideo(t, fake, 2, 60)
			require.EqualValues(t, 24, after[0].Payload[0]&0x1f, "the first packet starts a keyframe")
			require.Greater(t, len(fake.Received()), heard, "audio goes on")
			modelVideo(t, fake, 1, 60)
		})
	}
}
