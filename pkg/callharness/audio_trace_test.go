package callharness_test

import (
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
	"github.com/stretchr/testify/require"
)

func TestTracedAudioJoinsWriteAndEchoAtEveryCallerBoundary(t *testing.T) {
	var mu sync.Mutex
	var receipts []callharness.AudioReceipt
	opts := callharness.CallOptions{InitialSequenceNumbers: &callharness.RTPSequenceNumbers{Audio: 65532}, AudioTrace: func(r callharness.AudioReceipt) {
		mu.Lock()
		defer mu.Unlock()
		receipts = append(receipts, r)
	}}
	report := runCall(t, opts, time.Second, nil)
	type header struct {
		port, seq uint16
		ssrc, ts  uint32
	}
	type point struct {
		boundary callharness.AudioBoundary
		header
	}
	count := map[point]int{}
	inputs, echoes := map[uint32]header{}, map[uint32]header{}
	writes := 0
	for _, r := range receipts {
		h := header{r.Port, r.Sequence, r.SSRC, r.Timestamp}
		count[point{r.Boundary, h}]++
		switch r.Boundary {
		case callharness.AudioSocketWrite:
			require.Equal(t, callharness.AudioSocketOK, r.ErrorCode)
			require.Equal(t, r.Length, r.Bytes)
			require.Greater(t, int(r.Bytes), 12)
		case callharness.AudioPacketized:
			inputs[r.Ordinal] = h
		case callharness.AudioMatched:
			echoes[r.Ordinal] = h
		case callharness.AudioSampleWritten:
			writes++
		}
	}
	require.Equal(t, report.SentAudio.Frames, writes)
	require.Len(t, inputs, writes)
	require.Len(t, echoes, writes)
	for ord, h := range inputs {
		require.NotZero(t, ord)
		require.NotZero(t, h.port)
		require.Equal(t, 1, count[point{callharness.AudioSocketWrite, h}])
		echo := echoes[ord]
		require.Equal(t, 1, count[point{callharness.AudioSocketRead, echo}])
		require.Equal(t, 1, count[point{callharness.AudioTrackRead, echo}])
	}
}
