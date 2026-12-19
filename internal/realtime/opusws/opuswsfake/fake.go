// Package opuswsfake is a loopback fake of a raw-Opus WebSocket realtime
// vendor shaped like xAI's Grok Voice Agent (ADR 0021 "Fakes"). It requires
// the bearer header, session.update with audio/opus and binary transport both
// ways, answers session.updated, records each binary frame it hears and
// speaks raw Opus packets back. It never contacts a real vendor.
package opuswsfake

import (
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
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
	Fault       Fault
	Status      int
	RedirectTo  string
	CloseCode   ws.StatusCode
	// ErrorType and ErrorCode fill error events.
	ErrorType, ErrorCode string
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
	defer conn.Close()
	var writeMu sync.Mutex
	send := func(op ws.OpCode, p []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsutil.WriteServerMessage(conn, op, p)
	}
	sendJSON := func(v any) { b, _ := json.Marshal(v); _ = send(ws.OpText, b) }
	updated := false
	for {
		data, op, err := wsutil.ReadClientData(conn)
		if err != nil {
			if _, ok := err.(wsutil.ClosedError); ok {
				s.mu.Lock()
				s.closeFrames++
				s.mu.Unlock()
			}
			return
		}
		if op == ws.OpBinary {
			h := sha256.Sum256(data)
			s.mu.Lock()
			if updated {
				s.received = append(s.received, h)
			} else {
				s.mediaBeforeUpdated++
			}
			s.mu.Unlock()
			continue
		}
		var ev clientEvent
		if json.Unmarshal(data, &ev) != nil || ev.Type != "session.update" || updated {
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
		if s.opts.Fault == FaultNoUpdated {
			continue
		}
		s.mu.Lock()
		updated = true
		s.mu.Unlock()
		sendJSON(map[string]any{"type": "session.updated", "session": ev.Session})
		go s.speak(conn, send, sendJSON)
	}
}

func (s *Server) speak(conn net.Conn, send func(ws.OpCode, []byte) error, sendJSON func(any)) {
	o := s.opts
	if o.Fault == FaultErrorAfterUpdated {
		sendJSON(map[string]any{"type": "error", "error": map[string]string{"type": o.ErrorType, "code": o.ErrorCode}})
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
	for _, t := range o.Transcripts {
		sendJSON(map[string]any{"type": "conversation.item.input_audio_transcription.updated", "transcript": t})
	}
	sendJSON(map[string]any{"type": "response.done"})
	if o.Fault == FaultCloseAfterOutput {
		time.Sleep(50 * time.Millisecond)
		_ = send(ws.OpClose, ws.NewCloseFrameBody(o.CloseCode, "fake close"))
		time.Sleep(50 * time.Millisecond)
		_ = conn.Close()
	}
}
