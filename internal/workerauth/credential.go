// Package workerauth authenticates registration on the private worker network.
package workerauth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/privateapi"

	"github.com/relaishq/relais/pkg/metrics"
)

// Credential is independently generated per deployment. Only worker and control
// receive it. Proofs bind each direction to a fresh challenge during polling.
type Credential struct{ key string }

func Load() (Credential, error) {
	value := os.Getenv("RELAIS_WORKER_CREDENTIAL")
	if len(value) < 26 || len(value) > 128 {
		return Credential{}, errors.New("RELAIS_WORKER_CREDENTIAL requires a generated credential of 26 to 128 bytes")
	}
	return Credential{key: value}, nil
}

// String and GoString keep accidental formatting of a credential safe.
func (Credential) String() string   { return "[redacted]" }
func (Credential) GoString() string { return "[redacted]" }

func (c Credential) Set() bool { return c.key != "" }

func (c Credential) proof(label string) string {
	mac := hmac.New(sha256.New, []byte(c.key))
	mac.Write([]byte(label))
	return hex.EncodeToString(mac.Sum(nil))
}

// New generates a credential for an isolated, in-process deployment.
func New() Credential { return Credential{key: rand.Text()} }

// Allow 15 seconds of relative clock skew and 15 seconds for transport and
// scheduling, well above the 100 ms heartbeat and 400 ms detection timers.
// A nonce is spent once even inside that window.
const window = 30 * time.Second

func (c Credential) Authorize(req *http.Request, name string, body []byte) {
	c.sign(req, name, body, time.Now())
}
func (c Credential) sign(r *http.Request, name string, body []byte, now time.Time) {
	stamp, nonce := strconv.FormatInt(now.Unix(), 10), rand.Text()
	r.Header.Set("X-Relais-Time", stamp)
	r.Header.Set("X-Relais-Nonce", nonce)
	digest := sha256.Sum256(body)
	r.Header.Set("X-Relais-Content-SHA256", hex.EncodeToString(digest[:]))
	r.Header.Set("Authorization", c.requestProof(r, name))
}
func (c Credential) requestProof(r *http.Request, name string) string {
	return "Bearer " + c.proof(strings.Join([]string{"worker", name, r.Method, r.URL.RequestURI(), r.Header.Get("X-Relais-Time"), r.Header.Get("X-Relais-Nonce"), r.Header.Get("X-Relais-Content-SHA256")}, "\n"))
}

// Verifier belongs to one control server. Remember accepted nonces until no
// timestamp accepted at the same time could still be valid.
type Verifier struct {
	mu        sync.Mutex
	seen      map[string]time.Time
	nextSweep time.Time
}

func (v *Verifier) Accepts(c Credential, r *http.Request, name string) bool {
	now := time.Now()
	second, err := strconv.ParseInt(r.Header.Get("X-Relais-Time"), 10, 64)
	nonce := r.Header.Get("X-Relais-Nonce")
	// Compare seconds directly so even extreme timestamp inputs fail closed.
	if !c.Set() || err != nil || second < now.Add(-window).Unix() || second > now.Add(window).Unix() || (len(nonce) < 26 || len(nonce) > 128) || !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte(c.requestProof(r, name))) {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = make(map[string]time.Time)
	}
	if !now.Before(v.nextSweep) {
		for key, expiry := range v.seen {
			if !now.Before(expiry) {
				delete(v.seen, key)
			}
		}
		v.nextSweep = now.Add(window)
	}
	if _, used := v.seen[nonce]; used {
		return false
	}
	v.seen[nonce] = time.Unix(second, 0).Add(window + time.Second)
	return true
}
func BodyMatches(r *http.Request, digest []byte) bool {
	return r.Header.Get("X-Relais-Content-SHA256") == hex.EncodeToString(digest)
}

// ReadBody bounds ordinary worker requests and restores their body for the
// endpoint. The streaming command link verifies only its framed hello.
func ReadBody(r *http.Request) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	original := r.Body
	defer func() { _ = original.Close() }()
	data, err := io.ReadAll(io.LimitReader(original, privateapi.MaxBody+1))
	if err != nil || len(data) > privateapi.MaxBody {
		return nil, errors.New("invalid worker request body")
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	return data, nil
}

func (c Credential) challenge(req *http.Request, name string) string {
	nonce := rand.Text()
	req.Header.Set("X-Relais-Status-Challenge", nonce)
	req.Header.Set("Authorization", "Bearer "+c.proof("poll/"+name+"/"+nonce))
	return nonce
}
func (c Credential) StatusHandler(name string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := r.Header.Get("X-Relais-Status-Challenge")
		if r.Method == http.MethodGet && r.URL.Path == "/status" && nonce != "" {
			if !c.Set() || len(nonce) > 128 || !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+c.proof("poll/"+name+"/"+nonce))) {
				http.Error(w, "registration refused", http.StatusForbidden)
				return
			}
			w.Header().Set("X-Relais-Status-Proof", c.proof("status/"+name+"/"+nonce))
		}
		next.ServeHTTP(w, r)
	})
}

type pollEvidenceKey struct{}

// CapturePollDigest records the digest of the issued nonce only after the
// verifier matches the responding worker's proof for this specific request.
// The nonce and the proof stay private to the transport.
func CapturePollDigest(ctx context.Context, digest *string) context.Context {
	return context.WithValue(ctx, pollEvidenceKey{}, digest)
}

// pollTransport verifies that the responding worker knows the deployment
// credential before control can use its inventory for registration or recovery.
type pollTransport struct {
	credential Credential
	name       string
	next       http.RoundTripper
}

func (t pollTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet || r.URL.Path != "/status" {
		return t.next.RoundTrip(r)
	}
	if !t.credential.Set() {
		return nil, errors.New("worker credential required")
	}
	req := r.Clone(r.Context())
	nonce := t.credential.challenge(req, t.name)
	resp, err := t.next.RoundTrip(req)
	if err == nil && !hmac.Equal([]byte(resp.Header.Get("X-Relais-Status-Proof")), []byte(t.credential.proof("status/"+t.name+"/"+nonce))) {
		_ = resp.Body.Close()
		return nil, errors.New("worker status credential refused")
	}
	if err == nil {
		if capture, ok := r.Context().Value(pollEvidenceKey{}).(*string); ok {
			sum := sha256.Sum256([]byte(nonce))
			*capture = hex.EncodeToString(sum[:])
		}
	}
	return resp, err
}

type workerTransport struct {
	credential Credential
	name       string
	next       http.RoundTripper
}

func (t workerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	if !t.credential.Set() {
		return nil, errors.New("worker credential required")
	}
	body, err := ReadBody(req)
	if err != nil {
		return nil, err
	}
	t.credential.Authorize(req, t.name, body)
	return t.next.RoundTrip(req)
}
func (c Credential) WorkerClient(base *http.Client, name string) *http.Client {
	next := base.Transport
	if next == nil {
		next = privateTransport
	}
	return &http.Client{Timeout: base.Timeout, Transport: workerTransport{c, name, next}, CheckRedirect: noRedirect}
}
func (c Credential) PollClient(base *http.Client, name string) *http.Client {
	next := base.Transport
	if next == nil {
		next = privateTransport
	}
	return &http.Client{Timeout: base.Timeout, Transport: pollTransport{c, name, next}, CheckRedirect: noRedirect}
}

// Announced private addresses are contacted directly, even on a host with
// an environment proxy configured. Keep the metered transport and connection pool.
var privateTransport = func() http.RoundTripper {
	if base, ok := metrics.HTTPTransport().(*http.Transport); ok {
		t := base.Clone()
		t.Proxy = nil
		return t
	}
	return metrics.HTTPTransport()
}()

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
