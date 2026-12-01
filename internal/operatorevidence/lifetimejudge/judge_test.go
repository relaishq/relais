package lifetimejudge

import (
	"compress/gzip"
	"io"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/pkg/callharness"
)

// Decode the stored bytes once; each case modifies its own receipts.
var fixture = sync.OnceValues(func() (Input, error) {
	f, err := os.Open("testdata/complete.json.gz")
	if err != nil {
		return Input{}, err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return Input{}, err
	}
	defer z.Close()
	data, err := io.ReadAll(z)
	if err != nil {
		return Input{}, err
	}
	return DecodeInput(data)
})

func input(t *testing.T) Input {
	t.Helper()
	in, err := fixture()
	require.NoError(t, err)
	in.Plan = slices.Clone(in.Plan)
	in.Receipts = slices.Clone(in.Receipts)
	for i, r := range in.Receipts {
		if r.Cold != nil {
			c := *r.Cold
			in.Receipts[i].Cold = &c
		}
		if r.Pacing != nil {
			p := *r.Pacing
			in.Receipts[i].Pacing = &p
		}
		if r.Move != nil {
			m := *r.Move
			d := *m.Report.Distributed
			d.Gaps = slices.Clone(d.Gaps)
			e := *m.Report.Receipt
			m.Report.Distributed, m.Report.Receipt = &d, &e
			in.Receipts[i].Move = &m
		}
	}
	return in
}

func position(t *testing.T, in Input, id string) int {
	t.Helper()
	i := slices.IndexFunc(in.Receipts, func(r Receipt) bool { return r.Identity.TrialID == id })
	require.NotEqual(t, -1, i)
	return i
}

func result(t *testing.T, in Input) Result {
	t.Helper()
	out, err := Judge(in)
	require.NoError(t, err)
	return out
}

func find(t *testing.T, out Result, id string) Row {
	t.Helper()
	i := slices.IndexFunc(out.Rows, func(r Row) bool { return r.ID == id })
	require.NotEqual(t, -1, i)
	return out.Rows[i]
}

func TestStoredPopulation(t *testing.T) {
	out := result(t, input(t))
	require.Len(t, out.Rows, 69)
	for _, c := range out.Cold {
		require.True(t, c.Complete)
		require.Equal(t, map[string]int{"cold": 20}, c.Counts)
		require.Equal(t, time.Duration(1010+c.MemoryMiB)*time.Millisecond, *c.P50)
		require.Equal(t, time.Duration(1019+c.MemoryMiB)*time.Millisecond, *c.P95)
	}
	require.Len(t, out.Pacing, 6)
	for _, pair := range out.Pacing {
		require.True(t, pair.Complete)
		for _, id := range []string{pair.HostTrial, pair.WorkerTrial} {
			r := find(t, out, id)
			require.Equal(t, pair.Block, r.Block)
			p := r.Pacing
			require.Equal(t, 1, *p.Lost)
			jitter := time.Duration(r.MemoryMiB/1024+1) * time.Millisecond
			require.Equal(t, 2999, p.Egress.Intervals)
			require.Equal(t, 2998, p.Caller.Intervals)
			require.Zero(t, p.Egress.Missing)
			require.EqualValues(t, 1, p.Caller.Missing)
			require.Equal(t, []time.Duration{jitter, -jitter}, p.Egress.Signed[:2])
			require.Equal(t, jitter, *p.Egress.AbsoluteP95)
			require.Equal(t, jitter*3/2, *p.Caller.AbsoluteP99)
			require.Equal(t, 40*time.Millisecond, p.Caller.WorstSpacing)
		}
	}
	require.Len(t, out.Moves, 3)
	for i, n := range []int{10, 10, 20} {
		s := out.Moves[i]
		require.Equal(t, "pass", s.Outcome)
		require.Equal(t, n, s.Included)
		require.Len(t, s.Pool.Tracks, 2)
		for _, track := range s.Pool.Tracks {
			require.Equal(t, n, track.Moves)
			require.Equal(t, n*12, track.Certain)
			require.Equal(t, 45*time.Millisecond, track.GapP95.Upper)
		}
	}
	require.Equal(t, Campaign{"inconclusive", []string{"too few distributed trials: moves 20/20, takeovers 0/10"}}, out.FullCampaign)
}

func TestColdCensoring(t *testing.T) {
	in := input(t)
	for i, class := range []string{"warm", "unknown", "timeout", "failed", "missing", "unbound initialization"} {
		r := &in.Receipts[2*i]
		switch class {
		case "timeout", "failed":
			r.Status = class
			r.Identity.Invocation, r.Identity.Session, r.Identity.Epoch = "", "", 0
		case "missing":
			r.Cold.Media = nil
		case "unbound initialization":
			r.Cold.InitInvocation = "another"
		default:
			r.Cold.Class = class
		}
	}
	out := result(t, in)
	c := out.Cold[0]
	require.False(t, c.Complete)
	require.Equal(t, map[string]int{"cold": 14, "warm": 1, "unknown": 2, "timeout": 1, "failed": 1, "missing": 1}, c.Counts)
	require.Equal(t, 2037*time.Millisecond, *c.P50)
	require.Equal(t, 2044*time.Millisecond, *c.P95)
	require.True(t, out.Cold[1].Complete)
}

func TestColdUsesLiveCallerMonotonicObservation(t *testing.T) {
	submitted := time.Now()
	r := callharness.Report{StartedAt: submitted.Add(time.Second), SentAudio: callharness.SentTrack{SSRC: 1, Frames: 7},
		Tracks: []callharness.TrackReport{{Kind: "audio", SSRC: 2, Packets: 7, FirstArrival: 40 * time.Millisecond},
			{Kind: "video", Video: &callharness.VideoReport{FirstDecodedFrameAt: 80 * time.Millisecond}}}}
	m, err := MeasureColdMedia(submitted, &r)
	require.NoError(t, err)
	require.Equal(t, &ColdMedia{1040 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond, 7}, m)
	_, err = MeasureColdMedia(submitted.Round(0), &r)
	require.Error(t, err)
	r.Tracks[0].UnmatchedPayloads = 1
	_, err = MeasureColdMedia(submitted, &r)
	require.Error(t, err)
	r.Tracks = r.Tracks[1:]
	_, err = MeasureColdMedia(submitted, &r)
	require.Error(t, err)
}

func TestMoveFixtures(t *testing.T) {
	const id = "move-1024-1"
	for _, tc := range []struct {
		name        string
		change      func(*Move)
		cohort, all string
		included    int
	}{
		{"over limit", func(m *Move) {
			m.Report.Distributed.Gaps[0].EventGap = callharness.DurationInterval{Lower: 151 * time.Millisecond, Upper: 151 * time.Millisecond}
		}, "fail", "pass", 20},
		{"clock straddles relative limit", func(m *Move) {
			m.Report.Distributed.Gaps[0].EventGap = callharness.DurationInterval{Lower: 70 * time.Millisecond, Upper: 71 * time.Millisecond}
		}, "inconclusive", "pass", 20},
		{"missing track", func(m *Move) { m.Report.Distributed.Gaps = m.Report.Distributed.Gaps[:1] }, "inconclusive", "inconclusive", 19},
		{"missing clock", func(m *Move) { m.Clock = nil }, "inconclusive", "inconclusive", 19},
		{"clock does not reproduce mapping", func(m *Move) { m.Report.Distributed.End.Latest = m.Report.Distributed.End.Latest.Add(time.Nanosecond) }, "inconclusive", "inconclusive", 19},
		{"wrong destination", func(m *Move) { m.Report.Receipt.Result.To = "other" }, "inconclusive", "inconclusive", 19},
		{"wrong armed epoch", func(m *Move) { m.Report.Receipt.Identity.Epoch++ }, "inconclusive", "inconclusive", 19},
		{"baseline not a subset", func(m *Move) {
			g := &m.Report.Distributed.Gaps[0]
			g.BaselineCertain = slices.Clone(g.BaselineCertain)
			g.BaselineCertain[0] = time.Hour
		}, "inconclusive", "inconclusive", 19},
		{"too few guaranteed intervals", func(m *Move) { g := &m.Report.Distributed.Gaps[0]; g.BaselineCertain = g.BaselineCertain[:9] }, "inconclusive", "inconclusive", 19},
		{"baseline spread", func(m *Move) {
			g := &m.Report.Distributed.Gaps[0]
			g.BaselinePossible = append(slices.Clone(g.BaselinePossible), 99*time.Millisecond)
		}, "inconclusive", "inconclusive", 20},
		{"caller window failure", func(m *Move) { m.Report.Distributed.WindowOutcome = "fail" }, "fail", "fail", 20},
		{"lost call without clock", func(m *Move) { m.Report.Receipt.Result.Lost = true; m.Clock = nil }, "fail", "fail", 19},
		{"deadline reached", func(m *Move) { m.Remaining = new(time.Duration) }, "fail", "fail", 20},
		{"missing source time", func(m *Move) { m.Remaining = nil }, "inconclusive", "inconclusive", 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := input(t)
			tc.change(in.Receipts[position(t, in, id)].Move)
			out := result(t, in)
			require.Equal(t, tc.cohort, out.Moves[0].Outcome)
			require.Equal(t, "pass", out.Moves[1].Outcome)
			require.Equal(t, tc.all, out.Moves[2].Outcome)
			require.Equal(t, tc.included, out.Moves[2].Included)
			if tc.included != 20 {
				require.NotEmpty(t, find(t, out, id).Move.Excluded)
			}
		})
	}
}

func TestInventoryFixtures(t *testing.T) {
	const id = "move-1024-1"
	in := input(t)
	i := position(t, in, id)
	in.Receipts = append(in.Receipts, in.Receipts[i])
	out := result(t, in)
	require.Equal(t, "duplicate receipt", find(t, out, id).Status)
	require.Equal(t, 19, out.Moves[2].Included)
	require.Equal(t, "inconclusive", out.Moves[2].Outcome)
	in.Receipts[i].Move.Report.Receipt.Result.Lost = true
	require.Equal(t, "fail", result(t, in).Moves[2].Outcome)
	in = input(t)
	in.Receipts = slices.Delete(in.Receipts, i, i+1)
	out = result(t, in)
	require.Equal(t, "missing", find(t, out, id).Status)
	require.Len(t, out.Rows, 69)
	require.Equal(t, "inconclusive", out.Moves[2].Outcome)
	in.Plan = in.Plan[:len(in.Plan)-1]
	_, err := Judge(in)
	require.ErrorContains(t, err, "incomplete expected")
}

func TestMissingMoveCannotEraseDefiniteAbsoluteFailure(t *testing.T) {
	in := input(t)
	for _, id := range []string{"move-1024-1", "move-1024-2"} {
		r := in.Receipts[position(t, in, id)]
		r.Move.Report.Distributed.Gaps[0].EventGap = callharness.DurationInterval{Lower: time.Second, Upper: time.Second}
	}
	in.Receipts = in.Receipts[:len(in.Receipts)-1]
	out := result(t, in)
	require.Equal(t, 19, out.Moves[2].Included)
	require.Equal(t, "fail", out.Moves[2].Outcome)
}

func TestBoundIdentities(t *testing.T) {
	const id = "move-1024-1"
	for _, change := range []func(*Receipt){
		func(r *Receipt) { r.Identity.CallerOrdinal++ }, func(r *Receipt) { r.Identity.RunID = "other" },
		func(r *Receipt) { r.Identity.Worker = "other" }, func(r *Receipt) { r.Identity.Invocation = "lifetime-worker-move-2048-1" },
		func(r *Receipt) { r.Identity.Session = "call-move-2048-1" }, func(r *Receipt) { r.WorkerSHA256 = "other" },
		func(r *Receipt) { size := 2048; r.MemoryMiB = &size },
		func(r *Receipt) { r.Move.SuccessorInvocation = r.Identity.Invocation },
	} {
		in := input(t)
		change(&in.Receipts[position(t, in, id)])
		out := result(t, in)
		require.NotEqual(t, "observed", find(t, out, id).Status)
		require.Equal(t, "inconclusive", out.Moves[2].Outcome)
	}
}

func TestPacingWindows(t *testing.T) {
	const host = "pacing-0-1"
	for _, change := range []func(*Receipt){
		func(r *Receipt) { r.WorkerSHA256 = "other" },
		func(r *Receipt) { r.Pacing.Caller.Continuous = false },
		func(r *Receipt) { r.Pacing.Egress.Duration -= time.Nanosecond },
		func(r *Receipt) { r.Pacing.Egress.Offsets = []time.Duration{0} },
		func(r *Receipt) { r.Pacing.Egress.TrialID = "previous" },
		func(r *Receipt) { r.Pacing.Caller.SSRC++ },
		func(r *Receipt) { r.Pacing.Caller.Epoch++ },
		func(r *Receipt) {
			r.Pacing.Caller.Offsets = slices.Clone(r.Pacing.Caller.Offsets)
			r.Pacing.Caller.Offsets[3] = 1
		},
		func(r *Receipt) {
			r.Pacing.Egress.Indices = r.Pacing.Egress.Indices[1:]
			r.Pacing.Egress.Offsets = r.Pacing.Egress.Offsets[1:]
		},
	} {
		in := input(t)
		change(&in.Receipts[position(t, in, host)])
		out := result(t, in)
		for _, pair := range out.Pacing {
			require.Equal(t, pair.Block != 1, pair.Complete)
		}
	}
}

func TestInvalidEvidenceEnvelope(t *testing.T) {
	in := input(t)
	in.Version++
	_, err := Judge(in)
	require.Error(t, err)
	in = input(t)
	in.Receipts[0].Identity.TrialID = "unplanned"
	_, err = Judge(in)
	require.Error(t, err)
	for _, raw := range []string{`{"version":1,"version":1}`, `{"Version":1}`, `{} {}`} {
		_, err := DecodeInput([]byte(raw))
		require.Error(t, err)
	}
}
