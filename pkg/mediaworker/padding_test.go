package mediaworker

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
	"github.com/stretchr/testify/require"
)

// An echoed padded packet must not carry the previous packet's plaintext in
// its padding (#726): the session reuses one marshal buffer, and pion/rtp
// writes only the final padding-length byte.
func TestEchoPaddingIsZeroAfterLargerPacket(t *testing.T) {
	w := newTestWorker(t)
	sink := listenTestUDP(t)
	state := sessionState{ID: "echo-padding", ICE: iceState{RemoteAddr: sink.LocalAddr().(*net.UDPAddr).AddrPort()},
		SRTP:  srtpState{Inbound: map[uint32]uint64{456: 9}},
		Audio: trackState{MID: "0", SSRC: 123, PayloadType: 111, Anchored: true, InboundSSRC: 456, SeqOffset: 8192, Packets: 1, HighestSentIndex: 9 + 8192},
	}
	sess := sessionFromState(w, state)
	defer sess.close()
	profile := srtp.ProtectionProfileAeadAes128Gcm
	keys := testSessionKeys(t, profile)
	sess.srtpIn = testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
	sess.srtpOut = testContext(t, keys.LocalMasterKey, keys.LocalMasterSalt, profile)
	caller := testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
	receiver := testContext(t, keys.LocalMasterKey, keys.LocalMasterSalt, profile)

	send := func(p rtp.Packet) {
		raw, err := p.Marshal()
		require.NoError(t, err)
		encrypted, err := caller.EncryptRTP(nil, raw, nil)
		require.NoError(t, err)
		sess.handleRTP(encrypted)
	}
	receive := func() []byte {
		buf := make([]byte, 1500)
		require.NoError(t, sink.SetReadDeadline(time.Now().Add(5*time.Second)))
		n, _, err := sink.ReadFrom(buf)
		require.NoError(t, err)
		plain, err := receiver.DecryptRTP(nil, buf[:n], nil)
		require.NoError(t, err)

		return plain
	}

	send(rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: 10, SSRC: 456}, Payload: bytes.Repeat([]byte{0xee}, 64)})
	receive()
	send(rtp.Packet{Header: rtp.Header{Version: 2, Padding: true, PaddingSize: 8, PayloadType: 111, SequenceNumber: 11, SSRC: 456}, Payload: []byte{1, 2, 3}})
	plain := receive()

	require.Equal(t, append(make([]byte, 7), 8), plain[len(plain)-8:], "padding is zero except its length byte")
}

// Marshalling a padded packet gives the same bytes in a clean buffer and in
// one a larger packet left dirty, and matches pion/rtp's allocating Marshal.
func TestMarshalRTPPaddingIgnoresBufferContents(t *testing.T) {
	p := rtp.Packet{Header: rtp.Header{Version: 2, Padding: true, PaddingSize: 8, PayloadType: 111, SequenceNumber: 11, SSRC: 123}, Payload: []byte{1, 2, 3}}
	want, err := p.Marshal()
	require.NoError(t, err)

	clean := make([]byte, receiveMTU)
	n, err := marshalRTP(clean, &p)
	require.NoError(t, err)
	dirty := bytes.Repeat([]byte{0xee}, receiveMTU)
	m, err := marshalRTP(dirty, &p)
	require.NoError(t, err)

	require.Equal(t, want, clean[:n])
	require.Equal(t, want, dirty[:m])
}
