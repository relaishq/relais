package lifetimejudge

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestColdTolerance(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		slow, failures, timeouts, unknown int
		want                              string
	}{
		{"at 2s", 0, 0, 0, 0, "pass"},
		{"one slow", 1, 0, 0, 0, "pass"},
		{"p95 one ns over", 2, 0, 0, 0, "fail"},
		{"rank finite but censored", 0, 1, 0, 0, "inconclusive"},
		{"rank infinite", 0, 1, 1, 0, "fail"},
		{"certain slow and timeout", 1, 0, 1, 0, "fail"},
		{"rank unknown", 0, 1, 0, 1, "inconclusive"},
		{"missing cannot erase known failure", 1, 1, 0, 3, "fail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := input(t)
			i := 0
			for j := range in.Receipts {
				r := &in.Receipts[j]
				if r.Cold == nil || *r.MemoryMiB != sizes[0] {
					continue
				}
				media := *r.Cold.Media
				media.SubmitToAudio = 2 * time.Second
				r.Cold.Media = &media
				switch {
				case i < tc.slow:
					media.SubmitToAudio++
				case i < tc.slow+tc.failures:
					r.Status = "failed"
				case i < tc.slow+tc.failures+tc.timeouts:
					r.Status = "timeout"
				case i < tc.slow+tc.failures+tc.timeouts+tc.unknown:
					r.Cold.Class = "unknown"
				}
				i++
			}
			out := result(t, in)
			require.Equal(t, tc.want, out.Cold[0].Outcome)
			require.Equal(t, "fail", out.Cold[1].Outcome)
			require.Equal(t, tc.want, out.ColdOutcome)
		})
	}
}

// Reuse the fixture's identities, clock and observed losses. Offsets are
// generated from each unique packet index so both taps see the same stream.
func setSpacing(p *Pacing, offset func(int) time.Duration) {
	for _, c := range []*Capture{&p.Egress, &p.Caller} {
		c.Offsets = make([]time.Duration, len(c.Indices))
		for i, index := range c.Indices {
			c.Offsets[i] = offset(int(index - *p.First))
		}
	}
}

func steady(i int) time.Duration { return time.Duration(i) * 20 * time.Millisecond }

func TestPacingToleranceBoundaries(t *testing.T) {
	for _, delta := range []time.Duration{5 * time.Millisecond, 5*time.Millisecond + 1} {
		for _, side := range []string{"egress", "caller"} {
			in := input(t)
			for _, r := range in.Receipts {
				if r.Pacing == nil {
					continue
				}
				setSpacing(r.Pacing, steady)
				if *r.MemoryMiB == sizes[0] {
					c := &r.Pacing.Egress
					if side == "caller" {
						c = &r.Pacing.Caller
					}
					for i, index := range c.Indices {
						if (index-*r.Pacing.First)%2 == 1 {
							c.Offsets[i] += delta
						}
					}
				}
			}
			out := result(t, in)
			check := func(s PacingScore) {
				t.Helper()
				want := "pass"
				if delta > 5*time.Millisecond {
					want = "fail"
				}
				require.Equal(t, want, s.Outcome)
				require.Zero(t, *s.LostDelta)
				if side == "egress" {
					require.Equal(t, delta, *s.EgressP99Delta)
					require.Zero(t, *s.CallerP99Delta)
				} else {
					require.Equal(t, delta, *s.CallerP99Delta)
					require.Zero(t, *s.EgressP99Delta)
				}
			}
			for _, pair := range out.Pacing[:3] {
				check(pair.PacingScore)
			}
			check(out.PacingBySize[0].PacingScore)
		}
	}
}

func TestPacingPoolsSamplesAndSumsLoss(t *testing.T) {
	in := input(t)
	for _, r := range in.Receipts {
		if r.Pacing != nil {
			setSpacing(r.Pacing, steady)
		}
	}
	w := in.Receipts[position(t, in, "pacing-1024-1")].Pacing
	// Forty intervals in block one exceed the tolerance. They account for
	// less than one percent of the three blocks combined.
	setSpacing(w, func(i int) time.Duration {
		if i < 40 && i%2 == 1 {
			return steady(i) + 8*time.Millisecond
		}
		return steady(i)
	})
	out := result(t, in)
	require.Equal(t, "fail", out.Pacing[0].Outcome)
	require.Equal(t, 8*time.Millisecond, *out.Pacing[0].EgressP99Delta)
	require.Equal(t, "pass", out.PacingBySize[0].Outcome)
	require.Zero(t, *out.PacingBySize[0].EgressP99Delta)
	w = in.Receipts[position(t, in, "pacing-1024-2")].Pacing
	w.Caller.Indices, w.Caller.Offsets = w.Caller.Indices[1:], w.Caller.Offsets[1:]
	out = result(t, in)
	require.Zero(t, *out.Pacing[1].CallerP99Delta)
	require.Equal(t, 1, *out.Pacing[1].LostDelta)
	require.Equal(t, "fail", out.Pacing[1].Outcome)
	require.Equal(t, 1, *out.PacingBySize[0].LostDelta)
	require.Equal(t, "fail", out.PacingBySize[0].Outcome)
	require.Equal(t, "pass", out.PacingBySize[1].Outcome)
}

func TestDuplicateHostCannotQualifySlowWorker(t *testing.T) {
	in := input(t)
	host := in.Receipts[position(t, in, "pacing-0-1")].Pacing
	worker := in.Receipts[position(t, in, "pacing-1024-1")].Pacing
	setSpacing(host, steady)
	setSpacing(worker, func(i int) time.Duration {
		offsets := [...]time.Duration{0, 45 * time.Millisecond, 50 * time.Millisecond, 60 * time.Millisecond}
		return time.Duration(i/4)*80*time.Millisecond + offsets[i%4]
	})
	out := result(t, in)
	require.Equal(t, "fail", out.Pacing[0].Outcome)
	require.Equal(t, 25*time.Millisecond, *out.Pacing[0].EgressP99Delta)
	clean := find(t, out, "pacing-0-1").Pacing.Egress
	for _, c := range []*Capture{&host.Egress, &host.Caller} {
		var indices []uint64
		var offsets []time.Duration
		for i, index := range c.Indices {
			indices, offsets = append(indices, index), append(offsets, c.Offsets[i])
			if i%96 == 95 || i == len(c.Indices)-1 {
				at := c.Offsets[i]
				if i == len(c.Indices)-1 {
					at += time.Nanosecond
				}
				indices, offsets = append(indices, index), append(offsets, at)
			}
		}
		c.Indices, c.Offsets = indices, offsets
		// Counting all copies would give the host a 20 ms p99 at both taps,
		// just enough for a 25 ms worker to appear to pass.
		var withCopies []time.Duration
		for i := 1; i < len(offsets); i++ {
			d := offsets[i] - offsets[i-1] - 20*time.Millisecond
			withCopies = append(withCopies, max(d, -d))
		}
		slices.Sort(withCopies)
		require.Equal(t, 20*time.Millisecond, *rank(withCopies, 99))
	}
	out = result(t, in)
	s := find(t, out, "pacing-0-1").Pacing.Egress
	require.Equal(t, 32, s.Duplicates)
	require.Equal(t, clean.Signed, s.Signed)
	require.Equal(t, clean.QuietTail, s.QuietTail)
	require.Zero(t, *s.AbsoluteP99)
	require.False(t, s.Complete)
	require.Equal(t, "inconclusive", out.Pacing[0].Outcome)
	require.Equal(t, "inconclusive", out.PacingBySize[0].Outcome)
}

func TestPacingGeneratorEligibility(t *testing.T) {
	for _, id := range []string{"pacing-0-1", "pacing-1024-1"} {
		for _, change := range []func(*Pacing){
			func(p *Pacing) { v := true; p.Saturated = &v },
			func(p *Pacing) { v := 1; p.SkippedFrames = &v },
			func(p *Pacing) { p.SendLatenessP99 = nil },
		} {
			in := input(t)
			change(in.Receipts[position(t, in, id)].Pacing)
			out := result(t, in)
			require.Equal(t, "inconclusive", out.Pacing[0].Outcome)
			require.Equal(t, "pass", out.Pacing[1].Outcome)
			require.Equal(t, "inconclusive", out.PacingBySize[0].Outcome)
		}
	}
}

func TestPacingRequiresSameScheduledMinute(t *testing.T) {
	for _, change := range []func(*Trial, *Pacing){
		func(t *Trial, p *Pacing) { t.ScheduledStart = nil },
		func(t *Trial, p *Pacing) { p.Egress.WindowStart = time.Time{} },
		func(t *Trial, p *Pacing) { p.Caller.WindowStart = p.Caller.WindowStart.Add(time.Nanosecond) },
		func(t *Trial, p *Pacing) {
			start := t.ScheduledStart.Add(time.Minute)
			t.ScheduledStart, p.Egress.WindowStart, p.Caller.WindowStart = &start, start, start
		},
	} {
		in := input(t)
		const id = "pacing-1024-1"
		i := slices.IndexFunc(in.Plan, func(t Trial) bool { return t.ID == id })
		change(&in.Plan[i], in.Receipts[position(t, in, id)].Pacing)
		out := result(t, in)
		require.False(t, out.Pacing[0].Complete)
		require.Equal(t, "inconclusive", out.Pacing[0].Outcome)
		require.Equal(t, "pass", out.Pacing[1].Outcome)
		require.Equal(t, "inconclusive", out.PacingBySize[0].Outcome)
	}
}

func TestAggregateDoesNotCountSameMinuteTwice(t *testing.T) {
	in := input(t)
	var blockOne time.Time
	for i, trial := range in.Plan {
		if trial.Phase != "pacing" {
			continue
		}
		if trial.Block == 1 {
			blockOne = *trial.ScheduledStart
		}
		if trial.Block == 2 {
			in.Plan[i].ScheduledStart = &blockOne
			p := in.Receipts[position(t, in, trial.ID)].Pacing
			p.Egress.WindowStart, p.Caller.WindowStart = blockOne, blockOne
		}
	}
	out := result(t, in)
	for _, pair := range out.Pacing {
		require.Equal(t, "pass", pair.Outcome)
	}
	for _, size := range out.PacingBySize {
		require.Equal(t, "inconclusive", size.Outcome)
	}
}

func TestFailedMoveWithoutObservationLatches(t *testing.T) {
	const id = "move-1024-1"
	in := input(t)
	i := position(t, in, id)
	before := in.Receipts[i]
	r := &in.Receipts[i]
	r.Status, r.Move, r.Identity.Invocation, r.Identity.Session, r.Identity.Epoch = "failed", nil, "", "", 0
	check := func(out Result, want string) {
		t.Helper()
		require.Equal(t, want, out.Moves[0].Outcome)
		require.Equal(t, "pass", out.Moves[1].Outcome)
		require.Equal(t, want, out.Moves[2].Outcome)
		require.Equal(t, 19, out.Moves[2].Included)
		require.Equal(t, Campaign{"inconclusive", []string{"too few distributed trials: moves 19/20, takeovers 0/10"}}, out.FullCampaign)
	}
	check(result(t, in), "fail")
	in.Receipts = append(in.Receipts, before)
	check(result(t, in), "fail")
	in.Receipts[i].Identity.RunID = "foreign"
	check(result(t, in), "inconclusive")
	in.Receipts = in.Receipts[:len(in.Receipts)-1]
	in.Receipts[i].Identity.RunID = in.RunID
	in.Receipts[i].Status = "timeout"
	check(result(t, in), "inconclusive")
}
