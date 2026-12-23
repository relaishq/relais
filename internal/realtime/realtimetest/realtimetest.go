// Package realtimetest holds the shared fixtures and recording sink for model
// adapter tests (ADR 0021 "Fixtures"): fixture C is what the caller sends and
// fixture M is what a fake model speaks. Every payload is unique and valid
// Opus framing, so the playout path accepts it and hashes identify it.
package realtimetest

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/realtime"
)

// Opus TOC bytes for one-frame packets (RFC 6716 section 3.1).
const (
	TOC2500us byte = 16 << 3 // CELT, 2.5 ms
	TOC10ms   byte = 0 << 3  // SILK, 10 ms
	TOC20ms   byte = 1 << 3  // SILK, 20 ms
)

func fixture(tag byte, toc byte, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		p := []byte{toc, tag, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(p[2:], uint32(i))
		out[i] = p
	}
	return out
}

// FixtureC is the caller's audio: n unique 20 ms Opus packets.
func FixtureC(n int) [][]byte { return fixture('C', TOC20ms, n) }

// FixtureM is a model's audio: n unique Opus packets with the given TOC.
func FixtureM(n int, toc byte) [][]byte { return fixture('M', toc, n) }

func Hashes(payloads [][]byte) [][32]byte {
	out := make([][32]byte, len(payloads))
	for i, p := range payloads {
		out[i] = sha256.Sum256(p)
	}
	return out
}

// CompareHashes returns "" when got equals want exactly, or a description of
// the first difference: a missing, extra, duplicate or substituted payload.
func CompareHashes(got, want [][32]byte) string {
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			if slices.Contains(want, got[i]) {
				return fmt.Sprintf("payload %d is out of order or duplicated", i)
			}
			return fmt.Sprintf("payload %d is not in the fixture", i)
		}
	}
	switch {
	case len(got) < len(want):
		return fmt.Sprintf("missing %d payloads", len(want)-len(got))
	case len(got) > len(want):
		return fmt.Sprintf("%d extra payloads", len(got)-len(want))
	}
	return ""
}

type Audio struct {
	Scope  realtime.Scope
	Packet realtime.Packet
}

type Event struct {
	Scope realtime.Scope
	Event realtime.Event
}

// Sink records every callback with its scope.
type Sink struct {
	mu        sync.Mutex
	audio     []Audio
	events    []Event
	keyframes int
}

func NewSink() *Sink { return &Sink{} }

func (s *Sink) Audio(scope realtime.Scope, p realtime.Packet) {
	s.mu.Lock()
	s.audio = append(s.audio, Audio{scope, p})
	s.mu.Unlock()
}

func (s *Sink) KeyframeRequest(realtime.Scope) {
	s.mu.Lock()
	s.keyframes++
	s.mu.Unlock()
}

// Keyframes counts the keyframe requests.
func (s *Sink) Keyframes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keyframes
}

func (s *Sink) Event(scope realtime.Scope, ev realtime.Event) {
	s.mu.Lock()
	s.events = append(s.events, Event{scope, ev})
	s.mu.Unlock()
}

func (s *Sink) AudioPackets() []Audio {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.audio)
}

func (s *Sink) Events() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

// WaitFor polls until cond holds or the timeout passes.
func WaitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// Push is one model packet arriving at the playout path at At.
type Push struct {
	At         time.Time
	Generation uint64
	Packet     realtime.Packet
}

// Sent is one packet the playout path sent at At.
type Sent struct {
	At time.Time
	realtime.PlayoutSend
}

// Drive runs a Playout on a deterministic clock: it delivers each push at its
// time and wakes the pacer when it asks; a timer wait is late by wakeLate.
func Drive(p *realtime.Playout, pushes []Push, wakeLate func(int) time.Duration) []Sent {
	var out []Sent
	var next time.Time
	i, wakes := 0, 0
	for range 1_000_000 {
		var now time.Time
		switch {
		case i < len(pushes) && (next.IsZero() || !pushes[i].At.After(next)):
			now = pushes[i].At
		case !next.IsZero():
			now = next
		default:
			return out
		}
		for i < len(pushes) && !pushes[i].At.After(now) {
			p.Push(pushes[i].At, pushes[i].Generation, pushes[i].Packet)
			i++
		}
		sends, n := p.Due(now)
		for _, s := range sends {
			out = append(out, Sent{At: now, PlayoutSend: s})
		}
		next = n
		if next.After(now) && wakeLate != nil {
			next = next.Add(wakeLate(wakes))
			wakes++
		}
	}
	panic("realtimetest: playout did not drain")
}

// tocDurations is the gate's own reading of the fixtures' TOC bytes, kept
// apart from the pacer's Opus parser so a misreading pacer cannot pass.
var tocDurations = map[byte]time.Duration{
	TOC2500us: 2500 * time.Microsecond,
	TOC10ms:   10 * time.Millisecond,
	TOC20ms:   20 * time.Millisecond,
}

// PacingProblems checks ADR 0021 slice 1 gate 8 on a send log split into talk
// spurts by Marker: the cumulative encoded duration sent never exceeds the
// elapsed time since the spurt started plus catchUp; when ideal is set, each
// spurt plays within 1% of real time; timestamps step by encoded duration
// inside a spurt and by the elapsed time across a spurt boundary. Encoded
// durations come from each fixture payload's TOC byte, not from the pacer.
func PacingProblems(sent []Sent, catchUp time.Duration, ideal bool) []string {
	var problems []string
	durations := make([]time.Duration, len(sent))
	for i, s := range sent {
		d, ok := tocDurations[s.Payload[0]]
		if !ok {
			return []string{fmt.Sprintf("send %d: payload TOC %#x is not a fixture TOC", i, s.Payload[0])}
		}
		if s.Duration != d {
			problems = append(problems, fmt.Sprintf("send %d: pacer reports %v, payload TOC encodes %v", i, s.Duration, d))
		}
		durations[i] = d
	}
	var start time.Time
	var total time.Duration
	for i, s := range sent {
		if i == 0 || s.Marker {
			if i > 0 {
				problems = append(problems, spurtSpeed(sent[i-1].At, durations[i-1], start, total, ideal)...)
				prev := sent[i-1]
				// The previous packet's audio ends at start+total; the gap
				// after it is silence the receiver must play.
				want := ticks(durations[i-1]) + ticks(s.At.Sub(start.Add(total)))
				if got := s.Timestamp - prev.Timestamp; got != want {
					problems = append(problems, fmt.Sprintf("send %d: timestamp step across the gap is %d ticks, want %d", i, got, want))
				}
			}
			start, total = s.At, 0
		} else if got, want := s.Timestamp-sent[i-1].Timestamp, ticks(durations[i-1]); got != want {
			problems = append(problems, fmt.Sprintf("send %d: timestamp step %d ticks, want encoded duration %d", i, got, want))
		}
		total += durations[i]
		if limit := s.At.Sub(start) + catchUp; total > limit {
			problems = append(problems, fmt.Sprintf("send %d: %v sent after %v of spurt (limit %v)", i, total, s.At.Sub(start), limit))
		}
	}
	if len(sent) > 0 {
		problems = append(problems, spurtSpeed(sent[len(sent)-1].At, durations[len(sent)-1], start, total, ideal)...)
	}
	return problems
}

func spurtSpeed(lastAt time.Time, lastDuration time.Duration, start time.Time, total time.Duration, ideal bool) []string {
	wall := lastAt.Add(lastDuration).Sub(start)
	if !ideal || wall <= 0 {
		return nil
	}
	if speed := float64(total) / float64(wall); speed < 0.99 || speed > 1.01 {
		return []string{fmt.Sprintf("spurt starting %v plays %v in %v (speed %.3f)", start, total, wall, speed)}
	}
	return nil
}

func ticks(d time.Duration) uint32 {
	return uint32(uint64(d/time.Second)*48000 + uint64(d%time.Second)*48000/uint64(time.Second))
}
