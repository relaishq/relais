package callharness

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
)

// AudioBoundary identifies an observation made by the optional audio trace.
type AudioBoundary uint8

const (
	AudioPacketized AudioBoundary = iota + 1
	AudioSocketWrite
	AudioSocketRead
	AudioTrackRead
	AudioMatched
	AudioSampleWritten
)

// AudioSocketError is the public class of the underlying PacketConn error.
type AudioSocketError uint8

const (
	AudioSocketOK AudioSocketError = iota
	AudioSocketClosed
	AudioSocketTimeout
	AudioSocketOther
)

// AudioReceipt contains only numeric caller metadata. Ordinal is one-based
// and assigned before packetization. SentAt shares ContentDelivery.LostAt's clock.
type AudioReceipt struct {
	Boundary        AudioBoundary
	Ordinal         uint32
	SentAt          time.Duration
	Port, Sequence  uint16
	SSRC, Timestamp uint32
	Length, Bytes   uint16
	ErrorCode       AudioSocketError
}

type audioTrace struct {
	interceptor.NoOp
	record func(AudioReceipt)
	rec    *recorder
	port   uint16
	next   uint32 // under recorder.mu
}

func (a *audioTrace) NewInterceptor(string) (interceptor.Interceptor, error) { return a, nil }
func (a *audioTrace) BindLocalStream(info *interceptor.StreamInfo, next interceptor.RTPWriter) interceptor.RTPWriter {
	if info.PayloadType != opusPayloadType {
		return next
	}
	return interceptor.RTPWriterFunc(func(h *rtp.Header, p []byte, attrs interceptor.Attributes) (int, error) {
		a.rec.mu.Lock()
		unit := a.rec.sentAudioUnits[string(p)]
		a.rec.mu.Unlock()
		a.header(AudioPacketized, h, unit)
		return next.Write(h, p, attrs)
	})
}
func (a *audioTrace) header(boundary AudioBoundary, h *rtp.Header, u contentUnit) {
	a.record(AudioReceipt{Boundary: boundary, Port: a.port, Ordinal: u.traceOrdinal, SentAt: u.at, SSRC: h.SSRC, Sequence: h.SequenceNumber, Timestamp: h.Timestamp})
}
func (a *audioTrace) socket(boundary AudioBoundary, p []byte, n int, err error) {
	if len(p) < 12 || p[0]>>6 != 2 || p[1]&0x7f != opusPayloadType {
		return
	}
	var code AudioSocketError
	if err != nil {
		switch {
		case errors.Is(err, net.ErrClosed), errors.Is(err, io.ErrClosedPipe):
			code = AudioSocketClosed
		case os.IsTimeout(err):
			code = AudioSocketTimeout
		default:
			code = AudioSocketOther
		}
	}
	a.record(AudioReceipt{Boundary: boundary, Port: a.port, SSRC: binary.BigEndian.Uint32(p[8:12]), Sequence: binary.BigEndian.Uint16(p[2:4]), Timestamp: binary.BigEndian.Uint32(p[4:8]), Length: uint16(len(p)), Bytes: uint16(n), ErrorCode: code})
}
func (a *audioTrace) bind(addr net.Addr) {
	if udp, ok := addr.(*net.UDPAddr); ok {
		a.port = uint16(udp.Port)
	}
}
