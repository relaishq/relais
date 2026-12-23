// Package opusws is the realtime model adapter for a raw-Opus WebSocket
// vendor shaped like xAI's Grok Voice Agent (ADR 0021 "Mapping: raw-Opus
// WebSocket vendor"): session.update selects audio/opus with binary transport
// both ways, session.updated is the ready rule, and each binary frame carries
// one raw Opus packet.
package opusws

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gobwas/ws"
	"github.com/relaishq/relais/internal/realtime"
)

const (
	Name                = "raw-opus-ws/v1"
	path                = "/v1/realtime"
	defaultOpenTimeout  = 10 * time.Second
	defaultCloseTimeout = 5 * time.Second
	audioQueuePackets   = 100
	controlQueueFrames  = 16
	// writeTimeout bounds each frame write. A vendor that stops reading for
	// this long ends the session.
	writeTimeout = 2 * time.Second
	// maxMessageBytes bounds one vendor message, at startup and live. Raw
	// Opus packets and JSON events are far smaller.
	maxMessageBytes = 64 << 10
)

// Codes maps vendor error values to internal codes. No error values are
// documented, so every vendor value becomes realtime.CodeUnknown.
var Codes = realtime.CodeTable{}

// closeCodes maps WebSocket close codes (RFC 6455 section 7.4.1) to failures.
var closeCodes = map[ws.StatusCode]struct{ reason, code string }{
	ws.StatusNormalClosure:       {realtime.ReasonRemoteHangup, "normal_close"},
	ws.StatusGoingAway:           {realtime.ReasonRemoteHangup, "going_away"},
	ws.StatusPolicyViolation:     {realtime.ReasonRejected, "policy_violation"},
	ws.StatusInternalServerError: {realtime.ReasonProviderError, "server_error"},
	1013:                         {realtime.ReasonRateLimited, "try_again_later"},
}

type Config struct {
	Endpoint realtime.Endpoint
	Key      realtime.Key
	// OutputPtime is the model's packet duration: 10 or 20 ms (default 20).
	OutputPtime  time.Duration
	OpenTimeout  time.Duration
	CloseTimeout time.Duration
	Logger       *slog.Logger
}

type Adapter struct {
	cfg Config
	// netDial replaces the TCP dial in tests only; nil uses the default.
	netDial func(ctx context.Context, network, addr string) (net.Conn, error)
}

var errConfig = errors.New("opusws: invalid configuration")

func New(cfg Config) (*Adapter, error) {
	if !cfg.Endpoint.Valid() || cfg.Key.Empty() {
		return nil, errConfig
	}
	if cfg.OutputPtime == 0 {
		cfg.OutputPtime = 20 * time.Millisecond
	}
	if cfg.OutputPtime != 10*time.Millisecond && cfg.OutputPtime != 20*time.Millisecond {
		return nil, errConfig
	}
	if cfg.OpenTimeout <= 0 {
		cfg.OpenTimeout = defaultOpenTimeout
	}
	if cfg.CloseTimeout <= 0 {
		cfg.CloseTimeout = defaultCloseTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Adapter{cfg: cfg}, nil
}

func (a *Adapter) Name() string { return Name }

func (a *Adapter) Capabilities() realtime.Capabilities {
	return realtime.Capabilities{
		Input:    realtime.AudioFormat{Encoding: realtime.EncodingOpus, Framing: realtime.FramingRaw, Channels: 1},
		Output:   realtime.AudioFormat{Encoding: realtime.EncodingOpus, Framing: realtime.FramingRaw, Channels: 1, Durations: []time.Duration{a.cfg.OutputPtime}},
		Commands: []realtime.CommandKind{realtime.CommandClose},
	}
}

type sessionUpdate struct {
	Type    string `json:"type"`
	Session struct {
		Instructions string `json:"instructions,omitempty"`
		Audio        struct {
			Input  audioSide `json:"input"`
			Output audioSide `json:"output"`
		} `json:"audio"`
	} `json:"session"`
}
type audioSide struct {
	Format struct {
		Type  string `json:"type"`
		Ptime int    `json:"ptime_ms,omitempty"`
	} `json:"format"`
	Transport string `json:"transport"`
}

func (a *Adapter) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	if req.Video != nil {
		return nil, a.refuse(req.Scope, realtime.NewFailure(realtime.ReasonCodecUnsupported, "video_not_declared"))
	}
	if len(req.Vendor) > 0 {
		return nil, a.refuse(req.Scope, realtime.NewFailure(realtime.ReasonRejected, "vendor_settings"))
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.OpenTimeout)
	defer cancel()
	header := http.Header{}
	a.cfg.Key.SetAuthorization(header)
	var gate *authorizedConn
	dialer := ws.Dialer{Header: ws.HandshakeHeaderHTTP(header), NetDial: a.netDial, WrapConn: func(c net.Conn) net.Conn {
		gate = &authorizedConn{Conn: c, ctx: ctx, authorize: req.Authorize}
		return gate
	}}
	conn, br, _, err := dialer.Dial(ctx, a.cfg.Endpoint.URL(path))
	if err != nil {
		var status ws.StatusError
		switch {
		case gate != nil && gate.refused.Load():
			return nil, a.refuse(req.Scope, realtime.NewFailure(realtime.ReasonNetwork, "not_authorized"))
		case errors.As(err, &status):
			return nil, a.refuse(req.Scope, realtime.HTTPFailure(int(status), ""))
		case gate != nil && gate.authorized.Load():
			// The upgrade request may have reached the vendor and opened a
			// session whose reply was lost (ADR 0021 "Ambiguous create").
			return nil, a.refuse(req.Scope, realtime.NewFailure(realtime.ReasonBillingUncertain, "reply_lost"))
		default: // the dial or the TLS handshake: no request was sent
			return nil, a.refuse(req.Scope, realtime.NewFailure(realtime.ReasonNetwork, "connect"))
		}
	}
	s := &session{
		scope: req.Scope, sink: sink, logger: a.cfg.Logger, closeTimeout: a.cfg.CloseTimeout, conn: conn, r: conn,
		audio: make(chan []byte, audioQueuePackets), control: make(chan ws.Frame, controlQueueFrames),
		done: make(chan struct{}), readerDone: make(chan struct{}), writerDone: make(chan struct{}),
	}
	if br != nil {
		s.r = io.MultiReader(br, conn)
	}
	var update sessionUpdate
	update.Type = "session.update"
	update.Session.Instructions = req.Instructions
	update.Session.Audio.Input.Format.Type = "audio/opus"
	update.Session.Audio.Input.Transport = "binary"
	update.Session.Audio.Output.Format.Type = "audio/opus"
	update.Session.Audio.Output.Format.Ptime = int(a.cfg.OutputPtime / time.Millisecond)
	update.Session.Audio.Output.Transport = "binary"
	go s.write()
	if f := s.ready(ctx, update); f != nil {
		s.abort()
		return nil, a.refuse(req.Scope, f)
	}
	s.readyAt = time.Now()
	go s.read()
	sink.Event(req.Scope, realtime.Event{Kind: realtime.EventReady})
	a.cfg.Logger.Info("model session ready", "adapter", Name, "generation", req.Scope.Generation)
	return s, nil
}

// authorizedConn runs the host's last permit check at the first write: after
// the TCP connection and the TLS handshake, immediately before the upgrade
// request, which carries the key and opens the vendor session. A refusal
// fails that write, so the vendor receives no request; once it passed
// (authorized), the vendor may have the request.
type authorizedConn struct {
	net.Conn
	ctx        context.Context
	authorize  func() error
	once       sync.Once
	err        error
	refused    atomic.Bool
	authorized atomic.Bool
}

var errNotAuthorized = errors.New("opusws: session not authorized")

func (c *authorizedConn) Write(p []byte) (int, error) {
	c.once.Do(func() {
		if tc, ok := c.Conn.(*tls.Conn); ok {
			if c.err = tc.HandshakeContext(c.ctx); c.err != nil {
				return
			}
		}
		if c.authorize != nil && c.authorize() != nil {
			c.refused.Store(true)
			c.err = errNotAuthorized
			return
		}
		c.authorized.Store(true)
	})
	if c.err != nil {
		return 0, c.err
	}
	return c.Conn.Write(p)
}

func (a *Adapter) refuse(scope realtime.Scope, f *realtime.Failure) *realtime.Failure {
	a.cfg.Logger.Warn("model session open failed", "adapter", Name, "generation", scope.Generation, "reason", f.Reason, "code", f.Code)
	return f
}

// session owns one WebSocket. One reader goroutine parses frames under the
// message size limit; one writer goroutine performs every write, control
// replies included, each under a write deadline.
type session struct {
	scope        realtime.Scope
	sink         realtime.Sink
	logger       *slog.Logger
	closeTimeout time.Duration
	conn         net.Conn
	r            io.Reader
	readyAt      time.Time // session time zero for transcript stamps
	audio        chan []byte
	control      chan ws.Frame
	dropped      atomic.Uint64
	done         chan struct{}
	readerDone   chan struct{}
	writerDone   chan struct{}

	mu       sync.Mutex
	closing  bool
	finished bool
	stopped  bool              // the writer sends no more audio
	failure  *realtime.Failure // first failure seen by the writer
	result   realtime.Result

	closeOnce sync.Once
}

type serverEvent struct {
	Type       string `json:"type"`
	Transcript string `json:"transcript"`
}

// ready sends session.update and waits for session.updated under the open
// context. The vendor has no explicit ready event; this is the declared rule.
// Cancelling the context, or its deadline, ends the wait at once.
func (s *session) ready(ctx context.Context, update sessionUpdate) *realtime.Failure {
	b, err := json.Marshal(update)
	if err != nil || !s.queueControl(ws.NewTextFrame(b)) {
		return realtime.NewFailure(realtime.ReasonNetwork, "connect")
	}
	stop := context.AfterFunc(ctx, func() { _ = s.conn.SetReadDeadline(time.Now()) })
	f := s.awaitUpdated()
	if !stop() && f == nil {
		// The context ended as session.updated arrived; the read deadline
		// may already be set, so the session cannot continue.
		f = realtime.NewFailure(realtime.ReasonNetwork, "ready_timeout")
	}
	return f
}

func (s *session) awaitUpdated() *realtime.Failure {
	for {
		op, data, f := s.readMessage()
		if f != nil {
			if f.Code == "transport_closed" {
				return realtime.NewFailure(realtime.ReasonNetwork, "transport_closed")
			}
			return f
		}
		if op != ws.OpText {
			s.dropped.Add(1) // audio before the ready rule is not live
			continue
		}
		var ev serverEvent
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "session.updated":
			return nil
		case "error":
			return realtime.NewFailure(realtime.ReasonRejected, realtime.CodeUnknown)
		}
	}
}

// readMessage returns the next data message. It answers pings through the
// writer, maps a close frame to its failure, and refuses any message larger
// than maxMessageBytes before reading its payload.
func (s *session) readMessage() (ws.OpCode, []byte, *realtime.Failure) {
	var (
		op  ws.OpCode
		msg []byte
	)
	for {
		h, err := ws.ReadHeader(s.r)
		if err != nil {
			return 0, nil, readFailure(err)
		}
		if h.Length < 0 || h.Masked || h.Rsv != 0 || (h.OpCode.IsControl() && (!h.Fin || h.Length > ws.MaxControlFramePayloadSize)) {
			return 0, nil, realtime.NewFailure(realtime.ReasonProviderError, "protocol_error")
		}
		// Compare with the remaining room, never a sum: a declared length
		// near math.MaxInt64 must not overflow or reach make.
		if !h.OpCode.IsControl() && uint64(h.Length) > uint64(maxMessageBytes-len(msg)) {
			return 0, nil, realtime.NewFailure(realtime.ReasonProviderError, "message_too_large")
		}
		payload := make([]byte, h.Length)
		if _, err := io.ReadFull(s.r, payload); err != nil {
			return 0, nil, readFailure(err)
		}
		switch h.OpCode {
		case ws.OpPing:
			s.queueControl(ws.NewPongFrame(payload))
			continue
		case ws.OpPong:
			continue
		case ws.OpClose:
			code, _ := ws.ParseCloseFrameData(payload)
			s.queueControl(ws.NewCloseFrame(ws.NewCloseFrameBody(code, "")))
			return 0, nil, closeFailure(code)
		case ws.OpContinuation:
			if op == 0 {
				return 0, nil, realtime.NewFailure(realtime.ReasonProviderError, "protocol_error")
			}
		case ws.OpText, ws.OpBinary:
			if op != 0 {
				return 0, nil, realtime.NewFailure(realtime.ReasonProviderError, "protocol_error")
			}
			op = h.OpCode
		default:
			return 0, nil, realtime.NewFailure(realtime.ReasonProviderError, "protocol_error")
		}
		msg = append(msg, payload...)
		if h.Fin {
			return op, msg, nil
		}
	}
}

func readFailure(err error) *realtime.Failure {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return realtime.NewFailure(realtime.ReasonNetwork, "ready_timeout")
	}
	return realtime.NewFailure(realtime.ReasonConnectionLost, "transport_closed")
}

func closeFailure(code ws.StatusCode) *realtime.Failure {
	if c, ok := closeCodes[code]; ok {
		return realtime.NewFailure(c.reason, c.code)
	}
	return realtime.NewFailure(realtime.ReasonRemoteHangup, realtime.CodeUnknown)
}

// queueControl hands a frame to the writer. It reports false once the
// session has ended or the control queue is full.
func (s *session) queueControl(f ws.Frame) bool {
	select {
	case <-s.done:
		return false
	case s.control <- f:
		return true
	default:
		return false
	}
}

func (s *session) read() {
	defer close(s.readerDone)
	for {
		op, data, f := s.readMessage()
		if f != nil {
			s.mu.Lock()
			switch {
			case s.failure != nil:
				f = s.failure
			case s.closing:
				f = nil
			case f.Code == "ready_timeout":
				f = realtime.NewFailure(realtime.ReasonConnectionLost, "transport_closed")
			}
			s.mu.Unlock()
			s.finish(f)
			return
		}
		switch op {
		case ws.OpBinary:
			s.sink.Audio(s.scope, realtime.Packet{Payload: data})
		case ws.OpText:
			var ev serverEvent
			if json.Unmarshal(data, &ev) != nil {
				continue
			}
			switch ev.Type {
			case "conversation.item.input_audio_transcription.updated":
				// The vendor sends no times: the adapter stamps each
				// fragment with its arrival, in session milliseconds.
				at := time.Since(s.readyAt).Milliseconds()
				s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventTranscript, Transcript: &realtime.TranscriptFragment{Speaker: realtime.SpeakerUser, Text: ev.Transcript, StartMS: at, EndMS: at, Cumulative: true}})
			case "input_audio_buffer.speech_started":
				s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventSpeechStarted})
			case "response.done":
				s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventResponseDone})
			case "error":
				s.logger.Warn("model warning", "adapter", Name, "generation", s.scope.Generation, "code", realtime.CodeUnknown)
				s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventWarning, Warning: realtime.CodeUnknown})
			}
		}
	}
}

// write is the only goroutine that writes to the socket. Control frames go
// before queued audio. A write that misses its deadline may leave a partial
// frame, so it ends the session. A close frame is the last frame written.
// After the session ends, the writer flushes queued control frames (a close
// reply) and closes the socket.
func (s *session) write() {
	defer close(s.writerDone)
	defer func() { _ = s.conn.Close() }()
	for {
		var f ws.Frame
		select {
		case f = <-s.control:
		default:
			select {
			case <-s.done:
				s.flushControl()
				return
			case f = <-s.control:
			case p := <-s.audio:
				f = ws.NewBinaryFrame(p)
			}
		}
		if err := s.writeFrame(f); err != nil {
			s.mu.Lock()
			s.stopped = true
			if s.failure == nil && !s.closing {
				s.failure = realtime.NewFailure(realtime.ReasonConnectionLost, "write_failed")
			}
			s.mu.Unlock()
			_ = s.conn.Close() // the reader sees the closed socket and finishes
			<-s.done
			return
		}
		if f.Header.OpCode == ws.OpClose {
			// A sent close frame is the last frame: queued audio is
			// discarded, so no caller media follows it on the wire.
			s.mu.Lock()
			s.stopped = true
			s.mu.Unlock()
			<-s.done
			return
		}
	}
}

func (s *session) flushControl() {
	for {
		select {
		case f := <-s.control:
			if s.writeFrame(f) != nil || f.Header.OpCode == ws.OpClose {
				return
			}
		default:
			return
		}
	}
}

func (s *session) writeFrame(f ws.Frame) error {
	if err := s.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return ws.WriteFrame(s.conn, ws.MaskFrame(f))
}

// abort ends a session that never became ready: no events, socket closed.
func (s *session) abort() {
	s.mu.Lock()
	s.finished = true
	s.mu.Unlock()
	close(s.done)
	_ = s.conn.Close()
	<-s.writerDone
}

// finish records the result once. The vendor reports no final usage, so
// usage is never confirmed.
func (s *session) finish(f *realtime.Failure) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.result = realtime.Result{Failure: f}
	s.mu.Unlock()
	if f != nil {
		s.logger.Warn("model session ended", "adapter", Name, "generation", s.scope.Generation, "reason", f.Reason, "code", f.Code)
	}
	s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventUsage, Usage: &realtime.Usage{}})
	s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventClosed, Failure: f})
	close(s.done)
}

// WriteAudio sends one raw Opus packet per binary frame: the caller's RTP
// payload, unchanged. It refuses the packet once the session is closing or
// has finished, or its writer has stopped: no frame would carry it. The
// session counts finished as soon as it ends, before its sink hears it.
func (s *session) WriteAudio(p realtime.Packet) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.finished || s.stopped {
		s.dropped.Add(1)
		return false
	}
	select {
	case s.audio <- slices.Clone(p.Payload):
		return true
	default:
		s.dropped.Add(1)
		return false
	}
}

func (s *session) WriteVideo(realtime.Packet) bool { s.dropped.Add(1); return false }

func (s *session) Send(c realtime.Command) error {
	if c.Kind != realtime.CommandClose {
		return realtime.ErrUnsupported
	}
	select {
	case <-s.done:
		return realtime.ErrClosed
	default:
	}
	s.Close()
	return nil
}

// Close sends a normal close frame through the writer and waits up to the
// close timeout for the vendor to close the connection. Then it closes the
// socket, which ends a blocked read or write at once, so Close is bounded by
// the close timeout plus one write deadline.
func (s *session) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()
		if s.queueControl(ws.NewCloseFrame(ws.NewCloseFrameBody(ws.StatusNormalClosure, ""))) {
			timer := time.NewTimer(s.closeTimeout)
			select {
			case <-s.readerDone:
			case <-timer.C:
			}
			timer.Stop()
		}
		_ = s.conn.Close()
		<-s.readerDone
		<-s.writerDone
	})
	<-s.done
}

func (s *session) Done() <-chan struct{} { return s.done }

func (s *session) Result() realtime.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result
}

func (s *session) Dropped() uint64 { return s.dropped.Load() }
