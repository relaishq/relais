package callharness

import (
	"encoding/binary"
	"time"
)

func timePointer(at time.Time) *time.Time { return &at }

// VideoFrameSent describes one caller video frame after the UDP write of its
// last packet (the RTP marker packet). Gates join it to what a video agent
// received by SSRC and RTP timestamp.
type VideoFrameSent struct {
	SSRC      uint32
	Timestamp uint32
	At        time.Time // after the write of the frame's last packet
	// Position is the frame's place in the fixture file; 0 is its first
	// frame, the keyframe.
	Position int
	Keyframe bool
	// KeyframeRequestAt is when the caller received the PLI or FIR that this
	// keyframe answers; zero for every other frame.
	KeyframeRequestAt time.Time
	// Loop marks the keyframe the caller sent because the file ended and
	// restarted (a natural keyframe, not an answer to a request).
	Loop bool

	dropped bool // CallOptions.DropVideoFrame chose it
}

// droppedVideo reports a video RTP packet of a frame DropVideoFrame chose.
func (o *stunObserver) droppedVideo(packet []byte) bool {
	if o.dropVideoFrame == nil || len(packet) < 12 || packet[0]>>6 != 2 || packet[1]&0x7f != vp8PayloadType {
		return false
	}
	frame := o.videoFrame.Load()
	return frame != nil && frame.dropped
}

func (o *stunObserver) observeMediaSend(packet []byte, actual time.Time) {
	// SRTP retains the RTP header. Exclude STUN, DTLS and RTCP, whose
	// payload-type range is reserved by RTP/RTCP multiplexing.
	if len(packet) < 12 || packet[0]>>6 != 2 || (packet[1] >= 192 && packet[1] <= 223) {
		return
	}
	if frame := o.videoFrame.Load(); frame != nil && o.videoFrameSent != nil && packet[1] == 0x80|vp8PayloadType {
		sent := *frame
		sent.Timestamp, sent.SSRC, sent.At = binary.BigEndian.Uint32(packet[4:8]), binary.BigEndian.Uint32(packet[8:12]), actual
		o.videoFrameSent(sent)
	}
	if o.sendTiming == nil {
		return
	}
	var scheduled *time.Time
	var kind string
	switch packet[1] & 0x7f {
	case opusPayloadType:
		kind, scheduled = kindAudio, o.audioSchedule.Load()
	case vp8PayloadType:
		kind, scheduled = kindVideo, o.videoSchedule.Load()
	}
	if scheduled != nil {
		o.sendTiming(kind, *scheduled, actual)
	}
}
