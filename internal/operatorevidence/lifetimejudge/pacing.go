package lifetimejudge

import (
	"slices"
	"time"
)

// WindowStart maps the beginning of this capture onto the run timeline.
// Offsets use the capture's local clock. Indices include RTP rollover.
type Capture struct {
	WindowStart time.Time       `json:"windowStart"`
	TrialID     string          `json:"trialId"`
	Session     string          `json:"session"`
	Epoch       uint64          `json:"epoch"`
	SSRC        uint32          `json:"ssrc"`
	Duration    time.Duration   `json:"durationNs"`
	Continuous  bool            `json:"continuous"` // capture active throughout, no clock step
	Indices     []uint64        `json:"indices"`
	Offsets     []time.Duration `json:"offsetsNs"` // SentAt or decrypted arrival, relative to local window start
}

type Pacing struct {
	// Inclusive emitted sequence range expected in this window at both taps.
	First           *uint64        `json:"firstIndex"`
	Last            *uint64        `json:"lastIndex"`
	Egress          Capture        `json:"egress"`
	Caller          Capture        `json:"caller"`
	SkippedFrames   *int           `json:"skippedFrames"`
	SendLatenessP99 *time.Duration `json:"sendLatenessP99Ns"`
	Saturated       *bool          `json:"saturated"`
}

type Spacing struct {
	Complete     bool            `json:"complete"`
	Packets      int             `json:"packets"`
	Intervals    int             `json:"intervals"`
	Missing      uint64          `json:"missingEvents"`
	Duplicates   int             `json:"duplicates"`
	Signed       []time.Duration `json:"spacingMinus20msNs"`
	AbsoluteP50  *time.Duration  `json:"absoluteP50Ns"`
	AbsoluteP95  *time.Duration  `json:"absoluteP95Ns"`
	AbsoluteP99  *time.Duration  `json:"absoluteP99Ns"`
	WorstSpacing time.Duration   `json:"worstSpacingNs"`
	FirstOffset  *time.Duration  `json:"firstOffsetNs"`
	QuietTail    *time.Duration  `json:"quietTailNs"`
}

type PacingRow struct {
	Egress Spacing `json:"egress"`
	Caller Spacing `json:"caller"`
	// Unique packets observed leaving the worker but absent at the caller.
	Lost            *int           `json:"lostAfterEgress"`
	SkippedFrames   *int           `json:"skippedFrames"`
	SendLatenessP99 *time.Duration `json:"sendLatenessP99Ns"`
	Saturated       *bool          `json:"saturated"`
}

type PacingScore struct {
	Complete       bool           `json:"complete"`
	Outcome        string         `json:"outcome"`
	EgressP95Delta *time.Duration `json:"egressAbsoluteP95MinusHostNs"`
	CallerP95Delta *time.Duration `json:"callerAbsoluteP95MinusHostNs"`
	EgressP99Delta *time.Duration `json:"egressAbsoluteP99MinusHostNs"`
	CallerP99Delta *time.Duration `json:"callerAbsoluteP99MinusHostNs"`
	LostDelta      *int           `json:"lostDelta"`
}

type SizeComparison struct {
	MemoryMiB    int `json:"memoryMiB"`
	PairedBlocks int `json:"pairedBlocks"`
	PacingScore
}

type Comparison struct {
	Block       int    `json:"block"`
	MemoryMiB   int    `json:"memoryMiB"`
	HostTrial   string `json:"hostTrial"`
	WorkerTrial string `json:"workerTrial"`
	PacingScore
}

// Windows use their own scheduled starts. Mark both sides of an ordering
// conflict so two overlapping minutes cannot qualify as separate samples.
func pacingSchedule(rows []Row) map[Slot]*Row {
	windows := make(map[Slot]*Row)
	for i := range rows {
		if rows[i].Phase == "pacing" {
			windows[rows[i].Slot] = &rows[i]
		}
	}
	exclude := func(r *Row) {
		if r.Status == "observed" {
			r.Status = "invalid pacing schedule"
		}
	}
	var earlier []*Row
	for index, slot := range pacingSlots() {
		row := windows[slot]
		position := index%3 + 1
		if row.Position == nil {
			row.Position = &position
		}
		if row.Duration == nil {
			row.Duration = new(time.Minute)
		}
		if *row.Position != position || *row.Duration != time.Minute || row.ScheduledStart == nil || row.ScheduledStart.IsZero() {
			exclude(row)
			continue
		}
		for _, prev := range earlier {
			if prev.ScheduledStart.Add(time.Minute).After(*row.ScheduledStart) {
				exclude(prev)
				exclude(row)
			}
		}
		earlier = append(earlier, row)
	}
	return windows
}

// Pool actual intervals within each observation point, never across block
// boundaries. Loss is additive over the disjoint blocks.
type pacingSamples struct {
	egress, caller []time.Duration
	lost           int
	impaired       bool
}

func (s *pacingSamples) add(p *PacingRow) {
	for _, d := range p.Egress.Signed {
		s.egress = append(s.egress, max(d, -d))
	}
	for _, d := range p.Caller.Signed {
		s.caller = append(s.caller, max(d, -d))
	}
	s.lost += *p.Lost
	s.impaired = s.impaired || *p.Saturated || *p.SkippedFrames > 0
}

func comparePacing(hosts, workers []Row) (PacingScore, bool) {
	score := PacingScore{Outcome: "inconclusive"}
	var host, worker pacingSamples
	for i, h := range hosts {
		w := workers[i]
		if h.Status != "observed" || w.Status != "observed" {
			return score, false
		}
		host.add(h.Pacing)
		worker.add(w.Pacing)
	}
	deltas := func(host, worker []time.Duration) (*time.Duration, *time.Duration) {
		if len(host) == 0 || len(worker) == 0 {
			return nil, nil
		}
		slices.Sort(host)
		slices.Sort(worker)
		p95 := *rank(worker, 95) - *rank(host, 95)
		p99 := *rank(worker, 99) - *rank(host, 99)
		return &p95, &p99
	}
	score.EgressP95Delta, score.EgressP99Delta = deltas(host.egress, worker.egress)
	score.CallerP95Delta, score.CallerP99Delta = deltas(host.caller, worker.caller)
	score.Complete = score.EgressP99Delta != nil && score.CallerP99Delta != nil
	lost := worker.lost - host.lost
	score.LostDelta = &lost
	if host.impaired || worker.impaired || len(host.egress) == 0 || len(host.caller) == 0 {
		return score, false
	}
	overTolerance := func(delta *time.Duration) bool { return delta != nil && *delta > 5*time.Millisecond }
	if lost > 0 || overTolerance(score.EgressP99Delta) || overTolerance(score.CallerP99Delta) {
		score.Outcome = "fail"
	} else if score.Complete {
		score.Outcome = "pass"
	}
	return score, true
}

func spacing(c Capture, first, last uint64, id Identity) Spacing {
	s := Spacing{Packets: len(c.Offsets), Missing: last - first + 1}
	seen := map[uint64]bool{}
	if c.TrialID != id.TrialID || c.Session != id.Session || c.Epoch != id.Epoch || c.SSRC == 0 || c.Duration != time.Minute || c.Indices == nil || c.Offsets == nil || len(c.Indices) != len(c.Offsets) {
		return s
	}
	var absolute []time.Duration
	var previous time.Duration
	for i, at := range c.Offsets {
		index := c.Indices[i]
		if index < first || index > last || at < 0 || at >= c.Duration || (i > 0 && at < c.Offsets[i-1]) {
			return s
		}
		if seen[index] {
			s.Duplicates++
			continue
		}
		if len(seen) > 0 {
			interval := at - previous
			delta := interval - 20*time.Millisecond
			s.Signed = append(s.Signed, delta)
			absolute = append(absolute, max(delta, -delta))
			s.WorstSpacing = max(s.WorstSpacing, interval)
			s.Intervals++
		}
		seen[index] = true
		s.Missing--
		previous = at
	}
	if len(seen) > 0 {
		firstOffset, tail := c.Offsets[0], c.Duration-previous
		s.FirstOffset, s.QuietTail = &firstOffset, &tail
	}
	if len(absolute) > 0 {
		slices.Sort(absolute)
		s.AbsoluteP50, s.AbsoluteP95, s.AbsoluteP99 = rank(absolute, 50), rank(absolute, 95), rank(absolute, 99)
	}
	s.Complete = c.Continuous && s.Duplicates == 0
	return s
}

func judgePacing(p *Pacing, id Identity, scheduled *time.Time) (*PacingRow, bool) {
	if p == nil || p.First == nil || p.Last == nil || *p.Last < *p.First || *p.Last >= 1<<48 {
		return nil, false
	}
	e := spacing(p.Egress, *p.First, *p.Last, id)
	c := spacing(p.Caller, *p.First, *p.Last, id)
	row := &PacingRow{Egress: e, Caller: c, SkippedFrames: p.SkippedFrames, SendLatenessP99: p.SendLatenessP99, Saturated: p.Saturated}
	if p.Egress.SSRC != p.Caller.SSRC ||
		scheduled == nil || scheduled.IsZero() || !p.Egress.WindowStart.Equal(*scheduled) || !p.Caller.WindowStart.Equal(*scheduled) {
		return row, false
	}
	if e.Complete && c.Complete && e.Missing == 0 {
		// Every expected index was sent. Both taps contain only unique
		// indices in that range, even if no packet reached the caller.
		lost := e.Packets - c.Packets
		row.Lost = &lost
	}
	return row, row.Lost != nil && p.SkippedFrames != nil && *p.SkippedFrames >= 0 && p.SendLatenessP99 != nil && *p.SendLatenessP99 >= 0 && p.Saturated != nil
}
