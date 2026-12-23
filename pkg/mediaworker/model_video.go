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
	tries   int       // keyframe requests sent since pending was set
	asked   time.Time // the last one sent to the caller, whatever its trigger

	haveSeq bool
	seq     uint64 // the last packet's extended index

	unit      []realtime.Packet // the current access unit, a possible keyframe
	unitBytes int
	unitNALs  nalSet

	queue      []modelVideoPacket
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
func (f *modelVideoFeed) request() {
	if !f.pending {
		f.pending, f.tries = true, 0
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
	f.tries++
}

// push takes the caller's next video packet. It reports whether the queue
// overflowed: then everything queued is dropped, up to the next keyframe.
func (f *modelVideoFeed) push(p realtime.Packet, now time.Time) (overflow bool) {
	if f.haveSeq && p.Seq != f.seq+1 {
		// Lost or reordered: some access unit is incomplete.
		f.request()
		f.dropUnit()
	}
	f.haveSeq, f.seq = true, p.Seq
	if !f.pending && f.full(now, videoCharge(p)) {
		f.queue, f.queueBytes = nil, 0
		f.request()
		overflow = true
	}
	if f.pending {
		return f.assemble(p, now) || overflow
	}
	p.Payload = slices.Clone(p.Payload)
	f.enqueue(p, now)
	return false
}

// assemble collects the current access unit, which may answer the pending
// request. Parameter sets precede every slice, so a unit that holds an SPS
// lost no slice before it; push drops a unit with a loss after its start.
func (f *modelVideoFeed) assemble(p realtime.Packet, now time.Time) (overflow bool) {
	if len(f.unit) > 0 && p.RTPTime != f.unit[0].RTPTime {
		f.dropUnit() // its marker never came
	}
	p.Payload = slices.Clone(p.Payload)
	f.unit = append(f.unit, p)
	f.unitBytes += videoCharge(p)
	f.unitNALs |= h264NALs(p.Payload)
	if len(f.queue) > 0 && f.full(now, f.unitBytes) {
		f.queue, f.queueBytes = nil, 0
		overflow = true
	}
	complete := p.Marker && f.unitNALs == nalSPS|nalPPS|nalIDR
	if f.unitBytes > modelVideoBytes || p.Marker && !complete {
		f.dropUnit()
		return overflow
	}
	if complete {
		for _, p := range f.unit {
			f.enqueue(p, now)
		}
		f.dropUnit()
		f.pending = false
	}
	return overflow
}

func (f *modelVideoFeed) dropUnit() { f.unit, f.unitBytes, f.unitNALs = nil, 0, 0 }

func (f *modelVideoFeed) full(now time.Time, more int) bool {
	return len(f.queue) > 0 && now.Sub(f.queue[0].at) > modelVideoAge || f.queueBytes+more > modelVideoBytes
}

func (f *modelVideoFeed) enqueue(p realtime.Packet, now time.Time) {
	f.queue = append(f.queue, modelVideoPacket{p, now})
	f.queueBytes += videoCharge(p)
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// next removes the oldest queued packet.
func (f *modelVideoFeed) next() (realtime.Packet, bool) {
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

// h264NALs reads which of them end in an RTP payload of packetization mode 1
// (RFC 6184 section 5.4): a single NAL unit, a STAP-A or an FU-A.
func h264NALs(payload []byte) (found nalSet) {
	add := func(header byte) {
		switch header & 0x1f {
		case 5:
			found |= nalIDR
		case 7:
			found |= nalSPS
		case 8:
			found |= nalPPS
		}
	}
	if len(payload) == 0 {
		return 0
	}
	switch payload[0] & 0x1f {
	case 24: // STAP-A: 16-bit sizes
		for rest := payload[1:]; len(rest) > 2; {
			size := int(binary.BigEndian.Uint16(rest))
			if size == 0 || len(rest) < 2+size {
				break
			}
			add(rest[2])
			rest = rest[2+size:]
		}
	case 28: // FU-A: the NAL unit ends with the fragment that has the E bit
		if len(payload) > 1 && payload[1]&0x40 != 0 {
			add(payload[1])
		}
	default:
		add(payload[0])
	}
	return found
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
// blocked WriteVideo holds only video. It stops forwarding while the export
// fence or flush is set.
func (s *session) modelVideoLoop(scope realtime.Scope, live realtime.Session) {
	for {
		s.mu.Lock()
		m := s.unit.agent.v2.model
		if m.current != scope {
			s.mu.Unlock()
			return
		}
		wake, frozen := m.video.wake, s.modelFrozenLocked()
		var p realtime.Packet
		var ok bool
		if !frozen {
			p, ok = m.video.next()
		}
		s.mu.Unlock()
		if ok {
			live.WriteVideo(p)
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
