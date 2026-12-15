package mediaworker

import (
	"encoding/binary"
	"fmt"
	"sync"
)

// memberDTLSBound is one member transport's DTLS sequence bound (ADR 0020 §2):
// the checkpoint module holds one per member whose DTLS state it captures. A
// call has one member, so the module holds exactly one. The session's mu
// guards every field except epochWarning.
type memberDTLSBound struct {
	acknowledged *dtlsSequenceCheckpoint // captured next sequence of the last successful PutState
	provisional  *dtlsSequenceCheckpoint // first write capture, retained until acknowledgment
	requested    bool                    // one guard wakeup per bound value
	epochWarning sync.Once               // warn once for an unexpected plaintext checkpoint capture
}

// armed reports whether a checkpoint write has captured this member's bound.
func (b *memberDTLSBound) armed() bool {
	return b.provisional != nil || b.acknowledged != nil
}

// current returns the acknowledged bound, else the provisional one, else nil.
func (b *memberDTLSBound) current() *dtlsSequenceCheckpoint {
	if b.acknowledged != nil {
		return b.acknowledged
	}
	return b.provisional
}

// arm runs under session.mu before the first write is sent. Refuse plaintext
// setup: its exempt epoch cannot bound subsequent encrypted records.
func (b *memberDTLSBound) arm(next dtlsSequenceCheckpoint) error {
	if next.epoch == 0 {
		return fmt.Errorf("%w: epoch %d", errDTLSCheckpointEpoch, next.epoch)
	}
	if !b.armed() {
		b.provisional = &next
	}
	return nil
}

// acknowledge records a successful write's captured bound under session.mu.
// Keep the wakeup latch on identical acknowledgments: retransmission spam must
// not request another write until the acknowledged bound actually moves.
func (b *memberDTLSBound) acknowledge(next dtlsSequenceCheckpoint) {
	if bound := b.current(); bound == nil || *bound != next {
		b.requested = false
	}
	b.acknowledged = &next
	b.provisional = nil
}

// allow runs under session.mu, at the last point before a caller datagram can
// leave the worker. A coalesced datagram is all-or-nothing: every record must
// fit. No caller bytes are sent when any record cannot be parsed. On a drop,
// wake is true once per bound value: the caller then requests a checkpoint.
func (b *memberDTLSBound) allow(p []byte) (ok, wake bool) {
	bound := b.current()
	if bound == nil {
		return true, false // no checkpoint write has been attempted
	}
	// Invariant: every encrypted record this owner sends has
	// sequence < N_c + R for every checkpoint c that could be latest at takeover.
	// The first capture arms the provisional bound under this same lock;
	// only successful writes advance it. Serialized captures are monotone,
	// so a lost reply can only leave a stricter bound than the committed one.
	for len(p) > 0 {
		const headerBytes = 13 // DTLS 1.2, no connection ID negotiated by this worker
		if len(p) < headerBytes || !isDTLS(p) || p[0] == 25 {
			return false, b.latch()
		}
		size := headerBytes + int(binary.BigEndian.Uint16(p[11:13]))
		if size > len(p) {
			return false, b.latch()
		}
		epoch := binary.BigEndian.Uint16(p[3:5])
		sequence := uint64(binary.BigEndian.Uint16(p[5:7]))<<32 | uint64(binary.BigEndian.Uint32(p[7:11]))
		// Epoch zero is plaintext and has no AEAD nonce to reuse. Pion
		// coalesces its retransmitted ChangeCipherSpec with encrypted Finished;
		// allowing it is necessary to complete a handshake after packet loss.
		// Only the checkpointed encrypted epoch is supported; a new keyed epoch
		// would require an explicitly supported rekey protocol.
		if epoch != 0 && (epoch != bound.epoch || sequence >= bound.next+dtlsSequenceReservation) {
			return false, b.latch()
		}
		p = p[size:]
	}
	return true, false
}

// latch reports whether this drop is the first since the bound last moved.
func (b *memberDTLSBound) latch() bool {
	if b.requested {
		return false
	}
	b.requested = true
	return true
}

// allowDTLSLocked runs under session.mu and applies the call's one member
// bound. A dropped datagram counts once and requests one checkpoint per bound
// value, so the bound can advance.
func (c *sessionCheckpoint) allowDTLSLocked(p []byte) bool {
	ok, wake := c.dtls.allow(p)
	if !ok {
		c.session.worker.metrics.dtlsSequenceDrops.Add(1)
		if wake {
			c.request()
		}
	}
	return ok
}
