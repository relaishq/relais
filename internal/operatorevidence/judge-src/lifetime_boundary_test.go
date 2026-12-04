package main

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/operatorevidence/lifetimejudge"
	"github.com/relaishq/relais/pkg/callharness"
)

func TestLifetimeMoveSettlementMatchesPinnedRule(t *testing.T) {
	const label = "classification changes within event-time interval; width=6ms"
	const bounds = "duration=[347ms,353ms]; event interval width=6ms"
	const extra = "no decoded new content after resume before limit"
	trusted := callharness.MetricVerdict{Trusted: true}
	verdict := func(reasons ...string) callharness.MetricVerdict {
		return callharness.MetricVerdict{Reasons: reasons}
	}
	type testCase struct {
		name               string
		first, newContent  callharness.MetricVerdict
		window             string
		windowCauses       []string
		untrustedFreshness bool
		untrusted          string // one non-content verdict left untrusted
	}
	var cases []testCase
	for _, tc := range []testCase{
		{"all trusted", trusted, trusted, "pass", nil, false, ""},
		{"one reason", verdict(label), trusted, "inconclusive", []string{label}, false, ""},
		{"two reasons", trusted, verdict(label, bounds), "inconclusive", []string{label, bounds}, false, ""},
		{"both metrics", verdict(label), verdict(label, bounds), "inconclusive", []string{label, bounds}, false, ""},
		{"no reason", verdict(), trusted, "inconclusive", nil, false, ""},
		{"extra cause", verdict(label, extra), trusted, "inconclusive", []string{label, extra}, false, ""},
		{"wrong order", verdict(bounds, label), trusted, "inconclusive", []string{label, bounds}, false, ""},
		{"three reasons", verdict(label, bounds, extra), trusted, "inconclusive", []string{label, bounds, extra}, false, ""},
		{"window with extra cause", verdict(label), trusted, "inconclusive", []string{label, extra}, false, ""},
		{"untrusted freshness", verdict(label), trusted, "inconclusive", []string{label}, true, ""},
		{"window already pass", verdict(label), trusted, "pass", nil, false, ""},
		{"window already fail", trusted, verdict(label), "fail", []string{extra}, false, ""},
		{"inconclusive window without causes", verdict(label), trusted, "inconclusive", nil, false, ""},
	} {
		cases = append(cases, tc)
	}
	for _, name := range []string{"AudioLoss", "VideoLoss", "Video", "Resume", "FirstLive"} {
		cases = append(cases, testCase{"untrusted " + name, verdict(label), trusted, "inconclusive", []string{label}, false, name})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := func() callharness.MoveReport {
				m := callharness.MoveReport{Kind: "move", Distributed: &callharness.DistributedMeasurement{
					Mapped: true, Causes: slices.Clone(tc.windowCauses), WindowOutcome: tc.window, Outcome: tc.window,
				}}
				v := &m.Measurement
				v.AudioLoss, v.VideoLoss = trusted, trusted
				v.Audio.Verdict, v.Video.Verdict = trusted, trusted
				v.Audio.Verdict.Trusted = !tc.untrustedFreshness
				v.FirstLiveVerdict, v.ResumeVerdict = trusted, trusted
				v.FirstContentVerdict, v.FirstNewContentVerdict = tc.first, tc.newContent
				v.FirstContentVerdict.Reasons = slices.Clone(tc.first.Reasons)
				v.FirstNewContentVerdict.Reasons = slices.Clone(tc.newContent.Reasons)
				switch tc.untrusted {
				case "AudioLoss":
					v.AudioLoss.Trusted = false
				case "VideoLoss":
					v.VideoLoss.Trusted = false
				case "Video":
					v.Video.Verdict.Trusted = false
				case "Resume":
					v.ResumeVerdict.Trusted = false
				case "FirstLive":
					v.FirstLiveVerdict.Trusted = false
				}
				v.Inconclusive = !tc.first.Trusted || !tc.newContent.Trusted || tc.untrustedFreshness || tc.untrusted != ""
				return m
			}
			want := report()
			var rows []lifetimejudge.BoundaryMetric
			for _, metric := range boundaryMetrics(&want) {
				if !metric.verdict.Trusted && onlyLabelDiffers(*metric.verdict) {
					row := lifetimejudge.BoundaryMetric{Metric: metric.name}
					for _, reason := range metric.verdict.Reasons {
						row.Causes = append(row.Causes, timingCause(reason))
					}
					rows = append(rows, row)
				}
			}
			settleBoundaryTakeover(&want)
			got, gotRows := lifetimejudge.SettleBoundaryMove(report())
			require.Equal(t, want, got)
			require.Equal(t, rows, gotRows)
		})
	}
}
