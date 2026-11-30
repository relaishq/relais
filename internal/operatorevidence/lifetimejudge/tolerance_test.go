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

func TestPacingLossWithFewArrivals(t *testing.T) {
	const id = "pacing-1024-1"
	for _, tc := range []struct {
		name     string
		arrivals int
	}{
		{"two packets", 2},
		{"one packet", 1},
		{"no packets", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := input(t)
			p := in.Receipts[position(t, in, id)].Pacing
			p.Caller.Indices = p.Caller.Indices[:tc.arrivals]
			p.Caller.Offsets = p.Caller.Offsets[:tc.arrivals]
			out := result(t, in)
			row := find(t, out, id).Pacing
			lost := len(p.Egress.Indices) - tc.arrivals
			require.EqualValues(t, lost, row.Caller.Missing)
			require.Equal(t, &lost, row.Lost)
			pair := out.Pacing[0]
			require.Equal(t, "fail", pair.Outcome)
			require.Equal(t, tc.arrivals >= 2, pair.Complete)
			require.Equal(t, tc.arrivals < 2, pair.CallerP99Delta == nil)
			require.Equal(t, lost-1, *pair.LostDelta) // one packet lost on the host
			require.Equal(t, "fail", out.PacingBySize[0].Outcome)
			require.Equal(t, lost-1, *out.PacingBySize[0].LostDelta)

			p.Caller.Continuous = false
			out = result(t, in)
			require.Nil(t, find(t, out, id).Pacing.Lost)
			require.Equal(t, "inconclusive", out.Pacing[0].Outcome)
		})
	}
}

func TestPacingHostWithoutCallerIntervals(t *testing.T) {
	in := input(t)
	for _, id := range []string{"pacing-0-1", "pacing-1024-1"} {
		c := &in.Receipts[position(t, in, id)].Pacing.Caller
		c.Indices, c.Offsets = c.Indices[:0], c.Offsets[:0]
	}
	out := result(t, in)
	pair := out.Pacing[0]
	require.Nil(t, pair.CallerP99Delta)
	require.NotNil(t, pair.EgressP99Delta)
	require.Equal(t, new(int), pair.LostDelta)
	require.Equal(t, "inconclusive", pair.Outcome)
	// Removing the event lists makes the worker capture unavailable.
	c := &in.Receipts[position(t, in, "pacing-1024-1")].Pacing.Caller
	c.Indices, c.Offsets = nil, nil
	out = result(t, in)
	require.Nil(t, find(t, out, "pacing-1024-1").Pacing.Lost)
	require.Nil(t, out.Pacing[0].LostDelta)
	require.Equal(t, 2, out.PacingBySize[0].PairedBlocks)
	require.Equal(t, "pass", out.PacingBySize[0].Outcome)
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
	require.Equal(t, 2, out.PacingBySize[0].PairedBlocks)
	require.Equal(t, "pass", out.PacingBySize[0].Outcome)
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
			require.Equal(t, 2, out.PacingBySize[0].PairedBlocks)
			require.Equal(t, "pass", out.PacingBySize[0].Outcome)
		}
	}
}

func TestPacingRequiresItsOwnScheduledMinute(t *testing.T) {
	for _, change := range []func(*Trial, *Pacing){
		func(t *Trial, p *Pacing) { t.ScheduledStart = nil },
		func(t *Trial, p *Pacing) { t.Position = new(3) },
		func(t *Trial, p *Pacing) { t.Duration = new(time.Minute - time.Nanosecond) },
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
		require.Equal(t, 2, out.PacingBySize[0].PairedBlocks)
		require.Equal(t, "pass", out.PacingBySize[0].Outcome)
	}
}

func TestSimultaneousVersionOneWindowsStayReadable(t *testing.T) {
	in := input(t)
	start := time.Date(2025, 1, 1, 1, 0, 0, 0, time.UTC)
	for i, trial := range in.Plan {
		if trial.Phase != "pacing" {
			continue
		}
		minute := start.Add(time.Duration(trial.Block-1) * time.Minute)
		in.Plan[i].Position, in.Plan[i].Duration, in.Plan[i].ScheduledStart = nil, nil, &minute
		p := in.Receipts[position(t, in, trial.ID)].Pacing
		p.Egress.WindowStart, p.Caller.WindowStart = minute, minute
	}
	out := result(t, in)
	for _, pair := range out.Pacing {
		require.Equal(t, "inconclusive", pair.Outcome)
	}
	for _, size := range out.PacingBySize {
		require.Equal(t, "inconclusive", size.Outcome)
		require.Zero(t, size.PairedBlocks)
	}
}

func TestPacingWindowOrder(t *testing.T) {
	in := input(t)
	first := "pacing-2048-2"
	last := "pacing-0-2"
	setStart := func(id string, start time.Time) {
		i := slices.IndexFunc(in.Plan, func(trial Trial) bool { return trial.ID == id })
		in.Plan[i].ScheduledStart = &start
		p := in.Receipts[position(t, in, id)].Pacing
		p.Egress.WindowStart, p.Caller.WindowStart = start, start
	}
	// Bare version 1 declarations have unambiguous positions and duration.
	for i := range in.Plan {
		in.Plan[i].Position, in.Plan[i].Duration = nil, nil
	}
	out := result(t, in)
	require.Equal(t, 1, *find(t, out, first).Position)
	require.Equal(t, 3, *find(t, out, last).Position)
	require.Equal(t, time.Minute, *find(t, out, first).Duration)
	require.Equal(t, 3, out.PacingBySize[1].PairedBlocks)
	firstStart, lastStart := *find(t, out, first).ScheduledStart, *find(t, out, last).ScheduledStart
	setStart(first, firstStart.Add(-time.Nanosecond))
	out = result(t, in)
	require.Equal(t, "inconclusive", out.Pacing[3].Outcome) // last window of block one
	require.Equal(t, "inconclusive", out.Pacing[4].Outcome) // first window of block two
	require.Equal(t, 1, out.PacingBySize[1].PairedBlocks)
	require.Equal(t, 3, out.PacingBySize[0].PairedBlocks)
	// All nine minutes are disjoint, but the middle block ran forwards.
	setStart(first, lastStart)
	setStart(last, firstStart)
	out = result(t, in)
	require.Equal(t, "inconclusive", out.Pacing[1].Outcome)
	require.Equal(t, "inconclusive", out.Pacing[4].Outcome)
	require.Equal(t, 2, out.PacingBySize[0].PairedBlocks)
	require.Equal(t, 2, out.PacingBySize[1].PairedBlocks)
}

func TestPacingUsesOnlyValidPairsForEachSize(t *testing.T) {
	in := input(t)
	remove := func(id string) {
		i := position(t, in, id)
		in.Receipts = slices.Delete(in.Receipts, i, i+1)
	}
	// Without this block's host, the worker's extra loss must stay out of
	// the pool. A missing worker in block two affects only its own size.
	p := in.Receipts[position(t, in, "pacing-1024-1")].Pacing
	p.Caller.Indices, p.Caller.Offsets = p.Caller.Indices[10:], p.Caller.Offsets[10:]
	remove("pacing-0-1")
	remove("pacing-2048-2")
	out := result(t, in)
	require.Equal(t, "inconclusive", out.Pacing[0].Outcome)
	require.Equal(t, "inconclusive", out.Pacing[3].Outcome)
	require.Equal(t, 2, out.PacingBySize[0].PairedBlocks)
	require.Zero(t, *out.PacingBySize[0].LostDelta)
	require.Equal(t, "pass", out.PacingBySize[0].Outcome)
	require.Equal(t, 1, out.PacingBySize[1].PairedBlocks)
	require.Nil(t, out.PacingBySize[1].LostDelta)
	require.Equal(t, "inconclusive", out.PacingBySize[1].Outcome)

	// A failing eligible pair still contributes its loss to the size verdict.
	p = in.Receipts[position(t, in, "pacing-1024-2")].Pacing
	p.Caller.Indices, p.Caller.Offsets = p.Caller.Indices[1:], p.Caller.Offsets[1:]
	out = result(t, in)
	require.Equal(t, 2, out.PacingBySize[0].PairedBlocks)
	require.Equal(t, 1, *out.PacingBySize[0].LostDelta)
	require.Equal(t, "fail", out.PacingBySize[0].Outcome)
	remove("pacing-1024-3")
	out = result(t, in)
	require.Equal(t, "fail", out.Pacing[1].Outcome)
	require.Equal(t, 1, out.PacingBySize[0].PairedBlocks)
	require.Equal(t, "inconclusive", out.PacingBySize[0].Outcome)
}

func TestUnpairedHostLossCannotHideWorkerLoss(t *testing.T) {
	in := input(t)
	i := position(t, in, "pacing-1024-1")
	in.Receipts = slices.Delete(in.Receipts, i, i+1)
	host := &in.Receipts[position(t, in, "pacing-0-1")].Pacing.Caller
	host.Indices, host.Offsets = host.Indices[10:], host.Offsets[10:]
	worker := &in.Receipts[position(t, in, "pacing-1024-2")].Pacing.Caller
	worker.Indices, worker.Offsets = worker.Indices[1:], worker.Offsets[1:]
	out := result(t, in)
	small, large := out.PacingBySize[0], out.PacingBySize[1]
	require.Equal(t, 2, small.PairedBlocks)
	require.Equal(t, 1, *small.LostDelta)
	require.Equal(t, "fail", small.Outcome)
	require.Equal(t, 3, large.PairedBlocks)
	require.Equal(t, -10, *large.LostDelta)
	require.Equal(t, "pass", large.Outcome)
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
