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
		cut := slices.Clone(video)
		for i := range cut {
			cut[i].Packet.Seq += 10
		}
		cut = append(slices.Clone(video[:2]), cut...)
		require.NotEmpty(t, VideoProblems(cut), "a cut keyframe before a whole one")
		require.NotEmpty(t, VideoProblems(video[:2]), "only a cut keyframe")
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
	t.Run("fixture", func(t *testing.T) {
		fixture := realtimetest.FixtureC(10)
		var audio []AudioPacket
		for i, hash := range realtimetest.Hashes(fixture[3:8]) {
			audio = append(audio, AudioPacket{Hash: hash, Seq: uint16(i)})
		}
		first, problems := FixtureProblems(audio, fixture)
		require.Empty(t, problems)
		require.Equal(t, 3, first)
		for name, hash := range map[string][32]byte{"the packet before it": audio[1].Hash, "a foreign packet": {}} {
			damaged := slices.Clone(audio)
			damaged[2].Hash = hash
			require.Empty(t, AudioProblems(damaged), "the numbering does not show it")
			_, problems := FixtureProblems(damaged, fixture)
			require.NotEmpty(t, problems, "one packet replaced by "+name)
		}
		_, problems = FixtureProblems(append(slices.Clone(audio[:2]), audio[3:]...), fixture)
		require.NotEmpty(t, problems, "a hole")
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
