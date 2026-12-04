package lifetimejudge

import (
	"github.com/relaishq/relais/internal/operatorgates/observe"
	"github.com/relaishq/relais/pkg/callharness"
)

// BoundaryMetric identifies a newly trusted metric on its planned move row.
type BoundaryMetric struct {
	Metric string   `json:"metric"`
	Causes []string `json:"causes"`
}

const (
	labelVaries    = "classification-varies-with-clock-interval"
	durationBounds = "duration-bounds-uncertain"
)

func labelOnlyCauses(reasons []string) []string {
	if len(reasons) == 0 || len(reasons) > 2 || observe.TimingCause(reasons[0]) != labelVaries {
		return nil
	}
	if len(reasons) == 1 {
		return []string{labelVaries}
	}
	if observe.TimingCause(reasons[1]) == durationBounds {
		return []string{labelVaries, durationBounds}
	}
	return nil
}

// SettleBoundaryMove mirrors the 2026-11-14 owner decision for a bound planned
// move with a distributed window. judge-src keeps its own copy because its
// production files are hash-pinned. The caller's evidence stays intact.
func SettleBoundaryMove(m callharness.MoveReport) (callharness.MoveReport, []BoundaryMetric) {
	v := &m.Measurement
	var rows []BoundaryMetric
	for _, metric := range []struct {
		name    string
		verdict *callharness.MetricVerdict
	}{
		{"first_content", &v.FirstContentVerdict},
		{"first_new_content", &v.FirstNewContentVerdict},
	} {
		if !metric.verdict.Trusted {
			if causes := labelOnlyCauses(metric.verdict.Reasons); causes != nil {
				metric.verdict.Trusted = true
				rows = append(rows, BoundaryMetric{Metric: metric.name, Causes: causes})
			}
		}
	}
	if len(rows) == 0 {
		return m, rows
	}
	v.Inconclusive = false
	for _, verdict := range []callharness.MetricVerdict{
		v.AudioLoss, v.VideoLoss, v.Audio.Verdict, v.Video.Verdict,
		v.ResumeVerdict, v.FirstContentVerdict, v.FirstNewContentVerdict, v.FirstLiveVerdict,
	} {
		if !verdict.Trusted {
			v.Inconclusive = true
			break
		}
	}
	if v.Inconclusive || m.Distributed.WindowOutcome != "inconclusive" {
		return m, rows
	}
	for _, reason := range m.Distributed.Causes {
		if cause := observe.TimingCause(reason); cause != labelVaries && cause != durationBounds {
			return m, rows
		}
	}
	d := *m.Distributed
	d.WindowOutcome, d.Outcome = "pass", "pass"
	m.Distributed = &d
	return m, rows
}
