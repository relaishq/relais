package callharness

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Pin both the legacy verdict and its ordered causes before reusing the pool.
func TestDistributedCampaignBoundaries(t *testing.T) {
	const ms = time.Millisecond
	const over = "audio move gaps over 150ms or baseline p95+50ms in more than 1 per full 20 moves across clock interval"
	const maybe = "audio move gaps over 150ms or baseline p95+50ms may exceed 1 per full 20 moves across clock interval"
	for _, tc := range []struct {
		name         string
		base, lo, hi time.Duration
		outcome      string
		causes       []string
	}{
		{"absolute equality", 110 * ms, 150 * ms, 150 * ms, "pass", nil},
		{"absolute exceeded", 110 * ms, 150*ms + 1, 150*ms + 1, "fail", []string{over}},
		{"absolute uncertain", 110 * ms, 150 * ms, 150*ms + 1, "inconclusive", []string{maybe}},
		{"relative equality", 20 * ms, 70 * ms, 70 * ms, "pass", nil},
		{"relative exceeded", 20 * ms, 70*ms + 1, 70*ms + 1, "fail", []string{over}},
		{"relative uncertain", 20 * ms, 70 * ms, 70*ms + 1, "inconclusive", []string{maybe}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := make([]time.Duration, 10)
			for i := range base {
				base[i] = tc.base
			}
			trials := trialsWithBaseline(base, base, tc.lo)
			for _, m := range trials[:20] {
				m.Distributed.Gaps[0].EventGap.Upper = tc.hi
			}
			outcome, causes := JudgeDistributedTrials(trials)
			require.Equal(t, tc.outcome, outcome)
			require.Equal(t, tc.causes, causes)
			observed, observedCauses := JudgeObservedTrials(trials[:1])
			require.Equal(t, tc.outcome, observed)
			require.Equal(t, tc.causes, observedCauses)
			pool := JudgeDistributedMoves(trials)
			require.Equal(t, outcome, pool.Outcome)
			require.Equal(t, causes, pool.Causes)
			require.Equal(t, DurationInterval{Lower: tc.lo, Upper: tc.hi}, pool.Tracks["audio"].GapP95)
			require.Equal(t, DurationInterval{Lower: tc.base, Upper: tc.base}, pool.Tracks["audio"].BaselineP95)
		})
	}

	base := make([]time.Duration, 10)
	for i := range base {
		base[i] = 20 * ms
	}
	trials := trialsWithBaseline(base, base, 20*ms)
	// A takeover never contributes a move gap, but its pause still counts.
	trials[20].Distributed.Gaps = []DistributedGap{{Kind: "video", BaselineCertain: base, BaselinePossible: base, EventGap: DurationInterval{Lower: time.Second, Upper: 2 * time.Second}}}
	outcome, causes := JudgeDistributedTrials(trials)
	require.Equal(t, "inconclusive", outcome)
	require.Equal(t, []string{"video pause may reach 2s within clock interval"}, causes)
	trials[20].Distributed.Gaps[0].EventGap.Lower = 2 * time.Second
	trials[21].Distributed = &DistributedMeasurement{Outcome: "inconclusive", Causes: []string{"clock unavailable"}}
	outcome, causes = JudgeDistributedTrials(trials[:29])
	require.Equal(t, "fail", outcome)
	require.Equal(t, []string{"video pause reaches 2s for every mapped window", "event window evidence incomplete", "clock unavailable", "too few distributed trials: moves 20/20, takeovers 9/10"}, causes)
	require.Equal(t, "pass", JudgeDistributedMoves(trials[:29]).Outcome)
	outcome, causes = JudgeObservedTrials(trials[:29])
	require.Equal(t, "fail", outcome)
	require.Equal(t, []string{"video pause reaches 2s for every mapped window", "event window evidence incomplete", "clock unavailable"}, causes)
	outcome, causes = JudgeObservedTrials(nil)
	require.Equal(t, "inconclusive", outcome)
	require.Equal(t, []string{"no observed trials"}, causes)
}
