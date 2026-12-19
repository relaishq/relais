package callharness

import (
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

// Audio hashes grow with the call, so only calls that opt in keep them.
func TestReceivedAudioHashesAreOptIn(t *testing.T) {
	for _, opted := range []bool{false, true} {
		r := newRecorder()
		r.recordAudio = opted
		track := &trackRecord{}
		for i := range 3 {
			r.packet(track, &rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(i), Timestamp: uint32(i) * 960}, Payload: []byte{0xf8, byte(i)}}, time.Now())
		}
		if opted {
			require.Len(t, r.receivedAudio, 3)
		} else {
			require.Empty(t, r.receivedAudio, "an ordinary call keeps no audio hashes")
		}
	}
}
