package mediaworker

import (
	"net/netip"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
)

// sessionStateVersion is bumped whenever the layout of sessionState or of
// its exported form (snapshot, in handover.go) changes, so exported session
// state can be checked before a worker resumes it. Version 3 is the first
// exported form: the state plus the DTLS connection state.
// Version 4 persists counter advance accumulated while a track is silent.
// Version 5 persists the cache replay floor across subsequent resumes.
// Version 6 persists checkpoint observations and measured packet rates.
// Version 7 adds the agent state/progress pair. Version-six legacy echo
// snapshots can be read; older workers must reject new application snapshots.
const sessionStateVersion = 7

// sessionState is the session state: everything needed to continue a session
// on another media worker except the established DTLS connection state, kept
// as one plain value. Its fields are exported so the value serializes with
// encoding/json (see snapshot).
//
// The established DTLS connection state (master secret, cipher suite, epochs
// and record sequence numbers) is deliberately not held here. It lives in the
// dtls.Conn, which updates it on every record, and is exported only at
// snapshot time: export marshals it with the conn's ConnectionState and
// dtls.State.MarshalBinary next to this value, and a resuming worker rebuilds
// the connection with dtls.ResumeWithOptions. This value holds everything
// else.
//
// The live transport objects on a session are caches built from this value
// (plus, for DTLS, that exported connection state):
//
//   - the DTLS connection, established by the handshake or rebuilt with
//     dtls.ResumeWithOptions.
//   - the SRTP contexts, which are re-derived from DTLS keying material and
//     continue from the indexes below (restoreInboundIndex,
//     restoreOutboundIndex and SetIndex).
type sessionState struct {
	RestartIdentity string `json:",omitempty"`
	// Agent is held by the session's owned unit (ownedUnit.agentState) and is
	// zero in session.state; it is set only in the encoded form (see
	// session.snapshotState).
	Agent      agentState
	Checkpoint CheckpointState
	Version    int
	ID         string // the session ID, which is also the worker's ICE ufrag

	ICE  iceState
	DTLS dtlsState
	SRTP srtpState

	// Audio and Video are the worker's outbound tracks. A track the offer did
	// not include (or the answer rejected) is the zero value; see negotiated.
	Audio trackState
	Video trackState
}

type iceState struct {
	Relay       *RelaySlot `json:",omitempty"`
	LocalUfrag  string
	LocalPwd    string
	RemoteUfrag string
	RemotePwd   string

	// RemoteAddr is the caller address nominated with USE-CANDIDATE. The
	// worker sends everything there, and only checks from there refresh
	// consent. A USE-CANDIDATE from another address re-nominates. It is the
	// zero value until nomination.
	RemoteAddr netip.AddrPort
}

type dtlsState struct {
	// Certificate (DER) and PrivateKey (PKCS #8 DER) are the worker's DTLS
	// certificate for this session. Its fingerprint is in the answer.
	Certificate []byte
	PrivateKey  []byte

	// CallerFingerprintHash and CallerFingerprint pin the caller's DTLS
	// certificate, from the offer (e.g. "sha-256", "AB:CD:...").
	CallerFingerprintHash string
	CallerFingerprint     string
}

type srtpState struct {
	// Profile is the negotiated SRTP protection profile. It is zero until the
	// DTLS handshake completes.
	Profile srtp.ProtectionProfile

	// Inbound maps each caller SSRC (audio and video alike) to the highest
	// extended sequence number (rollover counter << 16 | sequence number)
	// the worker has decrypted.
	Inbound map[uint32]uint64

	// Received is each caller SSRC's receive window below Inbound: bit i is
	// set when index Inbound[ssrc]-i was authenticated (bit 0 is Inbound
	// itself). It spans the 64-index SRTP replay window, so a planned export
	// states exactly which recent input it consumed (ADR 0009). A missing
	// entry is inexact; tracking then starts by assuming every index at or
	// below Inbound was consumed. Older workers ignore this optional field.
	Received map[uint32]uint64 `json:",omitempty"`
}

// trackState is one of the worker's outbound tracks. The worker echoes one
// of the caller's tracks back as its own continuous RTP stream: its own SSRC,
// and sequence numbers and timestamps that start at the worker's own random
// values. Audio and video are rewritten independently, each in its own
// sequence and timestamp space.
//
// Rewriting shifts the caller's sequence numbers and timestamps by offsets
// fixed at the first packet, so loss and reordering on the caller's stream
// stay visible to the caller's jitter buffer and NACK logic.
type trackState struct {
	ID          string // msid track ID advertised in the answer
	MID         string // the answered m-line; empty when the track is not negotiated
	PayloadType uint8
	SSRC        uint32 // the worker's outbound SSRC

	// Rewriting.
	InitialSeq  uint16 // first outbound sequence number
	InitialTS   uint32 // first outbound timestamp
	Anchored    bool   // the offsets are fixed once the first packet arrives
	InboundSSRC uint32 // the caller SSRC this track echoes
	SeqOffset   uint16
	TSOffset    uint32

	// Counters updated at encrypt time.
	// AdvanceSinceSend accumulates takeover margins until this track sends.
	// It survives snapshots, including failed adoption and silent cameras.
	AdvanceSinceSend uint32
	Packets          uint64
	// HighestSentIndex is the highest extended sequence number (rollover
	// counter << 16 | sequence number) sent or durably reserved on the track.
	HighestSentIndex uint64
	// ReplayFloor protects cached indexes and advances to the snapshot high
	// water mark on later resumes. Never echo a
	// rewritten source index at or below it, including after planned resumes.
	// After a margin-zero move of an ever-replayed session, reordered late packets
	// never echoed by the old owner are dropped: a small quality cost, not a safety issue.
	ReplayFloor   uint64
	LastTimestamp uint32
	// SRTCPIndex is the last SRTCP index the worker used for RTCP it sent
	// with this track's SSRC as the sender: the keyframe requests (PLI) it
	// sends the caller on the video track. It stays zero until the first.
	SRTCPIndex uint32
	// Opened is the durable send gate (#738). The owner sets it, and a fenced
	// checkpoint stores it, before the track's first RTP packet. An unsent
	// track without it has never sent in any tenure, so takeover resumes it at
	// InitialSeq without a margin. It never clears.
	Opened bool `json:",omitempty"`
}

// negotiated reports whether the answer includes the track.
func (t *trackState) negotiated() bool {
	return t.MID != ""
}

// unopened reports a track that no tenure has opened for sending (#738).
func (t *trackState) unopened() bool {
	return t.Packets == 0 && !t.Opened
}

// rewrite returns the outbound header for an inbound packet. It reports false
// for packets from a caller SSRC other than the one the track echoes.
func (t *trackState) rewrite(in *rtp.Header) (rtp.Header, bool) {
	if !t.Anchored {
		t.Anchored = true
		t.InboundSSRC = in.SSRC
		t.SeqOffset = t.InitialSeq - in.SequenceNumber
		t.TSOffset = t.InitialTS - in.Timestamp
	} else if in.SSRC != t.InboundSSRC {
		return rtp.Header{}, false
	}

	// Header extensions are dropped: the answer negotiates none. Padding is
	// kept so padding-only packets still fill their place in the sequence.
	return rtp.Header{
		Version:        2,
		Padding:        in.Padding,
		PaddingSize:    in.PaddingSize,
		Marker:         in.Marker,
		PayloadType:    t.PayloadType,
		SequenceNumber: in.SequenceNumber + t.SeqOffset,
		Timestamp:      in.Timestamp + t.TSOffset,
		SSRC:           t.SSRC,
	}, true
}

// noteSent records a packet the track has encrypted.
func (t *trackState) noteSent(header *rtp.Header) {
	if t.Packets == 0 {
		t.HighestSentIndex = uint64(header.SequenceNumber)
	} else if index := extendIndex(t.HighestSentIndex, header.SequenceNumber); index > t.HighestSentIndex {
		t.HighestSentIndex = index
	}
	t.LastTimestamp = header.Timestamp
	t.Packets++
	t.AdvanceSinceSend = 0
}

// noteInbound records a packet the worker has decrypted.
func (s *srtpState) noteInbound(ssrc uint32, seq uint16) {
	if s.Received == nil {
		s.Received = make(map[uint32]uint64)
	}
	highest, ok := s.Inbound[ssrc]
	if !ok {
		s.Inbound[ssrc] = uint64(seq)
		s.Received[ssrc] = 1

		return
	}
	window, exact := s.Received[ssrc]
	if !exact {
		window = ^uint64(0) // conservative: an inherited export named no window
	}
	switch index := extendIndex(highest, seq); {
	case index > highest:
		if shift := index - highest; shift < replayWindow {
			window = window<<shift | 1
		} else {
			window = 1
		}
		s.Inbound[ssrc] = index
	case highest-index < replayWindow:
		window |= 1 << (highest - index)
	}
	s.Received[ssrc] = window
}

// extendIndex estimates the extended sequence number (rollover counter << 16
// | sequence number) of seq from the highest one seen so far, as in RFC 3711
// section 3.3.1.
func extendIndex(highest uint64, seq uint16) uint64 {
	roc := highest >> 16
	last := uint16(highest)

	if last < 1<<15 {
		if seq > last && seq-last > 1<<15 && roc > 0 {
			roc--
		}
	} else if last-(1<<15) > seq {
		roc++
	}

	return roc<<16 | uint64(seq)
}
