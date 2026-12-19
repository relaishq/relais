package realtime

import (
	"slices"
	"time"

	"github.com/relaishq/relais/internal/opuspacket"
)

// PlayoutConfig bounds model-to-caller playback (ADR 0021 "Playback").
type PlayoutConfig struct {
	Framing     string        // the adapter's output framing: FramingRTP or FramingRaw
	ReorderWait time.Duration // how long a sequence gap may hold later packets
	MaxDuration time.Duration // buffered encoded audio; overflow drops the oldest
	MaxBytes    int
	CatchUp     time.Duration // allowance above real time for the cumulative send rule
	RebaseAfter time.Duration // an idle gap this long starts a new talk spurt
	MaxPerWake  int
}

// Playout bounds per output framing (ADR 0021 "Playback"). RTP-framed output
// arrives in real time, so a jitter-sized buffer is enough. Burst vendors send
// raw-framed speech faster than real time, so the buffer must hold a full
// reply; a caller barge-in flushes it (Flush).
const (
	RTPPlayoutMaxDuration = time.Second
	RTPPlayoutMaxBytes    = 64 << 10
	RawPlayoutMaxDuration = 30 * time.Second
	RawPlayoutMaxBytes    = 1 << 20
)

// DefaultPlayoutConfig returns the bounds for an adapter's output framing
// (FramingRTP or FramingRaw).
func DefaultPlayoutConfig(framing string) PlayoutConfig {
	maxDuration, maxBytes := RTPPlayoutMaxDuration, RTPPlayoutMaxBytes
	if framing == FramingRaw {
		maxDuration, maxBytes = RawPlayoutMaxDuration, RawPlayoutMaxBytes
	}
	return PlayoutConfig{
		Framing:     framing,
		ReorderWait: 60 * time.Millisecond,
		MaxDuration: maxDuration,
		MaxBytes:    maxBytes,
		CatchUp:     100 * time.Millisecond,
		RebaseAfter: 200 * time.Millisecond,
		MaxPerWake:  5,
	}
}

// PlayoutCounters count every packet that is not sent.
type PlayoutCounters struct {
	Stale     uint64 `json:"stale"`   // from another generation
	Invalid   uint64 `json:"invalid"` // failed Opus framing validation
	Late      uint64 `json:"late"`    // sequence below the playout point
	Duplicate uint64 `json:"duplicate"`
	Overflow  uint64 `json:"overflow"`
	Skipped   uint64 `json:"skipped"` // sequence numbers never received before the reorder deadline
	Flushed   uint64 `json:"flushed"` // buffered when the caller barged in
}

// PlayoutSend is one packet to send to the caller now.
type PlayoutSend struct {
	Payload   []byte
	Timestamp uint32 // caller RTP timestamp, 48 kHz ticks
	Duration  time.Duration
	Marker    bool // first packet of a talk spurt
}

type playoutPacket struct {
	payload  []byte
	duration time.Duration
}

// Playout is the per-call reorder buffer and pacer. It reads no clock: every
// method takes the current time, so tests drive it on a deterministic clock.
// It is not safe for concurrent use; the host guards it with its own lock.
//
// The pacing rule is stated in time: at every send, the cumulative encoded
// duration sent in the current talk spurt is at most the elapsed time since
// the spurt started plus CatchUp. Packets are due at their real-time position
// in the spurt, so a burst plays at real speed whatever its packet durations.
type Playout struct {
	cfg        PlayoutConfig
	generation uint64

	held     map[uint64]playoutPacket // RTP framing, waiting for a gap
	nextSeq  uint64
	seqKnown bool
	gapSince time.Time
	ready    []playoutPacket
	bytes    int
	duration time.Duration

	started    bool
	spurtStart time.Time
	spurtSent  time.Duration
	newSpurt   bool
	nextTS     uint32

	counters PlayoutCounters
}

func NewPlayout(cfg PlayoutConfig, generation uint64, initialTS uint32) *Playout {
	return &Playout{cfg: cfg, generation: generation, nextTS: initialTS, held: map[uint64]playoutPacket{}}
}

// Reset starts a new model generation: buffered packets are dropped and older
// generations' packets are refused. The caller timestamp clock continues.
func (p *Playout) Reset(generation uint64) {
	p.generation = generation
	clear(p.held)
	p.ready = nil
	p.bytes, p.duration = 0, 0
	p.seqKnown = false
	p.gapSince = time.Time{}
}

// Flush drops every buffered packet of raw-framed output: the caller barged
// in, so the rest of a burst vendor's reply must not play. The generation,
// the talk spurt and the caller timestamp clock continue. RTP-framed output
// arrives in real time and keeps its sequence floor, so Flush leaves it
// alone.
func (p *Playout) Flush() {
	if p.cfg.Framing != FramingRaw {
		return
	}
	p.counters.Flushed += uint64(len(p.ready) + len(p.held))
	p.Reset(p.generation)
}

func (p *Playout) Counters() PlayoutCounters { return p.counters }

// Clock reports the caller timestamp clock: the next packet's timestamp and
// the time it is due at real speed. ok is false before the first send.
func (p *Playout) Clock() (ts uint32, at time.Time, ok bool) {
	return p.nextTS, p.spurtStart.Add(p.spurtSent), p.started
}

// ContinueClock resumes a clock that Clock reported, on another playout:
// a planned move's target goes on from the source's caller timestamps. The
// first send after an idle gap moves the timestamp forward by the gap.
func (p *Playout) ContinueClock(ts uint32, at time.Time) {
	p.nextTS, p.started, p.spurtStart, p.spurtSent = ts, true, at, 0
}

// Buffered reports the encoded audio waiting to be sent.
func (p *Playout) Buffered() time.Duration { return p.duration }

// Push accepts one model packet. The payload is copied.
func (p *Playout) Push(now time.Time, generation uint64, pkt Packet) {
	if generation != p.generation {
		p.counters.Stale++
		return
	}
	d, err := opuspacket.Duration(pkt.Payload)
	if err != nil {
		p.counters.Invalid++
		return
	}
	item := playoutPacket{payload: slices.Clone(pkt.Payload), duration: d}
	if !pkt.Timing {
		p.ready = append(p.ready, item)
	} else {
		if !p.seqKnown {
			p.nextSeq, p.seqKnown = pkt.Seq, true
		}
		if _, dup := p.held[pkt.Seq]; dup {
			p.counters.Duplicate++
			return
		}
		if pkt.Seq < p.nextSeq {
			p.counters.Late++
			return
		}
		p.held[pkt.Seq] = item
		p.drainHeld(now)
	}
	p.bytes += len(item.payload)
	p.duration += d
	for len(p.ready)+len(p.held) > 0 && (p.bytes > p.cfg.MaxBytes || p.duration > p.cfg.MaxDuration) {
		p.dropOldest(now)
	}
}

// drainHeld moves in-order packets to the ready queue. Each gap gets its own
// reorder wait: when the drain closes a gap and packets stay held, a new gap
// starts now.
func (p *Playout) drainHeld(now time.Time) {
	advanced := false
	for {
		item, ok := p.held[p.nextSeq]
		if !ok {
			break
		}
		delete(p.held, p.nextSeq)
		p.ready = append(p.ready, item)
		p.nextSeq++
		advanced = true
	}
	switch {
	case len(p.held) == 0:
		p.gapSince = time.Time{}
	case advanced || p.gapSince.IsZero():
		p.gapSince = now
	}
}

func (p *Playout) dropOldest(now time.Time) {
	var item playoutPacket
	if len(p.ready) > 0 {
		item = p.ready[0]
		p.ready = p.ready[1:]
	} else {
		seq := p.lowestHeld()
		item = p.held[seq]
		delete(p.held, seq)
		p.counters.Skipped += seq - p.nextSeq
		p.nextSeq = seq + 1
		p.gapSince = time.Time{} // the eviction closed the gap; a later one gets its own wait
		p.drainHeld(now)
	}
	p.bytes -= len(item.payload)
	p.duration -= item.duration
	p.counters.Overflow++
}

func (p *Playout) lowestHeld() uint64 {
	first := true
	var low uint64
	for seq := range p.held {
		if first || seq < low {
			low, first = seq, false
		}
	}
	return low
}

// Due returns the packets to send at now, at most MaxPerWake, and the time of
// the next wake. A zero next time means nothing is buffered.
func (p *Playout) Due(now time.Time) ([]PlayoutSend, time.Time) {
	if len(p.held) > 0 && !now.Before(p.gapSince.Add(p.cfg.ReorderWait)) {
		low := p.lowestHeld()
		p.counters.Skipped += low - p.nextSeq
		p.nextSeq = low
		p.gapSince = time.Time{}
		p.drainHeld(now)
	}
	var out []PlayoutSend
	for len(p.ready) > 0 {
		head := p.ready[0]
		if !p.started {
			p.started, p.spurtStart, p.spurtSent, p.newSpurt = true, now, 0, true
		}
		sched := p.spurtStart.Add(p.spurtSent)
		if now.Sub(sched) >= p.cfg.RebaseAfter {
			// Idle or a stalled wake: the receiver plays the gap as silence.
			p.nextTS += rtpTicks(now.Sub(sched))
			p.spurtStart, p.spurtSent, sched, p.newSpurt = now, 0, now, true
		}
		due := sched.Add(max(0, head.duration-p.cfg.CatchUp))
		if now.Before(due) {
			return out, due
		}
		if len(out) == p.cfg.MaxPerWake {
			return out, now
		}
		out = append(out, PlayoutSend{Payload: head.payload, Timestamp: p.nextTS, Duration: head.duration, Marker: p.newSpurt})
		p.newSpurt = false
		p.nextTS += rtpTicks(head.duration)
		p.spurtSent += head.duration
		p.bytes -= len(head.payload)
		p.duration -= head.duration
		p.ready[0] = playoutPacket{}
		p.ready = p.ready[1:]
	}
	if len(p.held) > 0 {
		return out, p.gapSince.Add(p.cfg.ReorderWait)
	}
	return out, time.Time{}
}

// rtpTicks converts to the 48 kHz Opus RTP clock without overflowing; the
// 32-bit wrap is intentional.
func rtpTicks(d time.Duration) uint32 {
	return uint32(uint64(d/time.Second)*48000 + uint64(d%time.Second)*48000/uint64(time.Second))
}
