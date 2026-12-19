// Package gptlivefake is a loopback fake of an OpenAI GPT-Live shaped Live API
// (ADR 0021 "Fakes"). It follows the documented create contract, the
// oai-events data channel, session.started readiness and
// session.close/session.closed, and injects the faults the gates need. It
// never contacts a real vendor.
package gptlivefake

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

const CreatePath = "/v1/live/sessions"

type Fault int

const (
	FaultNone Fault = iota
	// FaultStartupError accepts the offer, sends an error event before
	// session.started, then closes.
	FaultStartupError
	// FaultNoDataChannel rejects the data channel section, so it never opens.
	FaultNoDataChannel
	// FaultNoClosed ignores session.close.
	FaultNoClosed
	// FaultLostReply starts the session and then drops the 201 reply.
	FaultLostReply
	// FaultStatus replies Options.Status with an error body.
	FaultStatus
	// FaultRedirect replies 307 to Options.RedirectTo.
	FaultRedirect
	// FaultDropAfterOutput closes the peer connection after speaking, without
	// session.closed.
	FaultDropAfterOutput
	// FaultErrorAfterStarted sends one error event after session.started.
	FaultErrorAfterStarted
)

type Transcript struct {
	Output  bool // assistant speech; otherwise caller speech
	Delta   string
	StartMS int64
	EndMS   int64
}

type Options struct {
	Key          string        // the expected bearer token
	StartedDelay time.Duration // after the data channel opens
	// Output is fixture M: payloads spoken after session.started, in send
	// order. OutputSeqs, when set, gives each one's RTP sequence number.
	Output         [][]byte
	OutputSeqs     []uint16
	OutputInterval time.Duration // zero sends a burst
	Transcripts    []Transcript
	Fault          Fault
	Status         int
	// ErrorType and ErrorCode fill every error body and error event.
	ErrorType, ErrorCode string
	RedirectTo           string
	UsageSeconds         float64
	// Generation, when set, is read at the moment each create arrives, so a
	// test can compare the durable generation with the request.
	Generation func() uint64
}

// Create records one accepted create request.
type Create struct {
	Model        string
	Instructions string
	InputItems   int
	Voice        string
	Generation   uint64
}

type Server struct {
	URL  string
	opts Options
	http *httptest.Server
	api  *webrtc.API

	mu                    sync.Mutex
	requests              int
	creates               []Create
	rejections            []string
	received              [][32]byte
	mediaBeforeStarted    int
	commandsBeforeStarted int
	closeRequests         int
	sentClosed            int
	peers                 []*webrtc.PeerConnection
}

func New(opts Options) (*Server, error) {
	if opts.ErrorType == "" {
		opts.ErrorType = "invalid_request_error"
	}
	if opts.UsageSeconds == 0 {
		opts.UsageSeconds = 15
	}
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	se := webrtc.SettingEngine{}
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetIncludeLoopbackCandidate(true)
	se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	s := &Server{opts: opts, api: webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se))}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.http.URL
	return s, nil
}

func (s *Server) Close() {
	s.http.Close()
	s.mu.Lock()
	peers := s.peers
	s.peers = nil
	s.mu.Unlock()
	for _, pc := range peers {
		_ = pc.Close()
	}
}

// Requests counts every HTTP request that reached the create path.
func (s *Server) Requests() int { s.mu.Lock(); defer s.mu.Unlock(); return s.requests }

// Creates lists the creates that passed every contract check.
func (s *Server) Creates() []Create {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Create(nil), s.creates...)
}

// Rejections lists the contract check each refused create failed.
func (s *Server) Rejections() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.rejections...)
}

// Received is the ordered SHA-256 of every caller payload the fake heard.
func (s *Server) Received() [][32]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][32]byte(nil), s.received...)
}

func (s *Server) MediaBeforeStarted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mediaBeforeStarted
}

func (s *Server) CommandsBeforeStarted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commandsBeforeStarted
}

func (s *Server) CloseRequests() int { s.mu.Lock(); defer s.mu.Unlock(); return s.closeRequests }

type createBody struct {
	Session struct {
		Model        string            `json:"model"`
		Instructions string            `json:"instructions"`
		Input        []json.RawMessage `json:"input"`
		Audio        *struct {
			Output struct {
				Voice string `json:"voice"`
			} `json:"output"`
		} `json:"audio"`
	} `json:"session"`
	Transport struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	} `json:"transport"`
}

// tokenProxy is the fake's own stand-in for rendered tokens: four bytes each.
const (
	maxInputItems  = 128
	maxInputTokens = 8192
)

func (s *Server) reject(w http.ResponseWriter, status int, check string) {
	s.mu.Lock()
	s.rejections = append(s.rejections, check)
	s.mu.Unlock()
	writeError(w, status, "invalid_request_error", check)
}

func writeError(w http.ResponseWriter, status int, typ, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": typ, "code": code, "message": "fake error " + typ + " " + code}})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != CreatePath || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	s.requests++
	s.mu.Unlock()
	switch s.opts.Fault {
	case FaultRedirect:
		http.Redirect(w, r, s.opts.RedirectTo, http.StatusTemporaryRedirect)
		return
	case FaultStatus:
		writeError(w, s.opts.Status, s.opts.ErrorType, s.opts.ErrorCode)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+s.opts.Key || s.opts.Key == "" {
		s.reject(w, http.StatusUnauthorized, "bearer")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		s.reject(w, http.StatusUnsupportedMediaType, "content_type")
		return
	}
	var body createBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		s.reject(w, http.StatusBadRequest, "json")
		return
	}
	if body.Transport.Type != "webrtc" {
		s.reject(w, http.StatusBadRequest, "transport_type")
		return
	}
	if check := offerCheck(body.Transport.SDP); check != "" {
		s.reject(w, http.StatusBadRequest, check)
		return
	}
	tokens := 0
	for _, item := range body.Session.Input {
		tokens += (len(item) + 3) / 4
	}
	if len(body.Session.Input) > maxInputItems || tokens > maxInputTokens {
		s.reject(w, http.StatusBadRequest, "input_limit")
		return
	}
	c := Create{Model: body.Session.Model, Instructions: body.Session.Instructions, InputItems: len(body.Session.Input)}
	if body.Session.Audio != nil {
		c.Voice = body.Session.Audio.Output.Voice
	}
	if s.opts.Generation != nil {
		c.Generation = s.opts.Generation()
	}
	s.mu.Lock()
	s.creates = append(s.creates, c)
	id := "live_fake_" + strconv.Itoa(len(s.creates))
	s.mu.Unlock()

	answer, err := s.answer(id, body.Transport.SDP)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "fake_answer")
		return
	}
	if s.opts.Fault == FaultLostReply {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"session": map[string]string{"id": id}, "transport": map[string]string{"type": "webrtc", "sdp": answer}})
}

// offerCheck returns the failed check, or "" for a gathered offer with audio.
// A gathered offer has candidates and a=end-of-candidates on its bundled
// transport: the first media section.
func offerCheck(raw string) string {
	var d sdp.SessionDescription
	if raw == "" || d.UnmarshalString(raw) != nil || len(d.MediaDescriptions) == 0 {
		return "offer"
	}
	audio := false
	for _, m := range d.MediaDescriptions {
		if m.MediaName.Media == "audio" && m.MediaName.Port.Value != 0 {
			audio = true
		}
	}
	if !audio {
		return "audio_section"
	}
	first := d.MediaDescriptions[0]
	_, end := first.Attribute("end-of-candidates")
	_, candidate := first.Attribute("candidate")
	if !end || !candidate {
		return "ungathered_offer"
	}
	return ""
}

func (s *Server) answer(id, offer string) (string, error) {
	pc, err := s.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.peers = append(s.peers, pc)
	s.mu.Unlock()
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "fake-model")
	if err != nil {
		return "", err
	}
	if _, err := pc.AddTrack(track); err != nil {
		return "", err
	}
	p := &peer{server: s, pc: pc, track: track, id: id, ready: make(chan struct{})}
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { go p.readCaller(t) })
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if dc.Label() != "oai-events" {
			return
		}
		p.dc = dc
		dc.OnOpen(func() { go p.start() })
		dc.OnMessage(func(m webrtc.DataChannelMessage) { p.command(m.Data) })
	})
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", err
	}
	a, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(a); err != nil {
		return "", err
	}
	<-gathered
	out := pc.LocalDescription().SDP
	if s.opts.Fault == FaultNoDataChannel {
		var d sdp.SessionDescription
		if err := d.UnmarshalString(out); err != nil {
			return "", err
		}
		for _, m := range d.MediaDescriptions {
			if m.MediaName.Media == "application" {
				m.MediaName.Port.Value = 0
			}
		}
		b, err := d.Marshal()
		if err != nil {
			return "", err
		}
		out = string(b)
	}
	return out, nil
}

type peer struct {
	server *Server
	pc     *webrtc.PeerConnection
	dc     *webrtc.DataChannel
	track  *webrtc.TrackLocalStaticRTP
	id     string

	mu      sync.Mutex
	started bool
	ready   chan struct{}
}

func (p *peer) isStarted() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.started }

func (p *peer) send(v any) {
	b, _ := json.Marshal(v)
	_ = p.dc.SendText(string(b))
}

func (p *peer) errorEvent(clientEventID string) map[string]any {
	e := map[string]any{"type": p.server.opts.ErrorType, "code": p.server.opts.ErrorCode, "message": "fake error"}
	if clientEventID != "" {
		e["client_event_id"] = clientEventID
	}
	return map[string]any{"type": "error", "event_id": "event_error", "error": e}
}

func (p *peer) start() {
	time.Sleep(p.server.opts.StartedDelay)
	if p.pc.ConnectionState() == webrtc.PeerConnectionStateClosed {
		return
	}
	if p.server.opts.Fault == FaultStartupError {
		p.send(p.errorEvent(""))
		time.Sleep(50 * time.Millisecond)
		_ = p.pc.Close()
		return
	}
	p.mu.Lock()
	p.started = true
	close(p.ready)
	p.mu.Unlock()
	p.send(map[string]any{"type": "session.started", "session": map[string]string{"id": p.id}})
	if p.server.opts.Fault == FaultErrorAfterStarted {
		p.send(p.errorEvent(""))
	}
	for _, t := range p.server.opts.Transcripts {
		typ := "session.input_transcript.delta"
		if t.Output {
			typ = "session.output_transcript.delta"
		}
		p.send(map[string]any{"type": typ, "delta": t.Delta, "start_ms": t.StartMS, "end_ms": t.EndMS})
	}
	p.speak()
	if p.server.opts.Fault == FaultDropAfterOutput {
		time.Sleep(100 * time.Millisecond)
		_ = p.pc.Close()
	}
}

func (p *peer) speak() {
	o := p.server.opts
	for i, payload := range o.Output {
		seq := uint16(100 + i)
		if i < len(o.OutputSeqs) {
			seq = o.OutputSeqs[i]
		}
		h := rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: uint32(seq) * 960}
		if err := p.track.WriteRTP(&rtp.Packet{Header: h, Payload: payload}); err != nil {
			return
		}
		if o.OutputInterval > 0 {
			time.Sleep(o.OutputInterval)
		}
	}
}

func (p *peer) command(data []byte) {
	var c struct {
		Type    string `json:"type"`
		EventID string `json:"event_id"`
	}
	if json.Unmarshal(data, &c) != nil {
		return
	}
	s := p.server
	if !p.isStarted() {
		s.mu.Lock()
		s.commandsBeforeStarted++
		s.mu.Unlock()
		p.send(p.errorEvent(c.EventID))
		return
	}
	if c.Type != "session.close" {
		return
	}
	s.mu.Lock()
	s.closeRequests++
	s.mu.Unlock()
	if s.opts.Fault == FaultNoClosed {
		return
	}
	p.send(map[string]any{"type": "session.closed", "reason": "close_requested", "usage": map[string]any{"seconds": s.opts.UsageSeconds}})
	s.mu.Lock()
	s.sentClosed++
	s.mu.Unlock()
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = p.pc.Close()
	}()
}

func (p *peer) readCaller(t *webrtc.TrackRemote) {
	for {
		pkt, _, err := t.ReadRTP()
		if err != nil {
			return
		}
		h := sha256.Sum256(pkt.Payload)
		started := p.isStarted()
		s := p.server
		s.mu.Lock()
		if started {
			s.received = append(s.received, h)
		} else {
			s.mediaBeforeStarted++
		}
		s.mu.Unlock()
	}
}
