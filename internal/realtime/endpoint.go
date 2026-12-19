package realtime

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	ErrEndpoint = errors.New("realtime: invalid endpoint")
	// ErrRedirect is the error every redirect becomes: a redirect could
	// forward the Authorization header to another origin.
	ErrRedirect = errors.New("realtime: redirect refused")
)

// Endpoint is one pinned vendor origin. Adapters build every request URL from
// it with a fixed path and never follow a redirect.
type Endpoint struct {
	scheme, host string
	loopback     bool
}

// ParseEndpoint accepts an https or wss origin with no user, path, query or
// fragment.
func ParseEndpoint(raw string) (Endpoint, error) {
	return parseEndpoint(raw, false)
}

// LoopbackTestEndpoint is the explicit test option: plain http or ws to a
// loopback IP literal, and model-leg ICE candidates on private addresses.
// It refuses any host that is not a loopback IP.
func LoopbackTestEndpoint(raw string) (Endpoint, error) {
	return parseEndpoint(raw, true)
}

func parseEndpoint(raw string, loopback bool) (Endpoint, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.Hostname() == "" {
		return Endpoint{}, ErrEndpoint
	}
	secure := u.Scheme == "https" || u.Scheme == "wss"
	plain := u.Scheme == "http" || u.Scheme == "ws"
	if loopback {
		ip, err := netip.ParseAddr(u.Hostname())
		if err != nil || !ip.IsLoopback() || (!secure && !plain) {
			return Endpoint{}, ErrEndpoint
		}
	} else if !secure {
		return Endpoint{}, ErrEndpoint
	}
	return Endpoint{scheme: u.Scheme, host: u.Host, loopback: loopback}, nil
}

func (e Endpoint) Valid() bool { return e.host != "" }

// Loopback reports the explicit test option.
func (e Endpoint) Loopback() bool { return e.loopback }

// URL joins the pinned origin with an adapter's fixed path.
func (e Endpoint) URL(path string) string {
	return (&url.URL{Scheme: e.scheme, Host: e.host, Path: path}).String()
}

// SameOrigin reports whether a request URL targets this origin.
func (e Endpoint) SameOrigin(u *url.URL) bool {
	return u != nil && u.Scheme == e.scheme && strings.EqualFold(u.Host, e.host)
}

// HTTPClient refuses every redirect and every request to another origin, so
// the key cannot leave the pinned origin through the client. It speaks
// HTTP/1.1 only: GODEBUG=http2debug would print HTTP/2 header values, the
// Authorization header included.
func (e Endpoint) HTTPClient(timeout time.Duration) *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Protocols = new(http.Protocols)
	base.Protocols.SetHTTP1(true)
	// Once the default transport has been used it holds an HTTP/2 upgrade and
	// offers h2; the clone must drop both.
	base.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if base.TLSClientConfig != nil {
		base.TLSClientConfig.NextProtos = nil
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: pinnedTransport{endpoint: e, next: base},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirect
		},
	}
}

type pinnedTransport struct {
	endpoint Endpoint
	next     http.RoundTripper
}

func (t pinnedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !t.endpoint.SameOrigin(r.URL) {
		return nil, ErrEndpoint
	}
	return t.next.RoundTrip(r)
}

// AllowedRemote reports whether a model-leg ICE destination is acceptable:
// public unicast only, so a hostile answer cannot steer traffic into the
// private network. The loopback test option also allows private addresses.
func (e Endpoint) AllowedRemote(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	if e.loopback {
		return a.IsLoopback() || a.IsPrivate()
	}
	return PublicUnicast(a)
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // shared address space (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// PublicUnicast excludes loopback, private, link-local (including the
// 169.254.169.254 metadata address), multicast, unspecified and reserved ranges.
func PublicUnicast(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
