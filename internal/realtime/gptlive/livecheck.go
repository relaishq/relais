//go:build modellive

package gptlive

// Live-check hooks (pkg/callharness model live check). Built only with the
// modellive tag: no worker, test or CI build contains them.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/realtime"
)

// CreateReply is what the live check records of one create reply: the HTTP
// status, the time to the reply headers and, for a status other than 201,
// the vendor's error fields, each one masked. Never a header, the request or
// an SDP.
type CreateReply struct {
	Status  int
	Elapsed time.Duration
	At      time.Time // when the headers arrived
	Type    string
	Code    string
	Param   string
	Message string
	// SessionID names a 201's session, known once its body was read.
	SessionID string
	// VideoAnswer is what a 201's answer says about video, in words.
	VideoAnswer string
	// Paths are the kinds of ICE candidate in a 201's answer, in words.
	Paths []string
}

// CaptureCreateReplies reports every create reply to f, with the context
// of the Open that sent it, a 201 once more with its session ID and
// video answer, and adds the secrets a reply carries to secrets.
// It also copies vendor error codes into failures unmapped, so a contract
// mismatch on the data channel can be read too: the caller must pass every
// failure and event through LiveSecrets before anything else sees it. Call
// it before the first Open.
func (a *Adapter) CaptureCreateReplies(secrets *LiveSecrets, f func(context.Context, CreateReply)) {
	a.client.Transport = captureTransport{next: a.client.Transport, secrets: secrets, report: f}
	a.variant.copyVendorCode = true
}

// LiveSecrets holds, in memory only, the key and every ephemeral secret one
// live check saw, and masks them in vendor text.
type LiveSecrets struct {
	note func(string) // called once per new secret

	mu   sync.Mutex
	seen []string
}

func NewLiveSecrets(note func(string)) *LiveSecrets { return &LiveSecrets{note: note} }

func (s *LiveSecrets) Add(secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if secret == "" || slices.Contains(s.seen, secret) {
		return
	}
	s.seen = append(s.seen, secret)
	s.note(secret)
}

const (
	liveFieldBytes   = 200
	liveMessageBytes = 500
	liveTextBytes    = 2000
	liveMasked       = "[masked]"
)

// secretLike is what is masked by shape: key and token prefixes, an
// authorization value, and SDP lines with a credential or an address.
var secretLike = regexp.MustCompile(`(?i)sk-[a-z0-9_*.\-]+|ek_[a-z0-9_*.\-]{8,}|(authorization:\s*)?bearer\s+\S+|authorization:\s*\S+|a=(ice-pwd|ice-ufrag|fingerprint|candidate):[^\r\n]*`)

// Mask makes one vendor field reportable: known secrets and secret-like
// text are masked, and what is left is cut to 200 bytes.
func (s *LiveSecrets) Mask(v string) string { return s.mask(v, liveFieldBytes) }

// MaskText is Mask for a transcript: cut to 2,000 bytes.
func (s *LiveSecrets) MaskText(v string) string { return s.mask(v, liveTextBytes) }

func (s *LiveSecrets) mask(v string, limit int) string {
	s.mu.Lock()
	for _, secret := range s.seen {
		v = strings.ReplaceAll(v, secret, liveMasked)
	}
	s.mu.Unlock()
	v = secretLike.ReplaceAllString(v, liveMasked)
	if len(v) > limit { // cut last: a cut secret would no longer match
		v = strings.ToValidUTF8(v[:limit], "") + "..."
	}
	return v
}

var (
	tokenLike  = regexp.MustCompile(`sk-[A-Za-z0-9_\-]{16,}|ek_[A-Za-z0-9_\-]{16,}`)
	icePwd     = regexp.MustCompile(`a=ice-pwd:([^\s\\"]+)`)
	secretName = regexp.MustCompile(`(?i)secret|token|password|credential|api_?key`)
)

// addFrom adds the secrets in one reply body: token-shaped text, ICE
// passwords, and every string under a field named like a secret.
func (s *LiveSecrets) addFrom(body []byte) {
	for _, m := range tokenLike.FindAll(body, -1) {
		s.Add(string(m))
	}
	for _, m := range icePwd.FindAllSubmatch(body, -1) {
		s.Add(string(m[1]))
	}
	var walk func(v any, named bool)
	walk = func(v any, named bool) {
		switch v := v.(type) {
		case map[string]any:
			for name, field := range v {
				walk(field, named || secretName.MatchString(name))
			}
		case []any:
			for _, item := range v {
				walk(item, named)
			}
		case string:
			if named && len(v) >= 16 { // shorter: a word such as a token type
				s.Add(v)
			}
		}
	}
	var v any
	if json.Unmarshal(body, &v) == nil {
		walk(v, false)
	}
}

type captureTransport struct {
	next    http.RoundTripper // the pinned transport: the origin check runs first
	secrets *LiveSecrets
	report  func(context.Context, CreateReply)
}

func (t captureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	at := time.Now()
	reply := CreateReply{Status: resp.StatusCode, Elapsed: at.Sub(start), At: at}
	if resp.StatusCode == http.StatusCreated {
		// Open reads this body to its end or its error, then closes it.
		resp.Body = &notedBody{ReadCloser: resp.Body, done: func(body []byte) {
			t.secrets.addFrom(body)
			var created createReply
			if json.Unmarshal(body, &created) == nil && created.Session.ID != "" {
				reply.SessionID = t.secrets.Mask(created.Session.ID)
				reply.VideoAnswer = t.secrets.Mask(videoAnswer(created.Transport.SDP))
				reply.Paths = candidatePaths(created.Transport.SDP)
				t.report(r.Context(), reply)
			}
		}}
	} else {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorReply))
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		t.secrets.addFrom(body)
		var e struct {
			Error struct {
				Type    any `json:"type"`
				Code    any `json:"code"`
				Param   any `json:"param"`
				Message any `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil {
			reply.Type, reply.Code, reply.Param = t.secrets.Mask(text(e.Error.Type)), t.secrets.Mask(text(e.Error.Code)), t.secrets.Mask(text(e.Error.Param))
			reply.Message = t.secrets.mask(text(e.Error.Message), liveMessageBytes)
		}
	}
	t.report(r.Context(), reply)
	return resp, nil
}

// reportableCodecs are the codec names videoAnswer reports. Any other text of
// the vendor's stays out.
var reportableCodecs = []string{"H264", "VP8", "VP9", "AV1", "rtx", "red", "ulpfec"}

// videoAnswer describes the answer's video section by its parsed H.264
// parameters, never by an SDP line. The adapter takes the first format only.
func videoAnswer(raw string) string {
	var d sdp.SessionDescription
	if d.UnmarshalString(raw) != nil {
		return "answer does not parse"
	}
	for _, m := range d.MediaDescriptions {
		if m.MediaName.Media != "video" {
			continue
		}
		if m.MediaName.Port.Value == 0 {
			return "video section rejected"
		}
		out := "sendrecv"
		for _, direction := range []string{"recvonly", "sendonly", "inactive"} {
			if _, ok := m.Attribute(direction); ok {
				out = direction
			}
		}
		for _, pt := range m.MediaName.Formats {
			codec, params := "other codec", realtime.H264Params{}
			for _, attr := range m.Attributes {
				of, value, _ := strings.Cut(attr.Value, " ")
				switch {
				case of == pt && attr.Key == "rtpmap":
					name, _, _ := strings.Cut(value, "/")
					if i := slices.IndexFunc(reportableCodecs, func(c string) bool { return strings.EqualFold(c, name) }); i >= 0 {
						codec = reportableCodecs[i]
					}
				case of == pt && attr.Key == "fmtp":
					params, _ = realtime.ParseH264(value)
				}
			}
			out += "; " + codec
			if params.Profile != "" {
				out += fmt.Sprintf(" mode %d profile %s level %s", params.Mode, params.Profile, params.Level)
			}
		}
		return out
	}
	return "no video section"
}

// candidatePaths names the kinds of path an answer offers, such as
// "host tcp passive port 443", and never an address. A worker that may open
// only TCP 443 can use such a path, and no other, without a TURN server.
func candidatePaths(raw string) []string {
	var paths []string
	for line := range strings.Lines(raw) {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "a=candidate:")
		if !ok {
			continue
		}
		c, err := ice.UnmarshalCandidate(value)
		if err != nil {
			paths = append(paths, "unreadable")
			continue
		}
		path := c.Type().String() + " " + c.NetworkType().NetworkShort()
		if c.TCPType() != ice.TCPTypeUnspecified {
			path += " " + c.TCPType().String()
		}
		paths = append(paths, path+" port "+portWord(c.Port()))
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func portWord(port int) string {
	if port == 443 {
		return "443"
	}
	return "other"
}

// SelectedPath names the ICE pair that carries an open session of this
// adapter, such as "tcp, host active to host passive, port 443", and never an
// address: the protocol, the local and the vendor's kind of candidate and the
// vendor's port. It is "none" without a selected pair.
func SelectedPath(s realtime.Session) string {
	pair, err := s.(*session).pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return "none"
	}
	kind := func(c *webrtc.ICECandidate) string { return strings.TrimSpace(c.Typ.String() + " " + c.TCPType) }
	return fmt.Sprintf("%s, %s to %s, port %s", pair.Remote.Protocol, kind(pair.Local), kind(pair.Remote), portWord(int(pair.Remote.Port)))
}

// notedBody hands on what Open read of a create reply when Open closes it.
type notedBody struct {
	io.ReadCloser
	done func([]byte)
	read bytes.Buffer
}

func (b *notedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read.Write(p[:n])
	return n, err
}

func (b *notedBody) Close() error {
	b.done(b.read.Bytes())
	return b.ReadCloser.Close()
}

func text(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}
