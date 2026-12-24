// Package gptlive is the realtime model adapter for an OpenAI GPT-Live
// shaped WebRTC Live API (ADR 0021 "Mapping: OpenAI GPT-Live"): Opus both
// ways and the caller's H.264 to the model on RTP, the oai-events data channel
// for events, a JSON create request with a fully gathered offer,
// session.started readiness and session.close/session.closed at the end.
package gptlive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/sdp/v3"
	"github.com/pion/transport/v4"
	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/realtime"
)

const (
	Name         = "openai-gpt-live/v1"
	DefaultModel = "gpt-live-1.2"
	backendModel = "gpt-6-luna" // runs delegated reasoning; billed by token
	createPath   = "/v1/live/sessions"
	eventsLabel  = "oai-events"
	// The documented limits for text history; per-message overhead is not
	// documented, so the byte budget is a conservative proxy for 8,192 tokens.
	historyItems = 128
	historyBytes = 6144

	defaultOpenTimeout  = 10 * time.Second
	defaultCloseTimeout = 15 * time.Second
	audioQueuePackets   = 100 // 2 s of 20 ms packets
	videoPayloadType    = 102
	maxCreateReply      = 1 << 20
	maxErrorReply       = 64 << 10
	// deliveryGrace bounds the wait, after the peer connection ends, for the
	// data channel to hand every message it already received to the session.
	// That hand-off takes microseconds; the bound only covers a stuck sink.
	deliveryGrace = 2 * time.Second
)

var opusCapability = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}

// h264Profiles and h264MaxLevel are ASSUMED: OpenAI does not document which
// H.264 profiles and levels GPT-Live accepts (ADR 0021 "Vendor facts").
// Constrained baseline is WebRTC's mandatory H.264 profile (RFC 7742 section
// 6.2), and browsers offer it at level 3.1. The paid test checks both.
var h264Profiles = []string{"42e0"}

const h264MaxLevel = "1f"

// Codes maps documented vendor error values to internal codes. Every other
// value becomes realtime.CodeUnknown.
var Codes = realtime.CodeTable{
	"invalid_model":               "rejected_model",
	"immutable_field_update":      "immutable_field",
	"invalid_request_error":       "invalid_request",
	"responses_validation_failed": "rejected_backend_settings", // the session stays open
}

// closeReasons maps documented session.closed reasons to failure classes.
var closeReasons = map[string]string{
	"expired":         realtime.ReasonExpired,
	"content":         realtime.ReasonContent,
	"remote_hangup":   realtime.ReasonRemoteHangup,
	"connection_lost": realtime.ReasonConnectionLost,
}

type Config struct {
	Endpoint realtime.Endpoint
	Key      realtime.Key
	Model    string
	Voice    string
	// OpenTimeout is one deadline for create, ICE, DTLS, the data channel and
	// session.started.
	OpenTimeout time.Duration
	// CloseTimeout bounds the wait for session.closed and its final usage.
	CloseTimeout time.Duration
	// TURN, when set, carries every model leg through the operator's TURN
	// server and nothing else.
	TURN realtime.TURN
	// ICETCP lets a leg also connect to a passive TCP candidate in the
	// vendor's answer; the offer stays the same. New refuses it together with
	// TURN, which it would go around.
	ICETCP bool
	// Net, when set, replaces the host's network for ICE sockets; a test
	// blocks UDP with it. Active TCP and the TURN connection do not use it.
	Net    transport.Net
	Logger *slog.Logger
}

// testVariant breaks one part of the documented contract, so tests can show
// that the fake rejects it. Production code never sets it.
type testVariant struct {
	noBearer, wrongContentType, noTransportType, noBackendModel, unknownDelegation, ungathered, commandBeforeStarted bool
	copyVendorCode                                                                                                   bool
	// handleDelay slows every data channel message handler, so transport
	// closure can overtake application delivery.
	handleDelay time.Duration
	// openDelay slows the data channel's open handler, which Pion runs in its
	// own goroutine, so transport closure can overtake it too.
	openDelay time.Duration
}

type Adapter struct {
	cfg     Config
	api     *webrtc.API
	client  *http.Client // one pinned client, so creates share its connections
	variant testVariant
}

var errConfig = errors.New("gptlive: invalid configuration")

func New(cfg Config) (*Adapter, error) {
	if !cfg.Endpoint.Valid() || cfg.Key.Empty() || cfg.TURN.Enabled() && cfg.ICETCP {
		return nil, errConfig
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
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
	api, err := newAPI(cfg, cfg.Endpoint.AllowedRemote, nil, nil)
	if err != nil {
		return nil, err
	}
	return &Adapter{cfg: cfg, api: api, client: cfg.Endpoint.HTTPClient(0)}, nil
}

// newAPI builds the model leg's WebRTC stack. remote filters every remote
// candidate the ICE agent learns, from the answer or from inbound checks.
// video, when set, is the one H.264 format the leg offers; turn, when set,
// is the session's TURN connection.
func newAPI(cfg Config, remote func(net.IP) bool, video *realtime.VideoFormat, turn *turnDialer) (*webrtc.API, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opusCapability, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	if video != nil {
		codec := webrtc.RTPCodecParameters{RTPCodecCapability: h264Capability(video), PayloadType: videoPayloadType}
		codec.RTCPFeedback = []webrtc.RTCPFeedback{{Type: "ccm", Parameter: "fir"}} // the NACK interceptor adds nack and nack pli
		if err := m.RegisterCodec(codec, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}
	registry := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, registry); err != nil {
		return nil, err
	}
	se := webrtc.SettingEngine{}
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetRemoteIPFilter(remote)
	types := []webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6}
	if cfg.ICETCP {
		types = append(types, webrtc.NetworkTypeTCP4, webrtc.NetworkTypeTCP6)
	}
	if cfg.Endpoint.Loopback() {
		se.SetIncludeLoopbackCandidate(true)
		se.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
		types = slices.DeleteFunc(types, func(t webrtc.NetworkType) bool {
			return t == webrtc.NetworkTypeUDP6 || t == webrtc.NetworkTypeTCP6
		})
	}
	se.SetNetworkTypes(types)
	if cfg.Net != nil {
		se.SetNet(cfg.Net)
	}
	if turn != nil {
		se.SetICEProxyDialer(turn)
		se.SetRelayAcceptanceMinWait(0) // no other path is coming; Pion's default is 2 s
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(registry), webrtc.WithSettingEngine(se)), nil
}

func h264Capability(v *realtime.VideoFormat) webrtc.RTPCodecCapability {
	return webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + v.Profiles[0] + v.MaxLevel}
}

func (a *Adapter) Name() string { return Name }

func (a *Adapter) Capabilities() realtime.Capabilities {
	opus := realtime.AudioFormat{Encoding: realtime.EncodingOpus, Framing: realtime.FramingRTP, Channels: 2}
	return realtime.Capabilities{
		Input:    opus,
		Output:   opus,
		Video:    []realtime.VideoFormat{{Encoding: realtime.EncodingH264, PacketizationMode: 1, Profiles: h264Profiles, MaxLevel: h264MaxLevel}},
		Commands: []realtime.CommandKind{realtime.CommandClose},
		History:  realtime.HistoryLimits{MaxItems: historyItems, MaxBytes: historyBytes},
	}
}

// vendorSettings are the adapter-only OpenRequest.Vendor fields.
type vendorSettings struct {
	Voice string `json:"voice,omitempty"`
}

func (a *Adapter) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	var vendor vendorSettings
	if len(req.Vendor) > 0 {
		dec := json.NewDecoder(bytes.NewReader(req.Vendor))
		dec.DisallowUnknownFields()
		if len(req.Vendor) > realtime.MaxVendorSettingsBytes || dec.Decode(&vendor) != nil || dec.Decode(&struct{}{}) != io.EOF {
			return nil, a.refuse(req.Scope, realtime.NewFailure(realtime.ReasonRejected, "vendor_settings"))
		}
	}
	if vendor.Voice == "" {
		vendor.Voice = a.cfg.Voice
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.OpenTimeout)
	defer cancel()

	s, err := a.newSession(ctx, req, sink)
	if err != nil {
		return nil, a.refuse(req.Scope, realtime.NewFailure(realtime.ReasonNetwork, "peer_setup"))
	}
	offer, f := s.offer(ctx, a.variant.ungathered)
	if f != nil {
		s.abort()
		return nil, a.refuse(req.Scope, f)
	}
	if s.turn != nil {
		// The offer's only candidate lives on the TURN connection: without it
		// the create would start a billed session that nothing can reach.
		host := req.Authorize
		req.Authorize = func() error {
			if s.turn.lost.Load() {
				return errTURNLost
			}
			if host != nil {
				if err := host(); err != nil {
					return err
				}
			}
			// The host can wait for its own lock. It has then counted a create
			// that is not sent, which errs on the side of spending less.
			if s.turn.lost.Load() {
				return errTURNLost
			}
			return nil
		}
	}
	id, answer, f := a.create(ctx, req, vendor, offer)
	if f != nil {
		s.abort()
		return nil, a.refuse(req.Scope, f)
	}
	if f := s.connect(ctx, answer, a.cfg.Endpoint, a.variant.commandBeforeStarted); f != nil {
		s.abort()
		return nil, a.refuse(req.Scope, f)
	}
	s.providerID = id
	go s.writeAudio()
	sink.Event(req.Scope, realtime.Event{Kind: realtime.EventReady, ProviderSessionID: id})
	if req.Video != nil && !s.takesVideo {
		a.cfg.Logger.Warn("model warning", "adapter", Name, "generation", req.Scope.Generation, "code", realtime.WarningVideoRejected)
		sink.Event(req.Scope, realtime.Event{Kind: realtime.EventWarning, Warning: realtime.WarningVideoRejected})
	}
	a.cfg.Logger.Info("model session ready", "adapter", Name, "generation", req.Scope.Generation)
	return s, nil
}

func (a *Adapter) refuse(scope realtime.Scope, f *realtime.Failure) *realtime.Failure {
	a.cfg.Logger.Warn("model session open failed", "adapter", Name, "generation", scope.Generation, "reason", f.Reason, "code", f.Code)
	return f
}

type createBody struct {
	Session   createSession   `json:"session"`
	Transport createTransport `json:"transport"`
}
type createSession struct {
	Model        string            `json:"model"`
	Instructions string            `json:"instructions,omitempty"`
	Audio        *createAudio      `json:"audio,omitempty"`
	Input        []historyItem     `json:"input,omitempty"`
	Delegation   *createDelegation `json:"delegation,omitempty"`
}

// createDelegation is session.delegation (ADR 0021 adapter table). With
// "responses" OpenAI runs delegated reasoning on its own backend model. The
// default, "client", would send session.delegation.created here, and the
// bridge has no path that answers it.
type createDelegation struct {
	Type      string           `json:"type"`
	Responses *createResponses `json:"responses,omitempty"`
}
type createResponses struct {
	Model string `json:"model"`
}

type createAudio struct {
	Output struct {
		Voice string `json:"voice"`
	} `json:"output"`
}
type createTransport struct {
	Type string `json:"type,omitempty"`
	SDP  string `json:"sdp"`
}
type historyItem struct {
	Type    string        `json:"type"`
	Role    string        `json:"role"`
	Content []historyPart `json:"content"`
}
type historyPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}
type createReply struct {
	Session struct {
		ID string `json:"id"`
	} `json:"session"`
	Transport struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	} `json:"transport"`
}
type errorBody struct {
	Error struct {
		Type          string `json:"type"`
		Code          string `json:"code"`
		ClientEventID string `json:"client_event_id"`
	} `json:"error"`
}

// errorCode maps a vendor error to an internal code: the documented code
// first, then the documented type, otherwise realtime.CodeUnknown.
func (a *Adapter) errorCode(e errorBody) string {
	if a.variant.copyVendorCode {
		return e.Error.Code
	}
	if code := Codes.Map(e.Error.Code); code != realtime.CodeUnknown {
		return code
	}
	return Codes.Map(e.Error.Type)
}

func (a *Adapter) create(ctx context.Context, req realtime.OpenRequest, vendor vendorSettings, offer string) (string, string, *realtime.Failure) {
	body := createBody{
		Session:   createSession{Model: a.cfg.Model, Instructions: req.Instructions, Delegation: &createDelegation{Type: "responses", Responses: &createResponses{Model: backendModel}}},
		Transport: createTransport{Type: "webrtc", SDP: offer},
	}
	if vendor.Voice != "" {
		body.Session.Audio = &createAudio{}
		body.Session.Audio.Output.Voice = vendor.Voice
	}
	for _, h := range req.History {
		part := historyPart{Type: "input_text", Text: h.Text}
		if h.Speaker == realtime.SpeakerAssistant {
			part.Type = "output_text"
		}
		body.Session.Input = append(body.Session.Input, historyItem{Type: "message", Role: string(h.Speaker), Content: []historyPart{part}})
	}
	if a.variant.noBackendModel {
		body.Session.Delegation.Responses = nil
	}
	if a.variant.unknownDelegation {
		body.Session.Delegation.Type = "hosted"
	}
	if a.variant.noTransportType {
		body.Transport.Type = ""
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", "", realtime.NewFailure(realtime.ReasonRejected, "encode_request")
	}
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) {
		if i.Err == nil {
			wrote.Store(true)
		}
	}})
	gated := &authorizedBody{r: bytes.NewReader(payload), authorize: req.Authorize}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.Endpoint.URL(createPath), gated)
	if err != nil {
		return "", "", realtime.NewFailure(realtime.ReasonRejected, "encode_request")
	}
	// A declared length, and no GetBody: the transport neither probes nor
	// replays the body, so Authorize runs once, on the connection in use.
	hreq.ContentLength = int64(len(payload))
	hreq.Header.Set("Content-Type", "application/json")
	if a.variant.wrongContentType {
		hreq.Header.Set("Content-Type", "application/sdp")
	}
	if !a.variant.noBearer {
		a.cfg.Key.SetAuthorization(hreq.Header)
	}
	resp, err := a.client.Do(hreq)
	// The transport may read the body after Do returns (it closes or drains
	// it in its own goroutine): from here on, a first read never authorizes.
	gated.seal()
	if err != nil {
		switch {
		case gated.refused.Load() != nil:
			return "", "", realtime.NewFailure(realtime.ReasonNetwork, *gated.refused.Load())
		case errors.Is(err, realtime.ErrRedirect):
			return "", "", realtime.NewFailure(realtime.ReasonRejected, "redirect_refused")
		case wrote.Load():
			// The create may have started a billed session whose reply was lost.
			return "", "", realtime.NewFailure(realtime.ReasonBillingUncertain, "reply_lost")
		default:
			return "", "", realtime.NewFailure(realtime.ReasonNetwork, "connect")
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		var e errorBody
		_ = json.NewDecoder(io.LimitReader(resp.Body, maxErrorReply)).Decode(&e)
		return "", "", realtime.HTTPFailure(resp.StatusCode, a.errorCode(e))
	}
	// A 201 means the vendor started a billed session. Any reply this side
	// cannot use leaves that session unknown here, so it is an ambiguous
	// create (ADR 0021 "Ambiguous create"): a body lost after the headers,
	// by a read error, or cut short at a close-delimited EOF so it does not
	// parse; or a body that parses without the session.
	replyBody, err := io.ReadAll(io.LimitReader(resp.Body, maxCreateReply+1))
	var reply createReply
	if err != nil || json.Unmarshal(replyBody, &reply) != nil {
		return "", "", realtime.NewFailure(realtime.ReasonBillingUncertain, "reply_lost")
	}
	if len(replyBody) > maxCreateReply || reply.Session.ID == "" || reply.Transport.SDP == "" {
		return "", "", realtime.NewFailure(realtime.ReasonBillingUncertain, "malformed_answer")
	}
	return reply.Session.ID, reply.Transport.SDP, nil
}

// authorizedBody runs the host's last permit check at the transport's first
// read of the create body: after the connection (and TLS) is ready, and
// before any body byte is written. The transport may already have sent the
// headers (it flushes them before a body it cannot see into), but with a
// declared Content-Length the vendor cannot act on a request whose body
// never arrives: a refusal aborts it, and no create is handled.
type authorizedBody struct {
	r         io.Reader
	authorize func() error
	once      sync.Once
	refused   atomic.Pointer[string] // the internal code
	sealed    atomic.Bool
}

var (
	errNotAuthorized = errors.New("gptlive: create not authorized")
	errTURNLost      = errors.New("gptlive: the TURN connection ended before the create")
)

func (b *authorizedBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		if b.authorize == nil {
			return
		}
		if err := b.authorize(); err != nil {
			code := "not_authorized"
			if errors.Is(err, errTURNLost) {
				code = "turn_lost"
			}
			b.refused.Store(&code)
		}
	})
	if b.refused.Load() != nil || b.sealed.Load() {
		return 0, errNotAuthorized
	}
	return b.r.Read(p)
}

// seal ends the window in which a first read may authorize. After it
// returns, Authorize has either run already or never will.
func (b *authorizedBody) seal() {
	b.once.Do(func() { b.sealed.Store(true) })
}

// checkAnswer applies the strict local check to the model's answer and keeps
// only ICE candidates whose destination the endpoint allows. It reports
// whether the model takes the offered video: Pion's own match is too loose
// (ADR 0021 "Model answer check"). A video section that fails the check
// becomes a rejected one, so audio goes on without it.
func checkAnswer(raw string, endpoint realtime.Endpoint, video *realtime.VideoFormat) (out string, takesVideo bool, f *realtime.Failure) {
	var d sdp.SessionDescription
	if err := d.UnmarshalString(raw); err != nil {
		return "", false, realtime.NewFailure(realtime.ReasonProviderError, "malformed_answer")
	}
	audio := false
	kept := 0
	filter := func(attrs []sdp.Attribute) []sdp.Attribute {
		out := attrs[:0]
		for _, attr := range attrs {
			if attr.Key == "candidate" {
				c, err := ice.UnmarshalCandidate(attr.Value)
				if err != nil {
					continue
				}
				ip := net.ParseIP(c.Address())
				if ip == nil || !endpoint.AllowedRemote(ip) {
					continue
				}
				kept++
			}
			out = append(out, attr)
		}
		return out
	}
	d.Attributes = filter(d.Attributes)
	for _, m := range d.MediaDescriptions {
		m.Attributes = filter(m.Attributes)
		if m.MediaName.Media == "video" && video != nil {
			if takesVideo = answersH264(m, video); !takesVideo {
				rejectSection(m, video)
			}
			continue
		}
		if m.MediaName.Media != "audio" || m.MediaName.Port.Value == 0 {
			continue
		}
		for _, attr := range m.Attributes {
			if attr.Key == "rtpmap" && strings.HasSuffix(strings.ToLower(attr.Value), " opus/48000/2") {
				audio = true
			}
		}
	}
	if !audio {
		return "", false, realtime.NewFailure(realtime.ReasonRejected, "answer_without_opus")
	}
	if kept == 0 {
		return "", false, realtime.NewFailure(realtime.ReasonNetwork, "no_allowed_candidate")
	}
	marshaled, err := d.Marshal()
	if err != nil {
		return "", false, realtime.NewFailure(realtime.ReasonProviderError, "malformed_answer")
	}
	return string(marshaled), takesVideo, nil
}

// answersH264 reports whether an answered section receives the offered H.264:
// the same profile, packetization mode 1 and at least the level the caller
// may send, on the payload type the section prefers. It leaves only that
// payload type in the section, so Pion reads the format checked here and
// cannot refuse the whole answer over another one.
func answersH264(m *sdp.MediaDescription, video *realtime.VideoFormat) bool {
	if m.MediaName.Port.Value == 0 || len(m.MediaName.Formats) == 0 {
		return false
	}
	pt := m.MediaName.Formats[0]
	var codecs, fmtps []string
	var kept []sdp.Attribute
	for _, attr := range m.Attributes {
		of, value, _ := strings.Cut(attr.Value, " ")
		switch attr.Key {
		case "inactive", "sendonly":
			return false
		case "rtpmap", "fmtp", "rtcp-fb":
			if of != pt && (attr.Key != "rtcp-fb" || of != "*") { // "*": RFC 4585 section 4.2
				continue
			}
			switch attr.Key {
			case "rtpmap":
				codecs = append(codecs, value)
			case "fmtp":
				fmtps = append(fmtps, value)
			}
		}
		kept = append(kept, attr)
	}
	if len(codecs) != 1 || len(fmtps) != 1 {
		return false
	}
	answered, ok := realtime.ParseH264(fmtps[0])
	if !ok || !strings.EqualFold(codecs[0], "H264/90000") || answered.Mode != 1 ||
		answered.Profile != video.Profiles[0] || answered.Level < video.MaxLevel { // two lower-case hex digits
		return false
	}
	m.MediaName.Formats, m.Attributes = []string{pt}, kept
	return true
}

// rejectSection turns m into a rejected section (RFC 3264 section 6). It
// names the offered format: Pion refuses the whole answer when the offered
// track has no codec in it.
func rejectSection(m *sdp.MediaDescription, offered *realtime.VideoFormat) {
	pt := strconv.Itoa(videoPayloadType)
	m.MediaName.Port.Value = 0
	m.MediaName.Formats = []string{pt}
	kept := []sdp.Attribute{{Key: "inactive"}, {Key: "rtpmap", Value: pt + " H264/90000"},
		{Key: "fmtp", Value: pt + " " + h264Capability(offered).SDPFmtpLine}}
	for _, attr := range m.Attributes {
		if attr.Key == "mid" {
			kept = append(kept, attr)
		}
	}
	m.Attributes = kept
}
