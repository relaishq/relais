package gptlivefake

import (
	"os"
	"slices"
	"testing"

	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/stretchr/testify/require"
)

// Each judge passes clean media and names every kind of damage.
func TestJudges(t *testing.T) {
	t.Run("video", func(t *testing.T) {
		stream, err := os.ReadFile("../../../../pkg/callharness/testdata/caller-video.h264")
		require.NoError(t, err)
		var video []VideoPacket
		for _, p := range realtimetest.H264Packets(realtimetest.H264Units(stream)[:5], 65534) {
			video = append(video, VideoPacket{SSRC: 1, Packet: p})
		}
		require.Empty(t, VideoProblems(video))
		require.NotEmpty(t, VideoProblems(video[1:]), "a keyframe without its parameter sets")
		require.NotEmpty(t, VideoProblems(video[len(video)-1:]), "an inter picture first")
		require.NotEmpty(t, VideoProblems(slices.Delete(slices.Clone(video), 2, 3)), "a keyframe with a hole")
		other := slices.Clone(video)
		other[len(other)-1].SSRC = 2
		require.NotEmpty(t, VideoProblems(other), "a second source")
	})
	t.Run("audio", func(t *testing.T) {
		audio := []AudioPacket{{Seq: 65534}, {Seq: 65535}, {Seq: 0}, {Seq: 1}}
		require.Empty(t, AudioProblems(audio))
		require.NotEmpty(t, AudioProblems(slices.Delete(slices.Clone(audio), 1, 2)), "a hole")
		require.NotEmpty(t, AudioProblems(append(slices.Clone(audio), audio[3])), "a repeat")
	})
	t.Run("speech", func(t *testing.T) {
		all := realtimetest.FixtureM(20, realtimetest.TOC20ms)
		spoken := [][][]byte{all[:10], all[10:]}
		hashes := realtimetest.Hashes(all)
		// The first session was cut after six packets.
		clean := slices.Concat(hashes[:6], hashes[10:15])
		counts, problems := SpeechProblems(clean, spoken)
		require.Empty(t, problems)
		require.Equal(t, []int{6, 5}, counts)
		for name, heard := range map[string][][32]byte{
			"a hole":                      slices.Concat(hashes[:3], hashes[4:6]),
			"a repeat":                    slices.Concat(hashes[:3], hashes[2:6]),
			"a late start":                hashes[1:6],
			"the old session after a new": slices.Concat(clean, hashes[6:7]),
			"a foreign packet":            slices.Concat(clean, realtimetest.Hashes(realtimetest.FixtureC(1))),
		} {
			_, problems := SpeechProblems(heard, spoken)
			require.NotEmpty(t, problems, name)
		}
	})
}
