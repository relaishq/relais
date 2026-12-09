package callharness

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
)

// An unbound Pion track accepts WriteSample without sending a datagram.
func TestAudioWriteSampleSuccessCountsFrame(t *testing.T) {
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "audio", "caller")
	require.NoError(t, err)
	c := &Call{audio: track, rec: newRecorder(), socket: &callerSocket{observer: &stunObserver{}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, c.sendAudio(ctx, time.Now().Add(time.Minute)), context.Canceled)
	require.Equal(t, 1, c.rec.sentAudio.Frames)
}

type boundaryConn struct {
	net.PacketConn
	n   int
	err error
}

func (c boundaryConn) WriteTo([]byte, net.Addr) (int, error) { return c.n, c.err }
func (c boundaryConn) ReadFrom(p []byte) (int, net.Addr, error) {
	copy(p, []byte{0x80, 111})
	return c.n, &net.UDPAddr{Port: 42}, c.err
}
func TestMediaSocketPreservesIOResults(t *testing.T) {
	for _, failure := range []error{nil, errors.New("socket failure")} {
		o := newStunObserver(boundaryConn{n: 2, err: failure}, newRecorder())
		var sent, read []byte
		o.inspectSend = func(b []byte) { sent = append([]byte(nil), b...) }
		o.inspect = func(b []byte) { read = append([]byte(nil), b...) }
		p := []byte{0x80, 111, 1, 2}
		n, err := o.WriteTo(p, nil)
		require.Equal(t, 2, n)
		require.ErrorIs(t, err, failure)
		n, addr, err := o.ReadFrom(make([]byte, 32))
		require.Equal(t, 2, n)
		require.Equal(t, 42, addr.(*net.UDPAddr).Port)
		require.ErrorIs(t, err, failure)
		if failure == nil {
			require.Equal(t, p[:2], sent)
			require.Equal(t, p[:2], read)
		} else {
			require.Empty(t, sent)
			require.Empty(t, read)
		}
	}
}
func TestEarlyEchoMatchesUniqueAudioBeforeWriteCompletes(t *testing.T) {
	r := newRecorder()
	track := r.addTrack(kindAudio, 23, 111)
	frame := []byte{0xf8, 0xaa}
	first, err := r.sendingAudio(frame, 20*time.Millisecond)
	require.NoError(t, err)
	pkt := &rtp.Packet{Header: rtp.Header{SSRC: 23, SequenceNumber: 42, Timestamp: 100}, Payload: first}
	r.packet(track, pkt, r.start.Add(time.Second))
	require.Zero(t, r.sentAudio.Frames)
	r.sent(kindAudio, false)
	second, err := r.sendingAudio(frame, 20*time.Millisecond)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	r.packet(track, pkt, r.start.Add(2*time.Second))
	require.Len(t, r.audioReturns, 1)
	require.Len(t, r.repeatedAudioReturns, 1)
	require.Equal(t, time.Second, r.sentAudioUnits[string(first)].returnedAt)
	require.Zero(t, r.sentAudioUnits[string(second)].returnedAt)
	require.Zero(t, track.unmatchedPayloads)
}

func TestTraceKeepsAttemptedHeaderOnShortAndFailedAudioWrites(t *testing.T) {
	p := []byte{0x80, 111, 0, 7, 0, 0, 0, 8, 0, 0, 0, 9, 0xaa}
	for want, failure := range []error{nil, net.ErrClosed, os.ErrDeadlineExceeded, errors.New("private socket detail")} {
		r := newRecorder()
		var events []AudioReceipt
		r.trace = &audioTrace{port: 2222, record: func(e AudioReceipt) { events = append(events, e) }}
		o := newStunObserver(boundaryConn{n: 2, err: failure}, r)
		n, err := o.WriteTo(p, nil)
		require.Equal(t, 2, n)
		require.ErrorIs(t, err, failure)
		require.Equal(t, []AudioReceipt{{Boundary: AudioSocketWrite, Port: 2222, Sequence: 7, Timestamp: 8, SSRC: 9, Length: 13, Bytes: 2, ErrorCode: AudioSocketError(want)}}, events)
	}
}
