package lifetimejudge

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/pkg/callharness"
)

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
