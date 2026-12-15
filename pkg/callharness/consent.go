package callharness

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/relaishq/relais/internal/udpbuffer"
)

// The caller observes its ICE consent checks on its own UDP socket, not
// through the PeerConnection: Pion's GetStats is not safe while the
// PeerConnection closes, and a worker can close it at any time (a hangup,
// or its consent timer, sends a DTLS close_notify on which Pion closes the
// PeerConnection itself). The caller's ICE agent runs on a UDP mux over a
// socket the harness owns, wrapped in stunObserver, which timestamps every
// STUN binding request the caller sends and every binding success response
// it receives for one of them. Nothing here calls into the PeerConnection.

const (
	stunHeaderSize      = 20
	stunMagicCookie     = 0x2112A442
	stunBindingRequest  = 0x0001
	stunBindingSuccess  = 0x0101
	stunTransactionSize = 12

	// maxUnansweredChecks bounds the binding requests the observer waits
	// on; the caller sends one every 2 s once connected.
	maxUnansweredChecks = 1024
	// maxWrittenChecks bounds the transaction IDs the observer remembers,
	// about 2 h of checks. Past it the unanswered list is incomplete.
	maxWrittenChecks = 4096
)

// callerSocket is the UDP socket a call's ICE agent sends and receives on,
// through mux, with the observer in between.
type callerSocket struct {
	loggers  *callerLoggerFactory
	mux      *ice.UDPMuxDefault
	observer *stunObserver
	// Nil retains the existing loopback-only candidate filter.
	candidateIP net.IP
}

// loopbackCallerSocket opens a loopback UDP socket for one call.
func (h *Harness) loopbackCallerSocket(rec *recorder) (*callerSocket, error) {
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
	if err != nil {
		return nil, fmt.Errorf("callharness: caller socket: %w", err)
	}
	return h.wrapCallerSocket(rec, conn), nil
}

func (h *Harness) wrapCallerSocket(rec *recorder, conn net.PacketConn) *callerSocket {
	loggers := h.callerLoggers(rec)
	udpbuffer.Apply(conn, udpbuffer.Caller) // the echo arrives here; best effort, silent
	observer := newStunObserver(conn, rec)
	if rec.trace != nil {
		rec.trace.bind(conn.LocalAddr())
	}

	return &callerSocket{
		mux: ice.NewUDPMuxDefault(ice.UDPMuxParams{
			UDPConn: observer,
			Logger:  loggers.NewLogger("ice"),
		}),
		loggers:  loggers,
		observer: observer,
	}
}

// close closes the mux and the socket under it.
func (s *callerSocket) close() error {
	return s.mux.Close()
}

func newStunObserver(conn net.PacketConn, rec *recorder) *stunObserver {
	return &stunObserver{conn: conn, rec: rec, unanswered: make(map[[stunTransactionSize]byte]struct{}), written: make(map[[stunTransactionSize]byte]struct{})}
}

// stunObserver is a net.PacketConn over the caller's UDP socket that records
// the caller's consent checks. It does not embed the socket, so the mux uses
// its ReadFrom and WriteTo.
type stunObserver struct {
	conn                         net.PacketConn
	sendTiming                   func(string, time.Time, time.Time)
	audioSchedule, videoSchedule atomic.Pointer[time.Time]
	// videoFrameSent, when set, observes each video frame's marker packet;
	// videoFrame describes the frame sendVideo is writing.
	videoFrameSent func(VideoFrameSent)
	dropVideoFrame func(VideoFrameSent) bool
	videoFrame     atomic.Pointer[VideoFrameSent]
	rec            *recorder

	mu         sync.Mutex
	unanswered map[[stunTransactionSize]byte]struct{}
	// written keeps every request transaction ID the caller tried to send,
	// even after its answer or a failed write. Pion uses a fresh ID for
	// each request; a reused one could match another request's answer.
	written map[[stunTransactionSize]byte]struct{}
	// checks counts the binding requests sent to, and the answers received
	// from, each remote address. The caller has one local socket, so each
	// remote address is one candidate pair. The dial report reads them.
	checks      map[string]*pairChecks
	inspectSend func([]byte) // test-only observation of caller ciphertext headers
	inspect     func([]byte) // test-only raw caller observation; nil normally
}

// pairChecks counts one candidate pair's binding requests and answers.
type pairChecks struct {
	sent, answered                    uint64
	firstSent, lastSent, lastAnswered time.Time
}

// WriteTo sends a packet. A binding request counts as sent only once the
// write succeeded. Its answer is awaited from just before the write, so a
// response that the read loop sees before WriteTo returns still matches; the
// request is timestamped then too, so it never appears after its answer.
func (o *stunObserver) WriteTo(p []byte, addr net.Addr) (int, error) {
	txID, isRequest := stunMessage(p, stunBindingRequest)
	if !isRequest {
		if o.droppedVideo(p) {
			return len(p), nil
		}
		n, err := o.conn.WriteTo(p, addr)
		if o.rec.trace != nil {
			o.rec.trace.socket(AudioSocketWrite, p, n, err)
		}
		if err == nil {
			o.observeMediaSend(p[:n], time.Now())
			o.mu.Lock()
			if o.inspectSend != nil {
				o.inspectSend(p[:n])
			}
			o.mu.Unlock()
		}
		return n, err
	}

	o.mu.Lock()
	_, untracked := o.written[txID]
	if len(o.written) >= maxWrittenChecks {
		untracked = true
	} else {
		o.written[txID] = struct{}{}
	}
	if len(o.unanswered) >= maxUnansweredChecks {
		clear(o.unanswered)
	}
	o.unanswered[txID] = struct{}{}
	o.mu.Unlock()
	if untracked {
		o.rec.consentAmbiguous()
	}

	sentAt := time.Now()
	n, err := o.conn.WriteTo(p, addr)
	if err != nil {
		o.mu.Lock()
		delete(o.unanswered, txID)
		o.mu.Unlock()

		return n, err
	}
	o.rec.consentRequest(sentAt, time.Now(), txID)
	o.countCheck(addr, sentAt, false)

	return n, nil
}

func (o *stunObserver) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := o.conn.ReadFrom(p)
	if o.rec.trace != nil && n > 0 {
		o.rec.trace.socket(AudioSocketRead, p[:n], n, err)
	}
	if err != nil {
		return n, addr, err
	}
	if o.rec.crypto != nil {
		o.rec.crypto.observe(p[:n])
	}
	o.mu.Lock()
	if o.inspect != nil {
		o.inspect(p[:n])
	}
	o.mu.Unlock()
	if txID, ok := stunMessage(p[:n], stunBindingSuccess); ok {
		o.mu.Lock()
		_, answers := o.unanswered[txID]
		delete(o.unanswered, txID)
		o.mu.Unlock()
		if answers {
			now := time.Now()
			o.rec.consentResponse(now, txID)
			o.countCheck(addr, now, true)
		}
	}

	return n, addr, nil
}

// countCheck counts a binding request sent to addr, or an answer from it.
func (o *stunObserver) countCheck(addr net.Addr, at time.Time, answer bool) {
	if addr == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.checks == nil {
		o.checks = make(map[string]*pairChecks)
	}
	pair := o.checks[addr.String()]
	if pair == nil {
		pair = &pairChecks{}
		o.checks[addr.String()] = pair
	}
	if answer {
		pair.answered++
		pair.lastAnswered = at
		return
	}
	pair.sent++
	if pair.firstSent.IsZero() {
		pair.firstSent = at
	}
	pair.lastSent = at
}

// candidatePairs returns the checks counted so far, one entry per remote
// address in address order, with times as offsets from the dial's start.
func (o *stunObserver) candidatePairs() []CandidatePairChecks {
	local := o.conn.LocalAddr().String()
	offset := func(at time.Time) time.Duration {
		if at.IsZero() {
			return 0
		}
		return o.rec.since(at)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	pairs := make([]CandidatePairChecks, 0, len(o.checks))
	for remote, pair := range o.checks {
		pairs = append(pairs, CandidatePairChecks{
			Local: local, Remote: remote,
			ChecksSent: pair.sent, ResponsesReceived: pair.answered,
			FirstCheck: offset(pair.firstSent), LastCheck: offset(pair.lastSent), LastResponse: offset(pair.lastAnswered),
		})
	}
	slices.SortFunc(pairs, func(a, b CandidatePairChecks) int { return strings.Compare(a.Remote, b.Remote) })

	return pairs
}

func (o *stunObserver) Close() error                       { return o.conn.Close() }
func (o *stunObserver) LocalAddr() net.Addr                { return o.conn.LocalAddr() }
func (o *stunObserver) SetDeadline(t time.Time) error      { return o.conn.SetDeadline(t) }
func (o *stunObserver) SetReadDeadline(t time.Time) error  { return o.conn.SetReadDeadline(t) }
func (o *stunObserver) SetWriteDeadline(t time.Time) error { return o.conn.SetWriteDeadline(t) }

// stunMessage returns the transaction ID of a STUN message of the given type,
// read from its header only.
func stunMessage(p []byte, messageType uint16) ([stunTransactionSize]byte, bool) {
	var txID [stunTransactionSize]byte
	if len(p) < stunHeaderSize || p[0]&0xc0 != 0 ||
		binary.BigEndian.Uint16(p[0:2]) != messageType ||
		binary.BigEndian.Uint32(p[4:8]) != stunMagicCookie {
		return txID, false
	}
	copy(txID[:], p[8:stunHeaderSize])

	return txID, true
}

// consentAmbiguous records that an answer may match another request than
// its own, so the unanswered list is incomplete. The flag is sticky.
func (r *recorder) consentAmbiguous() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.consentIncomplete = true
}

// consentRequest records a binding request the caller sent: the write began
// at start and returned at end. Past the observer's bound, or when hangup
// discards a request whose write began during the call, the unanswered list
// is incomplete. The counts are unaffected.
func (r *recorder) consentRequest(start, end time.Time, txID [stunTransactionSize]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hungUp {
		if r.since(start) <= r.hungUpAt {
			r.consentIncomplete = true
		}
		return
	}
	r.consentEvent(start, 1, 0)
	if _, answered := r.consentEarly[txID]; answered {
		delete(r.consentEarly, txID)
		return
	}
	if len(r.consentOpen) >= maxUnansweredChecks {
		r.consentIncomplete = true
		return
	}
	r.consentOpen[txID] = ConsentSend{Start: r.since(start), End: r.since(end)}
}

// consentResponse records a binding success response to one of them. An
// answer read before WriteTo records its request waits in consentEarly.
func (r *recorder) consentResponse(at time.Time, txID [stunTransactionSize]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hungUp {
		return
	}
	r.consentEvent(at, 0, 1)
	if _, open := r.consentOpen[txID]; open {
		delete(r.consentOpen, txID)
		return
	}
	if len(r.consentEarly) >= maxUnansweredChecks {
		r.consentIncomplete = true
		return
	}
	r.consentEarly[txID] = struct{}{}
}

// consentEvent adds a sample with the running totals of requests sent and
// responses received. Samples stay in time order: a request recorded just
// after its own answer (see WriteTo) takes the answer's time. It runs under
// r.mu.
func (r *recorder) consentEvent(at time.Time, requests, responses uint64) {
	sample := consentSample{at: r.since(at), requests: requests, responses: responses}
	if n := len(r.consent); n > 0 {
		last := r.consent[n-1]
		sample.at = max(sample.at, last.at)
		sample.requests += last.requests
		sample.responses += last.responses
	}
	r.consent = append(r.consent, sample)
}
