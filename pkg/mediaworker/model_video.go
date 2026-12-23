package mediaworker

import (
	"encoding/binary"
	"slices"
	"time"

	"github.com/pion/rtp"
	"github.com/relaishq/relais/internal/realtime"
)

// Queued caller video is bounded by how long its oldest packet waited and by
// bytes (ADR 0021: 1 s and 2 MiB). Each packet is charged modelInputCharge
// too, so small packets cannot grow the queue past its bound.
const (
	modelVideoAge   = time.Second
	modelVideoBytes = 2 << 20
)

// modelVideoFeed hands the caller's H.264 to one live model session (ADR 0021
// "Keyframes"). The model can decode only from a complete keyframe with its
// parameter sets, so while a keyframe request is pending nothing else is
// queued: the feed holds back the access unit that may answer it until the
// unit is complete. Every generation starts pending. A planned move and a
// takeover therefore carry no video: what the source had queued continues a
// decoder state that the target's new model session does not have.
//
// session.mu guards it. It is pure state over a supplied clock.
type modelVideoFeed struct {
	wake     chan struct{} // tells this generation's writer; nil while no session takes video
	rejected bool          // this generation's model refused the video

	pending bool      // a complete keyframe is needed
	run     uint64    // counts the keyframes that ended a pending request
	tries   int       // keyframe requests sent since a picture was delivered
	asked   time.Time // the last one sent to the caller, whatever its trigger

	haveSeq bool
	seq     uint64 // the last packet's extended index

	unit      []modelVideoPacket // the current access unit, a possible keyframe
	unitBytes int
	unitNALs  nalScan

	queue      []modelVideoPacket // empty while pending
	queueBytes int
}

type modelVideoPacket struct {
	realtime.Packet
	at time.Time // when it was queued
}

// reset ends the generation's video. The time of the last request stays: a
// keyframe it brings may still arrive.
func (f *modelVideoFeed) reset() { *f = modelVideoFeed{asked: f.asked} }

func (f *modelVideoFeed) start() {
	f.wake = make(chan struct{}, 1)
	f.request()
}

// request sets the pending keyframe request; one already pending covers it.
// What is still queued goes: the model gets nothing before the keyframe.
func (f *modelVideoFeed) request() {
	if !f.pending {
		f.pending = true
		f.queue, f.queueBytes = nil, 0
	}
}

// delivered records that the model got a picture to its end. Until then the
// retries keep slowing down: a caller whose every keyframe is refused is not
// asked twice a second for good.
func (f *modelVideoFeed) delivered() {
	if !f.pending {
		f.tries = 0
	}
}

// due reports whether the pending request may go to the caller now. Requests
// for any reason are at least 0.5 s apart: the keyframe the last one brings
// answers this one too. Retries follow after 0.5 s, 1 s, then every 2 s.
func (f *modelVideoFeed) due(now time.Time) bool {
	wait := max(videoBackoff[1], videoBackoff[min(f.tries, len(videoBackoff)-1)])
	return f.pending && !now.Before(f.asked.Add(wait))
}

// requested records a keyframe request sent to the caller.
func (f *modelVideoFeed) requested(now time.Time) {
	f.asked = now
	if f.pending {
		f.tries++
	}
}

// push takes the caller's next video packet. It reports whether the queue
// overflowed.
func (f *modelVideoFeed) push(p realtime.Packet, now time.Time) (overflow bool) {
	if f.haveSeq && p.Seq != f.seq+1 {
		// Lost or reordered: some access unit is incomplete.
		f.request()
		f.dropUnit()
	}
	f.haveSeq, f.seq = true, p.Seq
	charge := videoCharge(p)
	if !f.pending && (f.stale(now) || f.queueBytes+charge > modelVideoBytes) {
		f.request()
		overflow = true
	}
	p.Payload = slices.Clone(p.Payload)
	if f.pending {
		f.assemble(p, now)
		return overflow
	}
	f.queue = append(f.queue, modelVideoPacket{p, now})
	f.queueBytes += charge
	f.wakeWriter()
	return false
}

// assemble collects the current access unit, which may answer the pending
// request. Parameter sets precede every slice, so a unit that holds an SPS
// lost no slice before it; push drops a unit with a loss after its start.
// The unit's age counts from its last packet: a keyframe that takes long to
// arrive on a slow uplink is still the newest picture.
func (f *modelVideoFeed) assemble(p realtime.Packet, now time.Time) {
	if len(f.unit) > 0 && p.RTPTime != f.unit[0].RTPTime {
		f.dropUnit() // its marker never came
	}
	f.unit = append(f.unit, modelVideoPacket{Packet: p})
	f.unitBytes += videoCharge(p)
	wellFormed := f.unitNALs.read(p.Payload)
	if wellFormed && p.Marker && f.unitNALs.keyframe() && f.unitBytes <= modelVideoBytes {
		for i := range f.unit {
			f.unit[i].at = now
		}
		f.queue, f.queueBytes = f.unit, f.unitBytes // empty while pending
		f.pending = false
		f.run++
		f.dropUnit()
		f.wakeWriter()
		return
	}
	if !wellFormed || p.Marker || f.unitBytes > modelVideoBytes {
		f.dropUnit()
	}
}

func (f *modelVideoFeed) dropUnit() { f.unit, f.unitBytes, f.unitNALs = nil, 0, nalScan{} }

func (f *modelVideoFeed) stale(now time.Time) bool {
	return len(f.queue) > 0 && now.Sub(f.queue[0].at) > modelVideoAge
}

func (f *modelVideoFeed) wakeWriter() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// next removes the oldest queued packet. One that waited too long is not
// sent: the queue goes, up to the next keyframe.
func (f *modelVideoFeed) next(now time.Time) (realtime.Packet, bool) {
	if f.stale(now) {
		f.request()
	}
	if len(f.queue) == 0 {
		return realtime.Packet{}, false
	}
	p := f.queue[0].Packet
	f.queue[0] = modelVideoPacket{}
	f.queue = f.queue[1:]
	f.queueBytes -= videoCharge(p)
	return p, true
}

func videoCharge(p realtime.Packet) int { return len(p.Payload) + modelInputCharge }

// nalSet is the kinds of NAL unit a keyframe needs (RFC 7742 section 6.2).
type nalSet uint8

const (
	nalSPS nalSet = 1 << iota
	nalPPS
	nalIDR
)

// nalScan reads the NAL units of one access unit from RTP payloads of
// packetization mode 1 (RFC 6184 section 5.4), in order without a gap.
type nalScan struct {
	found    nalSet // whole NAL units
	fragment byte   // the type of the NAL unit that FU-A fragments have begun, or 0
}

func (n *nalScan) keyframe() bool { return n.found == nalSPS|nalPPS|nalIDR && n.fragment == 0 }

func (n *nalScan) add(kind byte) {
	switch kind {
	case 5:
		n.found |= nalIDR
	case 7:
		n.found |= nalSPS
	case 8:
		n.found |= nalPPS
	}
}

// read takes the next payload. It reports false for one that is malformed or
// breaks a fragmented NAL unit. An empty payload is padding.
func (n *nalScan) read(payload []byte) bool {
	if len(payload) == 0 {
		return true
	}
	kind := payload[0] & 0x1f
	if n.fragment != 0 && kind != 28 {
		return false
	}
	switch {
	case kind == 24: // STAP-A: 16-bit sizes
		rest := payload[1:]
		for len(rest) > 2 {
			size := int(binary.BigEndian.Uint16(rest))
			if size == 0 || len(rest) < 2+size {
				return false
			}
			n.add(rest[2] & 0x1f)
			rest = rest[2+size:]
		}
		return len(rest) == 0
	case kind == 28: // FU-A
		if len(payload) < 2 { // a fragment may be empty
			return false
		}
		kind, first, last := payload[1]&0x1f, payload[1]&0x80 != 0, payload[1]&0x40 != 0
		if first == (n.fragment != 0) || first && last || !first && kind != n.fragment {
			return false
		}
		n.fragment = kind
		if last {
			n.fragment = 0
			n.add(kind)
		}
		return true
	case kind == 0 || kind > 24:
		return false
	}
	n.add(kind)
	return true
}

// forwardModelVideoLocked hands one caller H.264 packet to the live model
// session's video queue. Without one the packet is dropped: the next session
// starts from a new keyframe. A pending keyframe request goes to the caller
// from here, on a packet that anchors the source it names; one the SRTCP
// rate refuses stays pending.
func (s *session) forwardModelVideoLocked(in *rtp.Packet) {
	m := s.unit.agent.v2.model
	if m.video.wake == nil {
		return
	}
	now := m.now()
	if m.video.push(realtime.Packet{Payload: in.Payload, Seq: extendIndex(s.state.SRTP.Inbound[in.SSRC], in.SequenceNumber), RTPTime: in.Timestamp, Timing: true, Marker: in.Marker}, now) {
		s.log.Debugf("session %s: model video queue overflow; dropped to the next keyframe", s.id)
	}
	if m.video.due(now) {
		s.requestKeyframe("model-video")
	}
}

// modelVideoLoop is one model session's video writer, apart from audio's: a
// blocked WriteVideo holds only video. It takes nothing from the queue while
// the export fence or flush is set. A packet it took just before may still be
// written: it goes to this owner's own model session, which the export ends.
func (s *session) modelVideoLoop(scope realtime.Scope, live realtime.Session) {
	delivered := false
	for {
		s.mu.Lock()
		m := s.unit.agent.v2.model
		if m.current != scope {
			s.mu.Unlock()
			return
		}
		if delivered {
			m.video.delivered()
			delivered = false
		}
		wake, frozen := m.video.wake, s.modelFrozenLocked()
		var p realtime.Packet
		var ok bool
		if !frozen {
			p, ok = m.video.next(m.now())
		}
		run := m.video.run
		s.mu.Unlock()
		if ok {
			if sent := live.WriteVideo(p); !sent {
				s.modelVideoRefused(scope, run)
			} else {
				delivered = p.Marker
			}
			continue
		}
		var thaw <-chan time.Time
		if frozen {
			thaw = time.After(modelFeedRetry) // a failed export unfreezes the bridge
		}
		select {
		case <-s.ctx.Done():
			return
		case <-live.Done():
			return
		case <-wake:
		case <-thaw:
		}
	}
}

// modelVideoRefused handles a packet the live session did not send. The model
// misses it like a lost one, so it needs a new keyframe, unless one has
// arrived since the packet was taken.
func (s *session) modelVideoRefused(scope realtime.Scope, run uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.unit.agent.v2.model; m.current == scope && m.video.run == run {
		m.video.request()
	}
}
