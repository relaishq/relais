// Package opuswsfake is a loopback fake of a raw-Opus WebSocket realtime
// vendor shaped like xAI's Grok Voice Agent (ADR 0021 "Fakes"). It requires
// the bearer header, session.update with audio/opus and binary transport both
// ways, answers session.updated, records each binary frame it hears and
// speaks raw Opus packets back. It never contacts a real vendor.
package opuswsfake

import (
	"crypto/sha256"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gobwas/ws"
)

const Path = "/v1/realtime"

type Fault int

const (
	FaultNone Fault = iota
	// FaultStatus refuses the upgrade with Options.Status.
	FaultStatus
	// FaultRedirect replies 307 to Options.RedirectTo.
	FaultRedirect
	// FaultNoUpdated never answers session.update.
	FaultNoUpdated
	// FaultCloseAfterOutput closes with Options.CloseCode after speaking.
	FaultCloseAfterOutput
	// FaultErrorAfterUpdated sends one error event carrying Options.ErrorType
	// and Options.ErrorCode after session.updated.
	FaultErrorAfterUpdated
	// FaultStopReading stops reading the socket after session.updated, so the
	// client's writes eventually block.
	FaultStopReading
)

type Options struct {
	Key string
	// Output is fixture M, spoken after session.updated in bursts of
	// BurstPackets with BurstInterval between bursts (zero: one burst).
	Output        [][]byte
	BurstPackets  int
	BurstInterval time.Duration
	// Transcripts are cumulative caller transcripts sent after the output.
	Transcripts []string
	// BargeIn sends input_audio_buffer.speech_started BargeInDelay after
	// Output, as the vendor does when the caller talks over the model; after
	// ReplyDelay it speaks Reply, the next response.
	BargeIn                  bool
	BargeInDelay, ReplyDelay time.Duration
	// BargeInAfter, when set, is closed by the test to start BargeInDelay.
	BargeInAfter <-chan struct{}
	Reply        [][]byte
	Fault        Fault
	Status       int
	RedirectTo   string
	CloseCode    ws.StatusCode
	// ErrorType and ErrorCode fill error events.
	ErrorType, ErrorCode string
	// UpdatedDelay delays session.updated.
	UpdatedDelay time.Duration
	// Pings are sent, one per PingInterval, while the session runs.
	Pings        int
	PingInterval time.Duration
	// OversizeStartup sends a text message of this many bytes, in 16 KiB
	// fragments, before session.updated. OversizeLive sends a binary one
	// after it.
	OversizeStartup, OversizeLive int
	// OverflowStartup and OverflowLive send a small text fragment and then
	// a continuation header that declares math.MaxInt64 bytes.
	OverflowStartup, OverflowLive bool
	// CloseDelay delays the FaultCloseAfterOutput close frame.
	CloseDelay time.Duration
}

type Server struct {
	URL  string
	opts Options
	http *httptest.Server

	mu                 sync.Mutex
	requests           int
	rejections         []string
	received           [][32]byte
	mediaBeforeUpdated int
	closeFrames        int
	protocolErrors     int
	audioAfterClose    int
	ended              int
	conns              []net.Conn
}

func New(opts Options) *Server {
	s := &Server{opts: opts}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.http.URL
	return s
}

func (s *Server) Close() {
	s.mu.Lock()
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	s.http.Close()
}

func (s *Server) Requests() int { s.mu.Lock(); defer s.mu.Unlock(); return s.requests }

func (s *Server) Rejections() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.rejections...)
}

// Received is the ordered SHA-256 of every binary frame heard after
// session.updated.
func (s *Server) Received() [][32]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][32]byte(nil), s.received...)
}

func (s *Server) MediaBeforeUpdated() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mediaBeforeUpdated
}

// ProtocolErrors counts client frames the fake could not parse.
func (s *Server) ProtocolErrors() int { s.mu.Lock(); defer s.mu.Unlock(); return s.protocolErrors }

// AudioAfterClose counts client audio frames that followed the client's
// close frame.
func (s *Server) AudioAfterClose() int { s.mu.Lock(); defer s.mu.Unlock(); return s.audioAfterClose }

// Ended counts WebSocket connections that have ended.
func (s *Server) Ended() int { s.mu.Lock(); defer s.mu.Unlock(); return s.ended }

// CloseFrames counts client close frames.
func (s *Server) CloseFrames() int { s.mu.Lock(); defer s.mu.Unlock(); return s.closeFrames }

func (s *Server) reject(w http.ResponseWriter, status int, check string) {
	s.mu.Lock()
	s.rejections = append(s.rejections, check)
	s.mu.Unlock()
	http.Error(w, check, status)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != Path {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	s.requests++
	s.mu.Unlock()
	switch s.opts.Fault {
	case FaultStatus:
		http.Error(w, "fake status", s.opts.Status)
		return
	case FaultRedirect:
		http.Redirect(w, r, s.opts.RedirectTo, http.StatusTemporaryRedirect)
		return
	}
	if s.opts.Key == "" || r.Header.Get("Authorization") != "Bearer "+s.opts.Key {
		s.reject(w, http.StatusUnauthorized, "bearer")
		return
	}
	conn, _, _, err := ws.UpgradeHTTP(r, w)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.conns = append(s.conns, conn)
	s.mu.Unlock()
	go s.session(conn)
}

type clientEvent struct {
	Type    string `json:"type"`
	Session struct {
		Audio struct {
			Input  side `json:"input"`
			Output side `json:"output"`
		} `json:"audio"`
	} `json:"session"`
}
type side struct {
	Format struct {
		Type string `json:"type"`
	} `json:"format"`
	Transport string `json:"transport"`
}

func (s *Server) session(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		s.ended++
		s.mu.Unlock()
	}()
	clientClosed := false
	var writeMu sync.Mutex
	// Every write, control replies included, goes through one lock so frames
	// never interleave.
	writeFrame := func(f ws.Frame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return ws.WriteFrame(conn, f)
	}
	send := func(op ws.OpCode, p []byte) error { return writeFrame(ws.NewFrame(op, true, p)) }
	sendJSON := func(v any) { b, _ := json.Marshal(v); _ = send(ws.OpText, b) }
	// sendOverflow sends a one-byte text fragment and then a continuation
	// header that declares math.MaxInt64 bytes, with no payload.
	sendOverflow := func() {
		writeMu.Lock()
		defer writeMu.Unlock()
		if ws.WriteFrame(conn, ws.NewFrame(ws.OpText, false, []byte("x"))) == nil {
			_ = ws.WriteHeader(conn, ws.Header{Fin: true, OpCode: ws.OpContinuation, Length: math.MaxInt64})
		}
	}
	var serverClosed atomic.Bool
	updated := false
	for {
		f, err := ws.ReadFrame(conn)
		if err != nil {
			return
		}
		if !f.Header.Masked || !f.Header.Fin {
			s.mu.Lock()
			s.protocolErrors++
			s.mu.Unlock()
			return
		}
		ws.Cipher(f.Payload, f.Header.Mask, 0)
		switch f.Header.OpCode {
		case ws.OpPing:
			_ = send(ws.OpPong, f.Payload)
			continue
		case ws.OpPong:
			continue
		case ws.OpClose:
			s.mu.Lock()
			s.closeFrames++
			s.mu.Unlock()
			clientClosed = true
			if !serverClosed.Swap(true) {
				_ = send(ws.OpClose, f.Payload)
			}
			continue // keep reading: frames after the close are counted
		case ws.OpBinary:
			h := sha256.Sum256(f.Payload)
			s.mu.Lock()
			if clientClosed {
				s.audioAfterClose++
			} else if updated {
				s.received = append(s.received, h)
			} else {
				s.mediaBeforeUpdated++
			}
			s.mu.Unlock()
			continue
		case ws.OpText:
		default:
			s.mu.Lock()
			s.protocolErrors++
			s.mu.Unlock()
			return
		}
		var ev clientEvent
		if json.Unmarshal(f.Payload, &ev) != nil || ev.Type != "session.update" || updated {
			continue
		}
		a := ev.Session.Audio
		if a.Input.Format.Type != "audio/opus" || a.Output.Format.Type != "audio/opus" || a.Input.Transport != "binary" || a.Output.Transport != "binary" {
			s.mu.Lock()
			s.rejections = append(s.rejections, "audio_format")
			s.mu.Unlock()
			sendJSON(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "code": "audio_format"}})
			continue
		}
		if s.opts.OversizeStartup > 0 {
			sendFragmented(writeFrame, ws.OpText, s.opts.OversizeStartup)
		}
		if s.opts.OverflowStartup {
			sendOverflow()
		}
		if s.opts.Fault == FaultNoUpdated {
			continue
		}
		time.Sleep(s.opts.UpdatedDelay)
		s.mu.Lock()
		updated = true
		s.mu.Unlock()
		sendJSON(map[string]any{"type": "session.updated", "session": ev.Session})
		go s.speak(send, writeFrame, sendJSON, sendOverflow, &serverClosed)
		if s.opts.Fault == FaultStopReading {
			<-make(chan struct{}) // until the server closes the connection
		}
	}
}

// sendFragmented sends one message of n bytes in 16 KiB fragments.
func sendFragmented(writeFrame func(ws.Frame) error, op ws.OpCode, n int) {
	chunk := make([]byte, 16<<10)
	for i := range chunk {
		chunk[i] = 'x'
	}
	for sent := 0; sent < n; sent += len(chunk) {
		part := chunk[:min(len(chunk), n-sent)]
		frameOp := op
		if sent > 0 {
			frameOp = ws.OpContinuation
		}
		if writeFrame(ws.NewFrame(frameOp, sent+len(part) >= n, part)) != nil {
			return
		}
	}
}

func (s *Server) speak(send func(ws.OpCode, []byte) error, writeFrame func(ws.Frame) error, sendJSON func(any), sendOverflow func(), serverClosed *atomic.Bool) {
	o := s.opts
	if o.Pings > 0 {
		go func() {
			for range o.Pings {
				if writeFrame(ws.NewPingFrame([]byte("p"))) != nil {
					return
				}
				time.Sleep(o.PingInterval)
			}
		}()
	}
	if o.Fault == FaultErrorAfterUpdated {
		sendJSON(map[string]any{"type": "error", "error": map[string]string{"type": o.ErrorType, "code": o.ErrorCode}})
	}
	if o.OversizeLive > 0 {
		sendFragmented(writeFrame, ws.OpBinary, o.OversizeLive)
	}
	if o.OverflowLive {
		sendOverflow()
	}
	burst := o.BurstPackets
	if burst <= 0 {
		burst = len(o.Output)
	}
	for i, p := range o.Output {
		if i > 0 && i%burst == 0 && o.BurstInterval > 0 {
			time.Sleep(o.BurstInterval)
		}
		if send(ws.OpBinary, p) != nil {
			return
		}
	}
	if o.BargeIn {
		if o.BargeInAfter != nil {
			<-o.BargeInAfter
		}
		time.Sleep(o.BargeInDelay)
		sendJSON(map[string]any{"type": "input_audio_buffer.speech_started"})
		time.Sleep(o.ReplyDelay)
		for _, p := range o.Reply {
			if send(ws.OpBinary, p) != nil {
				return
			}
		}
	}
	for _, t := range o.Transcripts {
		sendJSON(map[string]any{"type": "conversation.item.input_audio_transcription.updated", "transcript": t})
	}
	sendJSON(map[string]any{"type": "response.done"})
	if o.Fault == FaultCloseAfterOutput {
		// TCP keeps order: the close frame follows the output. The reader
		// keeps reading until the client closes the connection.
		time.Sleep(o.CloseDelay)
		serverClosed.Store(true)
		_ = send(ws.OpClose, ws.NewCloseFrameBody(o.CloseCode, "fake close"))
	}
}
