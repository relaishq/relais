package lifetimejudge

import (
	"math"
	"slices"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
)

type MoveRow struct {
	Included        bool                                    `json:"included"`
	Failure         string                                  `json:"failure,omitempty"`
	Excluded        string                                  `json:"excluded,omitempty"`
	Window          string                                  `json:"window,omitempty"`
	Gaps            map[string]callharness.DurationInterval `json:"gaps,omitempty"`
	BoundaryMetrics []BoundaryMetric                        `json:"boundaryMetrics,omitempty"`
}

type MoveSummary struct {
	MemoryMiB int                         `json:"memoryMiB,omitempty"` // absent for all sizes
	Expected  int                         `json:"expected"`
	Included  int                         `json:"included"`
	Outcome   string                      `json:"outcome"`
	Pool      callharness.DistributedPool `json:"observedPool"`
}

func clockMatches(c *Clock, event *callharness.DistributedEvent, d *callharness.DistributedMeasurement) bool {
	if c == nil || c.ControlOffset == nil || !c.ControlOffset.Valid() || c.DriftPPM == nil || len(c.Probes) == 0 || !d.Mapped {
		return false
	}
	tracker, err := callharness.NewClockTracker(*c.DriftPPM)
	if err != nil {
		return false
	}
	for _, p := range c.Probes {
		if tracker.Add(p) != nil {
			return false
		}
	}
	matches := func(server time.Time, recorded callharness.TimeInterval) bool {
		got, err := tracker.Map(server, *c.ControlOffset)
		return err == nil && got.Earliest.Equal(recorded.Earliest) && got.Latest.Equal(recorded.Latest)
	}
	return matches(event.Start, d.Start) && matches(event.End, d.End)
}

// The possible baseline contains every guaranteed interval with multiplicity.
func validGap(g callharness.DistributedGap) bool {
	bounds := g.EventGap
	if bounds.Lower < 0 || bounds.Upper <= 0 || bounds.Upper < bounds.Lower || !g.HasBaselineSamples() {
		return false
	}
	counts := map[time.Duration]int{}
	for _, v := range g.BaselinePossible {
		if v < 0 || v > math.MaxInt64-50*time.Millisecond {
			return false
		}
		counts[v]++
	}
	for _, v := range g.BaselineCertain {
		if counts[v] == 0 {
			return false
		}
		counts[v]--
	}
	return true
}

// Called only for a receipt bound to the planned trial and caller.
func moveEvidence(t Trial, r Receipt, observed bool) (*MoveRow, *callharness.MoveReport) {
	if r.Status == "failed" && r.Move == nil {
		return &MoveRow{Failure: "planned move failed before completion", Excluded: "no move observation"}, nil
	}
	if r.Move == nil || r.Identity.Session == "" || r.Identity.Epoch == 0 {
		return nil, nil
	}
	m := *r.Move
	row := moveRow(t, r.Identity, &m, observed)
	return &row, &m.Report
}

func moveRow(t Trial, id Identity, m *Move, observed bool) MoveRow {
	row := MoveRow{}
	expected := callharness.OperationIdentity{RunID: id.RunID, OperationID: t.ID, SessionID: id.Session, Worker: t.Worker, Epoch: id.Epoch}
	if m.Report.Kind != "move" || m.Report.Identity == nil || *m.Report.Identity != expected {
		row.Excluded = "missing bound caller move"
		return row
	}
	event, d := m.Report.Receipt, m.Report.Distributed
	if event == nil || event.Identity != expected || event.Kind != "move" || event.Result.Kind != "move" || event.Result.ID != id.Session || event.Result.From != t.Worker {
		row.Excluded = "missing bound control receipt"
		return row
	}
	if m.Report.Lost || event.Result.Lost {
		row.Failure = "call lost"
	}
	if d != nil {
		row.Window = d.WindowOutcome
		if row.Window == "fail" || d.AudioLoss.Trusted && d.AudioLoss.Failed || d.VideoLoss.Trusted && d.VideoLoss.Failed {
			row.Failure = "caller window or server loss"
		}
	}
	if event.Uncertain || event.Result.Error != "" || m.Report.Error != "" || event.Result.To != t.Successor ||
		m.OwnerAfter != t.Successor || m.EpochAfter <= id.Epoch || m.SuccessorInvocation == "" || m.SuccessorInvocation == id.Invocation ||
		m.Moves == nil || *m.Moves != 1 || m.Takeovers == nil || *m.Takeovers != 0 || m.SourceCallsAfter == nil || *m.SourceCallsAfter != 0 {
		row.Excluded = "unconfirmed planned transfer"
		return row
	}
	if m.Remaining == nil {
		row.Excluded = "missing source deadline receipt"
		return row
	}
	if *m.Remaining <= 0 {
		row.Failure = "source deadline reached"
	}
	if event.End.Before(event.Start) || !event.Start.Equal(event.Result.Start) || !event.End.Equal(event.Result.End) ||
		d == nil || !clockMatches(m.Clock, event, d) {
		row.Excluded = "missing or inconsistent event clock"
		return row
	}
	row.Gaps = map[string]callharness.DurationInterval{}
	for _, g := range d.Gaps {
		_, repeat := row.Gaps[g.Kind]
		if (g.Kind != "audio" && g.Kind != "video") || repeat || !validGap(g) {
			row.Excluded = "invalid track evidence"
			return row
		}
		row.Gaps[g.Kind] = g.EventGap
		if g.EventGap.Lower >= 2*time.Second {
			row.Failure = "caller pause reaches 2s"
		}
	}
	if len(row.Gaps) != 2 {
		row.Excluded = "missing audio or video gap"
		return row
	}
	var metrics []BoundaryMetric
	if observed {
		m.Report, metrics = SettleBoundaryMove(m.Report)
	}
	window := m.Report.Distributed.WindowOutcome
	if (window != "pass" && window != "fail" && window != "inconclusive") ||
		(window == "pass" && (!d.AudioLoss.Trusted || !d.VideoLoss.Trusted)) {
		row.Excluded = "missing caller window verdict"
	} else {
		row.Included = true
		row.Window = window
		row.BoundaryMetrics = metrics
	}
	return row
}

func summarizeMoves(rows []Row, reports map[string]callharness.MoveReport, size int) (MoveSummary, []callharness.MoveReport) {
	var included []callharness.MoveReport
	s := MoveSummary{MemoryMiB: size}
	var failed bool
	for _, row := range rows {
		if row.Phase != "move" || size != 0 && row.MemoryMiB != size {
			continue
		}
		s.Expected++
		if row.Move != nil {
			failed = failed || row.Move.Failure != ""
			if row.Move.Included {
				included = append(included, reports[row.ID])
			}
		}
	}
	s.Included = len(included)
	s.Pool = callharness.JudgeDistributedMoves(included)
	slices.Sort(s.Pool.Causes) // deterministic serialization when both tracks fail
	s.Outcome = s.Pool.Outcome
	// A percentile over a subset answers a different population question.
	if s.Included != s.Expected {
		s.Outcome = "inconclusive"
		for _, track := range s.Pool.Tracks {
			failed = failed || track.FailsAbsoluteLimit(s.Expected)
		}
	}
	if failed {
		s.Outcome = "fail"
	}
	return s, included
}
