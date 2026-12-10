package callharness

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

const (
	baselineWindow            = time.Second
	freshnessDeadline         = 2 * time.Second
	freshnessStabilityWindow  = 3 * time.Second
	contentWindowMargin       = 250 * time.Millisecond
	contentSettleWindow       = 500 * time.Millisecond
	baselineMinSamples        = 10
	baselineSpreadLimit       = 20 * time.Millisecond
	freshnessTolerance        = 10 * time.Millisecond
	freshnessSustainedUnits   = 3
	freshnessLateWindowUnits  = 10
	freshnessLateWindowLimit  = 3
	freshnessLatePercentLimit = 10
	freshnessAbsoluteCeiling  = 50 * time.Millisecond
	freshnessLiveLatenessCap  = 200 * time.Millisecond
)

// MetricVerdict separates trust from an observed failure. Unknown metrics must
// not mask failures in other trusted metrics. Reasons explains either result.
type MetricVerdict struct {
	Trusted, Failed bool
	Reasons         []string
}

// EventMeasurement separates interruption, missing content, content age and
// decoded recovery. All times use the caller clock, not RTP timestamps.
// Pause retains the existing per-kind MoveTrackReport.Gap.
// Loss counts successful sends in [Start-250ms, max(End,MediaResumedAt)+250ms).
// Lost means no valid complete return by ObservedUntil: hangup, or the saved
// summary horizon for an event whose bounded history expired. Returns
// after SettledAt are late, separately from loss. Hangup before SettledAt makes
// loss unknown. Duplicate/reordered returns count once. Nearby event windows
// can overlap; never sum their losses. Video loss does not depend on decoding.
// FirstContent classifies the first decoded frame after resume. Prior complete
// receipt before Start means cache, regardless of who replays the frame.
// FirstNewContent skips those prior receipts. Its classes are keyframe (PLI/FIR
// requested at/after Start), outage media (sent from WindowStart until resume
// with latency above baseline p95+tolerance), natural keyframe (a keyframe
// restarting a broken decode chain without a post-event request), or live.
// Ticket #27 passes its first-new-content gate only for "outage media"; a
// natural keyframe wait does not pass it. Ordinary in-flight frames are live.
// FirstNewFrame is event-to-decode for that new content. FirstLiveFrame retains
// event-to-decode for the first frame sent at/after MediaResumedAt.
// Each verdict applies to one metric. Inconclusive is informational: at least
// one metric is unknown. Failed means at least one trusted metric failed.
// Missing resume/decoded content/recovery are failures, not uncertainty.
// Conflicting payload identities fail the affected video metrics, including
// when their observation window or another metric is inconclusive.
type EventMeasurement struct {
	ContentLoss                                                   ContentLossEvidence
	FirstContentIdentity, FirstNewContentIdentity                 uint64
	VideoExpected                                                 bool
	AudioPause, VideoPause                                        time.Duration
	WindowStart, WindowEnd, SettledAt, ObservedUntil              time.Duration
	SettleWindow                                                  time.Duration
	LostAudio, LateAudio                                          time.Duration
	LostVideoFrames, LateVideoFrames                              int
	AudioLoss, VideoLoss                                          MetricVerdict
	Audio, Video                                                  FreshnessReport
	MediaResumedAt                                                time.Duration
	ResumeVerdict                                                 MetricVerdict
	FirstLiveFrame, FirstNewFrame                                 time.Duration
	FirstContent, FirstNewContent                                 string
	FirstContentPictureID, FirstNewContentPictureID               uint16
	FirstContentSentAt, FirstNewContentSentAt                     time.Duration
	FirstContentVerdict, FirstNewContentVerdict, FirstLiveVerdict MetricVerdict
	DecodedFrames                                                 int
	DecodedSamples                                                int
	Inconclusive, Failed                                          bool
	Reasons                                                       []string
}

// FreshnessReport uses one latency sample per unique returned content unit:
// arrival minus send time (video arrival is completion of all frame packets).
// BaselineMedian and BaselineP95 use units received in the preceding 1s whose
// sends also precede the event. After a preceding takeover, the window starts
// no earlier than that event's measured audio/video recovery, or its end/resume
// if recovery failed. A failed event cannot truncate every later baseline.
// BaselineStart records the actual window start. Ten samples are required;
// p95-minus-median must be <=20ms. PeakLatency includes every post-event
// cache/outage return,
// even repeated content. Repeats cannot add samples or confirm recovery, but
// a stale repeat interrupts a run of fresh units.
// Recovery is evaluated only through EvaluationEnd: event start plus
// RecoveryLimit (default 2s) and StabilityWindow (default 3s), clipped at the
// next event/hangup. StabilityObserved measures the observed portion after
// Start+RecoveryLimit. A shortened window is inconclusive, unless a known
// absolute-latency or identity failure applies. Later units do not affect this
// event, including its peak.
// BackToBaseline is the start of the last fresh run confirmed by three unique
// units. Any post-resume receipt sent before resume breaks the run, regardless
// of latency. After a candidate run starts, 3 or more late returns in any 10
// consecutive eligible live returns break it. At window end, more than 10%
// late returns since the final candidate start also break it. LateWindowUnits,
// LateWindowLimit and LatePercentLimit record these rules. Fresh duplicates
// cannot improve confirmation or dilute either budget. LiveUnits/LateLiveUnits
// count eligible post-resume returns across the whole evaluation. Short live
// lateness streaks remain diagnostics, independently of the budget verdict.
// Any live return later than baseline p95 + LiveLatenessCap (default 200ms)
// breaks recovery, including duplicates, inside the evaluation window.
// JitterUnits and JitterMaxExcess report
// their count and maximum excess over baseline p95+tolerance. Repeats cannot
// confirm recovery. LastAboveTolerance records the last above-threshold unit.
// No recovery at window end, or recovery after RecoveryLimit, fails a trusted
// metric. FirstBaseline* retain the first call baseline; LastingLag flags a
// relative median/p95 above that trusted baseline by more than tolerance.
// LastingLag is diagnostic-only: small-sample p95 changes do not gate.
// AbsoluteLag fails when the trusted first baseline median exceeds the
// configurable AbsoluteLatencyCeiling (50ms by default for in-process/LAN).
// Freshness measures content age independently of whether it decoded.
type FreshnessReport struct {
	Verdict                                            MetricVerdict
	RecoveryLimit, StabilityWindow, EvaluationEnd      time.Duration
	StabilityObserved                                  time.Duration
	AbsoluteLatencyCeiling, LiveLatenessCap            time.Duration
	AbsoluteLag                                        bool
	LateWindowUnits, LateWindowLimit, LatePercentLimit int
	LiveUnits, LateLiveUnits                           int
	JitterUnits                                        int
	JitterMaxExcess                                    time.Duration
	FirstBaselineTrusted                               bool
	LastAboveTolerance                                 time.Duration
	FirstBaselineSamples                               int
	FirstBaselineMedian, FirstBaselineP95              time.Duration
	LastingLag                                         bool
	BaselineStart                                      time.Duration
	BaselineSamples, PostEventSamples                  int
	BaselineMedian, BaselineP95                        time.Duration
	PeakLatency, PeakAboveBaseline                     time.Duration
	BackToBaseline                                     time.Duration
	Recovered                                          bool
	Tolerance                                          time.Duration
	SustainedUnits                                     int
	SpreadLimit                                        time.Duration
}

// FreshnessPolicy configures event recovery attribution. Nonpositive values
// use defaults: 2s recovery, 3s stability, a 50ms absolute median ceiling,
// and a 200ms live lateness cap above baseline p95.
// Set the ceiling per call for a different network latency profile.
// RecoveryLimit is explicit through CallOptions.Freshness and retained on the
// report. Buffered-takeover acceptance (#27) uses 2s without race via
// RequireFreshnessRecovered. Existing phase-1 scenarios only report freshness,
// with or without race. Defaults and measured recovery times never change
// under the race detector.
type FreshnessPolicy struct {
	RecoveryLimit, StabilityWindow          time.Duration
	AbsoluteLatencyCeiling, LiveLatenessCap time.Duration
}

// EvaluationWindow is the full event observation duration, applying defaults.
func (p FreshnessPolicy) EvaluationWindow() time.Duration {
	p = p.defaults()
	return p.RecoveryLimit + p.StabilityWindow
}

func (p FreshnessPolicy) defaults() FreshnessPolicy {
	if p.RecoveryLimit <= 0 {
		p.RecoveryLimit = freshnessDeadline
	}
	if p.StabilityWindow <= 0 {
		p.StabilityWindow = freshnessStabilityWindow
	}
	if p.AbsoluteLatencyCeiling <= 0 {
		p.AbsoluteLatencyCeiling = freshnessAbsoluteCeiling
	}
	if p.LiveLatenessCap <= 0 {
		p.LiveLatenessCap = freshnessLiveLatenessCap
	}
	return p
}

type contentUnit struct {
	traceOrdinal             uint32
	at, duration, returnedAt time.Duration
	identity                 string
	ordinal                  int // measurement-view identity; zero uses the string fallback
	written                  bool
	replayed                 bool
}

type videoAssemblyKey struct {
	track     *trackRecord
	pictureID uint16
	timestamp uint32
}

type contentPacketSpan struct{ first, last uint16 }

func (s contentPacketSpan) contains(seq uint16) bool {
	return uint16(seq-s.first) <= uint16(s.last-s.first)
}

type contentAssembly struct {
	bytes        int
	lastAt       time.Duration
	parts        map[uint16][]byte
	starts, ends map[uint16]bool
	completed    []contentPacketSpan
}

// completeSpan finds an exact source payload in one contiguous transmission.
// A replay may keep its timestamp but use new sequence numbers. Retain start
// and marker candidates so its fragments cannot be mixed with a partial old
// transmission, even when the new marker arrives first.
func (a *contentAssembly) completeSpan(expected string) (contentPacketSpan, bool) {
	for first := range a.starts {
		for last := range a.ends {
			n := int(uint16(last-first)) + 1
			if n > len(a.parts) {
				continue
			}
			var data []byte
			complete := true
			for i := 0; i < n; i++ {
				part, ok := a.parts[first+uint16(i)] //nolint:gosec // RTP sequence wraps intentionally
				if !ok {
					complete = false
					break
				}
				data = append(data, part...)
				if len(data) > len(expected) {
					complete = false
					break
				}
			}
			if complete && string(data) == expected {
				return contentPacketSpan{first: first, last: last}, true
			}
		}
	}
	return contentPacketSpan{}, false
}

func (a *contentAssembly) finish(span contentPacketSpan) {
	a.completed = append(a.completed, span)
	for seq := range a.parts {
		if span.contains(seq) {
			a.bytes -= len(a.parts[seq])
			delete(a.parts, seq)
		}
	}
	for seq := range a.starts {
		if span.contains(seq) {
			delete(a.starts, seq)
		}
	}
	for seq := range a.ends {
		if span.contains(seq) {
			delete(a.ends, seq)
		}
	}
	if len(a.parts) == 0 {
		a.parts, a.starts, a.ends = nil, nil, nil
	}
}

// returnedVideo measures completeness separately from the arrival-order decoder
// used by phase 1. It accepts reordered fragments and exact duplicates, and
// checks the reassembled payload against the send identified by PictureID.
// Idle assemblies expire after one second; before a distributed call outlives
// its retention, only completed ones do. Fixed count/fragment limits apply.
// The epoch trailer makes (PictureID, payload) unique across source wraps.
func (r *recorder) returnedVideo(track *trackRecord, pkt *rtp.Packet, at time.Duration) {
	var desc codecs.VP8Packet
	payload, err := desc.Unmarshal(pkt.Payload)
	// Pion omits the descriptor extension for PictureID 0. Exact payload
	// comparison still disambiguates that first frame in these bounded calls.
	if err != nil {
		return
	}
	source, ok := r.sentVideoFrames[desc.PictureID]
	if !ok {
		return
	}
	key := videoAssemblyKey{track: track, pictureID: desc.PictureID, timestamp: pkt.Timestamp}
	a := r.contentAssemblies[key]
	if a == nil {
		if len(r.contentAssemblies) >= 4*maxAssemblyFrames {
			var oldest videoAssemblyKey
			oldestAt := at
			for key, candidate := range r.contentAssemblies {
				if candidate.lastAt <= oldestAt {
					oldest, oldestAt = key, candidate.lastAt
				}
			}
			delete(r.contentAssemblies, oldest)
			r.historyStart = max(r.historyStart, oldestAt)
		}
		a = &contentAssembly{parts: make(map[uint16][]byte), starts: make(map[uint16]bool), ends: make(map[uint16]bool)}
		r.contentAssemblies[key] = a
	}
	a.lastAt = at
	for _, span := range a.completed {
		if span.contains(pkt.SequenceNumber) {
			return
		}
	}
	if a.parts == nil {
		a.parts = make(map[uint16][]byte)
		a.starts, a.ends = make(map[uint16]bool), make(map[uint16]bool)
	}
	if previous, ok := a.parts[pkt.SequenceNumber]; ok {
		if !bytes.Equal(previous, payload) {
			r.contentIdentityErrors++
		}
		return
	}
	if len(a.parts) >= maxAssemblyPackets || len(a.completed) >= maxAssemblyPackets || a.bytes+len(payload) > maxAssemblyBytes {
		delete(r.contentAssemblies, key)
		r.contentIdentityErrors++
		return
	}
	a.parts[pkt.SequenceNumber] = bytes.Clone(payload)
	a.bytes += len(payload)
	if desc.S == 1 && desc.PID == 0 {
		a.starts[pkt.SequenceNumber] = true
	}
	if pkt.Marker {
		a.ends[pkt.SequenceNumber] = true
	}
	span, complete := a.completeSpan(source.data)
	if !complete {
		return
	}
	if source.returnedAt == 0 {
		source.returnedAt = at
		r.sentVideoFrames[desc.PictureID] = source
		r.videoReturns = append(r.videoReturns, evidenceRef{at: at, video: desc.PictureID, generation: source.identity})
	} else {
		unit := source.unit()
		unit.returnedAt, unit.identity, unit.replayed = at, strconv.FormatUint(source.identity, 10)+":"+strconv.FormatUint(uint64(desc.PictureID), 10), true
		r.repeatedVideoReturns = r.appendRepeat(r.repeatedVideoReturns, unit)
	}
	a.finish(span)
}

func (r *recorder) eventMeasurement(move MoveReport, limit, baselineFloor time.Duration) EventMeasurement {
	return r.measureEvent(move, limit, baselineFloor, false)
}

// Classification evaluations share the production yardstick. Raw denominator
// windows are computed once for the published point, not repeatedly per cell.
func (r *recorder) classificationMeasurement(move MoveReport, limit, baselineFloor time.Duration) EventMeasurement {
	return r.measureEvent(move, limit, baselineFloor, true)
}
func (r *recorder) measureEvent(move MoveReport, limit, baselineFloor time.Duration, classificationOnly bool) EventMeasurement {
	m := EventMeasurement{WindowStart: max(0, move.Start-contentWindowMargin), SettleWindow: contentSettleWindow, MediaResumedAt: move.Recovery.MediaResumedAt, ObservedUntil: r.hungUpAt, VideoExpected: r.sentVideo.Frames > 0 || r.sentVideo.SSRC != 0}
	for _, track := range move.Tracks {
		switch track.Kind {
		case kindAudio:
			m.AudioPause = track.Gap
		case kindVideo:
			m.VideoPause = track.Gap
		}
	}
	if move.Kind != "takeover" {
		for _, track := range r.tracks {
			first := sort.Search(len(track.arrivals), func(i int) bool { return track.arrivals[i] >= move.End })
			for _, at := range track.arrivals[first:] {
				if at >= move.End && at < limit {
					if m.MediaResumedAt == 0 || at < m.MediaResumedAt {
						m.MediaResumedAt = at
					}
					break
				}
			}
		}
	}
	m.WindowEnd = max(move.End, m.MediaResumedAt) + contentWindowMargin
	m.SettledAt = m.WindowEnd + m.SettleWindow
	m.AudioLoss, m.VideoLoss = MetricVerdict{Trusted: true}, MetricVerdict{Trusted: true}
	if r.hungUpAt < m.SettledAt {
		m.AudioLoss.untrust("content settle window truncated by hangup")
		m.VideoLoss.untrust("content settle window truncated by hangup")
	}
	var audio, video []contentUnit
	if r.prepared != nil {
		audio, video = r.prepared.audio.sent, r.prepared.video.sent
	} else {
		for identity, u := range r.sentAudioUnits {
			if u.written {
				u.identity = identity
				audio = append(audio, u)
			}
		}
		for identity, f := range r.sentVideoFrames {
			if f.written {
				u := f.unit()
				u.identity = strconv.FormatUint(f.identity, 10) + ":" + strconv.FormatUint(uint64(identity), 10)
				video = append(video, u)
			}
		}
	}
	if len(audio) == 0 {
		m.AudioLoss.untrust("no identified sent audio")
	}
	if m.VideoExpected && len(video) == 0 {
		m.VideoLoss.untrust("no identified sent video")
	}
	lossAudio, lossVideo := audio, video
	if classificationOnly && r.prepared != nil {
		lossAudio = r.indexedUnits(false, false, m.WindowStart, m.WindowEnd)
		lossVideo = r.indexedUnits(true, false, m.WindowStart, m.WindowEnd)
	}
	for _, u := range lossAudio {
		if missingInWindow(u, m) {
			m.LostAudio += u.duration
		} else if lateInWindow(u, m) {
			m.LateAudio += u.duration
		}
	}
	for _, u := range lossVideo {
		if missingInWindow(u, m) {
			m.LostVideoFrames++
		} else if lateInWindow(u, m) {
			m.LateVideoFrames++
		}
	}
	m.AudioLoss.Failed = m.AudioLoss.Trusted && m.LostAudio > 0
	m.VideoLoss.Failed = m.VideoLoss.Trusted && m.LostVideoFrames > 0
	if m.AudioLoss.Failed {
		m.AudioLoss.Reasons = append(m.AudioLoss.Reasons, "sent audio never returned")
	}
	if m.VideoLoss.Failed {
		m.VideoLoss.Reasons = append(m.VideoLoss.Reasons, "sent video never returned complete")
	}
	if !classificationOnly {
		m.ContentLoss = r.contentLossEvidence(move, m, audio, video, baselineFloor)
	}
	if classificationOnly && r.prepared != nil {
		lower := min(move.Start, max(0, move.Start-baselineWindow, baselineFloor))
		upper := min(limit, move.Start+r.freshnessPolicy.EvaluationWindow())
		audio = r.indexedUnits(false, true, lower, upper)
		video = r.indexedUnits(true, true, lower, upper)
	} else {
		audio = append(slices.Clone(audio), r.repeatedAudioReturns...)
		video = append(slices.Clone(video), r.repeatedVideoReturns...)
	}
	audioWork, videoWork := &freshnessWorkspace{}, &freshnessWorkspace{}
	if r.prepared != nil {
		audioWork, videoWork = &r.prepared.audioWork, &r.prepared.videoWork
	}
	audioWork.ordered, videoWork.ordered = classificationOnly && r.prepared != nil, classificationOnly && r.prepared != nil
	m.Audio = r.measureFreshnessCell(audio, move.Start, m.MediaResumedAt, limit, baselineFloor, audioWork)
	if m.VideoExpected {
		m.Video = r.measureFreshnessCell(video, move.Start, m.MediaResumedAt, limit, baselineFloor, videoWork)
	} else {
		m.Video.Verdict.Trusted = true
	}
	for _, track := range r.tracks {
		freshness := &m.Audio
		if track.kind == kindVideo {
			freshness = &m.Video
		}
		for _, at := range track.unmatchedTimes {
			if at >= freshness.BaselineStart && at <= freshness.EvaluationEnd {
				freshness.Verdict.untrust("returned content identity unavailable in freshness window")
				break
			}
		}
	}
	m.ResumeVerdict = MetricVerdict{Trusted: true, Failed: m.MediaResumedAt == 0}
	if m.ResumeVerdict.Failed {
		m.ResumeVerdict.Reasons = []string{"media resume not observed before limit"}
	}
	m.FirstContentVerdict, m.FirstNewContentVerdict, m.FirstLiveVerdict = MetricVerdict{Trusted: true}, MetricVerdict{Trusted: true}, MetricVerdict{Trusted: true}
	if m.VideoExpected {
		seenDecoded := map[time.Duration]bool{}
		var frames []frameMark
		if classificationOnly && r.prepared != nil {
			frames = r.prepared.frames
		} else {
			for _, track := range r.tracks {
				if track.video != nil {
					frames = append(frames, track.video.frames...)
				}
			}
			slices.SortFunc(frames, func(a, b frameMark) int { return cmp.Compare(a.at, b.at) })
		}
		if classificationOnly {
			first := sort.Search(len(frames), func(i int) bool { return frames[i].at >= m.MediaResumedAt })
			frames = frames[first:]
		}
		for _, frame := range frames {
			if classificationOnly && (frame.at >= limit || (m.FirstContent != "" && m.FirstNewContent != "" && m.FirstLiveFrame > 0)) {
				break
			}
			if m.MediaResumedAt == 0 || !frame.decodable || frame.at < m.MediaResumedAt || frame.at >= limit {
				continue
			}
			if frame.source.at == 0 {
				if m.FirstContent == "" {
					m.FirstContent = "unknown"
					m.FirstContentVerdict.untrust("first decoded content identity unavailable")
				}
				if m.FirstNewContent == "" {
					m.FirstNewContentVerdict.untrust("decoded content identity unavailable before first new content")
				}
				if m.FirstLiveFrame == 0 {
					m.FirstLiveVerdict.untrust("decoded content identity unavailable before first live content")
				}
				continue
			}
			if !frame.repeated && !seenDecoded[frame.source.at] {
				m.DecodedFrames++
				seenDecoded[frame.source.at] = true
			}
			prior := frame.source.returnedAt >= frame.source.at && frame.source.returnedAt > 0 && frame.source.returnedAt < move.Start
			class := classifyContent(frame, move.Start, m.WindowStart, m.MediaResumedAt, m.Video)
			if m.FirstContent == "" {
				m.FirstContent = class
				m.FirstContentPictureID = frame.pictureID
				m.FirstContentIdentity = frame.source.identity
				m.FirstContentSentAt = frame.source.at
			}
			if !frame.repeated && !prior && m.FirstNewContent == "" {
				m.FirstNewContent = class
				m.FirstNewFrame = frame.at - move.Start
				m.FirstNewContentPictureID = frame.pictureID
				m.FirstNewContentIdentity = frame.source.identity
				m.FirstNewContentSentAt = frame.source.at
			}
			if !frame.repeated && frame.source.at >= m.MediaResumedAt && m.FirstLiveFrame == 0 {
				m.FirstLiveFrame = frame.at - move.Start
			}
		}
		if m.FirstContent == "" {
			m.FirstContentVerdict.fail("no decoded frame after resume before limit")
		}
		if m.FirstNewContent == "" {
			m.FirstNewContentVerdict.fail("no decoded new content after resume before limit")
		}
		if m.FirstLiveFrame == 0 {
			m.FirstLiveVerdict.fail("no decoded frame sent after media resumed before limit")
		}
		// Latency distinguishes normal in-flight live content from outage replay.
		// Keyframe provenance and prior receipt remain known with a noisy baseline.
		if !m.Video.baselineTrusted() {
			if m.FirstContent == "live" || m.FirstContent == "outage media" {
				m.FirstContentVerdict.untrust("video baseline cannot distinguish live from outage media")
			}
			if m.FirstNewContent == "live" || m.FirstNewContent == "outage media" {
				m.FirstNewContentVerdict.untrust("video baseline cannot distinguish live from outage media")
			}
		}
	}
	if max(0, move.Start-baselineWindow) < r.historyStart {
		for _, verdict := range []*MetricVerdict{&m.AudioLoss, &m.VideoLoss, &m.Audio.Verdict, &m.Video.Verdict, &m.ResumeVerdict, &m.FirstContentVerdict, &m.FirstNewContentVerdict, &m.FirstLiveVerdict} {
			verdict.untrust("event history expired before observation")
		}
	}
	if m.VideoExpected && r.recording.DecodeEvery > 0 {
		m.DecodedSamples = r.eventDecodedSamples(move.Start, limit)
		failure := r.eventDecodeFailure(move.Start, limit)
		if failure == DecodeInvalid {
			for _, verdict := range []*MetricVerdict{&m.FirstContentVerdict, &m.FirstNewContentVerdict, &m.FirstLiveVerdict} {
				verdict.Trusted = true
				verdict.fail("online decoder reported invalid bitstream")
			}
		} else if m.DecodedSamples < minimumDecodedSamples || failure == DecodeUnavailable {
			for _, verdict := range []*MetricVerdict{&m.FirstContentVerdict, &m.FirstNewContentVerdict, &m.FirstLiveVerdict} {
				if m.DecodedSamples < minimumDecodedSamples {
					verdict.untrust("too few online decoded samples")
				} else {
					verdict.untrust("online decode samples unavailable or dropped")
				}
			}
		}
	}
	r.failIdentityMetrics(&m)
	m.ContentLoss.Event.Audio.Trusted = m.ContentLoss.Event.Audio.Trusted && m.AudioLoss.Trusted
	m.ContentLoss.Event.Video.Trusted = m.ContentLoss.Event.Video.Trusted && m.VideoLoss.Trusted
	m.updateJudgment()
	return m
}

// Identity conflicts prove corruption independently of timing/coverage. A
// known failure remains trusted even if another quantity is unmeasurable.
func (r *recorder) failIdentityMetrics(m *EventMeasurement) {
	if r.contentIdentityErrors == 0 {
		return
	}
	const reason = "conflicting video content identities"
	for _, v := range []*MetricVerdict{&m.VideoLoss, &m.Video.Verdict, &m.FirstContentVerdict, &m.FirstNewContentVerdict, &m.FirstLiveVerdict} {
		v.Trusted, v.Failed = true, true
		if !slices.Contains(v.Reasons, reason) {
			v.Reasons = append(v.Reasons, reason)
		}
	}
}

func classifyContent(frame frameMark, start, windowStart, resumed time.Duration, f FreshnessReport) string {
	source := frame.source
	if source.returnedAt > 0 && source.returnedAt >= source.at && source.returnedAt < start {
		return "cache"
	}
	if source.pli && source.requestedAt >= start {
		return "keyframe"
	}
	arrived := frame.receivedAt
	if arrived == 0 {
		arrived = frame.at
		if source.returnedAt >= resumed && source.returnedAt <= frame.at {
			arrived = source.returnedAt
		}
	}
	if source.at >= windowStart && source.at < resumed && arrived-source.at > f.BaselineP95+f.Tolerance {
		return "outage media"
	}
	if frame.restartsDecodeChain {
		return "natural keyframe"
	}
	return "live"
}

func missingInWindow(unit contentUnit, m EventMeasurement) bool {
	until := m.ObservedUntil
	if until == 0 {
		until = m.SettledAt
	}
	return unit.at >= m.WindowStart && unit.at < m.WindowEnd && (unit.returnedAt == 0 || unit.returnedAt < unit.at || unit.returnedAt > until)
}

func lateInWindow(unit contentUnit, m EventMeasurement) bool {
	return unit.at >= m.WindowStart && unit.at < m.WindowEnd && unit.returnedAt >= unit.at && unit.returnedAt > m.SettledAt && unit.returnedAt <= m.ObservedUntil
}

func (v *MetricVerdict) untrust(reason string) {
	v.Trusted = false
	v.Reasons = append(v.Reasons, reason)
}
func (v *MetricVerdict) fail(reason string) { v.Failed = true; v.Reasons = append(v.Reasons, reason) }
func (v MetricVerdict) Summary() string {
	state := "pass"
	if !v.Trusted {
		state = "inconclusive"
	} else if v.Failed {
		state = "fail"
	}
	if len(v.Reasons) > 0 {
		state += " (" + strings.Join(v.Reasons, ", ") + ")"
	}
	return state
}

// MinimumConclusivePercent applies to every metric a scenario asserts. Unknown
// events do not count as passes; at least 80% must have trustworthy judgments.
const MinimumConclusivePercent = 80

func EnoughConclusive(conclusive, total int) bool {
	return total > 0 && conclusive*100 >= total*MinimumConclusivePercent
}
func (m EventMeasurement) LossConclusive() bool {
	return m.SettleWindow > 0 && m.AudioLoss.Trusted && m.VideoLoss.Trusted
}
func (m EventMeasurement) Conclusive() bool {
	if m.SettleWindow <= 0 {
		return false
	}
	for _, v := range []MetricVerdict{m.AudioLoss, m.VideoLoss, m.Audio.Verdict, m.Video.Verdict, m.ResumeVerdict, m.FirstContentVerdict, m.FirstNewContentVerdict, m.FirstLiveVerdict} {
		if !v.Trusted {
			return false
		}
	}
	return true
}

// ContentRecoveryFailed gates resume and decoded-content evidence, including
// identity conflicts, without applying a freshness acceptance limit. Phase-1
// crash scenarios use this gate and retain loss/coverage as separate checks.
// Lost outage content is expected in today's unbuffered crashes.
func (m EventMeasurement) ContentRecoveryFailed() bool {
	for _, v := range []MetricVerdict{m.ResumeVerdict, m.FirstContentVerdict, m.FirstNewContentVerdict, m.FirstLiveVerdict} {
		if v.Trusted && v.Failed {
			return true
		}
	}
	return false
}

// RecoveryFailed excludes loss, which is expected in today's unbuffered crashes.
func (m EventMeasurement) RecoveryFailed() bool {
	for _, v := range []MetricVerdict{m.ResumeVerdict, m.FirstContentVerdict, m.FirstNewContentVerdict, m.FirstLiveVerdict, m.Audio.Verdict, m.Video.Verdict} {
		if v.Trusted && v.Failed {
			return true
		}
	}
	return false
}
func (m *EventMeasurement) updateJudgment() {
	m.Inconclusive, m.Failed = false, false
	m.Reasons = nil
	for _, metric := range []struct {
		name string
		v    MetricVerdict
	}{{"audio loss", m.AudioLoss}, {"video loss", m.VideoLoss}, {"audio freshness", m.Audio.Verdict}, {"video freshness", m.Video.Verdict}, {"resume", m.ResumeVerdict}, {"first content", m.FirstContentVerdict}, {"first new content", m.FirstNewContentVerdict}, {"first live", m.FirstLiveVerdict}} {
		m.Inconclusive = m.Inconclusive || !metric.v.Trusted
		m.Failed = m.Failed || metric.v.Trusted && metric.v.Failed
		for _, reason := range metric.v.Reasons {
			m.Reasons = append(m.Reasons, metric.name+": "+reason)
		}
	}
}

// A measurement view owns this scratch space. Reuse it across interval cells;
// published reports contain only values, never references to these buffers.
type identityVisits struct{ seen, post, counted uint64 }

type freshnessKey struct {
	start, resumed, limit, firstReturn time.Duration
	units                              int
}

type freshnessWorkspace struct {
	ordered                 bool
	cache                   map[freshnessKey]FreshnessReport
	baseline                []time.Duration
	post                    []contentUnit
	seen, seenPost, counted map[string]uint64
	generation              uint64
	visits                  []identityVisits
	ordinals                map[string]int
}

// Floors between adjacent returns select the same baseline and post-event
// units. Cache that exact computation, then retain the requested BaselineStart
// in the published value. No classification cell or evaluation is omitted.
func (r *recorder) measureFreshnessCell(units []contentUnit, start, resumed, limit, floor time.Duration, work *freshnessWorkspace) FreshnessReport {
	if !work.ordered {
		return measureFreshnessWithWorkspace(units, start, resumed, limit, floor, work, r.freshnessPolicy)
	}
	key := freshnessKey{start: start, resumed: resumed, limit: limit, units: len(units)}
	if len(units) > 0 {
		key.firstReturn = units[0].returnedAt
	}
	if f, ok := work.cache[key]; ok {
		f.BaselineStart = max(0, start-baselineWindow, floor)
		return f
	}
	f := measureFreshnessWithWorkspace(units, start, resumed, limit, floor, work, r.freshnessPolicy)
	if work.cache == nil {
		work.cache = make(map[freshnessKey]FreshnessReport)
	}
	f.Verdict.Reasons = slices.Clip(f.Verdict.Reasons)
	work.cache[key] = f
	return f
}

func measureFreshness(units []contentUnit, start, resumed, limit, baselineFloor time.Duration, policies ...FreshnessPolicy) FreshnessReport {
	return measureFreshnessWithWorkspace(units, start, resumed, limit, baselineFloor, &freshnessWorkspace{}, policies...)
}
func measureFreshnessWithWorkspace(units []contentUnit, start, resumed, limit, baselineFloor time.Duration, work *freshnessWorkspace, policies ...FreshnessPolicy) FreshnessReport {
	policy := FreshnessPolicy{}.defaults()
	if len(policies) > 0 {
		policy = policies[0].defaults()
	}
	f := FreshnessReport{RecoveryLimit: policy.RecoveryLimit, StabilityWindow: policy.StabilityWindow, EvaluationEnd: min(limit, start+policy.RecoveryLimit+policy.StabilityWindow), BaselineStart: max(0, start-baselineWindow, baselineFloor), Tolerance: freshnessTolerance, SustainedUnits: freshnessSustainedUnits, SpreadLimit: baselineSpreadLimit, LateWindowUnits: freshnessLateWindowUnits, LateWindowLimit: freshnessLateWindowLimit, LatePercentLimit: freshnessLatePercentLimit, AbsoluteLatencyCeiling: policy.AbsoluteLatencyCeiling, LiveLatenessCap: policy.LiveLatenessCap}
	f.StabilityObserved = max(0, f.EvaluationEnd-start-f.RecoveryLimit)
	baseline, post := work.baseline[:0], work.post[:0]
	if work.seen == nil {
		work.seen, work.seenPost, work.counted = map[string]uint64{}, map[string]uint64{}, map[string]uint64{}
	}
	work.generation++
	generation := work.generation
	seen, seenPost := work.seen, work.seenPost
	if !work.ordered {
		slices.SortFunc(units, func(a, b contentUnit) int { return cmp.Compare(a.returnedAt, b.returnedAt) })
	}
	for i, unit := range units {
		if unit.returnedAt == 0 || unit.returnedAt < unit.at {
			continue
		}
		if unit.identity == "" {
			unit.identity = strconv.Itoa(i)
			unit.ordinal = work.ordinals[unit.identity]
		} else if unit.ordinal == 0 {
			// Published point measurements mix indexed sends with raw repeats.
			// Resolve both to the same identity before deduplicating observations.
			unit.ordinal = work.ordinals[unit.identity]
		}
		var seenBefore bool
		if unit.ordinal > 0 && unit.ordinal < len(work.visits) {
			seenBefore = work.visits[unit.ordinal].seen == generation
		} else {
			seenBefore = seen[unit.identity] == generation
		}
		if !seenBefore && !unit.replayed && unit.returnedAt >= f.BaselineStart && unit.returnedAt < start && unit.at < start {
			baseline = append(baseline, unit.returnedAt-unit.at)
		}
		if unit.ordinal > 0 && unit.ordinal < len(work.visits) {
			work.visits[unit.ordinal].seen = generation
		} else {
			seen[unit.identity] = generation
		}
		if unit.returnedAt >= start && unit.returnedAt <= f.EvaluationEnd {
			f.PeakLatency = max(f.PeakLatency, unit.returnedAt-unit.at)
			post = append(post, unit)
			var newPost bool
			if unit.ordinal > 0 && unit.ordinal < len(work.visits) {
				newPost = work.visits[unit.ordinal].post != generation
				work.visits[unit.ordinal].post = generation
			} else {
				newPost = seenPost[unit.identity] != generation
				seenPost[unit.identity] = generation
			}
			if newPost {
				f.PostEventSamples++
			}
		}
	}
	f.BaselineSamples = len(baseline)
	slices.Sort(baseline)
	if len(baseline) > 0 {
		f.BaselineMedian = baseline[len(baseline)/2]
		f.BaselineP95 = baseline[(95*len(baseline)+99)/100-1]
	}
	f.FirstBaselineSamples, f.FirstBaselineMedian, f.FirstBaselineP95 = f.BaselineSamples, f.BaselineMedian, f.BaselineP95
	var runStart time.Duration
	sustained, lateLive := 0, 0
	var lateExcess time.Duration
	flushJitter := func() {
		if lateLive > 0 && lateLive < f.SustainedUnits {
			f.JitterUnits += lateLive
			f.JitterMaxExcess = max(f.JitterMaxExcess, lateExcess)
		}
		lateLive, lateExcess = 0, 0
	}
	var recent [freshnessLateWindowUnits]bool
	recentNext, recentLate, runLive, runLate := 0, 0, 0, 0
	resetRun := func() {
		sustained, runStart, recentNext, recentLate, runLive, runLate = 0, 0, 0, 0, 0, 0
		recent = [freshnessLateWindowUnits]bool{}
	}
	counted := work.counted
	count := func(u contentUnit) {
		if u.ordinal > 0 && u.ordinal < len(work.visits) {
			work.visits[u.ordinal].counted = generation
		} else {
			counted[u.identity] = generation
		}
	}
	wasCounted := func(u contentUnit) bool {
		if u.ordinal > 0 && u.ordinal < len(work.visits) {
			return work.visits[u.ordinal].counted == generation
		}
		return counted[u.identity] == generation
	}
	for _, unit := range post {
		latency := unit.returnedAt - unit.at
		excess := latency - f.BaselineP95 - f.Tolerance
		if excess > 0 {
			f.LastAboveTolerance = unit.returnedAt - start
		}
		if resumed == 0 || unit.returnedAt < resumed {
			continue
		}
		switch {
		case unit.at < resumed:
			flushJitter()
			resetRun()
			count(unit)
			continue
		case latency-f.BaselineP95 > f.LiveLatenessCap:
			flushJitter()
			resetRun()
			count(unit)
			f.LiveUnits++
			f.LateLiveUnits++
			continue
		case excess > 0:
			lateLive++
			lateExcess = max(lateExcess, excess)

		default:
			flushJitter()
			if wasCounted(unit) || unit.replayed {
				continue
			}
			if sustained == 0 {
				runStart = unit.returnedAt - start
			}
			sustained++
		}
		count(unit)
		f.LiveUnits++
		late := excess > 0
		if late {
			f.LateLiveUnits++
		}
		if sustained == 0 {
			continue
		}
		runLive++
		if recent[recentNext] {
			recentLate--
		}
		recent[recentNext] = late
		recentNext = (recentNext + 1) % len(recent)
		if late {
			recentLate++
			runLate++
		}
		if recentLate >= f.LateWindowLimit {
			resetRun()
		}
	}
	flushJitter()
	f.Recovered = resumed > 0 && sustained >= f.SustainedUnits && runLate*100 <= runLive*f.LatePercentLimit
	if f.Recovered {
		f.BackToBaseline = runStart
	}
	f.PeakAboveBaseline = max(0, f.PeakLatency-f.BaselineP95)
	f.FirstBaselineTrusted = f.baselineTrusted()
	f.updateVerdict()
	work.baseline, work.post = baseline, post
	return f
}

func (f FreshnessReport) baselineTrusted() bool {
	return f.BaselineSamples >= baselineMinSamples && f.BaselineP95-f.BaselineMedian <= f.SpreadLimit
}

func (f *FreshnessReport) updateVerdict() {
	f.Verdict = MetricVerdict{Trusted: true}
	if f.StabilityObserved < f.StabilityWindow {
		f.Verdict.untrust(fmt.Sprintf("stability window truncated: observed %s, need %s", f.StabilityObserved, f.StabilityWindow))
	}
	if f.BaselineSamples < baselineMinSamples {
		f.Verdict.Trusted = false
		f.Verdict.Reasons = append(f.Verdict.Reasons, fmt.Sprintf("baseline has %d samples (need %d)", f.BaselineSamples, baselineMinSamples))
	}
	if f.BaselineP95-f.BaselineMedian > f.SpreadLimit {
		f.Verdict.Trusted = false
		f.Verdict.Reasons = append(f.Verdict.Reasons, "baseline p95-minus-median exceeds 20ms")
	}
	if f.AbsoluteLatencyCeiling <= 0 {
		f.AbsoluteLatencyCeiling = freshnessAbsoluteCeiling
	}
	f.AbsoluteLag = f.FirstBaselineTrusted && f.FirstBaselineSamples >= baselineMinSamples && f.FirstBaselineMedian > f.AbsoluteLatencyCeiling
	if f.AbsoluteLag {
		// The absolute failure is known even if post-event stability was truncated.
		f.Verdict.Trusted = true
		f.Verdict.fail(fmt.Sprintf("AbsoluteLag: first baseline median %s exceeds %s", f.FirstBaselineMedian, f.AbsoluteLatencyCeiling))
	}
	f.LastingLag = f.FirstBaselineTrusted && f.FirstBaselineSamples >= baselineMinSamples && (f.BaselineMedian > f.FirstBaselineMedian+f.Tolerance || f.BaselineP95 > f.FirstBaselineP95+f.Tolerance)
	if f.Verdict.Trusted {
		switch {
		case !f.Recovered:
			f.Verdict.Failed = true
			f.Verdict.Reasons = append(f.Verdict.Reasons, "freshness not recovered before window end (need 3 unique units and live lateness within budget)")
		case f.BackToBaseline > f.RecoveryLimit:
			f.Verdict.Failed = true
			f.Verdict.Reasons = append(f.Verdict.Reasons, fmt.Sprintf("freshness recovery exceeds %s", f.RecoveryLimit))
		}
	}
}

func freshnessReasons(kind string, f FreshnessReport) []string {
	var reasons []string
	for _, reason := range f.Verdict.Reasons {
		reasons = append(reasons, kind+" "+reason)
	}
	return reasons
}

// Summary prints an event record with explicit units and measurement policy.
func (m EventMeasurement) Summary() string {
	if m.SettleWindow == 0 {
		return "inconclusive: event measurement not available"
	}
	state := "conclusive"
	if m.Failed {
		state = "failed"
	}
	if m.Inconclusive {
		state += "; inconclusive: " + strings.Join(m.Reasons, "; ")
	}
	return fmt.Sprintf("pause audio=%s video=%s; lost audio=%s video=%d frames; window=[%s,%s) settle=%s; freshness audio{%s} video{%s}; first_live=%s first_content=%s picture_id=%d sent_at=%s; first_new=%s new_decode=%s new_picture_id=%d new_sent_at=%s; late audio=%s video=%d frames observed_until=%s; trust audio_loss=%t video_loss=%t audio_fresh=%t video_fresh=%t first=%t new=%t live=%t resume=%t; verdict audio_loss=%s video_loss=%s first=%s new=%s live=%s resume=%s; %s",
		m.AudioPause, m.VideoPause, m.LostAudio, m.LostVideoFrames, m.WindowStart, m.WindowEnd, m.SettleWindow,
		m.Audio.summary(), m.Video.summary(), observedDuration(m.FirstLiveFrame, m.FirstLiveFrame > 0), m.FirstContent, m.FirstContentPictureID, m.FirstContentSentAt, m.FirstNewContent, observedDuration(m.FirstNewFrame, m.FirstNewContent != ""), m.FirstNewContentPictureID, m.FirstNewContentSentAt, m.LateAudio, m.LateVideoFrames, m.ObservedUntil, m.AudioLoss.Trusted, m.VideoLoss.Trusted, m.Audio.Verdict.Trusted, m.Video.Verdict.Trusted, m.FirstContentVerdict.Trusted, m.FirstNewContentVerdict.Trusted, m.FirstLiveVerdict.Trusted, m.ResumeVerdict.Trusted, m.AudioLoss.Summary(), m.VideoLoss.Summary(), m.FirstContentVerdict.Summary(), m.FirstNewContentVerdict.Summary(), m.FirstLiveVerdict.Summary(), m.ResumeVerdict.Summary(), state)
}

func (f FreshnessReport) summary() string {
	return fmt.Sprintf("live_lateness_cap=%s baseline_n=%d median=%s p95=%s peak=%s above_p95=%s back=%s tolerance=%s sustained=%d spread_limit=%s baseline_start=%s first_n=%d first_median=%s first_p95=%s first_trusted=%t lasting_lag=%t last_stale=%s recovery_limit=%s stability_window=%s evaluation_end=%s jitter_units=%d jitter_max_excess=%s stability_observed=%s late_window_units=%d late_window_limit=%d late_percent_limit=%d live_units=%d late_live_units=%d absolute_ceiling=%s absolute_lag=%t verdict=%s", f.LiveLatenessCap, f.BaselineSamples, f.BaselineMedian, f.BaselineP95, f.PeakLatency, f.PeakAboveBaseline, observedDuration(f.BackToBaseline, f.Recovered), f.Tolerance, f.SustainedUnits, f.SpreadLimit, f.BaselineStart, f.FirstBaselineSamples, f.FirstBaselineMedian, f.FirstBaselineP95, f.FirstBaselineTrusted, f.LastingLag, observedDuration(f.LastAboveTolerance, f.LastAboveTolerance > 0), f.RecoveryLimit, f.StabilityWindow, f.EvaluationEnd, f.JitterUnits, f.JitterMaxExcess, f.StabilityObserved, f.LateWindowUnits, f.LateWindowLimit, f.LatePercentLimit, f.LiveUnits, f.LateLiveUnits, f.AbsoluteLatencyCeiling, f.AbsoluteLag, f.Verdict.Summary())
}

func observedDuration(d time.Duration, observed bool) string {
	if !observed {
		return "not observed"
	}
	return d.String()
}
