package callharness

import (
	"cmp"
	"context"
	"slices"
	"time"
)

// MediaHistory contains only timing and identity matches from this caller.
// Packet bytes, media content and transport credentials never leave the recorder.
type MediaHistory struct {
	Start                     time.Time
	Complete                  bool
	FirstConsent, LastConsent time.Duration
	Requests, Answers         uint64
	// Writes of requests still unanswered at hangup, in start order.
	// UnansweredIncomplete means the list may miss or misattribute one.
	Unanswered           []ConsentSend
	UnansweredIncomplete bool
	IdentityErrors       int
	Audio, Video         ObservedTrack
}

// ConsentSend brackets one consent request's UDP write.
type ConsentSend struct{ Start, End time.Duration }

type ObservedTrack struct {
	Arrivals  []time.Duration
	Returns   []ObservedReturn
	LastWrite time.Duration
}

type ObservedReturn struct{ Sent, Received time.Duration }

// PeerID identifies the actual Pion peer independently of its signaling session.
func (c *Call) PeerID() string { return c.pc.ID() }

// HangupWhileSending keeps live media flowing through the normal echo drain
// and final status read. The callback stops and joins the sender immediately
// before the recorder marks hangup, so both observations use the same boundary.
func (c *Call) HangupWhileSending(ctx context.Context, stopSending func()) (*Report, error) {
	return c.hangup(ctx, stopSending)
}

// MediaHistory returns a copy of the retained observations. Once the retention
// bound evicts anything, the caller cannot certify whole-call coverage.
func (c *Call) MediaHistory() MediaHistory {
	r := c.rec
	r.mu.Lock()
	defer r.mu.Unlock()
	m := MediaHistory{Start: r.start, Complete: r.historyStart == 0, IdentityErrors: r.contentIdentityErrors}
	for _, s := range r.consent {
		if s.responses > m.Answers {
			if m.FirstConsent == 0 {
				m.FirstConsent = s.at
			}
			m.LastConsent = s.at
		}
		m.Requests, m.Answers = s.requests, s.responses
	}
	for _, send := range r.consentOpen {
		m.Unanswered = append(m.Unanswered, send)
	}
	slices.SortFunc(m.Unanswered, func(a, b ConsentSend) int { return cmp.Compare(a.Start, b.Start) })
	// An answer whose request was never recorded matched nothing.
	m.UnansweredIncomplete = r.consentIncomplete || len(r.consentEarly) > 0
	for _, t := range r.tracks {
		out := &m.Audio
		if t.video != nil {
			out = &m.Video
			seen := map[time.Duration]bool{}
			for _, s := range t.video.sampleResults {
				if s.decoded && s.sourceAt > 0 && !seen[s.sourceAt] {
					out.Returns = append(out.Returns, ObservedReturn{s.sourceAt, s.at})
					seen[s.sourceAt] = true
				}
			}
		}
		if out.Arrivals != nil {
			m.Complete = false
		}
		out.Arrivals = slices.Clone(t.arrivals)
	}
	for _, u := range r.sentAudioUnits {
		if u.written {
			m.Audio.LastWrite = max(m.Audio.LastWrite, u.at)
			if u.returnedAt >= u.at && u.returnedAt > 0 {
				m.Audio.Returns = append(m.Audio.Returns, ObservedReturn{u.at, u.returnedAt})
			}
		}
	}
	slices.SortFunc(m.Audio.Returns, func(a, b ObservedReturn) int { return cmp.Compare(a.Received, b.Received) })
	for _, f := range r.sentVideoFrames {
		if f.written {
			m.Video.LastWrite = max(m.Video.LastWrite, f.at)
		}
	}
	return m
}
