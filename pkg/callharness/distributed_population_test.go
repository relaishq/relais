package callharness

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Pin the existing campaign entry point before sharing its observed-trial rule.
// Takeovers have long pauses and a different baseline. Neither may enter the
// move percentile. Audio and video have separate populations.
func TestCampaignMixedPopulation(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name               string
		moves, kills       int
		audio, video, kill time.Duration
		want, cause        string
	}{
		{"inclusive", 20, 10, 70 * ms, 150 * ms, 2*time.Second - 1, "pass", ""},
		{"relative", 20, 10, 70*ms + 1, 150 * ms, ms, "fail", "audio move gaps over 150ms or baseline p95+50ms in more than 1 per full 20 moves across clock interval"},
		{"absolute", 20, 10, 70 * ms, 150*ms + 1, ms, "fail", "video move gaps over 150ms or baseline p95+50ms in more than 1 per full 20 moves across clock interval"},
		{"takeover", 20, 10, 70 * ms, 150 * ms, 2 * time.Second, "fail", "audio pause reaches 2s for every mapped window"},
		{"small", 19, 9, 70 * ms, 150 * ms, ms, "inconclusive", "too few distributed trials: moves 19/20, takeovers 9/10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var trials []MoveReport
			add := func(kind string, audio, video, audioBase, videoBase time.Duration) {
				d := &DistributedMeasurement{WindowOutcome: "pass"}
				for i, track := range []string{"audio", "video"} {
					base := slices.Repeat([]time.Duration{[]time.Duration{audioBase, videoBase}[i]}, 10)
					gap := []time.Duration{audio, video}[i]
					d.Gaps = append(d.Gaps, DistributedGap{Kind: track, BaselineCertain: base, BaselinePossible: base, EventGap: DurationInterval{Lower: gap, Upper: gap}})
				}
				trials = append(trials, MoveReport{Kind: kind, Distributed: d})
			}
			for range tc.moves {
				add("move", tc.audio, tc.video, 20*ms, 120*ms)
			}
			for range tc.kills {
				add("takeover", tc.kill, ms, 120*ms, 20*ms)
			}
			status, causes := JudgeDistributedTrials(trials)
			if status != tc.want {
				t.Fatalf("got %s %v, want %s", status, causes, tc.want)
			}
			if tc.cause == "" && len(causes) != 0 {
				t.Fatal(causes)
			}
			if tc.cause != "" {
				wantCauses := []string{tc.cause}
				if tc.name == "takeover" {
					wantCauses = slices.Repeat(wantCauses, tc.kills)
				}
				if !slices.Equal(causes, wantCauses) {
					t.Fatalf("got %v, want %v", causes, wantCauses)
				}
			}
		})
	}
}

// Per-window causes are emitted in receipt order. Campaign size is graded last.
func TestDistributedTrialCauseOrder(t *testing.T) {
	trials := []MoveReport{{Kind: "takeover", Distributed: &DistributedMeasurement{
		WindowOutcome: "inconclusive", Causes: []string{"first window detail", "second window detail"},
		Gaps: []DistributedGap{{Kind: "video"}, {Kind: "audio"}},
	}}}
	outcome, causes := JudgeDistributedTrials(trials)
	require.Equal(t, "inconclusive", outcome)
	require.Equal(t, []string{
		"event window evidence incomplete", "first window detail", "second window detail",
		"video gap baseline has fewer than 10 guaranteed intervals", "audio gap baseline has fewer than 10 guaranteed intervals",
		"too few distributed trials: moves 0/20, takeovers 1/10",
	}, causes)
}

func TestObservedTrialsGradeAvailablePopulation(t *testing.T) {
	outcome, causes := JudgeObservedTrials(nil)
	require.Equal(t, "inconclusive", outcome)
	require.Equal(t, []string{"no observed trials"}, causes)
	base := slices.Repeat([]time.Duration{20 * time.Millisecond}, 10)
	measurement := &DistributedMeasurement{WindowOutcome: "pass", Gaps: []DistributedGap{{Kind: "audio", BaselineCertain: base, BaselinePossible: base, EventGap: DurationInterval{Lower: 70 * time.Millisecond, Upper: 70 * time.Millisecond}}}}
	trials := []MoveReport{{Kind: "move", Distributed: measurement}}
	outcome, causes = JudgeObservedTrials(trials)
	require.Equal(t, "pass", outcome)
	require.Empty(t, causes)
	measurement.Gaps[0].EventGap.Lower++
	measurement.Gaps[0].EventGap.Upper++
	outcome, causes = JudgeObservedTrials(trials)
	require.Equal(t, "fail", outcome)
	require.Equal(t, []string{"audio move gaps over 150ms or baseline p95+50ms in more than 1 per full 20 moves across clock interval"}, causes)
}
