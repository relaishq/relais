package callharness

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// This exercises the same Pion recorder used on the runner, including actual
// online VP8 decoding. It needs only the in-process echo worker.
func TestWorkerMediaHistoryFromCaller(t *testing.T) {
	h, err := Start(Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	c, err := h.Dial(t.Context(), CallOptions{Video: true, Recording: RecordingOptions{DecodeEvery: 30}})
	require.NoError(t, err)
	peer := c.PeerID()
	require.NotEmpty(t, peer)
	send, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- c.SendMedia(send, time.Minute) }()
	time.Sleep(3 * time.Second)
	r, err := c.HangupWhileSending(t.Context(), func() {
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
	})
	require.NoError(t, err)
	require.Equal(t, peer, c.PeerID())
	m := c.MediaHistory()
	require.True(t, m.Complete)
	require.Equal(t, r.StartedAt, m.Start)
	require.Positive(t, m.Answers)
	require.Len(t, m.Unanswered, int(m.Requests-m.Answers))
	for _, track := range []ObservedTrack{m.Audio, m.Video} {
		require.NotEmpty(t, track.Arrivals)
		require.NotEmpty(t, track.Returns)
		require.LessOrEqual(t, track.LastWrite, r.HungUpAt)
		for _, live := range track.Returns {
			require.Positive(t, live.Sent)
			require.GreaterOrEqual(t, live.Received, live.Sent)
			require.GreaterOrEqual(t, track.LastWrite, live.Sent)
		}
	}
	c.rec.historyStart = time.Second
	require.False(t, c.MediaHistory().Complete)
}
