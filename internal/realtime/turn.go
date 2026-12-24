package realtime

import (
	"crypto/x509"
	"errors"
	"net/netip"

	"github.com/pion/stun/v4"
)

// ErrTURN never names the rejected values: one of them is a secret.
var ErrTURN = errors.New("realtime: invalid TURN server: want turns:host:port with TCP, a username and a credential")

// TURN is one operator TURN server for WebRTC model legs, reached with TLS
// over TCP (RFC 8656), so that a worker needs no UDP out: the server relays
// UDP to the vendor. The zero value is no TURN server. The credential follows
// the key rules of ADR 0021 "Secrets": it leaves this value only for the TURN
// client, whose protocol sends a hash of it and never the credential.
type TURN struct {
	url, host, username string
	credential          Key
	roots               *x509.CertPool // nil: the host's own
}

// ParseTURN accepts a turns: URI over TCP (RFC 7065). Without a port it means
// 5349, the URI scheme's default.
func ParseTURN(uri, username, credential string) (TURN, error) {
	u, err := stun.ParseURI(uri)
	if err != nil || u.Scheme != stun.SchemeTypeTURNS || u.Proto != stun.ProtoTypeTCP || username == "" || credential == "" {
		return TURN{}, ErrTURN
	}
	return TURN{url: u.String(), host: u.Host, username: username, credential: NewKey(credential)}, nil
}

// LoopbackTestTURN is the explicit test option: a server on a loopback IP
// literal whose certificate comes from the test's own authority. The
// certificate is checked as always.
func LoopbackTestTURN(uri, username, credential string, roots *x509.CertPool) (TURN, error) {
	t, err := ParseTURN(uri, username, credential)
	if err != nil {
		return TURN{}, err
	}
	if ip, err := netip.ParseAddr(t.host); err != nil || !ip.IsLoopback() {
		return TURN{}, ErrTURN
	}
	t.roots = roots
	return t, nil
}

func (t TURN) Enabled() bool { return t.url != "" }

// Client returns what a TURN client needs. Adapters pass it to that client
// only.
func (t TURN) Client() (url, username, credential string) {
	return t.url, t.username, t.credential.secret.value
}

// TLS returns the name the server's certificate must carry and the
// authorities to trust; nil means the host's own.
func (t TURN) TLS() (serverName string, roots *x509.CertPool) { return t.host, t.roots }
