package realtimetest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"sync/atomic"
	"time"

	"github.com/pion/transport/v4"
	"github.com/pion/transport/v4/stdnet"
	"github.com/pion/turn/v5"
)

// BlockedUDP is the host's network with UDP blocked, for a worker that may
// open only TCP. By default it blocks as a security group does: a socket
// opens, and every packet to or from it is dropped without an error. With
// Refuse, no socket opens.
type BlockedUDP struct {
	transport.Net
	Refuse  bool
	Sockets atomic.Int32 // UDP sockets asked for
	Dropped atomic.Int32 // packets sent into the block
}

var errUDPBlocked = errors.New("realtimetest: UDP is blocked")

func NewBlockedUDP() (*BlockedUDP, error) {
	host, err := stdnet.NewNet()
	return &BlockedUDP{Net: host}, err
}

// ListenUDP opens every ICE host candidate's socket.
func (n *BlockedUDP) ListenUDP(network string, addr *net.UDPAddr) (transport.UDPConn, error) {
	n.Sockets.Add(1)
	if n.Refuse {
		return nil, errUDPBlocked
	}
	c, err := n.Net.ListenUDP(network, addr)
	if err != nil {
		return nil, err
	}
	return &blockedConn{c, n}, nil
}

// ICE opens no UDP socket in another way without a STUN or TURN server on
// UDP. A test that finds one must fail.
func (n *BlockedUDP) ListenPacket(string, string) (net.PacketConn, error) {
	n.Sockets.Add(1)
	return nil, errUDPBlocked
}

func (n *BlockedUDP) DialUDP(string, *net.UDPAddr, *net.UDPAddr) (transport.UDPConn, error) {
	n.Sockets.Add(1)
	return nil, errUDPBlocked
}

type blockedConn struct {
	transport.UDPConn
	net *BlockedUDP
}

func (c *blockedConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.net.Dropped.Add(1)
	return len(p), nil
}

func (c *blockedConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		if _, _, err := c.UDPConn.ReadFrom(p); err != nil {
			return 0, nil, err
		}
	}
}

// TURNServer is a loopback TURN server that takes TLS over TCP only and
// relays UDP. Its certificate for 127.0.0.1 comes from its own authority.
type TURNServer struct {
	URL, Username, Credential string
	Roots                     *x509.CertPool
	TLSConfig                 *tls.Config // the server's own
	Allocations               atomic.Int32
	server                    *turn.Server
}

func NewTURNServer(username, credential string) (*TURNServer, error) {
	certificate, roots, err := loopbackCertificate()
	if err != nil {
		return nil, err
	}
	config := &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", config)
	if err != nil {
		return nil, err
	}
	s := &TURNServer{URL: "turns:" + listener.Addr().String() + "?transport=tcp", Username: username, Credential: credential, Roots: roots, TLSConfig: config}
	s.server, err = turn.NewServer(turn.ServerConfig{
		Realm: "fixture",
		AuthHandler: func(a *turn.RequestAttributes) (string, []byte, bool) {
			return a.Username, turn.GenerateAuthKey(username, a.Realm, credential), a.Username == username
		},
		EventHandler: turn.EventHandler{OnAllocationCreated: func(net.Addr, net.Addr, string, string, string, net.Addr, int) { s.Allocations.Add(1) }},
		ListenerConfigs: []turn.ListenerConfig{{Listener: listener,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1"}}},
	})
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	return s, nil
}

func (s *TURNServer) Close() { _ = s.server.Close() }

func loopbackCertificate() (tls.Certificate, *x509.CertPool, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relais loopback TURN fixture"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots, nil
}
