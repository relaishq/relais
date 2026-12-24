// Package gptlivefake is a loopback fake of an OpenAI GPT-Live shaped Live API
// (ADR 0021 "Fakes"). It follows the documented create contract, the
// oai-events data channel, session.started readiness and
// session.close/session.closed, and injects the faults the gates need. It
// never contacts a real vendor.
package gptlivefake

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/realtime"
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
	// FaultLostReplyAfterHeaders starts the session, sends the 201 headers
	// and then drops the connection before any body.
	FaultLostReplyAfterHeaders
	// FaultLostReplyMidBody starts the session and drops the connection
	// halfway through the 201 body.
	FaultLostReplyMidBody
	// FaultLostReplyCloseDelimited starts the session and sends half of a
	// 201 body that declares no length, then closes: the reader sees an
	// ordinary EOF.
	FaultLostReplyCloseDelimited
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
	// OmitUsage sends session.closed without usage.
	OmitUsage bool
	// ClosedDelay is the wait before each session.closed.
	ClosedDelay time.Duration
	// AnswerCandidates, when set, replace every candidate in the answer, so
	// the only way to reach the fake is a peer-reflexive candidate.
	AnswerCandidates []string
	// ICETCP also offers a passive ICE-TCP host candidate (RFC 6544), as
	// GPT-Live does; NoUDP then leaves only that one.
	ICETCP, NoUDP bool
	// Generation, when set, is read at the moment each create arrives, so a
	// test can compare the durable generation with the request.
	Generation func() uint64
	// BeforeDrop, when set with FaultDropAfterOutput, runs before the fake
	// drops the session of its create'th create (1-based); a test can hold
	// one session open until its checks finish. AfterDrop runs once the
	// peer connection is closed.
	BeforeDrop, AfterDrop func(create int)
	// OutputFor, when set, replaces Output for the create'th create
	// (1-based), so each model session can speak its own packets.
	OutputFor func(create int) [][]byte
	// TranscriptsFor, when set, replaces Transcripts for the create'th
	// create (1-based); each session's clock starts at zero.
	TranscriptsFor func(create int) []Transcript
	// TranscriptsAfterOutput, when set, is called once the create'th
	// session spoke its output; the transcripts it returns are sent then.
	// It may block, so a test can choose when they arrive.
	TranscriptsAfterOutput func(create int) []Transcript
	// VideoProfiles are the H.264 profiles the fake accepts, as profile_idc
	// and profile_iop; the default is constrained baseline. The real
	// vendor's are not documented.
	VideoProfiles []string
	// EditAnswer, when set, rewrites each answer before it is sent.
	EditAnswer func(sdp string) string
}

// InputItem is one text history message of a create's session.input.
type InputItem struct {
	Role, Type, Text string
}

// Create records one accepted create request.
type Create struct {
	Model        string
	Instructions string
	InputItems   int
	Input        []InputItem // nil when an item is not one text part
	Voice        string
	Delegation   string // session.delegation.type; empty when absent
	Generation   uint64
	Video        string // the video section's H.264 fmtp; empty without one
	At           time.Time
}

type Server struct {
	URL  string
	opts Options
	http *httptest.Server
	api  *webrtc.API
	tcp  ice.TCPMux // nil without Options.ICETCP

	mu                    sync.Mutex
	requests              int
	creates               []Create
	rejections            []string
	received              [][32]byte
	mediaBeforeStarted    int
	commandsBeforeStarted int
	closeRequests         int
	sentClosed            int
	connections           int
	peers                 []*webrtc.PeerConnection
	audio                 map[int][]AudioPacket // by create, 1-based
	spoken                map[int][]time.Time
	video                 map[int][]VideoPacket
	videoSSRC             map[int]uint32
	closed                chan struct{}
	speaking              sync.WaitGroup // Add only under mu and before closed
}

// AudioPacket is one packet of caller audio, as the fake received it. The
// adapter keeps the caller's numbering at a fixed distance, so a step in Seq
// is a packet the session never got.
type AudioPacket struct {
	Hash [32]byte
	Seq  uint16
	At   time.Time
}

// VideoPacket is one packet of caller video, as the fake received it.
type VideoPacket struct {
	SSRC   uint32
	Packet realtime.Packet // Seq is the 16-bit RTP sequence number
	At     time.Time
}

func New(opts Options) (*Server, error) {
	if opts.ErrorType == "" {
		opts.ErrorType = "invalid_request_error"
	}
	if opts.UsageSeconds == 0 {
		opts.UsageSeconds = 15
	}
	if opts.VideoProfiles == nil {
		opts.VideoProfiles = []string{"42e0"}
	}
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	for i, profile := range opts.VideoProfiles {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profile + "1f",
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "ccm", Parameter: "fir"}, {Type: "nack", Parameter: "pli"}}}, PayloadType: webrtc.PayloadType(120 + i)}, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}
	se := webrtc.SettingEngine{}
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetIncludeLoopbackCandidate(true)
	se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	var tcp ice.TCPMux
	if opts.ICETCP {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		tcp = webrtc.NewICETCPMux(logging.NewDefaultLoggerFactory().NewLogger("ice"), listener, 64)
		se.SetICETCPMux(tcp)
		types := []webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4}
		if opts.NoUDP {
			types = types[1:]
		}
		se.SetNetworkTypes(types)
	}
	s := &Server{opts: opts, tcp: tcp, audio: map[int][]AudioPacket{}, spoken: map[int][]time.Time{}, video: map[int][]VideoPacket{}, videoSSRC: map[int]uint32{}, closed: make(chan struct{}), api: webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se))}
	s.http = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.http.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			s.mu.Lock()
			s.connections++
			s.mu.Unlock()
		}
	}
	s.http.Start()
	s.URL = s.http.URL
	return s, nil
}

func (s *Server) Close() {
	s.http.Close()
	s.mu.Lock()
	peers := s.peers
	s.peers = nil
	if !isClosed(s.closed) {
		close(s.closed)
	}
	s.mu.Unlock()
	for _, pc := range peers {
		_ = pc.Close()
	}
	if s.tcp != nil {
		_ = s.tcp.Close()
	}
	s.speaking.Wait()
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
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

// Audio is the caller audio the create'th session (1-based) received after
// session.started, in arrival order.
func (s *Server) Audio(create int) []AudioPacket {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]AudioPacket(nil), s.audio[create]...)
}

// Spoken is when the create'th session (1-based) sent each packet of its
// output.
func (s *Server) Spoken(create int) []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.spoken[create]...)
}

// Video is the caller video the create'th session (1-based) received after
// session.started, in arrival order.
func (s *Server) Video(create int) []VideoPacket {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]VideoPacket(nil), s.video[create]...)
}

// Path is the caller-side end of the network path that a create's session
// uses, as "relay udp" or "prflx tcp"; "" before ICE selects one.
func (s *Server) Path(create int) string {
	s.mu.Lock()
	pc := s.peers[create-1]
	s.mu.Unlock()
	pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return ""
	}
	return pair.Remote.Typ.String() + " " + pair.Remote.Protocol.String()
}

// SendRTCP sends the adapter one compound packet from the create'th session
// (1-based). build gets the SSRC of the video it receives, which must have
// started.
func (s *Server) SendRTCP(create int, build func(video uint32) []rtcp.Packet) error {
	s.mu.Lock()
	ssrc, pc := s.videoSSRC[create], s.peers[create-1]
	s.mu.Unlock()
	if ssrc == 0 {
		return errors.New("gptlivefake: no video received yet")
	}
	return pc.WriteRTCP(build(ssrc))
}

// RequestKeyframe asks for a keyframe with a PLI for the received video.
func (s *Server) RequestKeyframe(create int) error {
	return s.SendRTCP(create, func(video uint32) []rtcp.Packet {
		return []rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: video}}
	})
}

func (s *Server) CloseRequests() int { s.mu.Lock(); defer s.mu.Unlock(); return s.closeRequests }

// Connections counts TCP connections accepted by the create endpoint.
func (s *Server) Connections() int { s.mu.Lock(); defer s.mu.Unlock(); return s.connections }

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
		Delegation *struct {
			Type      string `json:"type"`
			Responses struct {
				Model string `json:"model"`
			} `json:"responses"`
		} `json:"delegation"`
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

// inputItems decodes text history messages with exactly one text part each.
func inputItems(raw []json.RawMessage) []InputItem {
	var out []InputItem
	for _, r := range raw {
		var m struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(r, &m) != nil || m.Type != "message" || len(m.Content) != 1 {
			return nil
		}
		out = append(out, InputItem{Role: m.Role, Type: m.Content[0].Type, Text: m.Content[0].Text})
	}
	return out
}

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
	video, check := offerCheck(body.Transport.SDP, s.opts.VideoProfiles)
	if check != "" {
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
	c := Create{At: time.Now(), Video: video, Model: body.Session.Model, Instructions: body.Session.Instructions, InputItems: len(body.Session.Input), Input: inputItems(body.Session.Input)}
	if body.Session.Audio != nil {
		c.Voice = body.Session.Audio.Output.Voice
	}
	if d := body.Session.Delegation; d != nil {
		c.Delegation = d.Type
		// The create reference's types; "decisions" is not modelled here.
		if d.Type != "client" && (d.Type != "responses" || d.Responses.Model == "") {
			s.reject(w, http.StatusBadRequest, "delegation")
			return
		}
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
	reply, _ := json.Marshal(map[string]any{"session": map[string]string{"id": id}, "transport": map[string]string{"type": "webrtc", "sdp": answer}})
	if s.opts.Fault == FaultLostReplyAfterHeaders || s.opts.Fault == FaultLostReplyMidBody || s.opts.Fault == FaultLostReplyCloseDelimited {
		// The session exists; the connection ends after the status line, or
		// halfway through a body whose length was announced, or halfway
		// through one that ends at the close.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		head := "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nConnection: close\r\n"
		switch s.opts.Fault {
		case FaultLostReplyMidBody:
			head += "Content-Length: " + strconv.Itoa(len(reply)) + "\r\n\r\n" + string(reply[:len(reply)/2])
		case FaultLostReplyCloseDelimited:
			head += "\r\n" + string(reply[:len(reply)/2])
		default:
			head += "\r\n"
		}
		_, _ = conn.Write([]byte(head))
		_ = conn.Close()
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
	_, _ = w.Write(reply)
}

// offerCheck returns the failed check, or "" for a gathered offer with audio.
// A gathered offer has candidates and a=end-of-candidates on its bundled
// transport: the first media section. A video section must be one sendonly
// H.264 section with packetization mode 1 and an accepted profile; video is
// its fmtp.
func offerCheck(raw string, profiles []string) (video, check string) {
	var d sdp.SessionDescription
	if raw == "" || d.UnmarshalString(raw) != nil || len(d.MediaDescriptions) == 0 {
		return "", "offer"
	}
	audio := false
	for _, m := range d.MediaDescriptions {
		switch m.MediaName.Media {
		case "audio":
			audio = audio || m.MediaName.Port.Value != 0
		case "video":
			if video != "" {
				return "", "second_video_section"
			}
			if _, ok := m.Attribute("sendonly"); !ok {
				return "", "video_direction"
			}
			if video = h264Fmtp(m, profiles); video == "" {
				return "", "video_fmtp"
			}
		}
	}
	if !audio {
		return "", "audio_section"
	}
	first := d.MediaDescriptions[0]
	_, end := first.Attribute("end-of-candidates")
	_, candidate := first.Attribute("candidate")
	if !end || !candidate {
		return "", "ungathered_offer"
	}
	return video, ""
}

// h264Fmtp is the fmtp of the section's preferred payload when the fake
// accepts it, else "".
func h264Fmtp(m *sdp.MediaDescription, profiles []string) string {
	pt := m.MediaName.Formats[0]
	h264, fmtp := false, ""
	for _, a := range m.Attributes {
		h264 = h264 || a.Key == "rtpmap" && a.Value == pt+" H264/90000"
		if of, value, _ := strings.Cut(a.Value, " "); a.Key == "fmtp" && of == pt {
			fmtp = value
		}
	}
	if !h264 || !strings.Contains(fmtp, "packetization-mode=1") {
		return ""
	}
	_, id, _ := strings.Cut(fmtp, "profile-level-id=")
	if len(id) < 6 || !slices.Contains(profiles, id[:4]) {
		return ""
	}
	return fmtp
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
	p := &peer{server: s, pc: pc, track: track, id: id, ready: make(chan struct{}), gone: make(chan struct{})}
	p.leave = sync.OnceFunc(func() { close(p.gone) })
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			p.leave()
		}
	})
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
	if s.opts.Fault == FaultNoDataChannel || s.opts.AnswerCandidates != nil {
		var d sdp.SessionDescription
		if err := d.UnmarshalString(out); err != nil {
			return "", err
		}
		for i, m := range d.MediaDescriptions {
			if m.MediaName.Media == "application" && s.opts.Fault == FaultNoDataChannel {
				m.MediaName.Port.Value = 0
			}
			if s.opts.AnswerCandidates != nil {
				kept := m.Attributes[:0]
				for _, a := range m.Attributes {
					if a.Key != "candidate" {
						kept = append(kept, a)
					}
				}
				m.Attributes = kept
				if i == 0 {
					for _, c := range s.opts.AnswerCandidates {
						m.Attributes = append(m.Attributes, sdp.NewAttribute("candidate", c))
					}
				}
			}
		}
		b, err := d.Marshal()
		if err != nil {
			return "", err
		}
		out = string(b)
	}
	if s.opts.EditAnswer != nil {
		out = s.opts.EditAnswer(out)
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

	gone  chan struct{} // closed when the session's connection has ended
	leave func()        // closes gone
}

func (p *peer) isStarted() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.started }

func (p *peer) send(v any) {
	b, _ := json.Marshal(v)
	_ = p.dc.SendText(string(b))
}

// sendThenClose sends a final event and closes only after the adapter's SCTP
// stack has acknowledged it, so shutdown cannot overtake the event.
func (p *peer) sendThenClose(v any) {
	p.send(v)
	p.closeAfterDelivery()
}

// closeAfterDelivery closes the peer once every data channel message sent so
// far has been acknowledged by the adapter's SCTP stack.
func (p *peer) closeAfterDelivery() {
	deadline := time.Now().Add(5 * time.Second)
	for p.dc.BufferedAmount() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	p.leave()
	_ = p.pc.Close()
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
		p.sendThenClose(p.errorEvent(""))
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
	transcripts := p.server.opts.Transcripts
	if p.server.opts.TranscriptsFor != nil {
		transcripts = p.server.opts.TranscriptsFor(p.create())
	}
	p.transcribe(transcripts)
	if !p.speak() {
		return
	}
	if hook := p.server.opts.TranscriptsAfterOutput; hook != nil {
		p.transcribe(hook(p.create()))
	}
	if p.server.opts.Fault == FaultDropAfterOutput {
		if hook := p.server.opts.BeforeDrop; hook != nil {
			hook(p.create())
		}
		p.closeAfterDelivery() // session.started reaches the adapter first
		if hook := p.server.opts.AfterDrop; hook != nil {
			hook(p.create())
		}
	}
}

func (p *peer) transcribe(transcripts []Transcript) {
	for _, t := range transcripts {
		typ := "session.input_transcript.delta"
		if t.Output {
			typ = "session.output_transcript.delta"
		}
		p.send(map[string]any{"type": typ, "delta": t.Delta, "start_ms": t.StartMS, "end_ms": t.EndMS})
	}
}

// create is the peer's 1-based create index.
func (p *peer) create() int {
	n, _ := strconv.Atoi(strings.TrimPrefix(p.id, "live_fake_"))
	return n
}

// speak sends the session's output. It reports false when the session ended
// first: Pion takes packets for a closed connection without an error.
func (p *peer) speak() bool {
	s := p.server
	s.mu.Lock()
	if isClosed(s.closed) {
		s.mu.Unlock()
		return false
	}
	s.speaking.Add(1)
	s.mu.Unlock()
	defer s.speaking.Done()
	o := s.opts
	output := o.Output
	if o.OutputFor != nil {
		output = o.OutputFor(p.create())
	}
	for i, payload := range output {
		if isClosed(p.gone) || isClosed(s.closed) {
			return false
		}
		seq := uint16(100 + i)
		if i < len(o.OutputSeqs) {
			seq = o.OutputSeqs[i]
		}
		h := rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: uint32(seq) * 960}
		s.mu.Lock()
		s.spoken[p.create()] = append(s.spoken[p.create()], time.Now())
		s.mu.Unlock()
		if err := p.track.WriteRTP(&rtp.Packet{Header: h, Payload: payload}); err != nil {
			return true
		}
		if o.OutputInterval > 0 {
			select {
			case <-time.After(o.OutputInterval):
			case <-p.gone:
			case <-s.closed:
			}
		}
	}
	return true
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
	closed := map[string]any{"type": "session.closed", "reason": "close_requested", "usage": map[string]any{"seconds": s.opts.UsageSeconds}}
	if s.opts.OmitUsage {
		delete(closed, "usage")
	}
	s.mu.Lock()
	s.sentClosed++
	s.mu.Unlock()
	go func() {
		time.Sleep(s.opts.ClosedDelay)
		p.sendThenClose(closed)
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
		if started && t.Kind() == webrtc.RTPCodecTypeVideo {
			s.videoSSRC[p.create()] = pkt.SSRC
			s.video[p.create()] = append(s.video[p.create()], VideoPacket{SSRC: pkt.SSRC, At: time.Now(), Packet: realtime.Packet{Payload: pkt.Payload, Seq: uint64(pkt.SequenceNumber), RTPTime: pkt.Timestamp, Timing: true, Marker: pkt.Marker}})
		} else if started {
			s.received = append(s.received, h)
			s.audio[p.create()] = append(s.audio[p.create()], AudioPacket{Hash: h, Seq: pkt.SequenceNumber, At: time.Now()})
		} else {
			s.mediaBeforeStarted++
		}
		s.mu.Unlock()
	}
}
