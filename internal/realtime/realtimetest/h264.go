package realtimetest

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/pion/rtp/codecs"
	"github.com/relaishq/relais/internal/realtime"
)

// H264MTU is the largest RTP payload H264Packets makes, as Pion's caller does.
const H264MTU = 1188

// H264Units splits an Annex B stream with one slice per picture into its
// access units, start codes included: SPS and PPS go with the next slice.
func H264Units(stream []byte) [][]byte {
	var units [][]byte
	code := []byte{0, 0, 1}
	start, picture := 0, false
	for at := 0; ; {
		i := bytes.Index(stream[at:], code)
		if i < 0 {
			return append(units, stream[start:])
		}
		at += i
		begin := at
		if begin > 0 && stream[begin-1] == 0 {
			begin--
		}
		if picture {
			units = append(units, stream[start:begin])
			start = begin
		}
		kind := stream[at+3] & 0x1f
		picture = kind == 1 || kind == 5
		at += 3
	}
}

// H264Packets packetizes units as a caller at 30 frames per second does: one
// timestamp per unit, the marker on its last packet, sequence from first.
func H264Packets(units [][]byte, first uint64) []realtime.Packet {
	var out []realtime.Packet
	payloader := &codecs.H264Payloader{}
	for i, unit := range units {
		payloads := payloader.Payload(H264MTU, unit)
		for j, p := range payloads {
			out = append(out, realtime.Packet{Payload: p, Seq: first + uint64(len(out)), RTPTime: uint32(i) * 3000, Timing: true, Marker: j == len(payloads)-1})
		}
	}
	return out
}

// H264Problems plays packets, in arrival order, as a receiver that decodes
// nothing: it lists every inter picture that arrives with no intact keyframe
// before it, or after a loss, and a first picture that is not whole. A
// keyframe is an unbroken access unit with SPS, PPS and a whole IDR slice. It
// reads the NAL units with Pion's depacketizer,
// not with the worker's parser.
func H264Problems(packets []realtime.Packet) []string {
	var problems []string
	needKey, whole := true, false // whole: some picture was complete
	var unit []realtime.Packet
	for i, p := range packets {
		gap := i > 0 && uint16(p.Seq) != uint16(packets[i-1].Seq)+1
		if gap {
			if !whole {
				problems = append(problems, fmt.Sprintf("packet %d: a loss in the first picture", i))
			}
			needKey, unit = true, nil
		}
		if len(unit) > 0 && unit[0].RTPTime != p.RTPTime {
			problems = append(problems, fmt.Sprintf("packet %d: the picture before it has no marker", i))
			unit = nil
		}
		unit = append(unit, p)
		if !p.Marker {
			continue
		}
		kinds := h264Kinds(unit)
		unit, whole = nil, true
		switch {
		case slices.Contains(kinds, 7) && slices.Contains(kinds, 8) && slices.Contains(kinds, 5):
			needKey = false
		case needKey:
			problems = append(problems, fmt.Sprintf("packet %d: a picture with NAL units %v and no keyframe to refer to", i, kinds))
		}
	}
	if len(packets) > 0 && !whole {
		problems = append(problems, "no whole picture")
	}
	return problems
}

// h264Kinds is the type of each NAL unit that is whole in unit.
func h264Kinds(unit []realtime.Packet) []byte {
	var kinds []byte
	depacketizer := &codecs.H264Packet{}
	started := false
	for _, p := range unit {
		if len(p.Payload) > 1 && p.Payload[0]&0x1f == 28 {
			start, end := p.Payload[1]&0x80 != 0, p.Payload[1]&0x40 != 0
			if start == started {
				return nil // a fragment is missing or repeated: nothing is sure
			}
			started = !end
		}
		nals, err := depacketizer.Unmarshal(p.Payload)
		if err != nil {
			continue
		}
		for _, nal := range bytes.Split(nals, []byte{0, 0, 0, 1}) {
			if len(nal) > 0 {
				kinds = append(kinds, nal[0]&0x1f)
			}
		}
	}
	return kinds
}
