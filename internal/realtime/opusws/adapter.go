// Package opusws is the realtime model adapter for a raw-Opus WebSocket
// vendor shaped like xAI's Grok Voice Agent (ADR 0021 "Mapping: raw-Opus
// WebSocket vendor"): session.update selects audio/opus with binary transport
// both ways, session.updated is the ready rule, and each binary frame carries
// one raw Opus packet.
package opusws

import (
	"context"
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
	"github.com/gobwas/ws/wsutil"
	"github.com/relaishq/relais/internal/realtime"
)

const (
	Name                = "raw-opus-ws/v1"
	path                = "/v1/realtime"
	defaultOpenTimeout  = 10 * time.Second
	defaultCloseTimeout = 5 * time.Second
	audioQueuePackets   = 100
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

type Adapter struct{ cfg Config }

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
	conn, br, _, err := ws.Dialer{Header: ws.HandshakeHeaderHTTP(header)}.Dial(ctx, a.cfg.Endpoint.URL(path))
	if err != nil {
		var status ws.StatusError
		if errors.As(err, &status) {
			return nil, a.refuse(req.Scope, realtime.HTTPFailure(int(status), ""))
		}
		return nil, a.refuse(req.Scope, realtime.NewFailure(realtime.ReasonNetwork, "connect"))
	}
	s := &session{
		scope: req.Scope, sink: sink, logger: a.cfg.Logger, closeTimeout: a.cfg.CloseTimeout, conn: conn,
		audio: make(chan []byte, audioQueuePackets), done: make(chan struct{}), readerDone: make(chan struct{}),
	}
	s.rw = readWriter{Reader: conn, Writer: conn}
	if br != nil {
		s.rw.Reader = io.MultiReader(br, conn)
	}
	var update sessionUpdate
	update.Type = "session.update"
	update.Session.Instructions = req.Instructions
	update.Session.Audio.Input.Format.Type = "audio/opus"
	update.Session.Audio.Input.Transport = "binary"
	update.Session.Audio.Output.Format.Type = "audio/opus"
	update.Session.Audio.Output.Format.Ptime = int(a.cfg.OutputPtime / time.Millisecond)
	update.Session.Audio.Output.Transport = "binary"
	if f := s.ready(ctx, update); f != nil {
		_ = conn.Close()
		return nil, a.refuse(req.Scope, f)
	}
	go s.read()
	go s.write()
	sink.Event(req.Scope, realtime.Event{Kind: realtime.EventReady})
	a.cfg.Logger.Info("model session ready", "adapter", Name, "generation", req.Scope.Generation)
	return s, nil
}

func (a *Adapter) refuse(scope realtime.Scope, f *realtime.Failure) *realtime.Failure {
	a.cfg.Logger.Warn("model session open failed", "adapter", Name, "generation", scope.Generation, "reason", f.Reason, "code", f.Code)
	return f
}

type readWriter struct {
	io.Reader
	io.Writer
}

type session struct {
	scope        realtime.Scope
	sink         realtime.Sink
	logger       *slog.Logger
	closeTimeout time.Duration
	conn         net.Conn
	rw           readWriter
	writeMu      sync.Mutex
	audio        chan []byte
	dropped      atomic.Uint64
	done         chan struct{}
	readerDone   chan struct{}

	mu       sync.Mutex
	closing  bool
	finished bool
	result   realtime.Result

	closeOnce sync.Once
}

type serverEvent struct {
	Type       string `json:"type"`
	Transcript string `json:"transcript"`
}

// ready sends session.update and waits for session.updated under the open
// deadline. The vendor has no explicit ready event; this is the declared rule.
func (s *session) ready(ctx context.Context, update sessionUpdate) *realtime.Failure {
	if deadline, ok := ctx.Deadline(); ok {
		_ = s.conn.SetDeadline(deadline)
	}
	defer func() { _ = s.conn.SetDeadline(time.Time{}) }()
	b, err := json.Marshal(update)
	if err == nil {
		err = s.writeFrame(ws.OpText, b)
	}
	if err != nil {
		return realtime.NewFailure(realtime.ReasonNetwork, "connect")
	}
	for {
		data, op, err := wsutil.ReadServerData(s.rw)
		if err != nil {
			var closed wsutil.ClosedError
			if errors.As(err, &closed) {
				return closeFailure(closed.Code)
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return realtime.NewFailure(realtime.ReasonNetwork, "ready_timeout")
			}
			return realtime.NewFailure(realtime.ReasonNetwork, "transport_closed")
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

func closeFailure(code ws.StatusCode) *realtime.Failure {
	if c, ok := closeCodes[code]; ok {
		return realtime.NewFailure(c.reason, c.code)
	}
	return realtime.NewFailure(realtime.ReasonRemoteHangup, realtime.CodeUnknown)
}

func (s *session) writeFrame(op ws.OpCode, p []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return wsutil.WriteClientMessage(s.conn, op, p)
}

func (s *session) read() {
	defer close(s.readerDone)
	for {
		data, op, err := wsutil.ReadServerData(s.rw)
		if err != nil {
			s.mu.Lock()
			closing := s.closing
			s.mu.Unlock()
			var f *realtime.Failure
			var closed wsutil.ClosedError
			switch {
			case closing:
			case errors.As(err, &closed):
				f = closeFailure(closed.Code)
			default:
				f = realtime.NewFailure(realtime.ReasonConnectionLost, "transport_closed")
			}
			s.finish(f)
			return
		}
		switch op {
		case ws.OpBinary:
			s.sink.Audio(s.scope, realtime.Packet{Payload: slices.Clone(data)})
		case ws.OpText:
			var ev serverEvent
			if json.Unmarshal(data, &ev) != nil {
				continue
			}
			switch ev.Type {
			case "conversation.item.input_audio_transcription.updated":
				s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventTranscript, Transcript: &realtime.TranscriptFragment{Speaker: realtime.SpeakerUser, Text: ev.Transcript, Cumulative: true}})
			case "response.done":
				s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventResponseDone})
			case "error":
				s.logger.Warn("model warning", "adapter", Name, "generation", s.scope.Generation, "code", realtime.CodeUnknown)
				s.sink.Event(s.scope, realtime.Event{Kind: realtime.EventWarning, Warning: realtime.CodeUnknown})
			}
		}
	}
}

func (s *session) write() {
	for {
		select {
		case <-s.done:
			return
		case p := <-s.audio:
			if s.writeFrame(ws.OpBinary, p) != nil {
				s.dropped.Add(1)
			}
		}
	}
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
	_ = s.conn.Close()
}

// WriteAudio sends one raw Opus packet per binary frame: the caller's RTP
// payload, unchanged.
func (s *session) WriteAudio(p realtime.Packet) {
	select {
	case <-s.done:
		s.dropped.Add(1)
		return
	default:
	}
	select {
	case s.audio <- slices.Clone(p.Payload):
	default:
		s.dropped.Add(1)
	}
}

func (s *session) WriteVideo(realtime.Packet) { s.dropped.Add(1) }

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

// Close sends a normal close frame and waits up to the close timeout for the
// vendor to close the connection.
func (s *session) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()
		s.writeMu.Lock()
		err := ws.WriteFrame(s.conn, ws.MaskFrame(ws.NewCloseFrame(ws.NewCloseFrameBody(ws.StatusNormalClosure, ""))))
		s.writeMu.Unlock()
		if err == nil {
			timer := time.NewTimer(s.closeTimeout)
			select {
			case <-s.readerDone:
			case <-timer.C:
			}
			timer.Stop()
		}
		_ = s.conn.Close()
		<-s.readerDone
		s.finish(nil)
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
