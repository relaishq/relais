package opusws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gobwas/ws"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/opusws/opuswsfake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
)

const canaryKey = "sk-canary-key-93be1f"

var scope = realtime.Scope{Call: "call-1", Epoch: 2, Generation: 4}

type harness struct {
	fake    *opuswsfake.Server
	adapter *Adapter
	logs    *lockedBuffer
	sink    *realtimetest.Sink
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

func newHarness(t *testing.T, opts opuswsfake.Options, cfg Config) *harness {
	t.Helper()
	opts.Key = canaryKey
	fake := opuswsfake.New(opts)
	t.Cleanup(fake.Close)
	endpoint, err := realtime.LoopbackTestEndpoint(strings.Replace(fake.URL, "http://", "ws://", 1))
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	cfg.Endpoint, cfg.Key = endpoint, realtime.NewKey(canaryKey)
	cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if cfg.OpenTimeout == 0 {
		cfg.OpenTimeout = 3 * time.Second
	}
	if cfg.CloseTimeout == 0 {
		cfg.CloseTimeout = 2 * time.Second
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{fake: fake, adapter: a, logs: logs, sink: realtimetest.NewSink()}
}

func (h *harness) open(t *testing.T) (realtime.Session, *realtime.Failure) {
	t.Helper()
	s, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Instructions: "be brief"}, h.sink)
	if err != nil {
		var f *realtime.Failure
		if !errors.As(err, &f) {
			t.Fatalf("Open error is not a *realtime.Failure: %T", err)
		}
		return nil, f
	}
	t.Cleanup(s.Close)
	return s, nil
}

func TestCapabilitiesPassStartupCheck(t *testing.T) {
	a, err := New(Config{Endpoint: mustEndpoint(t), Key: realtime.NewKey("k")})
	if err != nil {
		t.Fatal(err)
	}
	if err := realtime.ValidateCapabilities(a.Capabilities()); err != nil {
		t.Fatal(err)
	}
}

func mustEndpoint(t *testing.T) realtime.Endpoint {
	e, err := realtime.ParseEndpoint("wss://model.example")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// Adapter half of gate 1 for the raw framing: the fake hears fixture C, one
// RTP payload per binary frame, and the adapter delivers fixture M in order.
func TestRoundTrip(t *testing.T) {
	m := realtimetest.FixtureM(150, realtimetest.TOC20ms) // a 3 s burst
	ready := make(chan struct{})
	h := newHarness(t, opuswsfake.Options{Output: m, Transcripts: []string{"hel", "hello"}, BargeIn: true, BargeInDelay: 20 * time.Millisecond, BargeInAfter: ready}, Config{})
	opening := time.Now()
	s, f := h.open(t)
	if f != nil {
		t.Fatal(f)
	}
	close(ready)
	c := realtimetest.FixtureC(40)
	for _, p := range c {
		s.WriteAudio(realtime.Packet{Payload: p, Seq: 9, Timing: true})
	}
	if !realtimetest.WaitFor(5*time.Second, func() bool { return len(h.fake.Received()) >= len(c) && len(h.sink.AudioPackets()) >= len(m) }) {
		t.Fatalf("fake heard %d, sink got %d", len(h.fake.Received()), len(h.sink.AudioPackets()))
	}
	if d := realtimetest.CompareHashes(h.fake.Received(), realtimetest.Hashes(c)); d != "" {
		t.Fatal("fake: " + d)
	}
	var got [][]byte
	for _, a := range h.sink.AudioPackets() {
		if a.Scope != scope || a.Packet.Timing {
			t.Fatalf("packet scope %+v timing %v", a.Scope, a.Packet.Timing)
		}
		got = append(got, a.Packet.Payload)
	}
	if d := realtimetest.CompareHashes(realtimetest.Hashes(got), realtimetest.Hashes(m)); d != "" {
		t.Fatal("caller: " + d)
	}
	// Gate 8 on the fake's 3 s burst: raw packets take their timing from the
	// Opus TOC, play at real speed and fit the raw-framing default bound.
	cfg := realtime.DefaultPlayoutConfig(realtime.FramingRaw)
	at := time.Unix(1_700_000_000, 0)
	var pushes []realtimetest.Push
	for _, a := range h.sink.AudioPackets() {
		pushes = append(pushes, realtimetest.Push{At: at, Generation: scope.Generation, Packet: a.Packet})
	}
	sent := realtimetest.Drive(realtime.NewPlayout(cfg, scope.Generation, 0), pushes, nil)
	if problems := realtimetest.PacingProblems(sent, 100*time.Millisecond, true); len(problems) > 0 {
		t.Fatal(problems[:min(5, len(problems))])
	}
	if span := sent[len(sent)-1].At.Sub(at); span != 2980*time.Millisecond {
		t.Fatalf("3 s burst played over %v", span)
	}
	if !realtimetest.WaitFor(2*time.Second, func() bool { return countKind(h.sink, realtime.EventResponseDone) == 1 }) {
		t.Fatal("no response.done")
	}
	sinceOpening := time.Since(opening).Milliseconds()
	var transcripts []string
	var last int64
	for _, e := range h.sink.Events() {
		if e.Event.Kind == realtime.EventTranscript {
			tr := e.Event.Transcript
			if !tr.Cumulative || tr.Speaker != realtime.SpeakerUser {
				t.Fatalf("transcript %+v", tr)
			}
			// The vendor sends no times: the adapter stamps arrival in
			// session milliseconds, after the 20 ms barge-in delay that
			// starts once the session is open.
			if tr.StartMS != tr.EndMS || tr.StartMS < 20 || tr.StartMS > sinceOpening || tr.StartMS < last {
				t.Fatalf("transcript stamp %d-%d after %d", tr.StartMS, tr.EndMS, last)
			}
			last = tr.StartMS
			transcripts = append(transcripts, tr.Text)
		}
	}
	if n := countKind(h.sink, realtime.EventSpeechStarted); n != 1 {
		t.Fatalf("%d speech-started events, want 1", n)
	}
	if strings.Join(transcripts, "|") != "hel|hello" {
		t.Fatalf("transcripts %v", transcripts)
	}
	if h.fake.MediaBeforeUpdated() != 0 {
		t.Fatal("media before session.updated")
	}
}

func countKind(s *realtimetest.Sink, k realtime.EventKind) int {
	n := 0
	for _, e := range s.Events() {
		if e.Event.Kind == k {
			n++
		}
	}
	return n
}

// Readiness and failures: session.updated is the declared ready rule.
func TestReadinessAndFailures(t *testing.T) {
	t.Run("no session.updated", func(t *testing.T) {
		h := newHarness(t, opuswsfake.Options{Fault: opuswsfake.FaultNoUpdated}, Config{OpenTimeout: 500 * time.Millisecond})
		assertOpenFailure(t, h, realtime.ReasonNetwork, "ready_timeout")
	})
	for status, want := range map[int]string{401: realtime.ReasonAuth, 429: realtime.ReasonRateLimited, 500: realtime.ReasonProviderError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := newHarness(t, opuswsfake.Options{Fault: opuswsfake.FaultStatus, Status: status}, Config{})
			assertOpenFailure(t, h, want, fmt.Sprintf("http_%d", status))
		})
	}
	for code, want := range map[ws.StatusCode][2]string{
		ws.StatusInternalServerError: {realtime.ReasonProviderError, "server_error"},
		ws.StatusPolicyViolation:     {realtime.ReasonRejected, "policy_violation"},
		1013:                         {realtime.ReasonRateLimited, "try_again_later"},
		4321:                         {realtime.ReasonRemoteHangup, realtime.CodeUnknown},
	} {
		t.Run(fmt.Sprintf("close code %d", code), func(t *testing.T) {
			h := newHarness(t, opuswsfake.Options{Fault: opuswsfake.FaultCloseAfterOutput, CloseCode: code, Output: realtimetest.FixtureM(3, realtimetest.TOC20ms)}, Config{})
			s, f := h.open(t)
			if f != nil {
				t.Fatal(f)
			}
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("close not detected")
			}
			if r := s.Result(); r.Failure == nil || r.Failure.Reason != want[0] || r.Failure.Code != want[1] || r.Usage.Confirmed {
				t.Fatalf("result %+v", r)
			}
		})
	}
}

func assertOpenFailure(t *testing.T, h *harness, reason, code string) {
	t.Helper()
	s, f := h.open(t)
	if s != nil || f == nil {
		t.Fatal("open succeeded")
	}
	if f.Reason != reason || f.Code != code {
		t.Fatalf("failure %s/%s, want %s/%s", f.Reason, f.Code, reason, code)
	}
	if len(h.sink.AudioPackets()) > 0 || len(h.fake.Received()) > 0 || h.fake.MediaBeforeUpdated() > 0 {
		t.Fatal("media flowed after a failed open")
	}
}

func TestClose(t *testing.T) {
	h := newHarness(t, opuswsfake.Options{}, Config{})
	s, f := h.open(t)
	if f != nil {
		t.Fatal(f)
	}
	s.Close()
	if r := s.Result(); r.Failure != nil || r.Usage.Confirmed {
		t.Fatalf("result %+v", r)
	}
	if !realtimetest.WaitFor(2*time.Second, func() bool { return h.fake.CloseFrames() == 1 }) {
		t.Fatal("no close frame reached the vendor")
	}
	if err := s.Send(realtime.Command{Kind: realtime.CommandClose}); !errors.Is(err, realtime.ErrClosed) {
		t.Fatalf("Send after close: %v", err)
	}
	if err := s.Send(realtime.Command{Kind: realtime.CommandTextAppend}); !errors.Is(err, realtime.ErrUnsupported) {
		t.Fatalf("undeclared command: %v", err)
	}
}

// Gate 9, adapter half, for the WebSocket adapter.
func TestErrorsAndKey(t *testing.T) {
	const canary = "zq_canary_code_4410"
	h := newHarness(t, opuswsfake.Options{Fault: opuswsfake.FaultErrorAfterUpdated, ErrorType: canary, ErrorCode: canary}, Config{})
	s, f := h.open(t)
	if f != nil {
		t.Fatal(f)
	}
	if !realtimetest.WaitFor(2*time.Second, func() bool { return countKind(h.sink, realtime.EventWarning) == 1 }) {
		t.Fatal("no warning")
	}
	s.Close()
	var all []string
	for _, e := range h.sink.Events() {
		b, _ := json.Marshal(e.Event)
		all = append(all, string(b), fmt.Sprintf("%+v", e.Event))
		if e.Event.Kind == realtime.EventWarning && e.Event.Warning != realtime.CodeUnknown {
			t.Fatalf("warning code %q", e.Event.Warning)
		}
	}
	cfg, _ := json.Marshal(h.adapter.cfg)
	all = append(all, h.logs.String(), string(cfg), fmt.Sprintf("%v %+v %#v", h.adapter.cfg, h.adapter.cfg, h.adapter.cfg.Key))
	joined := strings.Join(all, "\n")
	for _, secret := range []string{canary, canaryKey} {
		if strings.Contains(joined, secret) {
			t.Fatalf("%q leaked:\n%s", secret, joined)
		}
	}
}

func TestHostileRedirectGetsNoKey(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer other.Close()
	h := newHarness(t, opuswsfake.Options{Fault: opuswsfake.FaultRedirect, RedirectTo: other.URL + opuswsfake.Path}, Config{})
	assertOpenFailure(t, h, realtime.ReasonRejected, "redirect_refused")
	if hits.Load() != 0 || h.fake.Requests() != 1 {
		t.Fatalf("redirect target hits %d, fake requests %d", hits.Load(), h.fake.Requests())
	}
}

// Formatting or logging the adapter itself never shows the key.
func TestAdapterFormattingHidesKey(t *testing.T) {
	h := newHarness(t, opuswsfake.Options{}, Config{})
	var logs bytes.Buffer
	for _, handler := range []slog.Handler{slog.NewTextHandler(&logs, nil), slog.NewJSONHandler(&logs, nil)} {
		slog.New(handler).Info("adapter", "adapter", h.adapter, "config", h.adapter.cfg, "value", *h.adapter)
	}
	all := fmt.Sprintf("%v %+v %#v %v %+v %#v", h.adapter, h.adapter, h.adapter, *h.adapter, *h.adapter, *h.adapter) + logs.String()
	if strings.Contains(all, canaryKey) {
		t.Fatalf("key leaked:\n%s", all)
	}
}

// Close is bounded even when the vendor stops reading and the
// audio writer is blocked on a full socket.
func TestCloseIsBoundedWhenVendorStopsReading(t *testing.T) {
	h := newHarness(t, opuswsfake.Options{Fault: opuswsfake.FaultStopReading}, Config{CloseTimeout: 300 * time.Millisecond})
	s, f := h.open(t)
	if f != nil {
		t.Fatal(f)
	}
	payload := bytes.Repeat([]byte{realtimetest.TOC20ms}, 16<<10)
	for range 2000 {
		s.WriteAudio(realtime.Packet{Payload: payload})
		time.Sleep(50 * time.Microsecond)
	}
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return within 5 s")
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Done not closed after Close")
	}
}

// Pong replies share the one writer with audio, so frames never
// interleave on the wire.
func TestControlRepliesDoNotCorruptAudio(t *testing.T) {
	h := newHarness(t, opuswsfake.Options{Pings: 2000, PingInterval: 100 * time.Microsecond}, Config{})
	s, f := h.open(t)
	if f != nil {
		t.Fatal(f)
	}
	c := make([][]byte, 2000)
	for i := range c {
		c[i] = append(bytes.Repeat([]byte{realtimetest.TOC20ms}, 1200), byte(i>>8), byte(i))
	}
	for _, p := range c {
		s.WriteAudio(realtime.Packet{Payload: p})
		time.Sleep(100 * time.Microsecond)
	}
	realtimetest.WaitFor(3*time.Second, func() bool { return len(h.fake.Received()) == len(c) || h.fake.ProtocolErrors() > 0 })
	if n := h.fake.ProtocolErrors(); n > 0 {
		t.Fatalf("%d corrupted frames reached the vendor", n)
	}
	got, want := h.fake.Received(), realtimetest.Hashes(c)
	for i, j := 0, 0; i < len(got); i++ {
		for j < len(want) && want[j] != got[i] {
			j++
		}
		if j == len(want) {
			t.Fatalf("received payload %d is not the next sent payload", i)
		}
	}
	if len(got) < len(c)*9/10 {
		t.Fatalf("only %d of %d payloads arrived", len(got), len(c))
	}
}

// Message size limits apply at startup and on the live session.
func TestOversizeMessagesFail(t *testing.T) {
	t.Run("startup", func(t *testing.T) {
		h := newHarness(t, opuswsfake.Options{OversizeStartup: 1 << 20, Fault: opuswsfake.FaultNoUpdated}, Config{OpenTimeout: 2 * time.Second})
		assertOpenFailure(t, h, realtime.ReasonProviderError, "message_too_large")
	})
	t.Run("live", func(t *testing.T) {
		h := newHarness(t, opuswsfake.Options{OversizeLive: 1 << 20, Output: realtimetest.FixtureM(3, realtimetest.TOC20ms)}, Config{})
		s, f := h.open(t)
		if f != nil {
			t.Fatal(f)
		}
		select {
		case <-s.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("oversize message did not end the session")
		}
		if r := s.Result(); r.Failure == nil || r.Failure.Code != "message_too_large" || r.Failure.Reason != realtime.ReasonProviderError {
			t.Fatalf("result %+v", r)
		}
		if n := len(h.sink.AudioPackets()); n != 0 {
			t.Fatalf("sink got %d packets", n)
		}
	})
}

// Cancelling the open context ends readiness promptly, even if the
// vendor answers afterwards.
func TestReadinessHonoursCancellation(t *testing.T) {
	h := newHarness(t, opuswsfake.Options{UpdatedDelay: 400 * time.Millisecond}, Config{OpenTimeout: 3 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	s, err := h.adapter.Open(ctx, realtime.OpenRequest{Scope: scope}, h.sink)
	if err == nil {
		s.Close()
		t.Fatal("open succeeded after cancellation")
	}
	var f *realtime.Failure
	if !errors.As(err, &f) || f.Reason != realtime.ReasonNetwork || f.Code != "ready_timeout" {
		t.Fatalf("failure %v", err)
	}
	if d := time.Since(start); d > 350*time.Millisecond {
		t.Fatalf("cancellation took %v", d)
	}
}

// A continuation fragment that declares math.MaxInt64 bytes is refused by
// size before anything is allocated, at startup and live.
func TestFragmentLengthOverflow(t *testing.T) {
	t.Run("startup", func(t *testing.T) {
		h := newHarness(t, opuswsfake.Options{OverflowStartup: true, Fault: opuswsfake.FaultNoUpdated}, Config{OpenTimeout: 2 * time.Second})
		assertOpenFailure(t, h, realtime.ReasonProviderError, "message_too_large")
	})
	t.Run("live", func(t *testing.T) {
		h := newHarness(t, opuswsfake.Options{OverflowLive: true}, Config{})
		s, f := h.open(t)
		if f != nil {
			t.Fatal(f)
		}
		select {
		case <-s.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("overflowing fragment did not end the session")
		}
		if r := s.Result(); r.Failure == nil || r.Failure.Code != "message_too_large" {
			t.Fatalf("result %+v", r)
		}
	})
}

// After a remote close, no caller audio follows the close frame on the wire,
// even with the audio queue full.
func TestNoAudioAfterCloseFrame(t *testing.T) {
	for run := range 5 {
		h := newHarness(t, opuswsfake.Options{Fault: opuswsfake.FaultCloseAfterOutput, CloseCode: ws.StatusNormalClosure, CloseDelay: 50 * time.Millisecond}, Config{})
		s, f := h.open(t)
		if f != nil {
			t.Fatal(f)
		}
		payload := append(bytes.Repeat([]byte{realtimetest.TOC20ms}, 200), 0)
		for {
			select {
			case <-s.Done():
			default:
				s.WriteAudio(realtime.Packet{Payload: payload})
				time.Sleep(20 * time.Microsecond)
				continue
			}
			break
		}
		if !realtimetest.WaitFor(3*time.Second, func() bool { return h.fake.Ended() == 1 }) {
			t.Fatal("the fake connection did not end")
		}
		if h.fake.CloseFrames() != 1 || len(h.fake.Received()) == 0 {
			t.Fatalf("run %d: control did not reach its precondition: close frames %d, audio %d", run, h.fake.CloseFrames(), len(h.fake.Received()))
		}
		if n := h.fake.AudioAfterClose(); n != 0 {
			t.Fatalf("run %d: %d audio frames followed the close frame", run, n)
		}
	}
}

// The host's last permit check runs immediately before the upgrade
// request; a refusal there sends nothing.
func TestAuthorizeRefusalSendsNoRequest(t *testing.T) {
	h := newHarness(t, opuswsfake.Options{}, Config{})
	calls := 0
	_, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Authorize: func() error {
		calls++
		return errors.New("permit expired")
	}}, h.sink)
	var f *realtime.Failure
	if !errors.As(err, &f) {
		t.Fatalf("Open = %v, want a failure", err)
	}
	if calls != 1 || h.fake.Requests() != 0 {
		t.Fatalf("authorize calls %d, vendor requests %d; want 1 and 0", calls, h.fake.Requests())
	}
}

// The host's last permit check runs after the connection, immediately
// before the upgrade request that opens the vendor session: a transport hold
// before it (here, the dial) comes before Authorize, so a fence placed
// during the hold refuses the session and the vendor sees no request.
func TestAuthorizeAfterConnection(t *testing.T) {
	h := newHarness(t, opuswsfake.Options{}, Config{})
	dialing, release := make(chan struct{}, 1), make(chan struct{})
	var dialed, fenced, onConnection atomic.Bool
	var d net.Dialer
	h.adapter.netDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		select {
		case dialing <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		c, err := d.DialContext(ctx, network, addr)
		dialed.Store(err == nil)
		return c, err
	}
	var calls atomic.Int32
	done := make(chan error, 1)
	go func() {
		_, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Authorize: func() error {
			calls.Add(1)
			onConnection.Store(dialed.Load())
			if fenced.Load() {
				return errors.New("fenced")
			}
			return nil
		}}, h.sink)
		done <- err
	}()
	select {
	case <-dialing:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("no connection attempt")
	}
	fenced.Store(true) // the export fence, placed while the transport waits
	close(release)
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Open did not return")
	}
	var f *realtime.Failure
	if !errors.As(err, &f) || f.Code != "not_authorized" {
		t.Fatalf("Open = %v, want not_authorized", err)
	}
	if calls.Load() != 1 || !onConnection.Load() {
		t.Fatalf("authorize calls %d, on the connection %v; want 1 and true", calls.Load(), onConnection.Load())
	}
	time.Sleep(100 * time.Millisecond)
	if h.fake.Requests() != 0 {
		t.Fatalf("vendor requests %d; want 0", h.fake.Requests())
	}
}

// The vendor read the upgrade request and the connection reset before its
// reply: the request may have opened a session, so the open is an
// ambiguous create. A dial that fails sends nothing and stays a network
// failure, without the permit check.
func TestLostUpgradeReplyIsAmbiguous(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		r := bufio.NewReader(c)
		for {
			line, err := r.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		_ = c.(*net.TCPConn).SetLinger(0)
		_ = c.Close() // a reset: the reply never leaves
	}()
	for name, tc := range map[string]struct {
		dial   func(ctx context.Context, network, addr string) (net.Conn, error)
		reason string
		code   string
		calls  int32
	}{
		"reply lost": {dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, ln.Addr().String())
		}, reason: realtime.ReasonBillingUncertain, code: "reply_lost", calls: 1},
		"dial failed": {dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		}, reason: realtime.ReasonNetwork, code: "connect"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, opuswsfake.Options{}, Config{})
			h.adapter.netDial = tc.dial
			var calls atomic.Int32
			_, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Authorize: func() error {
				calls.Add(1)
				return nil
			}}, h.sink)
			var f *realtime.Failure
			if !errors.As(err, &f) || f.Reason != tc.reason || f.Code != tc.code {
				t.Fatalf("Open = %v, want %s/%s", err, tc.reason, tc.code)
			}
			if calls.Load() != tc.calls {
				t.Fatalf("authorize calls %d; want %d", calls.Load(), tc.calls)
			}
		})
	}
}

// On wss the check runs after the TLS handshake, before the first byte of
// the upgrade request.
func TestAuthorizeAfterTLSHandshake(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	raw, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	tc := tls.Client(raw, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // loopback test server
	t.Cleanup(func() { _ = tc.Close() })
	var handshaken bool
	c := &authorizedConn{Conn: tc, ctx: context.Background(), authorize: func() error {
		handshaken = tc.ConnectionState().HandshakeComplete
		return errors.New("fenced")
	}}
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\n")); !errors.Is(err, errNotAuthorized) || !c.refused.Load() {
		t.Fatalf("Write = %v, want a refusal", err)
	}
	if !handshaken {
		t.Fatal("authorized before the TLS handshake")
	}
}

// testSession builds a session around conn with no reader.
func testSession(conn net.Conn, sink realtime.Sink) *session {
	return &session{scope: scope, sink: sink, conn: conn, audio: make(chan []byte, 4), control: make(chan ws.Frame, 4), done: make(chan struct{}), writerDone: make(chan struct{})}
}

// Once the writer has failed, no frame can carry a packet: WriteAudio
// refuses it, so the host keeps it for the next generation.
func TestWriteAudioRefusedAfterWriterFails(t *testing.T) {
	client, server := net.Pipe()
	_ = server.Close()
	s := testSession(client, realtimetest.NewSink())
	go s.write()
	t.Cleanup(func() { close(s.done); <-s.writerDone })
	if !s.WriteAudio(realtime.Packet{Payload: []byte{realtimetest.TOC20ms}}) {
		t.Fatal("the first packet was refused")
	}
	if !realtimetest.WaitFor(3*time.Second, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.failure != nil
	}) {
		t.Fatal("the writer did not fail")
	}
	if s.WriteAudio(realtime.Packet{Payload: []byte{realtimetest.TOC20ms}}) {
		t.Fatal("a packet was accepted after the writer failed")
	}
}

// blockingSink holds its first event until release closes.
type blockingSink struct {
	*realtimetest.Sink
	entered, release chan struct{}
	once             sync.Once
}

func (b *blockingSink) Event(sc realtime.Scope, ev realtime.Event) {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	b.Sink.Event(sc, ev)
}

// A finishing session tells its sink before it is done; the host's sink
// callback may wait for the lock the host holds while it writes audio.
// From the start of finish, WriteAudio refuses packets.
func TestWriteAudioRefusedWhileFinishing(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	sink := &blockingSink{Sink: realtimetest.NewSink(), entered: make(chan struct{}), release: make(chan struct{})}
	s := testSession(client, sink)
	finished := make(chan struct{})
	go func() { defer close(finished); s.finish(nil) }()
	<-sink.entered
	refused := !s.WriteAudio(realtime.Packet{Payload: []byte{realtimetest.TOC20ms}})
	close(sink.release)
	<-finished
	if !refused {
		t.Fatal("a packet was accepted while the session was finishing")
	}
}
