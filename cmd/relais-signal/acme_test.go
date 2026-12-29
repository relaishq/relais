package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

const acmeTestDomain = "calls.relais.test"

func TestACMEConfig(t *testing.T) {
	valid := config{Listen: "127.0.0.1:9443", Control: "http://127.0.0.1:9200", ACMEDomain: acmeTestDomain, ACMECache: "/var/lib/relais-signal"}
	_, err := valid.validate()
	require.NoError(t, err)
	for name, change := range map[string]func(*config){
		"no domain":          func(c *config) { c.ACMEDomain = "" },
		"IP address":         func(c *config) { c.ACMEDomain = "192.0.2.1" },
		"wildcard":           func(c *config) { c.ACMEDomain = "*.relais.test" },
		"two names":          func(c *config) { c.ACMEDomain = "a.test,b.test" },
		"upper case":         func(c *config) { c.ACMEDomain = "Calls.relais.test" },
		"one label":          func(c *config) { c.ACMEDomain = "localhost" },
		"no cache":           func(c *config) { c.ACMECache = "" },
		"relative cache":     func(c *config) { c.ACMECache = "cache" },
		"plain directory":    func(c *config) { c.ACMEDirectory = "http://127.0.0.1/dir" },
		"supplied":           func(c *config) { c.CertFile, c.KeyFile = "a", "b" },
		"generated":          func(c *config) { c.CertOut = "a" },
		"advertised address": func(c *config) { c.AdvertiseIPs = "127.0.0.1" },
	} {
		c := valid
		change(&c)
		_, err := c.validate()
		require.Error(t, err, name)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, listener.Close()) }()
	return listener.Addr().String()
}

// An unreachable authority leaves signaling running without a certificate.
func TestSignalRunsWithoutACMEAuthority(t *testing.T) {
	logs := &lockedBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	addr := freeAddress(t)
	c := config{
		Listen: addr, Control: "http://127.0.0.1:9200", TokenEnv: "RELAIS_SIGNAL_TEST_TOKEN",
		ACMEDomain: acmeTestDomain, ACMECache: filepath.Join(t.TempDir(), "acme"), ACMEDirectory: "https://" + freeAddress(t) + "/dir",
	}
	t.Setenv(c.TokenEnv, testToken)
	ctx, cancel := context.WithCancel(context.Background())
	done, ready := make(chan error, 1), make(chan string, 1)
	go func() { done <- run(ctx, c, readyOutput{ready}) }()
	select {
	case line := <-ready:
		require.Equal(t, "https="+addr+" acme_domain="+acmeTestDomain+"\n", line)
	case err := <-done:
		t.Fatalf("startup failed: %v", err)
	}
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "no certificate for "+acmeTestDomain) && strings.Contains(logs.String(), "next attempt in 2m0s")
	}, 30*time.Second, 50*time.Millisecond)
	(&acmeSignal{addr: addr}).requireRefused(t, acmeTestDomain)
	select {
	case err := <-done:
		t.Fatalf("signaling stopped: %v", err)
	default:
	}
	cancel()
	require.NoError(t, <-done)
}

func TestACMECacheMustBeWritable(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0600))
	_, err := newACMECertificate(config{ACMEDomain: acmeTestDomain, ACMECache: filepath.Join(file, "acme")})
	require.ErrorContains(t, err, "not writable")
}

func TestRenewalLate(t *testing.T) {
	start := time.Unix(0, 0)
	cert := &tls.Certificate{Leaf: &x509.Certificate{NotBefore: start, NotAfter: start.Add(80 * time.Hour)}}
	require.False(t, renewalLate(cert, start.Add(59*time.Hour)))
	require.True(t, renewalLate(cert, start.Add(61*time.Hour)))
	year := &tls.Certificate{Leaf: &x509.Certificate{NotBefore: start, NotAfter: start.Add(365 * 24 * time.Hour)}}
	require.False(t, renewalLate(year, start.Add(340*24*time.Hour)))
	require.True(t, renewalLate(year, start.Add(344*24*time.Hour)))
}

// countOrders counts the certificate orders that reach the authority.
type countOrders struct {
	http.RoundTripper
	orders atomic.Int32
	down   atomic.Bool
	failed atomic.Int32
}

func (c *countOrders) RoundTrip(r *http.Request) (*http.Response, error) {
	if c.down.Load() {
		c.failed.Add(1)
		return nil, errors.New("authority is down")
	}
	if strings.HasSuffix(r.URL.Path, "/order-plz") {
		c.orders.Add(1)
	}
	return c.RoundTripper.RoundTrip(r)
}

// localDNS answers every A question with 127.0.0.1. Pebble asks over TCP.
func localDNS(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	answer := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		var size [2]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return
		}
		question := make([]byte, binary.BigEndian.Uint16(size[:]))
		var m dnsmessage.Message
		if _, err := io.ReadFull(conn, question); err != nil || m.Unpack(question) != nil || len(m.Questions) != 1 {
			return
		}
		q := m.Questions[0]
		reply := dnsmessage.Message{Header: dnsmessage.Header{ID: m.ID, Response: true}, Questions: m.Questions}
		if q.Type == dnsmessage.TypeA {
			reply.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 1},
				Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
			}}
		}
		if packed, err := reply.AppendPack(size[:]); err == nil {
			binary.BigEndian.PutUint16(packed, uint16(len(packed)-len(size))) // #nosec G115
			_, _ = conn.Write(packed)
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go answer(conn)
		}
	}()
	return listener.Addr().String()
}

// startPebble runs Let's Encrypt's test authority. It returns its directory URL,
// a transport that trusts its API, and the root of the certificates it issues.
func startPebble(t *testing.T, validationAddr string, validity time.Duration) (string, http.RoundTripper, *x509.CertPool) {
	t.Helper()
	pebble := os.Getenv("RELAIS_TEST_PEBBLE")
	if pebble == "" {
		t.Skip("set RELAIS_TEST_PEBBLE to a pebble binary")
	}
	dir := t.TempDir()
	api, apiPEM, _, err := certificate(config{AdvertiseIPs: "127.0.0.1"})
	require.NoError(t, err)
	key, err := x509.MarshalPKCS8PrivateKey(api.PrivateKey)
	require.NoError(t, err)
	certFile, keyFile, configFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(certFile, apiPEM, 0600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600))
	apiAddr, managementAddr := freeAddress(t), freeAddress(t)
	validation, err := net.ResolveTCPAddr("tcp", validationAddr)
	require.NoError(t, err)
	settings, err := json.Marshal(map[string]any{"pebble": map[string]any{
		"listenAddress": apiAddr, "managementListenAddress": managementAddr,
		"certificate": certFile, "privateKey": keyFile, "tlsPort": validation.Port, "keyAlgorithm": "ecdsa",
		"profiles": map[string]any{"default": map[string]any{"description": "test", "validityPeriod": int(validity.Seconds())}},
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configFile, settings, 0600))
	// The binary comes from the test's own environment.
	cmd := exec.Command(pebble, "-config", configFile, "-dnsserver", localDNS(t)) // #nosec G204 G702
	cmd.Env = append(os.Environ(), "PEBBLE_VA_NOSLEEP=1", "PEBBLE_WFE_NONCEREJECT=0")
	output := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = output, output
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(output.String())
		}
	})
	apiRoots := x509.NewCertPool()
	apiRoots.AddCert(api.Leaf)
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: apiRoots}}
	t.Cleanup(transport.CloseIdleConnections)
	issued := x509.NewCertPool()
	require.Eventually(t, func() bool {
		resp, err := (&http.Client{Transport: transport, Timeout: time.Second}).Get("https://" + managementAddr + "/roots/0")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		root, err := io.ReadAll(resp.Body)
		return err == nil && issued.AppendCertsFromPEM(root)
	}, 20*time.Second, 100*time.Millisecond)
	return "https://" + apiAddr + "/dir", transport, issued
}

// acmeSignal serves on one address with certificates of one test authority.
type acmeSignal struct {
	addr      string
	config    config
	authority *countOrders
	roots     *x509.CertPool
}

func newACMESignal(t *testing.T, validity time.Duration) *acmeSignal {
	t.Helper()
	s := &acmeSignal{addr: freeAddress(t)}
	s.config = config{ACMEDomain: acmeTestDomain, ACMECache: filepath.Join(t.TempDir(), "acme")}
	s.use(t, validity)
	return s
}

// use changes to a new authority.
func (s *acmeSignal) use(t *testing.T, validity time.Duration) {
	t.Helper()
	directory, transport, roots := startPebble(t, s.addr, validity)
	s.config.ACMEDirectory, s.authority, s.roots = directory, &countOrders{RoundTripper: transport}, roots
}

// serve runs the certificate as run does, with the test authority's own root.
func (s *acmeSignal) serve(t *testing.T) (*acmeCertificate, func()) {
	t.Helper()
	public, err := newACMECertificate(s.config)
	require.NoError(t, err)
	public.manager.Client.HTTPClient = &http.Client{Transport: s.authority}
	listener, err := net.Listen("tcp", s.addr)
	require.NoError(t, err)
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Proto) }), public.tlsConfig())
	done := make(chan struct{})
	go func() { defer close(done); _ = server.ServeTLS(listener, "", "") }()
	return public, func() { _ = server.Close(); <-done }
}

func (s *acmeSignal) get() (string, *x509.Certificate, error) {
	client := &http.Transport{
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: s.roots, ServerName: strings.ToUpper(acmeTestDomain)},
	}
	defer client.CloseIdleConnections()
	resp, err := (&http.Client{Transport: client, Timeout: 10 * time.Second}).Get("https://" + s.addr + "/")
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return string(body), resp.TLS.PeerCertificates[0], err
}

// requireRefused checks that signaling itself refuses the handshake: this client
// accepts every certificate.
func (s *acmeSignal) requireRefused(t *testing.T, name string) {
	t.Helper()
	s.requireHandshakeRefused(t, &tls.Config{ServerName: name})
}

func (s *acmeSignal) requireHandshakeRefused(t *testing.T, client *tls.Config) {
	t.Helper()
	client.InsecureSkipVerify = true // #nosec G402
	conn, err := tls.Dial("tcp", s.addr, client)
	if err == nil {
		_ = conn.Close()
	}
	require.ErrorContains(t, err, "remote error")
}

func TestACMECertificateFromLocalAuthority(t *testing.T) {
	s := newACMESignal(t, 90*24*time.Hour)

	// A caller causes no order, neither for the domain nor for another name.
	_, stop := s.serve(t)
	for _, name := range []string{acmeTestDomain, "other.relais.test", ""} {
		s.requireRefused(t, name)
	}
	require.Zero(t, s.authority.orders.Load())
	stop()

	public, stop := s.serve(t)
	go public.keep(t.Context())
	require.Eventually(t, public.ready.Load, 15*time.Second, 50*time.Millisecond)
	proto, first, err := s.get()
	require.NoError(t, err)
	require.Equal(t, "HTTP/2.0", proto)
	require.Equal(t, []string{acmeTestDomain}, first.DNSNames)
	s.requireRefused(t, "other.relais.test")
	// A client without ECDSA does not cause an order for a second key type.
	s.requireHandshakeRefused(t, &tls.Config{
		ServerName: acmeTestDomain, MaxVersion: tls.VersionTLS12, CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
	})
	require.EqualValues(t, 1, s.authority.orders.Load())
	stop()

	// A restart serves the stored certificate.
	public, stop = s.serve(t)
	go public.keep(t.Context())
	require.Eventually(t, public.ready.Load, 10*time.Second, 10*time.Millisecond)
	_, second, err := s.get()
	require.NoError(t, err)
	require.Equal(t, first.Raw, second.Raw)
	require.EqualValues(t, 1, s.authority.orders.Load())
	info, err := os.Stat(s.config.ACMECache)
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&0077)
	stop()

	// Another authority does not inherit that certificate.
	s.use(t, 90*24*time.Hour)
	public, stop = s.serve(t)
	defer stop()
	go public.keep(t.Context())
	require.Eventually(t, public.ready.Load, 15*time.Second, 50*time.Millisecond)
	_, third, err := s.get()
	require.NoError(t, err)
	require.NotEqual(t, first.Raw, third.Raw)
	require.EqualValues(t, 1, s.authority.orders.Load())
}

func TestACMERecoversFromFailedOrder(t *testing.T) {
	t.Parallel()
	s := newACMESignal(t, 90*24*time.Hour)
	s.authority.down.Store(true)
	public, stop := s.serve(t)
	defer stop()
	public.retry = 61 * time.Second // the manager keeps a failure for one minute
	go public.keep(t.Context())
	require.Eventually(t, func() bool { return s.authority.failed.Load() > 0 }, 15*time.Second, 10*time.Millisecond)
	require.False(t, public.ready.Load())
	s.authority.down.Store(false)
	require.Eventually(t, public.ready.Load, 75*time.Second, 100*time.Millisecond)
	_, _, err := s.get()
	require.NoError(t, err)
}

func TestACMERenewsCertificate(t *testing.T) {
	t.Parallel()
	s := newACMESignal(t, 30*time.Second)
	public, stop := s.serve(t)
	defer stop()
	go public.keep(t.Context())
	require.Eventually(t, public.ready.Load, 15*time.Second, 50*time.Millisecond)
	_, first, err := s.get()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, now, err := s.get()
		return err == nil && !now.Equal(first)
	}, 29*time.Second, 500*time.Millisecond)
}
