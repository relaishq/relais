package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/examples/voice-agent/voice"
	"github.com/relaishq/relais/internal/turnprovider"
	"github.com/relaishq/relais/internal/workerlink"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

const providerEnv = "RELAIS_TEST_TURN_PROVIDER_ENV"

// carrierSource is where the function workers of a test get their allocations.
type carrierSource struct {
	turn      *carrierTURN
	stun      string // finds the caller's public address
	args, env []string
	secrets   []string // that only control may have
}

// cloudflareSource makes control mint credentials at the real provider. An
// operator's GODEBUG could make Go log the headers of the request.
func cloudflareSource(keyID, token string) carrierSource {
	return carrierSource{turn: &carrierTURN{provider: true}, stun: "stun.cloudflare.com:3478", args: []string{"-cold-carrier-provider=cloudflare"},
		env: []string{"CF_TURN_KEY_ID=" + keyID, "CF_TURN_API_TOKEN=" + token, "GODEBUG="}, secrets: []string{keyID, token}}
}

// localSource is the local TURN server, and a STUN server that knows the same NAT.
func localSource(t *testing.T) carrierSource {
	secret := "canary-" + rand.Text()
	return carrierSource{turn: startCarrierTURN(t, secret), stun: startCarrierSTUN(t), env: []string{"RELAIS_TURN_SHARED_SECRET=" + secret}, secrets: []string{secret}}
}

var errNoProvider = errors.New("set " + providerEnv + " to the operator's file with CF_TURN_KEY_ID and CF_TURN_API_TOKEN")

// operatorSource is the provider of the file that the operator names. CI must
// never use a real provider, so it does not even open the file there.
func operatorSource() (carrierSource, error) {
	path := os.Getenv(providerEnv)
	if path == "" {
		return carrierSource{}, errNoProvider
	}
	if _, ci := os.LookupEnv("CI"); ci {
		return carrierSource{}, errors.New("a real TURN provider needs an operator's shell, and CI is set")
	}
	if strings.Contains(os.Getenv("GODEBUG"), "http2debug") {
		return carrierSource{}, errors.New("GODEBUG=http2debug logs credentials: unset it")
	}
	keyID, token, err := turnprovider.KeyFile(path)
	return cloudflareSource(keyID, token), err
}

func requireOperatorSource(t *testing.T) carrierSource {
	t.Helper()
	source, err := operatorSource()
	if errors.Is(err, errNoProvider) {
		t.Skip("NOT-RUN: " + err.Error())
	}
	require.NoError(t, err)
	return source
}

// providerHosts is a deployment whose caller finds its own public address, as
// behind a real NAT. The test cannot ask a provider for its allocations.
type providerHosts struct {
	*carrierHosts
	caller atomic.Pointer[natCaller] // of the last call

	mu      sync.Mutex
	secrets []string // the source's, and every credential that control gave a worker
	minted  int
}

func startProviderHosts(t *testing.T, source carrierSource) *providerHosts {
	t.Helper()
	h := &providerHosts{carrierHosts: startCarrierHostsWith(t, nil, source.turn), secrets: source.secrets}
	h.stopFunctions(t)
	h.scrub = h.hidePrivate
	h.controlArgs, h.controlEnv = source.args, source.env
	h.callerSocket = func() (net.PacketConn, error) {
		c, err := newNATCaller(h.ctx, source.stun, h.relayMedia)
		if err != nil {
			return nil, err
		}
		h.caller.Store(c)
		return c, nil
	}
	signaling := h.carrierHosts.caller.(publicCandidate).base
	h.carrierHosts.caller = signalTransportFunc(func(r *http.Request) (*http.Response, error) { return h.caller.Load().signal(signaling, r) })
	h.options.AudioTrace = func(r callharness.AudioReceipt) { h.caller.Load().trace(r) }

	// The script notes the names of the variables that control gives a function
	// worker, and puts the test on the worker's link to control.
	program := h.functionProgram
	h.functionProgram = filepath.Join(h.dir, "function")
	require.NoError(t, os.WriteFile(h.functionProgram, []byte("#!/bin/sh\nenv | cut -d= -f1 >>'"+h.functionNames()+"'\nexec '"+program+"' \"$@\" -control="+h.watchLink(t)+"\n"), 0700))
	return h
}

func (h *providerHosts) functionNames() string { return filepath.Join(h.dir, "function-names") }

// watchLink is control for the function workers. It passes everything on, and
// learns the TURN credentials that control sends. Nothing else tells the test
// what the provider minted.
func (h *providerHosts) watchLink(t *testing.T) string {
	t.Helper()
	link, plain := workerlink.Transport(), &http.Transport{}
	proxy := &httputil.ReverseProxy{FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(&url.URL{Scheme: "http", Host: h.controlHTTP}) },
		Transport: signalTransportFunc(func(r *http.Request) (*http.Response, error) {
			if r.ProtoMajor != 2 {
				return plain.RoundTrip(r)
			}
			resp, err := link.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			read, write := io.Pipe()
			go h.learn(read)
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.TeeReader(resp.Body, write), closers{resp.Body, write}}
			return resp, nil
		}),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{Handler: proxy, Protocols: protocols}
	t.Cleanup(func() { _ = server.Close(); link.CloseIdleConnections(); plain.CloseIdleConnections() })
	go func() { _ = server.Serve(listener) }()
	return "http://" + listener.Addr().String()
}

type closers []io.Closer

func (c closers) Close() (err error) {
	for _, closer := range c {
		err = errors.Join(err, closer.Close())
	}
	return err
}

// learn reads control's side of one link.
func (h *providerHosts) learn(link io.Reader) {
	defer func() { _, _ = io.Copy(io.Discard, link) }() // never hold the link up
	bodies := map[uint64][]byte{}
	for {
		m, err := workerlink.Read(link)
		if err != nil {
			return
		}
		if m.Kind != "request" {
			continue // a reply can have the ID of a request of the other side
		}
		body := append(bodies[m.ID], m.Body...)
		if m.More {
			bodies[m.ID] = body
			continue
		}
		delete(bodies, m.ID)
		var create mediaworker.CreateRequest
		if m.Method == http.MethodPost && json.Unmarshal(body, &create) == nil && create.Carrier != nil {
			h.mu.Lock()
			h.secrets = append(h.secrets, create.Carrier.Username, create.Carrier.Password)
			h.minted++
			h.mu.Unlock()
		}
	}
}

// requireNoSecret requires that nobody but control had the source's secrets, and
// that no secret and no minted credential is in a log or on a command line.
func (h *providerHosts) requireNoSecret(t *testing.T, minted int) {
	t.Helper()
	h.mu.Lock()
	secrets, got := slices.Clone(h.secrets), h.minted
	h.mu.Unlock()
	require.Equal(t, minted, got, "credentials that control gave to function workers")
	require.False(t, slices.Contains(secrets, ""), "a credential is empty") // never print the list
	require.Empty(t, published(t, h.dir, secrets...), "a TURN credential is public")
	names, err := os.ReadFile(h.functionNames())
	require.NoError(t, err)
	given := strings.Fields(string(names))
	require.Contains(t, given, "RELAIS_WORKER_CREDENTIAL")
	for _, name := range []string{"CF_TURN_KEY_ID", "CF_TURN_API_TOKEN", "RELAIS_TURN_SHARED_SECRET"} {
		require.NotContains(t, given, name)
	}
}

var (
	anyAddress = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?|[0-9a-fA-F]{0,4}(:[0-9a-fA-F]{0,4}){3,}`)
	anyID      = regexp.MustCompile(`[A-Za-z0-9+/=_-]{16,}`)
)

// hidePrivate takes the secrets, addresses and IDs out of the logs that a failed
// test prints. An ID is a long word that is not only small letters with "_" or "-" in it.
func (h *providerHosts) hidePrivate(text string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, secret := range h.secrets {
		text = strings.NewReplacer(secret, "[credential]", url.PathEscape(secret), "[credential]").Replace(text)
	}
	return anyID.ReplaceAllStringFunc(anyAddress.ReplaceAllString(text, "[address]"), func(word string) string {
		if strings.ContainsAny(word, "_-") && !strings.ContainsAny(word, "0123456789") && strings.ToLower(word) == word {
			return word
		}
		return "[id]"
	})
}

// natCaller is the media socket of one caller. It knows its own public address,
// and counts the audio packets by the path that they were sent on.
type natCaller struct {
	*net.UDPConn
	local, mapped netip.AddrPort
	relay         string

	mu                sync.Mutex
	offered, answered time.Time
	heard, changed    time.Time // the first returned audio, and the first audio to the relay
	sent              map[uint16]*sentAudio
	ordinals          map[uint32]uint16
	back              map[uint16]bool // by the worker's sequence number: audio that came to the socket, but not from the relay
}

type sentAudio struct{ relay, written, returned bool }

// newNATCaller asks the STUN server on the media socket itself, as a browser does.
// The socket has no address of its own, so it reaches the provider and the relay
// on loopback. The caller's host candidate is the address of the route to the server.
func newNATCaller(ctx context.Context, server, relay string) (*natCaller, error) {
	var dialer net.Dialer
	route, err := dialer.DialContext(ctx, "udp4", server)
	if err != nil {
		return nil, errors.New("no route to the STUN server")
	}
	local, remote := route.LocalAddr().(*net.UDPAddr).AddrPort().Addr(), route.RemoteAddr().(*net.UDPAddr)
	_ = route.Close()
	socket, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, errors.New("no socket for the caller")
	}
	mapped, err := turnprovider.MappedAddress(ctx, socket, remote)
	if err == nil && !mapped.Addr().Is4() {
		err = errors.New("the STUN server gave no IPv4 address")
	}
	if err != nil {
		_ = socket.Close()
		return nil, err
	}
	return &natCaller{UDPConn: socket, local: netip.AddrPortFrom(local, socket.LocalAddr().(*net.UDPAddr).AddrPort().Port()), mapped: mapped,
		relay: relay, sent: map[uint16]*sentAudio{}, ordinals: map[uint32]uint16{}, back: map[uint16]bool{}}, nil
}

func (c *natCaller) LocalAddr() net.Addr { return net.UDPAddrFromAddrPort(c.local) }

// isAudio is for a call with audio only. The other packets with version 2 are RTCP.
func isAudio(p []byte) bool { return len(p) >= 12 && p[0]>>6 == 2 && (p[1] < 192 || p[1] > 223) }

// ReadFrom counts what the network brings back. Pion's caller forgets the
// carrier at its ICE restart, and drops the audio that is still on its way.
func (c *natCaller) ReadFrom(p []byte) (int, net.Addr, error) {
	n, from, err := c.UDPConn.ReadFrom(p)
	if err == nil && isAudio(p[:n]) && from.String() != c.relay {
		c.mu.Lock()
		c.back[binary.BigEndian.Uint16(p[2:4])] = true
		c.mu.Unlock()
	}
	return n, from, err
}

func (c *natCaller) WriteTo(p []byte, to net.Addr) (int, error) {
	if !isAudio(p) {
		return c.UDPConn.WriteTo(p, to)
	}
	relay, sequence := to.String() == c.relay, binary.BigEndian.Uint16(p[2:4])
	packet, at := &sentAudio{relay: relay}, time.Now()
	c.mu.Lock()
	c.sent[sequence] = packet // before the write: the answer can be fast
	c.mu.Unlock()
	n, err := c.UDPConn.WriteTo(p, to)
	c.mu.Lock()
	defer c.mu.Unlock()
	packet.written = err == nil
	if packet.written && relay && c.changed.IsZero() {
		c.changed = at
	}
	return n, err
}

// signal adds the public candidate to the caller's offers.
func (c *natCaller) signal(base http.RoundTripper, r *http.Request) (*http.Response, error) {
	create := r.Method == http.MethodPost && r.URL.Path == "/calls"
	if create {
		c.mu.Lock()
		if c.offered.IsZero() {
			c.offered = time.Now()
		}
		c.mu.Unlock()
	}
	resp, err := withOffer(base, r, func(offer []byte) []byte {
		host := regexp.MustCompile(fmt.Sprintf(`a=candidate:\S+ 1 udp \d+ %s %d typ host[^\r\n]*\r\n`, regexp.QuoteMeta(c.local.Addr().String()), c.local.Port()))
		return host.ReplaceAll(offer, fmt.Appendf(nil, "${0}a=candidate:77 1 udp 1694498815 %s %d typ srflx raddr %s rport %d\r\n", c.mapped.Addr(), c.mapped.Port(), c.local.Addr(), c.local.Port()))
	})
	if create && err == nil && resp.StatusCode == http.StatusCreated {
		c.mu.Lock()
		c.answered = time.Now()
		c.mu.Unlock()
	}
	return resp, err
}

func (c *natCaller) trace(r callharness.AudioReceipt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch r.Boundary {
	case callharness.AudioPacketized:
		c.ordinals[r.Ordinal] = r.Sequence
	case callharness.AudioMatched:
		if c.heard.IsZero() {
			c.heard = time.Now()
		}
		if packet := c.sent[c.ordinals[r.Ordinal]]; packet != nil {
			packet.returned = true
		}
	}
}

// audio counts the packets that the caller sent on one path, and those whose
// payload it did not get back decrypted from any path.
func (c *natCaller) audio(relay bool) (sent, lost int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, packet := range c.sent {
		if packet.written && packet.relay == relay {
			sent++
			if !packet.returned {
				lost++
			}
		}
	}
	return sent, lost
}

func (c *natCaller) hears() bool { c.mu.Lock(); defer c.mu.Unlock(); return !c.heard.IsZero() }

// cycles makes whole calls, from the media host off to the media host off. Each one
// is answered on an allocation, hears its own audio there, changes to the local
// relay and moves to the host's worker. The function worker exits and the
// deployment is idle again.
func (h *providerHosts) cycles(t *testing.T, calls int) {
	t.Helper()
	for n := range calls {
		c := h.connect(t)
		caller := h.caller.Load()
		stop := h.send(t, c)
		require.Eventually(t, caller.hears, 10*time.Second, 5*time.Millisecond, "no returned audio on the carrier")
		c.audible = time.Since(c.started)
		require.Eventually(t, func() bool { sent, _ := caller.audio(false); return sent >= 150 }, 10*time.Second, 20*time.Millisecond, "the caller stopped on the carrier")
		h.requireNoSecret(t, n+1)
		h.boot(t)
		h.requireMoved(t, c)
		h.requireFunctionGone(t)
		require.Eventually(t, func() bool { sent, lost := caller.audio(true); return sent-lost >= 100 }, 10*time.Second, 20*time.Millisecond, "no returned audio after the change")
		stop()
		requireOwnMedia(t, h.ctx, c.Call)
		h.requireIdle(t, c, time.Now())
		h.requireNoSecret(t, n+1)
		sent, lost := caller.audio(false)
		later, laterLost := caller.audio(true)
		require.Greater(t, sent, lost, "no returned audio of the carrier")
		caller.mu.Lock()
		back := len(caller.back)
		caller.mu.Unlock()
		t.Logf("cycle %d: answer %v after the offer, first returned audio %v after it; %v on the carrier; audio packets: %d sent on the carrier, %d back at the socket from it, %d without a match in the caller; %d sent after the change, %d without a match",
			n+1, caller.answered.Sub(caller.offered).Round(time.Millisecond), caller.heard.Sub(caller.offered).Round(time.Millisecond), caller.changed.Sub(caller.answered).Round(time.Millisecond), sent, back, lost, later, laterLost)
	}
}

// voiceCall is one call to the voice agent. It hears an answer on the carrier and
// one on the media host, which knows the conversation.
func (h *providerHosts) voiceCall(t *testing.T) {
	t.Helper()
	v := startVoiceHostsOn(t, h.carrierHosts, splitCheckpoints, splitCheckpoints)
	v.hostCall(t, noHostAgent)
	c := v.connect(t)
	first := v.ask(t, c, 1)
	require.Empty(t, first.History)
	h.requireNoSecret(t, 1)
	v.boot(t)
	stop := v.send(t, c)
	v.requireMoved(t, c)
	v.requireFunctionGone(t)
	stop()
	second := v.ask(t, c, 2)
	require.NotEqual(t, first.worker, second.worker, "one process asked both questions")
	require.Equal(t, []voice.Exchange{{User: "question", Assistant: "answer 1"}}, second.History)
	_, err := c.Hangup(v.ctx)
	require.NoError(t, err)
	v.requireIdle(t, c, time.Now())
	h.requireNoSecret(t, 1)
	v.requireNoKey(t)
}

// The released programs use Cloudflare's TURN service together, from the machine
// of an operator who gives the key (#687). The caller is behind this machine's real NAT.
// Not observed: the provider's allocations, their number and their end, and the path
// of a packet between the caller and the provider, so the direction of a loss is not
// known. The test sets no limit for the loss.
func TestCarrierProviderCycles(t *testing.T) {
	startProviderHosts(t, requireOperatorSource(t)).cycles(t, 2)
}

// The voice agent is heard through the same provider. The agent's answers are a few
// packets that must all arrive, so one lost packet of an answer fails this test.
func TestCarrierProviderVoiceAgent(t *testing.T) {
	startProviderHosts(t, requireOperatorSource(t)).voiceCall(t)
}

// The two tests above with a local TURN server instead of the provider.
func TestCarrierGateProviderFixture(t *testing.T) {
	requireCarrierGate(t)
	for name, run := range map[string]func(*providerHosts, *testing.T){
		"cycles":      func(h *providerHosts, t *testing.T) { h.cycles(t, 2) },
		"voice agent": (*providerHosts).voiceCall,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run(startProviderHosts(t, localSource(t)), t)
		})
	}
}

// Control cannot reach the credential service. The caller waits for the media
// host, and the operator's key is nowhere but in control. The key is not a real
// one, and a proxy in the test refuses the connection, so nothing leaves the machine.
func TestCarrierGateProviderUnavailable(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	var asked atomic.Int32
	proxy := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect && r.Host == "rtc.live.cloudflare.com:443" {
			asked.Add(1)
		}
		w.WriteHeader(http.StatusForbidden)
	})}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = proxy.Close() })
	go func() { _ = proxy.Serve(listener) }()

	source := cloudflareSource("canary-"+rand.Text(), "canary-"+rand.Text())
	source.stun = startCarrierSTUN(t)
	for _, name := range []string{"HTTPS_PROXY", "https_proxy"} {
		source.env = append(source.env, name+"=http://"+listener.Addr().String())
	}
	source.env = append(source.env, "NO_PROXY=", "no_proxy=")
	h := startProviderHosts(t, source)
	answer := h.dialHost(t)
	require.Eventually(t, func() bool {
		return strings.Contains(h.controlLog(t), `cold carrier credential mint failed error="TURN credential service unavailable"`)
	}, 20*time.Second, 20*time.Millisecond)
	h.boot(t)
	c := answer()
	requireOwnMedia(t, h.ctx, c.Call)
	h.requireIdle(t, c, time.Now())
	t.Logf("control asked the credential service %d times and logged %d failure reports", asked.Load(), strings.Count(h.controlLog(t), "failure-report {"))
	require.Positive(t, asked.Load())
	h.requireNoSecret(t, 0)
}

func TestCarrierProviderSource(t *testing.T) {
	t.Setenv("CI", "") // restores it after the test
	t.Setenv(providerEnv, "")
	require.NoError(t, os.Unsetenv("CI"))
	_, err := operatorSource()
	require.ErrorIs(t, err, errNoProvider, "the tests skip")

	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv(providerEnv, missing)
	_, err = operatorSource()
	require.EqualError(t, err, "cannot open provider key file")
	require.NoError(t, os.Setenv("CI", "true"))
	_, err = operatorSource()
	require.ErrorContains(t, err, "CI is set", "it opened the file first")
	require.NoError(t, os.Unsetenv("CI"))

	t.Setenv("GODEBUG", "http2debug=1")
	_, err = operatorSource()
	require.ErrorContains(t, err, "logs credentials")
	t.Setenv("GODEBUG", "")

	require.NoError(t, os.WriteFile(missing, []byte("OTHER=x\nexport CF_TURN_KEY_ID='canary-id'\nCF_TURN_API_TOKEN=canary-token\n"), 0600))
	source, err := operatorSource()
	require.NoError(t, err)
	require.Equal(t, []string{"CF_TURN_KEY_ID=canary-id", "CF_TURN_API_TOKEN=canary-token", "GODEBUG="}, source.env)
	require.Equal(t, []string{"canary-id", "canary-token"}, source.secrets)
	require.NotContains(t, strings.Join(source.args, " "), "canary")
}

// A duplicate is one returned packet, and a failed write is no sent packet.
func TestCallerCountsPackets(t *testing.T) {
	socket := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	carrier, relay := socket(), socket()
	c := &natCaller{UDPConn: socket(), relay: relay.LocalAddr().String(), sent: map[uint16]*sentAudio{}, ordinals: map[uint32]uint16{}, back: map[uint16]bool{}}
	audio := func(sequence byte) []byte { return []byte{0x80, 111, 0, sequence, 11: 0} }
	for _, send := range []struct {
		from     *net.UDPConn
		sequence byte
	}{{carrier, 1}, {carrier, 1}, {relay, 2}, {carrier, 3}} {
		_, err := send.from.WriteTo(audio(send.sequence), c.UDPConn.LocalAddr())
		require.NoError(t, err)
		_, _, err = c.ReadFrom(make([]byte, 100))
		require.NoError(t, err)
	}
	require.Equal(t, map[uint16]bool{1: true, 3: true}, c.back)

	_, err := c.WriteTo(audio(1), carrier.LocalAddr())
	require.NoError(t, err)
	require.NoError(t, c.Close())
	for _, to := range []*net.UDPConn{carrier, relay} {
		_, err = c.WriteTo(audio(2), to.LocalAddr())
		require.Error(t, err)
	}
	sent, unmatched := c.audio(false)
	require.Equal(t, []int{1, 1}, []int{sent, unmatched})
	sent, _ = c.audio(true)
	require.Zero(t, sent)
	require.Zero(t, c.changed)
}

// The credentials of a create can come in parts, with a reply of the same ID between.
func TestLinkCredentials(t *testing.T) {
	create, err := json.Marshal(mediaworker.CreateRequest{Carrier: &mediaworker.CarrierConfig{Username: "canary-user", Password: "canary-password"}})
	require.NoError(t, err)
	var link bytes.Buffer
	for _, m := range []workerlink.Message{
		{Kind: "request", ID: 7, Method: http.MethodPost, Body: create[:20], More: true},
		{Kind: "reply", ID: 7, Body: []byte("{}")},
		{Kind: "request", ID: 7, Method: http.MethodPost, Body: create[20:]},
	} {
		require.NoError(t, workerlink.Write(&link, m))
	}
	h := &providerHosts{}
	h.learn(&link)
	require.Equal(t, 1, h.minted)
	require.Equal(t, []string{"canary-user", "canary-password"}, h.secrets)
}

func TestPublishedSecrets(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "control-0.log")
	require.NoError(t, os.WriteFile(log, []byte("call from 192.0.2.7:4000 session turnabc123def456ghij: cold_path_unreachable\n"), 0600))
	user, password := "canary:user/"+rand.Text(), "canary-"+rand.Text()
	require.Empty(t, published(t, dir, user, password))

	require.NoError(t, os.WriteFile(log, []byte("minted "+url.PathEscape(user)), 0600))
	require.Equal(t, []string{"control-0.log"}, published(t, dir, user, password))
	command := exec.Command("/bin/sh", "-c", "read -r line", user)
	input, err := command.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, command.Start())
	t.Cleanup(func() { _ = input.Close(); _ = command.Wait() })
	require.ElementsMatch(t, []string{"a command line", "control-0.log"}, published(t, dir, user, password))

	h := &providerHosts{secrets: []string{user, password}}
	require.Equal(t, "[credential] [credential] 16:10:59 at [address] and [address] session [id] request [id]: cold_path_unreachable credential_service_unavailable",
		h.hidePrivate(url.PathEscape(user)+" "+password+" 16:10:59 at 192.0.2.7:4000 and 2001:db8::7 session turnabcdefghijklmnop request ABCDEFGHIJKLMNOPQRSTUVWXYZ: cold_path_unreachable credential_service_unavailable"))
}
