package mediaworker

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/selfsign"
	"github.com/stretchr/testify/require"
)

// dtlsSerializedStateV318 is pion/dtls v3.1.8's serializedState, the layout
// that releases up to v0.4.4 write and read. Do not change it.
type dtlsSerializedStateV318 struct {
	LocalEpoch            uint16
	RemoteEpoch           uint16
	LocalRandom           [32]byte
	RemoteRandom          [32]byte
	CipherSuiteID         uint16
	MasterSecret          []byte
	SequenceNumber        uint64
	SRTPProtectionProfile uint16
	PeerCertificates      [][]byte
	IdentityHint          []byte
	SessionID             []byte
	LocalConnectionID     []byte
	RemoteConnectionID    []byte
	IsClient              bool
	NegotiatedProtocol    string
}

// v318Fields projects the mirror onto the v3.1.8 layout, field by name.
func v318Fields(t *testing.T, s dtlsSerializedState) dtlsSerializedStateV318 {
	t.Helper()
	var old dtlsSerializedStateV318
	src, dst := reflect.ValueOf(s), reflect.ValueOf(&old).Elem()
	for i := range dst.NumField() {
		field := src.FieldByName(dst.Type().Field(i).Name)
		require.True(t, field.IsValid(), "mirror lacks v3.1.8 field %s", dst.Type().Field(i).Name)
		dst.Field(i).Set(field)
	}
	return old
}

// Snapshots written by v0.4.4 (pion/dtls v3.1.8) carry neither new field.
// v3.1.14 refuses them as they are; the resume boundary must accept them.
func TestDTLSResumeAcceptsV318Bytes(t *testing.T) {
	for name, data := range map[string][]byte{
		"v7 fixture": dtlsFixture(t).DTLSConnection,
		"v9 fixture": componentFixture(t).DTLSConnection,
	} {
		t.Run(name, func(t *testing.T) {
			require.NotContains(t, string(data), "HandshakeComplete", "fixture must hold real v3.1.8 bytes")
			var state dtls.State
			require.Error(t, state.UnmarshalBinary(data), "pion v3.1.14 refuses v3.1.8 bytes directly")
			original, err := decodeDTLSSerializedState(data)
			require.NoError(t, err)
			for _, advance := range []bool{false, true} {
				resumable, err := resumeDTLSState(data, advance)
				require.NoError(t, err)
				require.NoError(t, state.UnmarshalBinary(resumable))
				reencoded, err := state.MarshalBinary()
				require.NoError(t, err)
				actual, err := decodeDTLSSerializedState(reencoded)
				require.NoError(t, err)
				want := original
				want.HandshakeComplete = true
				if advance {
					want.SequenceNumber += dtlsSequenceReservation
				}
				require.Equal(t, want, actual)
			}
		})
	}
}

// v0.4.4 reads bytes from this build with the v3.1.8 layout, through pion's
// UnmarshalBinary (planned move) or its own mirror (crash restore, v10 split).
// gob must ignore the new fields and keep every old one.
func TestDTLSNewBytesReadableByV318Layout(t *testing.T) {
	resumable, err := resumeDTLSState(dtlsFixture(t).DTLSConnection, false)
	require.NoError(t, err)
	source, err := decodeDTLSSerializedState(resumable)
	require.NoError(t, err)
	source.RemoteSequenceNumber = 77
	var encoded bytes.Buffer
	require.NoError(t, gob.NewEncoder(&encoded).Encode(source))
	var state dtls.State
	require.NoError(t, state.UnmarshalBinary(encoded.Bytes()))
	exported, err := state.MarshalBinary()
	require.NoError(t, err)
	current, err := decodeDTLSSerializedState(exported)
	require.NoError(t, err)
	require.Equal(t, source, current, "pion v3.1.14 exports both new fields")

	var old dtlsSerializedStateV318
	require.NoError(t, gob.NewDecoder(bytes.NewReader(exported)).Decode(&old))
	require.Equal(t, v318Fields(t, source), old)
}

func TestDTLSResumeRefusesPlaintextEpoch(t *testing.T) {
	source, err := decodeDTLSSerializedState(dtlsFixture(t).DTLSConnection)
	require.NoError(t, err)
	source.LocalEpoch = 0
	var encoded bytes.Buffer
	require.NoError(t, gob.NewEncoder(&encoded).Encode(source))
	_, err = resumeDTLSState(encoded.Bytes(), false)
	require.ErrorIs(t, err, errBadState)
}

// A crash restore resumes an older checkpoint. Its replay cutoff is the
// caller's next record sequence at capture time, and the caller's sequence
// only grows, so records sent after the dead owner's last read still arrive.
// With no records after capture, the caller's first new record carries exactly
// the cutoff sequence, which must not be dropped.
func TestDTLSCrashCheckpointCutoffAcceptsLaterCallerRecords(t *testing.T) {
	for _, after := range []int{0, 2} {
		t.Run(fmt.Sprintf("records_after_capture=%d", after), func(t *testing.T) {
			testDTLSCrashCheckpointCutoff(t, after)
		})
	}
}

func testDTLSCrashCheckpointCutoff(t *testing.T, recordsAfterCapture int) {
	listen := func(address string) *net.UDPConn {
		addr, err := net.ResolveUDPAddr("udp", address)
		require.NoError(t, err)
		conn, err := net.ListenUDP("udp", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	ownerSocket, callerSocket := listen("127.0.0.1:0"), listen("127.0.0.1:0")
	cert, err := selfsign.GenerateSelfSigned()
	require.NoError(t, err)
	owner, err := dtls.ServerWithOptions(ownerSocket, callerSocket.LocalAddr(), dtls.WithCertificates(cert))
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Close() })
	caller, err := dtls.ClientWithOptions(callerSocket, ownerSocket.LocalAddr(), dtls.WithInsecureSkipVerify(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = caller.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- owner.HandshakeContext(ctx) }()
	require.NoError(t, caller.HandshakeContext(ctx))
	require.NoError(t, <-done)

	send := func(from, to *dtls.Conn, message string) {
		t.Helper()
		_, err := from.Write([]byte(message))
		require.NoError(t, err)
		require.NoError(t, to.SetReadDeadline(time.Now().Add(5*time.Second)))
		buf := make([]byte, 64)
		n, err := to.Read(buf)
		require.NoError(t, err)
		require.Equal(t, message, string(buf[:n]))
	}
	send(caller, owner, "before-1")
	send(caller, owner, "before-2")
	state, ok := owner.ConnectionState()
	require.True(t, ok)
	checkpoint, err := state.MarshalBinary()
	require.NoError(t, err)
	captured, err := decodeDTLSSerializedState(checkpoint)
	require.NoError(t, err)
	require.True(t, captured.HandshakeComplete)
	require.Positive(t, captured.RemoteSequenceNumber, "the checkpoint carries a replay cutoff")
	// The owner reads more caller records after its last checkpoint, then dies
	// without a close_notify.
	for i := range recordsAfterCapture {
		send(caller, owner, fmt.Sprintf("after-%d", i+1))
	}
	address := ownerSocket.LocalAddr().String()
	require.NoError(t, ownerSocket.Close())

	resumable, err := resumeDTLSState(checkpoint, true)
	require.NoError(t, err)
	var restored dtls.State
	require.NoError(t, restored.UnmarshalBinary(resumable))
	takeover, err := dtls.ResumeWithOptions(&restored, listen(address), callerSocket.LocalAddr())
	require.NoError(t, err)
	t.Cleanup(func() { _ = takeover.Close() })
	require.NoError(t, takeover.HandshakeContext(ctx))
	send(caller, takeover, "after-takeover")
	send(takeover, caller, "reply-after-takeover")
}
