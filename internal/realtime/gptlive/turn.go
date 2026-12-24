package gptlive

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/realtime"
)

// turnDialer opens one session's connection to the operator's TURN server.
// Pion's own dial tells nobody why it failed and takes no test authority.
// Pion runs TURN directly on the connection this returns, for turns: too, so
// the TLS handshake and its certificate check are here.
type turnDialer struct {
	ctx    context.Context // the open's
	server realtime.TURN
	code   atomic.Value // why the session has no relayed address, as an internal code
	ended  func()       // called when the connection ends
}

func newTURNDialer(ctx context.Context, server realtime.TURN) *turnDialer {
	d := &turnDialer{ctx: ctx, server: server}
	d.code.Store("turn_connect")
	return d
}

func (d *turnDialer) Dial(network, addr string) (net.Conn, error) {
	name, roots := d.server.TLS()
	dialer := tls.Dialer{Config: &tls.Config{ServerName: name, RootCAs: roots, MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(d.ctx, network, addr)
	if err != nil {
		if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
			d.code.Store("turn_certificate")
		}
		return nil, err
	}
	d.code.Store("turn_allocation") // until Pion has a relayed address
	return &turnConn{Conn: conn, ended: d.ended}, nil
}

// turnWriteTimeout is how long the TURN connection may take no data at all.
const turnWriteTimeout = 5 * time.Second

// turnConn bounds each write: a peer that stops reading would otherwise block
// every writer, Pion's ICE agent and the close included, until TCP gives up.
// A write that times out ends the TLS connection. The connection carries the
// whole leg, so its end is the session's: ICE alone would need 30 s to see it.
type turnConn struct {
	net.Conn
	mu    sync.Mutex // deadline and write form one operation
	ended func()
}

func (c *turnConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.ended()
	}
	return n, err
}

func (c *turnConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.SetWriteDeadline(time.Now().Add(turnWriteTimeout)); err != nil {
		return 0, err
	}
	n, err := c.Conn.Write(p)
	if err != nil {
		c.ended()
	}
	return n, err
}

// configuration makes the leg use only the relayed address: it opens no UDP
// socket, and ICE does not wait for a better path.
func (d *turnDialer) configuration() webrtc.Configuration {
	url, username, credential := d.server.Client()
	return webrtc.Configuration{ICETransportPolicy: webrtc.ICETransportPolicyRelay,
		ICEServers: []webrtc.ICEServer{{URLs: []string{url}, Username: username, Credential: credential}}}
}
