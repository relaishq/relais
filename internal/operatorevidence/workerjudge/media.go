package workerjudge

import (
	"sort"
	"time"

	"github.com/relaishq/relais/internal/loadgen"
	"github.com/relaishq/relais/internal/operatorevidence/relayjudge"
	"github.com/relaishq/relais/internal/operatorgates/observe"
	"github.com/relaishq/relais/pkg/callharness"
)

func positive(n *int) bool { return n != nil && *n > 0 }

var origin = time.Unix(0, 0).UTC()

const newCallMinimumService = 30 * time.Second

// Assumed Part W loss limits, applied independently to each track.
const (
	lossWindowBefore      = time.Second
	lossWindowAfter       = 2 * time.Second
	settledPerAllowedLoss = 2000
)

func (j caseJudge) samples() []loadgen.Stats {
	g := j.c.Generator
	if !j.bound(g.Binding, "generator") || len(g.Samples) == 0 || observe.Numbers(g.Samples) != nil {
		return nil
	}
	stats := make([]loadgen.Stats, 0, len(g.Samples))
	for _, s := range g.Samples {
		if s.At <= 0 || s.Interval <= 0 || s.At < s.Interval || s.CPU == nil || s.P99 == nil || s.Max == nil || *s.Max < *s.P99 || s.Sent == 0 || s.Skipped == nil {
			return nil
		}
		stats = append(stats, loadgen.Stats{At: origin.Add(s.At), Interval: s.Interval, CPUPerGOMAXPROCS: *s.CPU, IntervalLateness: loadgen.Lateness{P99: *s.P99, Max: *s.Max}, IntervalPacing: loadgen.Pacing{SentFrames: s.Sent, SkippedFrames: *s.Skipped}})
	}
	return stats
}

type window struct {
	start, end, baseline Bounds
	actual               bool
}

func bounded(b *Bounds) bool {
	return b != nil && b.Lower > 0 && b.Lower <= b.Upper && int64(b.Upper) <= observe.MaxInteger
}

func eventWindow(h Handoff, path string) *window {
	if !bounded(h.Request) || !bounded(h.Completion) || h.Request.Lower > h.Completion.Lower {
		return nil
	}
	w := window{start: Bounds{Lower: h.Request.Lower, Upper: h.Completion.Upper}, end: *h.Completion, baseline: *h.Request}
	actual := path == "move" && h.Origin == "control-move" && h.OriginProcess != "" && h.OriginProcess == h.Control ||
		path == "takeover" && h.Origin == "worker-kill" && h.OriginProcess != "" && h.OriginProcess == h.From.Process
	if actual && h.ActualStart != nil {
		if !bounded(h.ActualStart) || h.ActualStart.Lower < h.Request.Lower || h.ActualStart.Upper > h.Completion.Lower {
			return nil
		}
		w.start, w.baseline, w.actual = *h.ActualStart, *h.ActualStart, true
	} else if path == "move" {
		return nil
	}
	return &w
}

func (j caseJudge) media(id CallID, row *Row, samples []loadgen.Stats) {
	var call *Call
	for i := range j.c.Calls {
		c := &j.c.Calls[i]
		if c.ID.Ordinal != id.Ordinal {
			continue
		}
		if call != nil || c.ID != id || !j.bound(c.Binding, "caller") {
			row.add(uncertain, "caller-binding")
			return
		}
		call = c
	}
	if call == nil {
		row.add(uncertain, "caller-missing")
		return
	}
	t := call.Transport
	if call.FinalPeer == "" || t == nil || !t.Complete || t.Reconnects == nil || t.Renegotiations == nil || t.Restarts == nil || t.IntegrityErrors == nil || observe.Numbers(t) != nil {
		row.add(uncertain, "transport-evidence")
	}
	if call.FinalPeer != "" && call.FinalPeer != id.Peer || t != nil && (positive(t.Reconnects) || positive(t.Renegotiations) || positive(t.Restarts)) {
		row.add(fail, "peer-changed")
	}
	if t != nil && positive(t.IntegrityErrors) {
		row.add(fail, "media-integrity")
	}
	if !call.HungUp {
		row.add(uncertain, "hangup-unconfirmed")
	}
	if call.Started <= 0 || call.Hangup <= call.Started || int64(call.Hangup) > observe.MaxInteger {
		row.add(uncertain, "caller-span")
		return
	}
	h := j.c.Handoff
	var w *window
	if j.bound(h.Binding, "handoff") && len(j.c.Actions) == 1 && h.Action != "" && h.Action == j.c.Actions[0].ID && h.Control == j.c.Before.Control && (h.Path == "move" || h.Path == "takeover") {
		w = eventWindow(h, h.Path)
	}
	if w == nil {
		row.add(uncertain, "event-clock")
	}
	isNew := row.Role == "new"
	if isNew && (call.Placement != "ordinary" || w != nil && call.Started <= w.end.Upper) {
		row.add(uncertain, "unpinned-placement")
	}
	var from, to time.Time
	if !isNew && w != nil {
		if call.Started > w.baseline.Lower-time.Second || call.Hangup <= w.end.Upper {
			row.add(uncertain, "caller-window")
		}
		from, to = origin.Add(w.start.Lower-time.Second), origin.Add(w.end.Upper)
	}
	generatorOK := len(samples) > 0 && samples[0].At.Add(-samples[0].Interval).Sub(origin) <= call.Started && relayjudge.CheckGeneratorWindow(samples, origin.Add(call.Started), origin.Add(call.Hangup), from, to)
	if !generatorOK {
		row.add(uncertain, "caller-generator")
	}
	for i, track := range []*Track{call.Audio, call.Video} {
		kind := []string{"audio", "video"}[i]
		result := judgeTrack(kind, track, call, row, w, samples, generatorOK)
		if i == 0 {
			row.Audio = result
		} else {
			row.Video = result
		}
		for _, cause := range result.Causes {
			row.add(result.Outcome, kind+"-"+cause)
		}
	}
	row.judgeHold(call, w)
	if row.Path == "takeover" && w != nil && w.actual && row.Video.FirstLive > 0 {
		// The first post-completion frame may be later than the first frame
		// sent after the kill. Bound both possible kill endpoints.
		if call.Video != nil && call.Video.Complete && row.Video.Outcome == pass {
			lo, hi := time.Duration(0), time.Duration(0)
			for _, live := range call.Video.Live {
				if live.Sent >= w.start.Lower && (lo == 0 || live.Received < lo) {
					lo = live.Received
				}
				if live.Sent >= w.start.Upper && (hi == 0 || live.Received < hi) {
					hi = live.Received
				}
			}
			if lo > 0 && hi > 0 {
				row.KillToLive = &Bounds{Lower: max(0, lo-w.start.Upper), Upper: hi - w.start.Lower}
			}
		}
	}
}

// Measure the time both tracks carry identified media with answered consent.
func (row *Row) judgeHold(call *Call, w *window) {
	isNew := row.Role == "new"
	resumed := max(row.Audio.FirstLive, row.Video.FirstLive)
	minimumHold := 60 * time.Second
	if isNew {
		minimumHold = newCallMinimumService
		// A confirmed scheduled end bounds the possible service time even
		// if another receipt is missing. A late first return can tighten
		// that bound when its complete track passed the media checks.
		firstPossible := call.Started
		for _, track := range []TrackResult{row.Audio, row.Video} {
			if track.Outcome == pass {
				firstPossible = max(firstPossible, track.FirstLive)
			}
		}
		if call.HungUp && call.PlannedHangup && call.Hangup-firstPossible < minimumHold {
			row.add(fail, "service-too-short")
		}
	} else if w != nil {
		resumed = max(resumed, w.end.Upper)
	}
	serviceStart := resumed
	consent := call.Consent
	if isNew && consent != nil {
		serviceStart = max(resumed, consent.First)
	}
	if (isNew || w != nil) && (resumed == 0 || row.Audio.LastLiveSent-serviceStart < minimumHold || row.Video.LastLiveSent-serviceStart < minimumHold) {
		row.add(uncertain, "live-hold")
	}
	if consent == nil {
		row.add(uncertain, "consent-evidence")
	} else {
		excused, listed := unansweredConsent(consent, call, row.Path, w)
		answersComplete := consent.Answers >= 2 && listed && consent.Answers+excused == consent.Requests
		withinCall := consent.First >= call.Started && consent.Last >= consent.First && consent.Last <= call.Hangup
		beforeEvent := isNew || w == nil || consent.First < w.start.Lower
		if !answersComplete || !withinCall || !beforeEvent {
			row.add(uncertain, "consent-evidence")
		} else {
			row.ConsentHold = max(0, consent.Last-serviceStart)
			if resumed == 0 || row.ConsentHold < minimumHold {
				row.add(uncertain, "consent-hold")
			}
		}
	}
}

// unansweredConsent reports whether the caller listed every unanswered
// request, in order and within the call, and counts those excused: a request
// written entirely between the earliest possible kill and the latest bound on
// control completion of a takeover, when the dead owner cannot answer. Any
// other unanswered request leaves consent uncertain.
func unansweredConsent(c *Consent, call *Call, path string, w *window) (excused int, listed bool) {
	if c.Answers < 2 || c.Requests < c.Answers {
		return 0, false
	}
	if c.Requests == c.Answers {
		// Every request was answered: there is nothing to excuse, so recorder
		// completeness cannot change the verdict.
		return 0, len(c.Unanswered) == 0
	}
	if c.Incomplete || len(c.Unanswered) > MaxUnanswered || len(c.Unanswered) != c.Requests-c.Answers {
		return 0, false
	}
	previous := call.Started
	for _, send := range c.Unanswered {
		if send.Start < previous || send.End < send.Start || send.End > call.Hangup {
			return 0, false
		}
		previous = send.Start
		if path == "takeover" && w != nil && send.Start >= w.start.Lower && send.End <= w.end.Upper {
			excused++
		}
	}
	return excused, true
}

// A generator delay can shorten the measured gap. Saturation attribution is
// local to the caller and the interval. An unrelated bad sample cannot excuse
// a confirmed steady-state loss.
func generatorAt(samples []loadgen.Stats, a, b time.Duration) (saturated bool, stall time.Duration) {
	start, end := origin.Add(a), origin.Add(b)
	i := sort.Search(len(samples), func(i int) bool { return samples[i].At.After(start.Add(-time.Second)) })
	limit := loadgen.DefaultLimits().P99
	for ; i < len(samples); i++ {
		s := samples[i]
		if !s.At.Add(-s.Interval).Before(end) {
			// Samples can overlap slightly at the cadence tolerance.
			if s.At.Add(-s.Interval).After(end.Add(time.Second)) {
				break
			}
			continue
		}
		if s.At.After(start) && relayjudge.SaturatedSample(s) {
			saturated = true
		}
		if s.IntervalLateness.Max > limit {
			stall = max(stall, s.IntervalLateness.Max+20*time.Millisecond)
		}
	}
	return
}

// A missing event sample can invalidate the handoff while another interval
// of this call still has complete, unsaturated caller evidence.
func intervalQualified(samples []loadgen.Stats, start, end time.Duration) bool {
	a, b := origin.Add(start), origin.Add(end)
	return len(samples) > 0 && !samples[0].At.Add(-samples[0].Interval).After(a) &&
		relayjudge.CheckGeneratorWindow(samples, a, b, a, b)
}

func judgeTrack(kind string, t *Track, c *Call, row *Row, w *window, samples []loadgen.Stats, generatorOK bool) TrackResult {
	r := TrackResult{Verdict: accepted()}
	if t == nil || observe.Numbers(t) != nil {
		r.add(uncertain, "track-missing")
		return r
	}
	if !t.Complete || t.Arrivals == nil || t.Live == nil {
		r.add(uncertain, "history-incomplete")
	}
	r.Packets = len(t.Arrivals)
	last := c.Started
	for _, arrival := range t.Arrivals {
		if arrival < last || arrival > c.Hangup {
			r.add(uncertain, "arrival-order")
			return r
		}
		last = arrival
	}
	r.Tail = c.Hangup - last
	d := t.Delivery
	if d == nil || t.Written <= 0 {
		r.add(uncertain, "delivery-missing")
	} else {
		r.Returned, r.Settled = d.Returned, d.Sent
		if d.Sent+d.Unsettled != t.Written || d.Returned+d.Lost != d.Sent || len(d.LostAt)+d.LostOverflow != d.Lost {
			r.add(uncertain, "delivery-accounting")
		}
		if d.LostOverflow > 0 {
			r.add(fail, "lost-inventory-overflow")
		}
		outsideLosses := 0
		for _, lost := range d.LostAt {
			sat, _ := generatorAt(samples, lost, lost+500*time.Millisecond)
			if lost < c.Started || lost > c.Hangup-500*time.Millisecond || sat || !generatorOK && !intervalQualified(samples, lost, lost+500*time.Millisecond) {
				r.add(uncertain, "loss-unqualified")
			} else if w == nil || (lost >= w.start.Lower-lossWindowBefore && lost <= w.end.Upper+lossWindowAfter) {
				r.add(fail, "content-lost")
			} else {
				outsideLosses++
			}
		}
		budget := r.Settled / settledPerAllowedLoss
		r.BudgetedLosses = min(outsideLosses, budget)
		if outsideLosses > budget {
			r.add(fail, "content-loss-budget")
		}
	}
	affected := row.Role == "affected" && (row.Path == "move" || row.Path == "takeover") && w != nil

	hadBaseline := false
	start := c.Started
	if w != nil && row.Role != "new" {
		start = w.end.Upper
	}
	for _, live := range t.Live {
		if live.Sent < c.Started || live.Received < live.Sent || live.Received > c.Hangup || len(t.Arrivals) == 0 || live.Received < t.Arrivals[0] {
			r.add(uncertain, "content-order")
			continue
		}

		if w != nil && live.Received < w.start.Lower {
			hadBaseline = true
		}
		if live.Sent >= start {
			r.LastLiveSent = max(r.LastLiveSent, live.Sent)
			if r.FirstLive == 0 || live.Received < r.FirstLive {
				r.FirstLive = live.Received
			}
		}
	}
	if w != nil && row.Role != "new" && !hadBaseline {
		r.add(uncertain, "baseline-content")
	}
	if d != nil && (d.Returned == 0 && len(t.Live) > 0 || d.Returned > 0 && len(t.Arrivals) == 0) {
		r.add(uncertain, "content-accounting")
	}
	sending := t.LastWrite >= start && t.LastWrite <= c.Hangup && t.LastWrite >= r.LastLiveSent
	if !sending {
		r.add(uncertain, "send-coverage")
	}
	if r.FirstLive == 0 || r.Packets == 0 {
		if t.Complete && t.Arrivals != nil && t.Live != nil && sending && generatorOK && d != nil && t.Written > 0 && start < c.Hangup && (len(t.Live) == 0 || w != nil) {
			r.add(fail, "silent")
		} else {
			r.add(uncertain, "live-content-unproven")
		}
	}
	g := callharness.DistributedGap{Kind: kind}
	// Include the last arrival to hangup. It is a lower bound on a pause
	// still in progress at the end of the caller's observation.
	previous := c.Started
	for i := 0; i <= len(t.Arrivals); i++ {
		at := c.Hangup
		if i < len(t.Arrivals) {
			at = t.Arrivals[i]
		}
		gap := at - previous
		a := previous
		previous = at
		if i == 0 && len(t.Arrivals) > 0 {
			continue
		} // setup before first media
		sat, stall := generatorAt(samples, a, at)
		possible := affected && at > w.start.Lower && a <= w.end.Upper
		certain := possible && at > w.start.Upper && a <= w.end.Lower
		if possible {
			g.EventGap.Upper = max(g.EventGap.Upper, gap+stall)
			if certain {
				g.EventGap.Lower = max(g.EventGap.Lower, gap)
			}
		}
		if affected && i < len(t.Arrivals) {
			if a >= w.baseline.Lower-time.Second && at < w.baseline.Upper {
				g.BaselinePossible = append(g.BaselinePossible, gap)
			}
			if a >= w.baseline.Upper-time.Second && at < w.baseline.Lower {
				g.BaselineCertain = append(g.BaselineCertain, gap)
			}
		}
		// Every path requires a pause below two seconds. Its attribution
		// can remain unknown while the caller proves the interruption.
		if gap >= 2*time.Second && t.Complete && t.Arrivals != nil && t.Written > 0 && sending && t.LastWrite > a && !sat &&
			(generatorOK || intervalQualified(samples, a, at)) {
			r.add(fail, "pause-ceiling")
		}
		if certain || row.Role == "unknown" || row.Role == "affected" && !affected {
			continue
		}
		if !possible {
			r.Outside = max(r.Outside, gap)
		}
		if gap+stall <= callharness.MediaGapCeiling {
			continue
		}
		if possible || sat || !sending || !generatorOK && !intervalQualified(samples, a, at) || !t.Complete || t.Arrivals == nil || gap <= callharness.MediaGapCeiling {
			r.add(uncertain, "outside-gap-unproven")
		} else {
			r.add(fail, "outside-gap")
		}
	}
	if affected {
		r.Event = &g.EventGap
		r.Baseline = len(g.BaselineCertain)
		if r.Baseline < 10 || len(t.Arrivals) < 2 || t.Arrivals[0] >= w.baseline.Lower-time.Second || last <= w.end.Upper {
			r.add(uncertain, "baseline-coverage")
		}
		outcome, _ := callharness.JudgeObservedTrials([]callharness.MoveReport{{Kind: row.Path, Distributed: &callharness.DistributedMeasurement{WindowOutcome: pass, Gaps: []callharness.DistributedGap{g}}}})
		if outcome != pass {
			if !generatorOK || !sending || !t.Complete {
				outcome = uncertain
			}
			r.add(outcome, "handoff-gap")
		}
	}
	return r
}
