package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"sync"
	"syscall"
	"time"

	"github.com/pion/logging"
	"github.com/relaishq/relais/internal/processrun"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
)

// The result line and the exit codes are a contract that operators script
// against (docs/check-calls.md). Adding a field keeps checkVersion; changing
// the meaning of a field, step, reason or exit code raises it.
const checkVersion = 1

const (
	checkPass  = "pass"  // exit 0
	checkFail  = "fail"  // exit 1: the call failed at Step
	checkError = "error" // exit 2: the checker could not do its work
	checkFull  = "full"  // exit 3: no worker has room for a call
)

var checkExitCodes = map[string]int{checkPass: 0, checkFail: 1, checkError: 2, checkFull: 3}

const (
	stepDNS         = "dns"
	stepConnect     = "connect"
	stepCertificate = "certificate"
	stepCreate      = "create"
	stepUDPPath     = "udp_path"
	stepEncryption  = "encryption"
	stepMedia       = "media"
	stepHangup      = "hangup"
)

const (
	expectEcho      = "echo"
	expectAudio     = "audio"
	expectConnected = "connected"
)

const (
	// checkMinAudio is how many returned packets show that an agent speaks.
	// It is no duration: a packet can hold 2.5 to 120 ms of audio.
	checkMinAudio = 10
	maxCheckReply = 64 << 10 // the signaling frontend's own response limit

	// checkPause is the time between an answer and the next create of -cold-start.
	checkPause     = time.Second
	checkRequestID = "Relais-Request-ID"
)

// checkResult holds fixed words, numbers and times only: never an address,
// a token, a call ID or an error's text.
type checkResult struct {
	Version         int              `json:"version"`
	Result          string           `json:"result"`
	Step            string           `json:"step,omitempty"`
	Reason          string           `json:"reason,omitempty"`
	HTTPStatus      int              `json:"http_status,omitempty"`
	Expect          string           `json:"expect,omitempty"`
	Media           string           `json:"media"`
	Hangup          string           `json:"hangup"`
	SentPackets     int              `json:"sent_packets"`
	ReturnedPackets int              `json:"returned_packets"`
	MS              map[string]int64 `json:"ms"`
	// Only with -cold-start.
	CreateAttempts int   `json:"create_attempts,omitempty"`
	CallerWaitMS   int64 `json:"caller_wait_ms,omitempty"`
}

// checkLimits bounds every step. The defaults add up to 59 s.
type checkLimits struct {
	dns, connect, certificate, create time.Duration
	// path covers udp_path and encryption together: the caller learns only at
	// the end which of the two did not finish.
	path          time.Duration
	media, hangup time.Duration
}

var defaultCheckLimits = checkLimits{
	dns: 5 * time.Second, connect: 5 * time.Second, certificate: 5 * time.Second,
	create: 12 * time.Second, path: 17 * time.Second, media: 5 * time.Second, hangup: 10 * time.Second,
}

// work is all the time before the hang-up.
func (l checkLimits) work() time.Duration {
	return l.dns + l.connect + l.certificate + l.create + l.path + l.media
}

// checkEnv is what a test replaces: name lookup, trusted roots, the media
// socket, the time limits and the lifetime of a request ID.
type checkEnv struct {
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	roots   *x509.CertPool
	socket  func(net.PacketConn) net.PacketConn
	limits  checkLimits
	// idLifetime is how long -cold-start repeats the create. Only that flag
	// adds it to the time for the work.
	idLifetime time.Duration
}

func systemCheckEnv() checkEnv {
	return checkEnv{
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		},
		limits:     defaultCheckLimits,
		idLifetime: mediaworker.CreateRetryWindow,
	}
}

// runCheck places one short call, writes one JSON line and returns the exit
// code. Only -h and a fixed line for wrong flags go to stderr.
func runCheck(args []string, stdout, stderr io.Writer, env checkEnv) int {
	ctx, stop := processrun.Context()
	defer stop()
	c := &checker{env: env, result: checkResult{Version: checkVersion, Media: "not_checked", Hangup: "not_needed", MS: map[string]int64{}}}
	if err := c.configure(args, stderr); errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if c.result.Reason == "flags" {
		_, _ = io.WriteString(stderr, "relais-load check: wrong flags; -h lists them\n")
	}
	if c.result.Result == "" {
		c.run(ctx)
	}
	_ = json.NewEncoder(stdout).Encode(c.result)
	return checkExitCodes[c.result.Result]
}

type checker struct {
	env    checkEnv
	origin *url.URL
	client *http.Client // through exchange; follows no redirect
	addrs  []netip.Addr // the signaling name's addresses
	result checkResult

	exchange *checkExchange

	firstMedia sync.Once
	waitEnd    time.Time // the end of caller_wait_ms
}

// finish records the first outcome other than pass. Later ones, such as the
// hang-up of a call that already failed, do not replace it.
func (c *checker) finish(result, step, reason string, status int) {
	if c.result.Result == "" {
		c.result.Result, c.result.Step, c.result.Reason, c.result.HTTPStatus = result, step, reason, status
	}
}

func (c *checker) configure(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("relais-load check", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // its errors repeat what the operator typed
	signaling := fs.String("signaling", "", "HTTPS calls URL, for example https://calls.example.org/calls (plain HTTP only on loopback, without a token)")
	tokenFile := fs.String("bearer-token-file", "", "file containing the signaling bearer token")
	certFile := fs.String("signaling-cert", "", "PEM file containing the pinned HTTPS server certificate; default: the system's trusted roots")
	fs.StringVar(&c.result.Expect, "expect", expectEcho, "what the agent returns: echo, audio (it speaks first) or connected (media is not checked)")
	coldStart := fs.Bool("cold-start", false, "repeat the create while the deployment starts, for up to 60 s, and report how long the caller waited")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stderr)
			fs.Usage()
		}
		c.result.Expect = ""
		c.finish(checkError, "", "flags", 0)
		return err
	}
	switch c.result.Expect {
	case expectEcho, expectAudio, expectConnected:
	default:
		c.result.Expect = "" // never print what the operator typed
		c.finish(checkError, "", "flags", 0)
		return nil
	}
	if fs.NArg() != 0 {
		c.finish(checkError, "", "flags", 0)
		return nil
	}
	origin, err := url.Parse(*signaling)
	if err != nil || origin.Scheme != "https" && (origin.Scheme != "http" || !loopbackHost(origin.Hostname()) || *tokenFile != "" || *certFile != "") {
		c.finish(checkError, "", "signaling_url", 0)
		return nil
	}
	if _, err := callerHTTPClient(*signaling, "", ""); err != nil {
		c.finish(checkError, "", "signaling_url", 0)
		return nil
	}
	if _, err := callerHTTPClient(*signaling, *certFile, ""); err != nil {
		c.finish(checkError, "", "certificate_file", 0)
		return nil
	}
	client, err := callerHTTPClient(*signaling, *certFile, *tokenFile)
	if err != nil {
		c.finish(checkError, "", "token_file", 0)
		return nil
	}
	caller := &callerTransport{base: http.DefaultTransport.(*http.Transport).Clone(), origin: origin}
	if client != nil {
		caller = client.Transport.(*callerTransport)
	}
	// A proxy would hide the path that callers use.
	caller.base.Proxy = nil
	// HTTP/2 can send a refused create again by itself, also after the check
	// gave up on it, and nothing would end that call.
	caller.base.Protocols = new(http.Protocols)
	caller.base.Protocols.SetHTTP1(true)
	caller.base.DialContext = c.dialSignaling
	caller.base.TLSHandshakeTimeout = c.env.limits.certificate
	if caller.base.TLSClientConfig == nil {
		caller.base.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	// A clone of the default transport still offers h2 in the handshake. A server
	// that picks it, such as an AWS load balancer, cannot read HTTP/1.1.
	caller.base.TLSClientConfig.NextProtos = []string{"http/1.1"}
	if c.env.roots != nil {
		caller.base.TLSClientConfig.RootCAs = c.env.roots
	}
	c.origin = origin
	c.exchange = &checkExchange{base: caller, limit: c.env.limits.create, ms: map[string]int64{}, deletion: checkRefusal{reason: "no_reply"}}
	if *coldStart {
		c.exchange.repeat = c.env.idLifetime
	}
	c.client = &http.Client{Transport: c.exchange, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return nil
}

func loopbackHost(host string) bool {
	ip, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && ip.IsLoopback()
}

// dialSignaling connects to the addresses that the dns step found, each with
// an equal share of the time that is left.
func (c *checker) dialSignaling(ctx context.Context, _, address string) (conn net.Conn, err error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(c.env.limits.connect)
	for i, addr := range c.addrs {
		dialer := net.Dialer{Timeout: time.Until(deadline) / time.Duration(len(c.addrs)-i)}
		if conn, err = dialer.DialContext(ctx, "tcp4", net.JoinHostPort(addr.String(), port)); err == nil {
			return conn, nil
		}
	}
	return nil, err
}

func (c *checker) run(ctx context.Context) {
	defer c.client.CloseIdleConnections()
	// Bounds local work too, which has no step of its own. ctx itself ends
	// only on a stop signal.
	work, done := context.WithTimeout(ctx, c.env.limits.work()+c.exchange.repeat)
	defer done()
	c.exchange.enter(stepDNS)
	lookup, cancel := context.WithTimeout(work, c.env.limits.dns)
	addrs, err := c.env.resolve(lookup, c.origin.Hostname())
	cancel()
	if err != nil || len(addrs) == 0 {
		c.exchange.enter("")
		maps.Copy(c.result.MS, c.exchange.times())
		if ctx.Err() != nil {
			c.finish(checkError, stepDNS, "interrupted", 0)
			return
		}
		c.finish(checkFail, stepDNS, failureReason(err, "failed"), 0)
		return
	}
	for _, addr := range addrs {
		c.addrs = append(c.addrs, addr.Unmap())
	}
	local, err := localAddress(c.addrs)
	if err != nil {
		c.finish(checkError, "", "local_network", 0)
		return
	}
	noStatus := func(context.Context) (controlplane.Status, error) { return controlplane.Status{}, nil }
	harness, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: c.origin.String(),
		RelayAddr:    netip.AddrPortFrom(netip.IPv4Unspecified(), 0), // the answer names the relay
		HTTPClient:   c.client,
		CallerSocket: func() (net.PacketConn, error) {
			conn, err := net.ListenPacket("udp4", net.JoinHostPort(local.String(), "0"))
			if err != nil {
				return nil, err
			}
			if c.env.socket != nil {
				conn = c.env.socket(conn)
			}
			end, _ := work.Deadline()
			return conn, conn.SetWriteDeadline(end) // a blocked write must not outlast the work
		},
		// Pion's messages contain addresses.
		CallerLoggerFactory: &logging.DefaultLoggerFactory{Writer: io.Discard, DefaultLogLevel: logging.LogLevelDisabled},
		// The check makes no other request than the create and the hang-up.
		Status: noStatus, FinalStatus: noStatus,
	}})
	if err != nil {
		c.finish(checkError, "", "local_network", 0)
		return
	}
	defer func() { _ = harness.Close() }()
	c.call(ctx, work, harness)
	times := c.exchange.times()
	maps.Copy(times, c.result.MS)
	c.result.MS = times
	c.finish(checkPass, "", "", 0)
}

// localAddress is the address this host uses to reach the first of addrs that
// it has a route to. Connecting a UDP socket sends nothing.
func localAddress(addrs []netip.Addr) (local netip.Addr, err error) {
	for _, addr := range addrs {
		var conn *net.UDPConn
		if conn, err = net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, 443))); err == nil {
			defer func() { _ = conn.Close() }()
			return conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), nil
		}
	}
	return netip.Addr{}, err
}

// call works until work ends. ctx tells a stop signal from that deadline.
func (c *checker) call(ctx, work context.Context, harness *callharness.Harness) {
	dial, cancel := context.WithCancel(work)
	defer cancel()
	c.exchange.created = func() { time.AfterFunc(c.env.limits.path, cancel) }
	started := time.Now()
	c.exchange.enter(stepConnect)
	opts := callharness.CallOptions{Worker: -1}
	if c.exchange.repeat > 0 {
		opts.AudioTrace = c.audioReceived
	}
	call, err := harness.Dial(dial, opts)
	c.result.CreateAttempts = c.exchange.attempts
	if err != nil {
		c.dialFailed(ctx, err)
		c.hangupAfterFailedDial(ctx)
		return
	}
	if c.result.Expect == expectConnected {
		c.waitEnd = time.Now()
	}
	c.pathTimes(call.DialReport())

	mediaStart := time.Now()
	if c.result.Expect != expectConnected {
		c.exchange.enter(stepMedia)
		media, stop := context.WithTimeout(work, c.env.limits.media)
		// The last second is for a late start, so a slow host still sends
		// for the same time. The judgment uses what was sent and returned.
		err := call.SendMedia(media, c.env.limits.media-time.Second)
		stop()
		switch {
		case ctx.Err() != nil:
			c.finish(checkError, stepMedia, "interrupted", 0)
		case err != nil:
			c.finish(checkError, stepMedia, "local_network", 0)
		}
	}
	c.exchange.enter(stepHangup)
	hangup, stop := context.WithTimeout(context.WithoutCancel(ctx), c.env.limits.hangup)
	defer stop()
	report, _ := call.Hangup(hangup) // the exchange keeps the outcome of the DELETE
	c.exchange.enter("")
	if c.result.Expect != expectConnected && c.result.Result == "" {
		c.judgeMedia(report, mediaStart.Sub(started))
	}
	if c.exchange.repeat > 0 && (c.result.Expect == expectConnected || c.result.Media == "ok") {
		c.result.CallerWaitMS = c.waitEnd.Sub(c.exchange.first).Milliseconds()
	}
	c.judgeHangup()
}

// audioReceived ends the caller's wait at the first packet that counts for
// -expect: with echo one that the check sent, with audio any audio.
func (c *checker) audioReceived(r callharness.AudioReceipt) {
	if c.result.Expect == expectEcho && r.Boundary == callharness.AudioMatched ||
		c.result.Expect == expectAudio && r.Boundary == callharness.AudioTrackRead {
		c.firstMedia.Do(func() { c.waitEnd = time.Now() })
	}
}

// dialFailed names the step from what the caller observed.
func (c *checker) dialFailed(ctx context.Context, err error) {
	step := c.exchange.enter("")
	if ctx.Err() != nil {
		c.finish(checkError, step, "interrupted", 0)
		return
	}
	var dial *callharness.DialError
	errors.As(err, &dial)
	switch dial.Report.Failure {
	case callharness.DialFailurePathNeverOpened:
		c.finish(checkFail, stepUDPPath, "no_answer", 0)
	case callharness.DialFailureICEStalled:
		c.finish(checkFail, stepUDPPath, "stalled", 0)
	case callharness.DialFailureICEConnectedStalled:
		c.pathTimes(dial.Report)
		c.finish(checkFail, stepEncryption, "stalled", 0)
	case callharness.DialFailureSignaling:
		refusal := c.exchange.refused()
		switch {
		case refusal.reason == "at_capacity":
			c.finish(checkFull, stepCreate, "at_capacity", refusal.status)
		case step == stepUDPPath:
			c.finish(checkFail, stepCreate, "bad_answer", 0) // the reply arrived; its SDP was not usable
		case refusal.reason != "":
			c.finish(checkFail, step, refusal.reason, refusal.status)
		case step == stepCreate:
			c.finish(checkFail, step, failureReason(err, "no_reply"), 0)
		default:
			c.finish(checkFail, step, failureReason(err, "failed"), 0)
		}
	default: // the caller's own socket or offer
		c.finish(checkError, "", "local_network", 0)
	}
}

// hangupAfterFailedDial ends a call that the server may have created. When
// the reply is late it waits for it, inside the hang-up limit, because only
// the reply names the call.
func (c *checker) hangupAfterFailedDial(ctx context.Context) {
	hangup, stop := context.WithTimeout(context.WithoutCancel(ctx), c.env.limits.hangup)
	defer stop()
	c.exchange.enter(stepHangup)
	defer c.exchange.enter("")
	location, possible := c.exchange.location(hangup)
	if location == "" {
		if possible {
			c.result.Hangup = "unknown_call"
		}
		return
	}
	req, err := http.NewRequestWithContext(hangup, http.MethodDelete, location, nil)
	if err == nil {
		var resp *http.Response
		if resp, err = c.client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
	c.judgeHangup()
}

func (c *checker) judgeHangup() {
	if failed := c.exchange.hangupOutcome(); failed.reason != "" {
		c.result.Hangup = "failed"
		c.finish(checkFail, stepHangup, failed.reason, failed.status)
		return
	}
	c.result.Hangup = "done"
}

func (c *checker) judgeMedia(report *callharness.Report, mediaStart time.Duration) {
	c.result.SentPackets = report.SentAudio.Frames
	received, first := 0, time.Duration(0)
	for _, track := range report.Tracks {
		if track.Kind == "audio" && track.Packets > 0 {
			received += track.Packets
			first = track.FirstArrival
		}
	}
	if received > 0 {
		c.result.MS["first_audio"] = max(first-mediaStart, 0).Milliseconds()
	}
	// Different frames that came back: a repeated frame is no echo.
	returned := report.Recording.Delivery.Audio.Returned
	c.result.Media = "failed"
	c.result.ReturnedPackets = received
	if c.result.Expect == expectEcho {
		c.result.ReturnedPackets = returned
	}
	switch {
	case received == 0:
		c.finish(checkFail, stepMedia, "no_media", 0)
	case c.result.Expect == expectEcho && returned < received-returned:
		c.finish(checkFail, stepMedia, "not_echo", 0)
	case c.result.Expect == expectEcho && 2*returned < c.result.SentPackets,
		c.result.Expect == expectAudio && received < checkMinAudio:
		c.finish(checkFail, stepMedia, "too_little", 0)
	default:
		c.result.Media = "ok"
	}
}

// pathTimes splits the time after the create at the moment ICE connected.
func (c *checker) pathTimes(report callharness.DialReport) {
	created, times := time.Duration(0), c.exchange.times()
	for _, step := range []string{stepConnect, stepCertificate, stepCreate} {
		created += time.Duration(times[step]) * time.Millisecond
	}
	for _, change := range report.ICEStates {
		if change.State == "connected" {
			c.result.MS[stepUDPPath] = max(change.At-created, 0).Milliseconds()
			c.result.MS[stepEncryption] = max(report.Elapsed-change.At, 0).Milliseconds()
			return
		}
	}
}

// failureReason turns an error into a fixed word.
func failureReason(err error, fallback string) string {
	var name *net.DNSError
	var invalid x509.CertificateInvalidError
	var host x509.HostnameError
	var authority x509.UnknownAuthorityError
	var timeout net.Error
	switch {
	case errors.As(err, &name) && name.IsNotFound:
		return "not_found"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "expired" // also a certificate that is not valid yet
	case errors.As(err, &host):
		return "name_mismatch"
	case errors.As(err, &authority):
		return "untrusted"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	default:
		return fallback
	}
}

type checkRefusal struct {
	status int
	reason string
	code   string // signaling's own word; never printed
}

// checkExchange carries the create and the hang-up. It names the step that a
// failed create reached, and keeps waiting for a create's reply after the
// caller gave up, so that a call that started late can still be ended.
type checkExchange struct {
	base    *callerTransport
	limit   time.Duration // of the create, from the open connection to the reply
	created func()        // runs once, when a usable reply names the call
	repeat  time.Duration // how long to repeat the create; zero sends it once

	attempts int       // counted only with repeat
	first    time.Time // when the first create had an open connection

	mu       sync.Mutex
	step     string
	entered  time.Time
	ms       map[string]int64
	cancel   context.CancelFunc // of the create; nil before it starts
	known    chan struct{}      // closed when the three fields below are final
	sent     bool               // the server may have the create request
	noCall   bool               // a reply proved that it made no call
	resource string             // the call's URL, once a reply named it
	refusal  checkRefusal       // of a create whose reply came in time
	deletion checkRefusal       // why the call is not known to have ended; empty after a confirmed DELETE
}

// enter starts a step, closes the time of the step before it and returns
// that step. An empty name only closes.
func (x *checkExchange) enter(step string) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	now, previous := time.Now(), x.step
	if previous != "" {
		x.ms[previous] += now.Sub(x.entered).Milliseconds()
	}
	x.step, x.entered = step, now
	return previous
}

func (x *checkExchange) times() map[string]int64 {
	x.mu.Lock()
	defer x.mu.Unlock()
	return maps.Clone(x.ms)
}

func (x *checkExchange) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		if x.repeat > 0 {
			return x.createRepeatedly(req)
		}
		return x.create(req)
	}
	resp, err := x.base.RoundTrip(req)
	failed := checkRefusal{}
	if err != nil {
		failed.reason = failureReason(err, "no_reply")
	} else if resp.StatusCode != http.StatusOK { // a 202 confirms nothing
		failed = checkRefusal{status: resp.StatusCode, reason: "http_error"}
	}
	x.mu.Lock()
	x.deletion = failed
	x.mu.Unlock()
	return resp, err
}

// createRepeatedly sends the identical create again while signaling answers
// that the deployment starts, or when the reply to a repeat is lost. The
// request ID binds all of them to at most one call. A first create that gets
// no reply has no ID, and a second one could make a second call.
func (x *checkExchange) createRepeatedly(req *http.Request) (*http.Response, error) {
	id := ""
	for {
		x.attempts++
		resp, err := x.create(req)
		refusal := x.refused()
		if id == "" && err == nil {
			id = resp.Header.Get(checkRequestID)
		}
		lost := err != nil && refusal.reason == ""
		expired := refusal.code == "create_expired"
		// While a host boots, the first answer can be either of the two codes.
		if id == "" || !lost && !expired && refusal.code != "pending" && refusal.code != "startup_unavailable" {
			return resp, err
		}
		// Signaling issued the ID after it got the first create, so the ID
		// lives a little longer than this.
		if expired || time.Since(x.first)+checkPause >= x.repeat {
			if !lost {
				x.mu.Lock()
				x.refusal.reason = "timeout"
				x.mu.Unlock()
			}
			return resp, err
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(checkPause):
		}
		// End an attempt that timed out, so that its reply cannot mix with the next.
		x.mu.Lock()
		cancel, known := x.cancel, x.known
		x.mu.Unlock()
		cancel()
		<-known
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		req = req.Clone(req.Context())
		req.Body = body
		req.Header.Set(checkRequestID, id)
		x.enter(stepConnect) // an open connection goes on to create at once
	}
}

func (x *checkExchange) create(req *http.Request) (*http.Response, error) {
	// The loop below takes each step before the request goes on, and none
	// after it returned: later events cannot change the outcome.
	steps, over := make(chan string), make(chan struct{})
	defer close(over)
	reached := func(step string) {
		select {
		case steps <- step:
		case <-over:
		}
	}
	trace := &httptrace.ClientTrace{
		TLSHandshakeStart: func() { reached(stepCertificate) },
		GotConn: func(httptrace.GotConnInfo) {
			x.mu.Lock()
			x.sent, x.noCall = true, false
			x.mu.Unlock()
			reached(stepCreate)
		},
	}
	detached, cancel := context.WithCancel(httptrace.WithClientTrace(context.WithoutCancel(req.Context()), trace))
	known := make(chan struct{})
	x.mu.Lock()
	x.cancel, x.known, x.refusal = cancel, known, checkRefusal{}
	x.mu.Unlock()
	type outcome struct {
		resp    *http.Response
		refusal checkRefusal
		err     error
	}
	replied := make(chan outcome, 1)
	go func() {
		defer cancel() // reply read the whole body
		once := sync.OnceFunc(func() { close(known) })
		defer once()
		resp, refusal, err := x.reply(req.WithContext(detached), once)
		replied <- outcome{resp, refusal, err}
	}()
	var limit <-chan time.Time
	for {
		select {
		case step := <-steps:
			x.enter(step)
			if step == stepCreate {
				if x.first.IsZero() {
					x.first = time.Now()
				}
				limit = time.After(x.limit)
			}
		case o := <-replied:
			x.mu.Lock()
			x.refusal = o.refusal
			x.mu.Unlock()
			if o.err == nil && o.resp.StatusCode == http.StatusCreated {
				x.enter(stepUDPPath)
				x.created()
			}
			return o.resp, o.err
		case <-limit:
			return nil, context.DeadlineExceeded
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
}

// reply reads the whole answer, so that the create step ends with it. It
// calls known as soon as the headers name the call.
func (x *checkExchange) reply(req *http.Request, known func()) (*http.Response, checkRefusal, error) {
	resp, err := x.base.RoundTrip(req)
	if err != nil {
		return nil, checkRefusal{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusCreated {
		location, err := req.URL.Parse(resp.Header.Get("Location"))
		if resp.Header.Get("Location") == "" || err != nil {
			return nil, checkRefusal{reason: "bad_answer"}, errors.New("create reply names no call")
		}
		x.mu.Lock()
		x.resource = location.String()
		x.mu.Unlock()
		known()
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCheckReply))
	if err != nil {
		return nil, checkRefusal{}, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if resp.StatusCode == http.StatusCreated {
		return resp, checkRefusal{}, nil
	}
	var failure struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &failure)
	refusal := checkRefusal{status: resp.StatusCode, reason: "http_error", code: failure.Code}
	// A refused repeat proves nothing about the attempts before it.
	noCall := resp.StatusCode < 500 && req.Header.Get(checkRequestID) == ""
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		refusal.reason = "unauthorized"
	case resp.StatusCode == http.StatusServiceUnavailable && (failure.Code == "at_capacity" || failure.Code == "startup_unavailable"):
		refusal.reason, noCall = failure.Code, true
	}
	x.mu.Lock()
	x.noCall = noCall
	x.mu.Unlock()
	return resp, refusal, nil
}

func (x *checkExchange) refused() checkRefusal {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.refusal
}

// location waits until it is known whether the create made a call. It returns
// the call's URL, or whether a call without a known URL is possible.
func (x *checkExchange) location(ctx context.Context) (resource string, possible bool) {
	x.mu.Lock()
	cancel, known := x.cancel, x.known
	if cancel == nil {
		x.mu.Unlock()
		return "", false
	}
	if !x.sent {
		cancel()
	}
	x.mu.Unlock()
	select {
	case <-known:
	case <-ctx.Done():
	}
	cancel()
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.resource, x.sent && !x.noCall
}

func (x *checkExchange) hangupOutcome() checkRefusal {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.deletion
}
