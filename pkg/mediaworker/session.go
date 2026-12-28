package mediaworker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/relaytrace"

	"github.com/pion/dtls/v3"
	"github.com/pion/dtls/v3/pkg/crypto/fingerprint"
	"github.com/pion/dtls/v3/pkg/crypto/selfsign"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/workerprobe"
	"github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"
)

const (
	// sessionIDLength is also the length of the worker's ICE ufrag: the ufrag
	// is the session ID, so whoever reads a STUN USERNAME (the worker today,
	// a relay later) knows which session a caller's packets belong to.
	sessionIDLength = 16
	icePwdLength    = 32

	receiveMTU = 8192

	// replayWindow matches Pion's default SRTP/SRTCP replay window.
	replayWindow = 64
)

var errNoSRTPProfile = errors.New("mediaworker: DTLS negotiated no supported SRTP protection profile")

// supportedSRTPProfiles are offered to the caller in the DTLS use_srtp
// extension, in preference order.
var supportedSRTPProfiles = []dtls.SRTPProtectionProfile{
	dtls.SRTP_AEAD_AES_128_GCM,
	dtls.SRTP_AEAD_AES_256_GCM,
	dtls.SRTP_AES128_CM_HMAC_SHA1_80,
	dtls.SRTP_AES128_CM_HMAC_SHA1_32,
}

// session is one caller's WebRTC connection on this media worker.
//
// state is the session state as one plain value (see sessionState).
// dtlsConn, srtpIn and srtpOut are caches built from it. mu is the session's
// one lock: it guards state and the caches, and every packet the session
// sends or receives is processed under it, so a snapshot taken under mu is
// atomic with the counters (see export).
type session struct {
	closeErr         error // available after closeOnce completes
	carrier          *carrierICE
	carrierPeers     map[netip.Addr]bool // granted at admission; the TURN server can expire an entry that is never written to
	nomination       *CarrierNomination
	commitTimer      *time.Timer // releases a carrier whose prepared answer never reaches signaling
	pendingRestart   *pendingRestart
	revokedRelayLegs map[netip.AddrPort]bool
	relayDelivery    *relayDelivery // C for the live generation; never exported
	relayAborted     uint64         // fences an in-flight offer racing with rollback
	previousRelay    relayPath
	previousUntil    time.Time

	id     string // state.ID; never changes
	worker *Worker
	log    logging.LeveledLogger

	mu           sync.Mutex
	state        sessionState
	unit         ownedUnit // one call is one unit (ADR 0020 §2); see ownedUnit for its locks
	dtlsConn     *dtls.Conn
	srtpIn       *srtp.Context // decrypts caller to worker
	srtpOut      *srtp.Context // encrypts worker to caller
	earlyPackets []earlyPacket // guarded by mu; ciphertext awaiting initial SRTP keys

	// fenced is set under mu when exported, when its lease is lost, or when
	// a failed resume must close without disturbing the continuing caller.
	// From then on this worker processes none of the session's packets and
	// sends the caller nothing, not even the close_notify of closing the
	// DTLS connection: the session continues on another worker.
	fenced atomic.Bool

	// decryptFailures counts SRTP and SRTCP packets from the caller that this
	// worker could not authenticate or decrypt. replayRejections separately
	// counts packets the replay window rejected as duplicate or too old.
	decryptFailures  atomic.Uint64
	replayRejections atomic.Uint64
	// restoredWindows names caller SSRCs whose exact replay window this
	// resume restored; it is set before adoption and never persisted.
	restoredWindows      map[uint32]bool
	audioRate, videoRate sourceRate  // guarded by mu
	rtcpRate             packetMeter // guarded by mu

	callerSequenceReserve uint32 // active recovery reserve, guarded by mu
	// openingAudio/openingVideo: Opened is set but not yet acknowledged by a
	// checkpoint write, so the track must not send (#738). Guarded by mu.
	openingAudio, openingVideo bool
	held                       []heldSend         // guarded by mu; sends waiting for their track's mark
	markGate                   context.CancelFunc // guarded by mu; ends a blocked test snapshot gate
	openTimers                 []*time.Timer      // guarded by mu; release held tracks at OpenHoldBound

	// Runtime plumbing, rebuilt by a worker that resumes the session.
	dtlsEndpoint  *dtlsEndpoint
	nominated     chan struct{} // closed when the caller first nominates an address
	nominatedOnce sync.Once
	consent       *time.Timer // set and stopped under mu; closes the session when consent checks stop

	// Scratch buffers for packet processing; guarded by mu.
	rtcpBuf    []byte
	decryptBuf []byte
	plainBuf   []byte
	encryptBuf []byte

	// ctx is the session's lifetime; close cancels it.
	ctx                 context.Context
	cancel              context.CancelFunc
	closeOnce           sync.Once
	componentMode       bool
	componentHistory    []byte    // guarded by mu; legacy v1 component fixture only
	needsKeyframe       bool      // resumed video may not yet have a known inbound SSRC
	video               *videoTap // agent video input; nil without a video agent
	cacheMu             sync.Mutex
	collector           frameCollector     // guarded by mu
	replay              []framecache.Frame // loaded and encoded before adoption
	afterReplay         bool               // first live video must follow the cached burst
	replaying           bool
	replayStart         uint64
	replayTimestamp     uint32
	replayAnchorAt      time.Time
	replayBurstDuration time.Duration
}

// newSession creates a session for an offer: the session state with fresh
// ICE credentials, a fresh DTLS certificate and an outbound echo track for
// each accepted m-line. The session answers the caller's ICE checks as soon
// as the worker registers it.
func newSession(w *Worker, offer *remoteOffer) (*session, error) {
	return newSessionWithCarrier(w, offer, nil, sessionstore.ControlLease{})
}

// newSessionWithCarrier creates a session on carrier, if any. guard is the
// control lease that admitted a held carrier; it is empty otherwise.
func newSessionWithCarrier(w *Worker, offer *remoteOffer, carrier *carrierICE, guard sessionstore.ControlLease) (*session, error) {
	id, err := randomString(sessionIDLength)
	if err != nil {
		return nil, err
	}
	if carrier != nil && guard.Holder != "" {
		id = "turn" + id
	}
	pwd, err := randomString(icePwdLength)
	if err != nil {
		return nil, err
	}
	certDER, keyDER, err := newCertificate()
	if err != nil {
		return nil, err
	}
	audio, err := newTrackState(offer.accepted(mediaAudio))
	if err != nil {
		return nil, err
	}
	video, err := newTrackState(offer.accepted(mediaVideo))
	if err != nil {
		return nil, err
	}

	if a, v, ok := workerprobe.InitialSequences(w.localAddr); ok {
		if audio.negotiated() {
			audio.InitialSeq = a
		}
		if video.negotiated() {
			video.InitialSeq = v
		}
	}
	sess := sessionFromStateOnCarrier(w, sessionState{
		Version: sessionStateVersion,
		ID:      id,
		ICE: iceState{
			LocalUfrag:  id,
			LocalPwd:    pwd,
			RemoteUfrag: offer.iceUfrag,
			RemotePwd:   offer.icePwd,
		},
		DTLS: dtlsState{
			Certificate:           certDER,
			PrivateKey:            keyDER,
			CallerFingerprintHash: offer.fingerprintHash,
			CallerFingerprint:     offer.fingerprint,
		},
		SRTP:  srtpState{Inbound: make(map[uint32]uint64)},
		Audio: audio,
		Video: video,
	}, carrier, guard)
	sess.componentMode = w.cfg.SplitCheckpoints
	if err := sess.initAgent(false, ResumeOptions{}); err != nil {
		sess.close()
		return nil, &createStepError{err, "agent"}
	}
	// A model bridge needs an accepted Opus audio m-line: a video-only offer,
	// or one whose audio is not Opus, is refused before any model work.
	if m := sess.modelHostLocked(); m != nil {
		if offer.accepted(mediaAudio) == nil {
			sess.close()
			return nil, fmt.Errorf("%w: model bridge requires Opus audio", ErrUnsupportedOffer)
		}
		m.fixCallerVideo(offer)
	}
	return sess, nil
}

// sessionFromState builds the runtime plumbing around a session state: a
// new session's, or one being resumed. The consent timer starts at once, and
// a shared socket routes the session to this worker.
func sessionFromState(w *Worker, state sessionState) *session {
	return sessionFromStateOnCarrier(w, state, nil, sessionstore.ControlLease{})
}

// snapshotState is the session state in its encoded form: the transport
// state with the owned unit's agent state in sessionState.Agent. It shares
// the agent state's slices; callers that keep it clone as before. The caller
// holds mu.
func (s *session) snapshotState() sessionState {
	state := s.state
	state.Agent = s.unit.agentState
	return state
}

// adoptSnapshotState installs an encoded session state: sessionState.Agent
// goes to the owned unit and the rest to the session. The session's own
// state.Agent stays zero. The caller holds mu or owns the session alone.
func (s *session) adoptSnapshotState(state sessionState) {
	s.unit.agentState, state.Agent = state.Agent, agentState{}
	s.state = state
}

func sessionFromStateOnCarrier(w *Worker, state sessionState, carrier *carrierICE, guard sessionstore.ControlLease) *session {
	ctx, cancel := context.WithCancel(context.Background())
	sess := &session{
		carrier:    carrier,
		id:         state.ID,
		worker:     w,
		log:        w.cfg.LoggerFactory.NewLogger("session"),
		nominated:  make(chan struct{}),
		rtcpBuf:    make([]byte, receiveMTU),
		decryptBuf: make([]byte, receiveMTU),
		plainBuf:   make([]byte, receiveMTU),
		encryptBuf: make([]byte, receiveMTU),
		ctx:        ctx,
		cancel:     cancel,
	}
	sess.adoptSnapshotState(state)
	sess.unit.carrierGuard = guard
	sess.unit.checkpoint = newSessionCheckpoint(sess)
	now := time.Now()
	sess.audioRate.peak, sess.audioRate.peakAt = state.Checkpoint.RTPPacketRate, now
	sess.videoRate.peak, sess.videoRate.peakAt = state.Checkpoint.RTPPacketRate, now
	sess.rtcpRate.peak, sess.rtcpRate.peakAt = state.Checkpoint.SRTCPPacketRate, now
	sess.dtlsEndpoint = newDTLSEndpoint(sess)
	// close takes mu before reading consent, even if the timer fires now.
	sess.mu.Lock()
	sess.consent = time.AfterFunc(w.cfg.consentTimeout, sess.consentExpired)
	if carrier != nil {
		sess.consent.Stop()
	}
	sess.mu.Unlock()
	w.claimSession(sess.id)

	return sess
}

// answerParams is the session's half of the SDP answer.
func (s *session) answerParams() answerParams {
	s.mu.Lock()
	defer s.mu.Unlock()

	tracks := make(map[string]trackState)
	for _, track := range []trackState{s.state.Audio, s.state.Video} {
		if track.negotiated() {
			tracks[track.MID] = track
		}
	}

	candidate := s.worker.MediaAddr()
	if s.state.ICE.Relay != nil {
		candidate = s.state.ICE.Relay.Public
	}
	return answerParams{
		iceUfrag:    s.state.ICE.LocalUfrag,
		icePwd:      s.state.ICE.LocalPwd,
		fingerprint: certificateFingerprint(s.state.DTLS.Certificate),
		candidate:   candidate,
		tracks:      tracks,
	}
}

// run drives the session after the answer is sent: it waits for the caller
// to nominate an address, runs the DTLS handshake as the DTLS server, derives
// the SRTP keys and keeps the session alive until the caller hangs up, its
// consent expires or the session is closed.
func (s *session) run() {
	defer s.close()

	dtlsConn, err := s.connect()
	if dtlsConn != nil {
		// close may already have run (and found no DTLS connection to
		// close), so run closes the connection it created too. A second
		// Close is harmless.
		defer func() { _ = dtlsConn.Close() }()
	}
	if err != nil {
		s.log.Warnf("session %s: %v", s.id, err)

		return
	}
	s.log.Infof("session %s: established with %s", s.id, s.dtlsEndpoint.RemoteAddr())
	s.serve(dtlsConn)
}

// connect waits for the caller's nomination, runs the DTLS handshake and
// starts SRTP. It returns the DTLS connection whenever it created one.
func (s *session) connect() (*dtls.Conn, error) {
	if s.carrier != nil {
		// Control starts the nomination budget only when it commits the answer.
		select {
		case <-s.nominated:
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	}
	connectCtx, cancel := context.WithTimeout(s.ctx, s.worker.cfg.ConnectTimeout)
	defer cancel()

	select {
	case <-s.nominated:
	case <-connectCtx.Done():
		return nil, fmt.Errorf("caller did not complete ICE: %w", connectCtx.Err())
	}

	options, err := s.dtlsServerOptions()
	if err != nil {
		return nil, fmt.Errorf("DTLS options: %w", err)
	}
	dtlsConn, err := dtls.ServerWithOptions(s.dtlsEndpoint, s.dtlsEndpoint.RemoteAddr(), options...)
	if err != nil {
		return nil, fmt.Errorf("create DTLS server: %w", err)
	}
	s.mu.Lock()
	s.dtlsConn = dtlsConn
	s.mu.Unlock()

	if err := dtlsConn.HandshakeContext(connectCtx); err != nil {
		return dtlsConn, fmt.Errorf("DTLS handshake: %w", err)
	}
	workerprobe.BeforeSRTP(s.worker.localAddr, connectCtx, s.id)
	if _, err := s.startSRTP(dtlsConn); err != nil {
		return dtlsConn, fmt.Errorf("start SRTP: %w", err)
	}

	workerprobe.BeforeInitialSnapshot(s.worker.localAddr, s.ctx, s.id)
	// The background loop can store the handshake and then accept changed
	// agent state before this attempt. A skip means a checkpoint is already
	// durable; the loop will persist the newer pair after the save interval.
	if err := s.unit.checkpoint.persist(s.ctx, checkpointOptional); err != nil && !errors.Is(err, errCheckpointSkipped) {
		return dtlsConn, err
	}
	if s.unit.agent != nil && s.unit.agent.v2 != nil {
		close(s.unit.agent.v2.ready)
	}
	return dtlsConn, nil
}

// serve keeps an established session alive until the caller hangs up, its
// consent expires or the session is closed. WebRTC without data channels
// carries no DTLS application data, but the DTLS connection still has to be
// read so alerts are processed: a close_notify from the caller ends the
// session.
func (s *session) serve(dtlsConn *dtls.Conn) {
	buf := make([]byte, receiveMTU)
	for {
		if _, err := dtlsConn.Read(buf); err != nil {
			s.log.Debugf("session %s: DTLS closed: %v", s.id, err)

			return
		}
	}
}

func (s *session) dtlsServerOptions() ([]dtls.ServerOption, error) {
	s.mu.Lock()
	certDER, keyDER := s.state.DTLS.Certificate, s.state.DTLS.PrivateKey
	s.mu.Unlock()

	key, err := x509.ParsePKCS8PrivateKey(keyDER)
	if err != nil {
		return nil, err
	}
	cert := tls.Certificate{Certificate: [][]byte{certDER}, PrivateKey: key}

	return []dtls.ServerOption{
		dtls.WithCertificates(cert),
		dtls.WithSRTPProtectionProfiles(supportedSRTPProfiles...),
		dtls.WithExtendedMasterSecret(dtls.RequireExtendedMasterSecret),
		dtls.WithClientAuth(dtls.RequireAnyClientCert),
		// WebRTC certificates are self-signed; the caller is authenticated by
		// the fingerprint from its offer instead, in verifyCallerCertificate.
		dtls.WithInsecureSkipVerify(true),
		dtls.WithVerifyPeerCertificate(s.verifyCallerCertificate),
		dtls.WithLoggerFactory(s.worker.cfg.LoggerFactory),
	}, nil
}

// verifyCallerCertificate checks the caller's DTLS certificate against the
// fingerprint in its SDP offer.
func (s *session) verifyCallerCertificate(rawCerts [][]byte, _ [][]*x509.Certificate) error {
	if len(rawCerts) == 0 {
		return errors.New("mediaworker: caller sent no DTLS certificate")
	}
	cert, err := x509.ParseCertificate(rawCerts[0])
	if err != nil {
		return err
	}

	s.mu.Lock()
	hashName, want := s.state.DTLS.CallerFingerprintHash, s.state.DTLS.CallerFingerprint
	s.mu.Unlock()

	hash, err := fingerprint.HashFromString(hashName)
	if err != nil {
		return err
	}
	got, err := fingerprint.Fingerprint(cert, hash)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, want) {
		return errors.New("mediaworker: caller DTLS certificate does not match the offer's fingerprint")
	}

	return nil
}

// startSRTP derives the session's SRTP keys from the DTLS connection
// (RFC 5764) and builds the inbound and outbound SRTP contexts. The keys are
// not part of the session state: they can always be derived again from the
// DTLS connection, which is how a resumed session gets them. They are
// returned for that case.
func (s *session) startSRTP(conn *dtls.Conn) (srtp.SessionKeys, error) {
	dtlsProfile, ok := conn.SelectedSRTPProtectionProfile()
	if !ok {
		return srtp.SessionKeys{}, errNoSRTPProfile
	}
	profile, err := srtpProfile(dtlsProfile)
	if err != nil {
		return srtp.SessionKeys{}, err
	}

	connState, ok := conn.ConnectionState()
	if !ok {
		return srtp.SessionKeys{}, errors.New("mediaworker: DTLS connection state unavailable")
	}
	config := srtp.Config{Profile: profile}
	if err := config.ExtractSessionKeysFromDTLS(&connState, false); err != nil {
		return srtp.SessionKeys{}, err
	}

	in, err := srtp.CreateContext(config.Keys.RemoteMasterKey, config.Keys.RemoteMasterSalt, profile,
		srtp.SRTPReplayProtection(replayWindow), srtp.SRTCPReplayProtection(replayWindow))
	if err != nil {
		return srtp.SessionKeys{}, err
	}
	out, err := srtp.CreateContext(config.Keys.LocalMasterKey, config.Keys.LocalMasterSalt, profile)
	if err != nil {
		return srtp.SessionKeys{}, err
	}

	s.mu.Lock()
	s.state.SRTP.Profile = profile
	s.srtpIn = in
	s.srtpOut = out
	// Install and drain under one lock: a later packet cannot overtake input
	// received during the handshake. Resume has no registered caller yet.
	var results []mediaPacketResult
	for _, pkt := range s.earlyPackets {
		if !s.fenced.Load() {
			result := s.processSRTPPacketLocked(pkt)
			// Admission cannot block on a cache channel: the shared pending cap
			// includes queued and in-flight work and matches channel capacity.
			s.appendFrame(result.complete)
			results = append(results, result)
		}
	}
	s.earlyPackets = nil
	s.mu.Unlock()
	for _, result := range results {
		s.logDecryptFailure(result.protocol, result.failure, result.decryptErr)
	}

	return config.Keys, nil
}

// handlePacket demultiplexes a non-STUN packet from the caller (RFC 7983):
// DTLS records go to the DTLS connection, SRTP and SRTCP are handled here.
func (s *session) handlePacket(pkt []byte) {
	switch {
	case isDTLS(pkt):
		s.dtlsEndpoint.deliver(pkt)
	case isRTCP(pkt):
		s.handleRTCP(pkt)
	case isRTP(pkt):
		s.handleRTP(pkt)
	}
}

// handleRTP decrypts a packet from the caller and echoes it back on the
// outbound track for its payload type (Opus on the audio track, VP8 on the
// video track). A model-bridge call's H.264 goes to its model, not back.
func (s *session) handleRTP(pkt []byte) {
	s.handleSRTPPacket(earlyPacket{data: pkt})
}

// handleRTPLocked is the ordinary authenticated media path; callers hold mu.
func (s *session) handleRTPLocked(pkt []byte, path relayPath) (complete *framecache.Frame, failure uint64, decryptErr error) {

	// A successful decryption advances the inbound SRTP context's rollover
	// counter and replay window, so the session state records the packet's
	// index at once, from the header the context authenticated. Nothing that
	// can fail may sit between the two, or a snapshot would carry an index
	// behind the context's.
	var authenticated rtp.Header
	plain, err := s.srtpIn.DecryptRTP(s.decryptBuf, pkt, &authenticated)
	if err != nil {
		if s.rejectedReplay(err) {
			return
		}
		failure, decryptErr = s.decryptFailures.Add(1), err
		s.worker.metrics.decryptFailures.Add(1)

		return
	}
	oldInbound := s.state.SRTP.Inbound[authenticated.SSRC]
	s.state.SRTP.noteInbound(authenticated.SSRC, authenticated.SequenceNumber)
	if workerprobe.Enabled() {
		workerprobe.AfterDecrypt(s.worker.localAddr, s.id, authenticated.SSRC, extendIndex(oldInbound, authenticated.SequenceNumber))
	}
	if oldInbound>>16 != s.state.SRTP.Inbound[authenticated.SSRC]>>16 {
		s.unit.checkpoint.request()
	}

	if s.switchRelayLocked(path) {
		s.requestKeyframe("relay-change")
	}

	var in rtp.Packet
	if err := in.Unmarshal(plain); err != nil {
		s.log.Debugf("session %s: drop RTP packet: %v", s.id, err)

		return
	}

	track := s.trackFor(in.PayloadType)
	if track == nil {
		return
	}
	header, ok := track.rewrite(&in.Header)
	if !ok {
		return
	}
	if track == &s.state.Video && s.h264Locked() != nil {
		s.forwardModelVideoLocked(&in)
		return
	}
	if track == &s.state.Video && s.video != nil {
		now := time.Now()
		if s.video.push(&in, extendIndex(s.state.SRTP.Inbound[in.SSRC], in.SequenceNumber), now) && s.requestKeyframe("agent-wait") {
			s.video.requested(now)
		}
	}

	if track == &s.state.Audio && s.unit.agent != nil {
		if s.unit.agent.v2 != nil && s.unit.agent.v2.model != nil {
			s.forwardModelAudioLocked(&in)
			return
		}
		if _, echo := s.unit.agent.instance.(*agent.Echo); !echo {
			if s.worker.cfg.Relay != nil {
				s.audioRate.observe(time.Now(), extendIndex(s.state.SRTP.Inbound[in.SSRC], in.SequenceNumber), in.Timestamp, 48000)
			}
			s.enqueueAudio(&in, header)
			return
		}
		// Echo uses the original synchronous media path, with no queue,
		// payload copy or per-packet context. Progress shares its packet lock.
		s.unit.agentState.Progress = agent.Progress{SSRC: in.SSRC, Index: extendIndex(s.state.SRTP.Inbound[in.SSRC], in.SequenceNumber), Timestamp: in.Timestamp, Consumed: s.unit.agentState.Progress.Consumed + 1}
		s.unit.agentState.Revision++
	}

	if track == &s.state.Video && (s.replaying || track.ReplayFloor > 0 && extendIndex(track.HighestSentIndex, header.SequenceNumber) <= track.ReplayFloor) {
		return
	}
	if track == &s.state.Video && s.afterReplay {
		s.continueAfterReplay(&in, &header)
	}
	if track == &s.state.Video && s.worker.cfg.cacheEnabled() {
		complete = s.collector.push(&in, framecache.Track{Kind: track.ID, SSRC: track.SSRC})
		if complete != nil {
			complete.EchoTimestamp = header.Timestamp
		}
	}
	if s.worker.cfg.Relay != nil {
		meter := &s.audioRate
		if track == &s.state.Video {
			meter = &s.videoRate
		}
		clockRate := uint32(48000)
		if track == &s.state.Video {
			clockRate = 90000
		}
		meter.observe(time.Now(), s.state.SRTP.Inbound[in.SSRC], in.Timestamp, clockRate)
	}
	if !s.trackSendableLocked(track) {
		// Held until the Opened mark is durable (#738), then sent in order.
		payload := slices.Clone(in.Payload)
		s.holdLocked(track, func() { s.echoLocked(track, header, payload) })
		return
	}
	s.echoLocked(track, header, in.Payload)
	return
}

// echoLocked encrypts and sends one rewritten echo packet. Callers hold mu.
func (s *session) echoLocked(track *trackState, header rtp.Header, payload []byte) {
	out := rtp.Packet{Header: header, Payload: payload}
	n, err := marshalRTP(s.plainBuf, &out)
	if err != nil {
		s.log.Debugf("session %s: marshal echo packet: %v", s.id, err)

		return
	}
	encrypted, err := s.srtpOut.EncryptRTP(s.encryptBuf, s.plainBuf[:n], nil)
	if err != nil {
		s.log.Warnf("session %s: encrypt echo packet: %v", s.id, err)

		return
	}
	s.encryptBuf = encrypted[:cap(encrypted)]
	oldOutbound := track.HighestSentIndex
	track.noteSent(&header)
	if track.Packets == 1 {
		if roc, ok := s.srtpOut.ROC(track.SSRC); ok {
			track.HighestSentIndex = uint64(roc)<<16 | uint64(header.SequenceNumber)
		}
	}
	if track.Packets == 1 || oldOutbound>>16 != track.HighestSentIndex>>16 {
		s.unit.checkpoint.request()
	}

	if _, err := s.send(encrypted, s.state.ICE.RemoteAddr); err != nil {
		s.log.Debugf("session %s: send echo packet: %v", s.id, err)
	} else {
		s.tracePacket(encrypted, "echo")
	}
	if s.needsKeyframe && track == &s.state.Video {
		s.requestKeyframe("resume-first-video")
	}
	workerprobe.AfterEcho(s.worker.localAddr, s.ctx, s.id, s.plainBuf[:n])
}

// marshalRTP marshals p into a reused buffer. pion/rtp MarshalTo writes only
// the final padding-length byte, so the rest of the padding would keep the
// previous packet's bytes; they are zeroed here, as Marshal leaves them (#726).
func marshalRTP(buf []byte, p *rtp.Packet) (int, error) {
	n, err := p.MarshalTo(buf)
	if err != nil {
		return 0, err
	}
	if p.Padding {
		clear(buf[p.Header.MarshalSize()+len(p.Payload) : n-1])
	}

	return n, nil
}

// trackFor returns the outbound track that echoes a payload type, or nil.
func (s *session) trackFor(payloadType uint8) *trackState {
	for _, track := range []*trackState{&s.state.Audio, &s.state.Video} {
		if track.negotiated() && track.PayloadType == payloadType {
			return track
		}
	}

	return nil
}

// handleRTCP decrypts the caller's RTCP, which keeps the inbound SRTCP
// context current, and relays keyframe requests: when the caller's receiver
// asks for a keyframe (PLI or FIR) on the worker's video track, the worker
// asks the caller for a keyframe on the caller's source video. Other RTCP
// (reports, NACKs, ...) is not acted on.
func (s *session) handleRTCP(pkt []byte) {
	s.handleSRTPPacket(earlyPacket{data: pkt, rtcp: true})
}

func (s *session) handleRTCPLocked(pkt []byte, path relayPath) (failure uint64, decryptErr error) {
	plain, err := s.srtpIn.DecryptRTCP(s.rtcpBuf, pkt, nil)
	if err != nil {
		if s.rejectedReplay(err) {
			return
		}
		failure, decryptErr = s.decryptFailures.Add(1), err
		s.worker.metrics.decryptFailures.Add(1)

		return
	}
	if !s.state.Video.negotiated() && s.relayDelivery == nil {
		return
	}
	packets, err := rtcp.Unmarshal(plain)
	if err != nil {
		s.log.Debugf("session %s: drop RTCP packet: %v", s.id, err)

		return
	}
	s.noteDeliveryLocked(packets, path)
	if !s.state.Video.negotiated() {
		return
	}
	if trigger := keyframeRequest(packets, s.state.Video.SSRC); trigger != "" {
		s.requestKeyframe(trigger)
	}
	return
}

// keyframeRequest returns "PLI" or "FIR" when a compound RTCP packet asks
// for a keyframe on ssrc, and "" otherwise.
func keyframeRequest(packets []rtcp.Packet, ssrc uint32) string {
	for _, packet := range packets {
		switch p := packet.(type) {
		case *rtcp.PictureLossIndication:
			if p.MediaSSRC == ssrc {
				return "PLI"
			}
		case *rtcp.FullIntraRequest:
			for _, entry := range p.FIR {
				if entry.SSRC == ssrc {
					return "FIR"
				}
			}
		}
	}

	return ""
}

// requestKeyframe sends the caller a PLI for the video SSRC the video track
// echoes. It runs under mu. Until the first video packet arrives the worker
// does not know that SSRC, and there is no echo that could need a keyframe.
// It reports whether the PLI was sent.
func (s *session) requestKeyframe(trigger string) bool {
	video := &s.state.Video
	if s.fenced.Load() || !video.Anchored {
		return false
	}

	pli := rtcp.PictureLossIndication{SenderSSRC: video.SSRC, MediaSSRC: video.InboundSSRC}
	plain, err := pli.Marshal()
	if err != nil {
		s.log.Debugf("session %s: marshal PLI: %v", s.id, err)

		return false
	}
	// At the 2^31-packet SRTCP key lifetime, encryption fails: log and
	// cease transmitting PLIs rather than wrap/reuse an index under these keys.
	if s.worker.cfg.Relay != nil && !s.rtcpRate.allow(time.Now(), uint64(video.SRTCPIndex)+1, s.worker.cfg.CheckpointEnvelope.MaxSRTCPPacketRate, checkpointSRTCPBurst) {
		return false
	}
	encrypted, err := s.srtpOut.EncryptRTCP(s.encryptBuf, plain, nil)
	if err != nil {
		s.log.Warnf("session %s: encrypt PLI: %v", s.id, err)

		return false
	}
	s.encryptBuf = encrypted[:cap(encrypted)]
	if index, ok := s.srtpOut.Index(video.SSRC); ok {
		video.SRTCPIndex = index
	}

	if _, err := s.send(encrypted, s.state.ICE.RemoteAddr); err != nil {
		s.log.Debugf("session %s: send PLI: %v", s.id, err)

		return false
	}
	s.needsKeyframe = false
	if m := s.modelHostLocked(); m != nil {
		m.video.requested(m.now()) // whatever asked, the model's request is answered too
	}
	if relaytrace.Enabled() {
		relaytrace.Emit("keyframe-request", s.currentLeg().String(), nil)
	}
	s.tracePacketTrigger(encrypted, "keyframe-request", trigger)
	s.log.Debugf("session %s: caller sent %s for video ssrc %d; sent PLI for caller ssrc %d",
		s.id, trigger, video.SSRC, video.InboundSSRC)
	return true
}

func (s *session) consentExpired() {
	s.log.Infof("session %s: no ICE consent check from the nominated address for %s, closing",
		s.id, s.worker.cfg.consentTimeout)
	s.close()
}

// close ends the session: it sends close_notify to the caller (when DTLS is
// up) and removes the session from the worker. A fenced session, one that
// was exported for a handover, sends nothing: it just leaves this worker. It
// is safe to call more than once and from any goroutine.
func (s *session) close() {
	s.closeOnce.Do(func() {
		s.cancel()
		if s.unit.agent != nil && s.unit.agent.v2 != nil && s.unit.agent.v2.bridge != nil {
			if hooks, ok := s.unit.agent.v2.instance.(agenthost.BridgeHooks); ok {
				hooks.Closed()
			}
		}
		s.releaseMoveBytes()

		s.mu.Lock()
		s.consent.Stop()
		if s.commitTimer != nil {
			s.commitTimer.Stop()
		}
		for _, timer := range s.openTimers {
			timer.Stop()
		}
		dtlsConn := s.dtlsConn
		s.mu.Unlock()
		if dtlsConn != nil {
			_ = dtlsConn.Close()
		}
		_ = s.dtlsEndpoint.Close()

		if !s.fenced.Load() && s.worker.cfg.Relay == nil && s.worker.cfg.cacheEnabled() {
			s.cacheMu.Lock()
			ctx, cancel := context.WithTimeout(context.Background(), ownershipTimeout)
			if err := s.worker.cfg.FrameCache.DeleteSession(ctx, s.id); err != nil {
				s.log.Warnf("session %s: delete frames: %v", s.id, err)
			}
			cancel()
			s.cacheMu.Unlock()
		}
		if s.carrier != nil && s.carrier.bridge != nil {
			s.closeErr = s.carrier.bridge.close()
			if s.closeErr != nil {
				s.log.Warnf("session %s: release carrier: %v", s.id, s.closeErr)
			}
		}
		s.worker.forget(s)
		s.worker.releaseSession(s.id)
		s.log.Infof("session %s: final decryption_failures=%d", s.id, s.decryptFailures.Load())
		if s.fenced.Load() {
			s.log.Debugf("session %s: handed over", s.id)
		} else {
			s.log.Debugf("session %s: closed", s.id)
		}
	})
}

// newTrackState creates the outbound track that answers an accepted m-line.
// A nil m-line gives the zero value: a track that is not negotiated.
func newTrackState(media *offeredMedia) (trackState, error) {
	if media == nil {
		return trackState{}, nil
	}

	var random [10]byte
	if _, err := rand.Read(random[:]); err != nil {
		return trackState{}, err
	}

	return trackState{
		ID:          media.kind, // "audio" or "video"
		MID:         media.mid,
		PayloadType: media.codec.payloadType,
		SSRC:        binary.BigEndian.Uint32(random[0:4]),
		// Reserve the upper half for a first takeover margin. A caller that
		// has never received this SSRC starts at ROC 0, so even an unanchored
		// handshake snapshot must not make its first echo start at ROC 1.
		InitialSeq: binary.BigEndian.Uint16(random[4:6]) & 0x7fff,
		InitialTS:  binary.BigEndian.Uint32(random[6:10]),
	}, nil
}

func srtpProfile(profile dtls.SRTPProtectionProfile) (srtp.ProtectionProfile, error) {
	switch profile {
	case dtls.SRTP_AEAD_AES_128_GCM:
		return srtp.ProtectionProfileAeadAes128Gcm, nil
	case dtls.SRTP_AEAD_AES_256_GCM:
		return srtp.ProtectionProfileAeadAes256Gcm, nil
	case dtls.SRTP_AES128_CM_HMAC_SHA1_80:
		return srtp.ProtectionProfileAes128CmHmacSha1_80, nil
	case dtls.SRTP_AES128_CM_HMAC_SHA1_32:
		return srtp.ProtectionProfileAes128CmHmacSha1_32, nil
	default:
		return 0, errNoSRTPProfile
	}
}

// newCertificate generates a self-signed DTLS certificate and returns it as
// DER plus its private key as PKCS #8 DER.
func newCertificate() (certDER, keyDER []byte, err error) {
	cert, err := selfsign.GenerateSelfSigned()
	if err != nil {
		return nil, nil, fmt.Errorf("mediaworker: generate DTLS certificate: %w", err)
	}
	keyDER, err = x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("mediaworker: encode DTLS key: %w", err)
	}

	return cert.Certificate[0], keyDER, nil
}

// certificateFingerprint is the SDP sha-256 fingerprint of a DER certificate,
// in upper-case hex as RFC 8122 writes it.
func certificateFingerprint(certDER []byte) string {
	digest := sha256.Sum256(certDER)
	parts := make([]string, len(digest))
	for i, b := range digest {
		parts[i] = fmt.Sprintf("%02X", b)
	}

	return strings.Join(parts, ":")
}

const iceChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// randomString returns n random ICE characters (RFC 8445 ice-char, without
// '+' and '/' so the value is also URL-safe).
func randomString(n int) (string, error) {
	out := make([]byte, n)
	limit := big.NewInt(int64(len(iceChars)))
	for i := range out {
		v, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		out[i] = iceChars[v.Int64()]
	}

	return string(out), nil
}

// Rate-limit failure logs and run them after releasing the packet-path lock.
// rejectedReplay counts a replay-window rejection (a duplicate or too-old
// index) separately from authentication and decryption failures. Pion's
// error type is unexported; TestReplayRejectionIsNotDecryptFailure pins
// its message. Runs under mu.
func (s *session) rejectedReplay(err error) bool {
	if !strings.Contains(err.Error(), "duplicated packet") {
		return false
	}
	if count := s.replayRejections.Add(1); count&(count-1) == 0 {
		s.log.Debugf("session %s: replay_rejections=%d: %v", s.id, count, err)
	}
	s.worker.metrics.replayRejections.Add(1)
	return true
}

func (s *session) logDecryptFailure(kind string, count uint64, err error) {
	if count != 0 && count&(count-1) == 0 {
		s.log.Infof("session %s: %s decryption_failures=%d: %v", s.id, kind, count, err)
	}
}
