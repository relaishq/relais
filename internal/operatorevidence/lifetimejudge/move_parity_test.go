package lifetimejudge

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/pkg/callharness"
)

func labelOnlyMoveInput(t *testing.T, id string) Input {
	t.Helper()
	in := input(t)
	m := &in.Receipts[position(t, in, id)].Move.Report
	v := &m.Measurement
	pass := callharness.MetricVerdict{Trusted: true}
	v.AudioLoss, v.VideoLoss = pass, pass
	v.Audio.Verdict, v.Video.Verdict = pass, pass
	v.ResumeVerdict, v.FirstLiveVerdict = pass, pass

	const label = "classification changes within event-time interval; width=6ms"
	const bounds = "duration=[347ms,353ms]; event interval width=6ms"
	v.FirstContentVerdict = callharness.MetricVerdict{Reasons: []string{label}}
	v.FirstNewContentVerdict = callharness.MetricVerdict{Reasons: []string{label, bounds}}
	v.Inconclusive = true
	v.Reasons = []string{"first content: " + label, "first new content: " + label, "first new content: " + bounds}
	d := m.Distributed
	d.WindowOutcome, d.Outcome, d.Causes = "inconclusive", "inconclusive", v.Reasons

	return in
}

func TestLabelOnlyMovePassesRowAndPools(t *testing.T) {
	const id = "move-1024-1"
	in := labelOnlyMoveInput(t, id)
	out := result(t, in)
	row := find(t, out, id).Move
	require.True(t, row.Included)
	require.Equal(t, "pass", row.Window)
	require.Equal(t, 10, out.Moves[0].Included)
	require.Equal(t, "pass", out.Moves[0].Pool.Outcome)
	require.Equal(t, "pass", out.Moves[1].Pool.Outcome)
	require.Equal(t, 20, out.Moves[2].Included)
	require.Equal(t, "pass", out.Moves[2].Pool.Outcome)
	require.Equal(t, []BoundaryMetric{
		{"first_content", []string{"classification-varies-with-clock-interval"}},
		{"first_new_content", []string{"classification-varies-with-clock-interval", "duration-bounds-uncertain"}},
	}, row.BoundaryMetrics)
	// Replaying the same receipts must preserve both the raw window and its explanation.
	require.Equal(t, "inconclusive", in.Receipts[position(t, in, id)].Move.Report.Distributed.WindowOutcome)
	require.Equal(t, row, find(t, result(t, in), id).Move)
}

func TestMoveWithAdditionalCauseStaysInconclusive(t *testing.T) {
	const id = "move-1024-1"
	for _, tc := range []struct {
		name        string
		metricCause bool
	}{
		{"independent window cause", false},
		{"first content disagreement", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := labelOnlyMoveInput(t, id)
			m := &in.Receipts[position(t, in, id)].Move.Report
			cause := "video pause may reach 2s within clock interval"
			if tc.metricCause {
				cause = "no decoded new content after resume before limit"
				v := &m.Measurement.FirstContentVerdict
				v.Reasons = append(v.Reasons, cause)
				m.Measurement.Reasons = append(m.Measurement.Reasons, "first content: "+cause)
			}
			m.Distributed.Causes = append(m.Distributed.Causes, cause)
			out := result(t, in)
			row := find(t, out, id).Move
			require.True(t, row.Included)
			require.Equal(t, "inconclusive", row.Window)
			require.Equal(t, "inconclusive", out.Moves[0].Pool.Outcome)
			require.Equal(t, "inconclusive", out.Moves[2].Pool.Outcome)
			if tc.metricCause {
				require.Len(t, row.BoundaryMetrics, 1)
				require.Equal(t, "first_new_content", row.BoundaryMetrics[0].Metric)
			} else {
				require.Len(t, row.BoundaryMetrics, 2)
			}
		})
	}
}

func TestExcludedMoveKeepsRawWindow(t *testing.T) {
	const id = "move-1024-1"
	in := labelOnlyMoveInput(t, id)
	in.Receipts[position(t, in, id)].WorkerSHA256 = "other"
	out := result(t, in)
	row := find(t, out, id).Move
	require.False(t, row.Included)
	require.Equal(t, "inconclusive", row.Window)
	require.Empty(t, row.BoundaryMetrics)
	require.Equal(t, 19, out.Moves[2].Included)
}

// A single delayed move is the p95 of its ten-move cohort, but falls
// above rank 19 in the twenty-move pool. Preserve both views and the
// independent mixed-campaign count check when adding other phase verdicts.
func TestPacingAndColdScoringPreserveMovePolicy(t *testing.T) {
	in := input(t)
	r := in.Receipts[position(t, in, "move-1024-1")]
	delayed := callharness.DurationInterval{Lower: 150*time.Millisecond + 1, Upper: 151 * time.Millisecond}
	r.Move.Report.Distributed.Gaps[0].EventGap = delayed
	out := result(t, in)
	require.Equal(t, delayed, out.Moves[0].Pool.Tracks["audio"].GapP95)
	require.Equal(t, "fail", out.Moves[0].Outcome)
	require.Equal(t, "pass", out.Moves[1].Outcome)
	all := out.Moves[2]
	require.Equal(t, 20, all.Included)
	require.Equal(t, "pass", all.Outcome)
	require.Equal(t, callharness.DurationInterval{Lower: 40 * time.Millisecond, Upper: 45 * time.Millisecond}, all.Pool.Tracks["audio"].GapP95)
	require.Equal(t, callharness.DurationInterval{Lower: 20 * time.Millisecond, Upper: 20 * time.Millisecond}, all.Pool.Tracks["audio"].BaselineP95)
	require.Equal(t, Campaign{"inconclusive", []string{"too few distributed trials: moves 20/20, takeovers 0/10"}}, out.FullCampaign)
}
