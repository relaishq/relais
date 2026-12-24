package gptlive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
)

// canaryKey is a planted key; no real key is ever used.
const canaryKey = "sk-canary-key-5c1e7a"

var scope = realtime.Scope{Call: "call-1", Epoch: 3, Generation: 1}

type harness struct {
	fake    *gptlivefake.Server
	adapter *Adapter
	logs    *bytes.Buffer
	sink    *realtimetest.Sink
}

func newHarness(t *testing.T, opts gptlivefake.Options, cfg Config) *harness {
	t.Helper()
	if opts.Key == "" {
		opts.Key = canaryKey
	}
	fake, err := gptlivefake.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	endpoint, err := realtime.LoopbackTestEndpoint(fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	cfg.Endpoint = endpoint
	cfg.Key = realtime.NewKey(canaryKey)
	cfg.Logger = slog.New(slog.NewTextHandler(&lockedWriter{w: logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if cfg.OpenTimeout == 0 {
		cfg.OpenTimeout = 5 * time.Second
	}
	if cfg.CloseTimeout == 0 {
		cfg.CloseTimeout = 3 * time.Second
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{fake: fake, adapter: a, logs: logs, sink: realtimetest.NewSink()}
}

type lockedWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (h *harness) open(t *testing.T) (realtime.Session, *realtime.Failure) {
	t.Helper()
	s, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Instructions: "be brief",
		History: []realtime.HistoryItem{{Speaker: realtime.SpeakerUser, Text: "hello"}, {Speaker: realtime.SpeakerAssistant, Text: "hi"}}}, h.sink)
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
	a := &Adapter{}
	if err := realtime.ValidateCapabilities(a.Capabilities()); err != nil {
		t.Fatal(err)
	}
	// ADR 0021 "Text history": the open trim is 128 items or 6,144 B.
	if got := a.Capabilities().History; got != (realtime.HistoryLimits{MaxItems: 128, MaxBytes: 6144}) {
		t.Fatalf("history limits %+v", got)
	}
}

// Gate 2 check: problems with the adapter's create, as the fake judged it.
func createContractProblems(t *testing.T, v testVariant) []string {
	t.Helper()
	h := newHarness(t, gptlivefake.Options{}, Config{Voice: "marin"})
	h.adapter.variant = v
	_, f := h.open(t)
	var problems []string
	if f != nil {
		problems = append(problems, "open failed: "+f.Code)
	}
	if r := h.fake.Rejections(); len(r) > 0 {
		problems = append(problems, "fake rejected: "+strings.Join(r, ","))
	}
	if c := h.fake.Creates(); len(c) != 1 || c[0].Model != DefaultModel || c[0].Voice != "marin" || c[0].InputItems != 2 || c[0].Instructions != "be brief" || c[0].Delegation != "responses" {
		problems = append(problems, fmt.Sprintf("creates %+v", c))
	}
	return problems
}

// Gate 2: bearer key, JSON, transport.type webrtc and a fully gathered offer
// with audio. Each control omits one and must be rejected by the fake.
func TestCreateContract(t *testing.T) {
	if p := createContractProblems(t, testVariant{}); len(p) > 0 {
		t.Fatalf("create contract: %v", p)
	}
	for name, c := range map[string]struct {
		v     testVariant
		check string
	}{
		"no bearer":          {testVariant{noBearer: true}, "bearer"},
		"wrong content type": {testVariant{wrongContentType: true}, "content_type"},
		"no transport type":  {testVariant{noTransportType: true}, "transport_type"},
		"no backend model":   {testVariant{noBackendModel: true}, "delegation"},
		"unknown delegation": {testVariant{unknownDelegation: true}, "delegation"},
		"ungathered offer":   {testVariant{ungathered: true}, "ungathered_offer"},
	} {
		t.Run("control/"+name, func(t *testing.T) {
			p := createContractProblems(t, c.v)
			if len(p) == 0 || !strings.Contains(strings.Join(p, ";"), c.check) {
				t.Fatalf("control was not rejected for %s: %v", c.check, p)
			}
		})
	}
}

// Gate 3: nothing counts as live before session.started.
func TestReadiness(t *testing.T) {
	t.Run("started inside the open deadline", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{StartedDelay: 400 * time.Millisecond}, Config{OpenTimeout: 4 * time.Second})
		s, f := h.open(t)
		if f != nil {
			t.Fatalf("open: %v", f)
		}
		if p := readinessProblems(h); len(p) > 0 {
			t.Fatal(p)
		}
		s.WriteAudio(realtime.Packet{Payload: realtimetest.FixtureC(1)[0], Seq: 1, Timing: true})
		if !realtimetest.WaitFor(3*time.Second, func() bool { return len(h.fake.Received()) == 1 }) {
			t.Fatal("audio after session.started did not arrive")
		}
	})
	t.Run("started beyond the open deadline", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{StartedDelay: 3 * time.Second}, Config{OpenTimeout: time.Second})
		assertOpenFailure(t, h, realtime.ReasonNetwork, "ready_timeout")
	})
	t.Run("startup error after SDP acceptance", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultStartupError, ErrorCode: "invalid_model"}, Config{})
		assertOpenFailure(t, h, realtime.ReasonRejected, "rejected_model")
	})
	t.Run("data channel never opens", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultNoDataChannel}, Config{OpenTimeout: 1500 * time.Millisecond})
		assertOpenFailure(t, h, realtime.ReasonNetwork, "datachannel_timeout")
	})
	for status, want := range map[int]string{401: realtime.ReasonAuth, 429: realtime.ReasonRateLimited, 500: realtime.ReasonProviderError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultStatus, Status: status, ErrorType: "not_in_table", ErrorCode: "not_in_table"}, Config{})
			assertOpenFailure(t, h, want, fmt.Sprintf("http_%d", status))
		})
	}
	t.Run("lost create reply", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultLostReply}, Config{})
		assertOpenFailure(t, h, realtime.ReasonBillingUncertain, "reply_lost")
	})
	t.Run("control/command before session.started", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{StartedDelay: 300 * time.Millisecond}, Config{})
		h.adapter.variant.commandBeforeStarted = true
		if _, f := h.open(t); f != nil {
			// The fake answers an early command with error, which the adapter
			// treats as a startup rejection; either way the gate must fail.
			t.Logf("control open: %v", f)
		}
		if p := readinessProblems(h); len(p) == 0 {
			t.Fatal("a command before session.started was not detected")
		}
	})
}

func readinessProblems(h *harness) []string {
	var p []string
	if n := h.fake.CommandsBeforeStarted(); n > 0 {
		p = append(p, fmt.Sprintf("%d commands before session.started", n))
	}
	if n := h.fake.MediaBeforeStarted(); n > 0 {
		p = append(p, fmt.Sprintf("%d media packets before session.started", n))
	}
	return p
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
	time.Sleep(200 * time.Millisecond)
	if n := len(h.sink.AudioPackets()); n > 0 || len(h.fake.Received()) > 0 || h.fake.MediaBeforeStarted() > 0 {
		t.Fatalf("media flowed after a failed open: sink %d", n)
	}
	if p := readinessProblems(h); len(p) > 0 {
		t.Fatal(p)
	}
}

// Gate 4: session.close then session.closed records usage; without it the
// usage is unconfirmed.
func TestClose(t *testing.T) {
	t.Run("session.closed", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{UsageSeconds: 42}, Config{})
		s, f := h.open(t)
		if f != nil {
			t.Fatal(f)
		}
		s.Close()
		r := s.Result()
		if r.Failure != nil || r.Usage != (realtime.Usage{Seconds: 42, Confirmed: true}) || h.fake.CloseRequests() != 1 {
			t.Fatalf("result %+v failure %v closes %d", r.Usage, r.Failure, h.fake.CloseRequests())
		}
		assertClosedEvent(t, h.sink, realtime.Usage{Seconds: 42, Confirmed: true})
	})
	t.Run("no session.closed", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultNoClosed}, Config{CloseTimeout: 500 * time.Millisecond})
		s, f := h.open(t)
		if f != nil {
			t.Fatal(f)
		}
		start := time.Now()
		s.Close()
		if r := s.Result(); r.Failure != nil || r.Usage.Confirmed {
			t.Fatalf("result %+v", r)
		}
		if time.Since(start) < 400*time.Millisecond {
			t.Fatal("close did not wait for session.closed")
		}
		assertClosedEvent(t, h.sink, realtime.Usage{})
	})
	t.Run("model drop", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultDropAfterOutput, Output: realtimetest.FixtureM(3, realtimetest.TOC20ms)}, Config{})
		s, f := h.open(t)
		if f != nil {
			t.Fatal(f)
		}
		select {
		case <-s.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("drop not detected")
		}
		if r := s.Result(); r.Failure == nil || r.Failure.Reason != realtime.ReasonConnectionLost || !r.Failure.Retryable || r.Usage.Confirmed {
			t.Fatalf("result %+v", r)
		}
	})
}

// The fake stops speaking when its session or the fake itself ends, though
// Pion takes packets for a closed connection without an error.
func TestFakeStopsSpeaking(t *testing.T) {
	for name, end := range map[string]func(*harness, realtime.Session){
		"session closed": func(_ *harness, s realtime.Session) { s.Close() },
		"fake closed":    func(h *harness, _ realtime.Session) { h.fake.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			const packets = 1000 // 10 s
			h := newHarness(t, gptlivefake.Options{Output: realtimetest.FixtureM(packets, realtimetest.TOC20ms), OutputInterval: 10 * time.Millisecond}, Config{})
			s, f := h.open(t)
			if f != nil {
				t.Fatal(f)
			}
			if !realtimetest.WaitFor(5*time.Second, func() bool { return len(h.fake.Spoken(1)) >= 5 }) {
				t.Fatal("precondition: the session speaks")
			}
			end(h, s)
			quiet := func() bool {
				before := len(h.fake.Spoken(1))
				time.Sleep(200 * time.Millisecond)
				return len(h.fake.Spoken(1)) == before
			}
			if !realtimetest.WaitFor(3*time.Second, quiet) || len(h.fake.Spoken(1)) == packets {
				t.Fatal("it speaks on")
			}
		})
	}
}

func assertClosedEvent(t *testing.T, sink *realtimetest.Sink, u realtime.Usage) {
	t.Helper()
	var usage *realtime.Usage
	closed := 0
	for _, e := range sink.Events() {
		if e.Scope != scope {
			t.Fatalf("event with scope %+v", e.Scope)
		}
		switch e.Event.Kind {
		case realtime.EventUsage:
			usage = e.Event.Usage
		case realtime.EventClosed:
			closed++
		}
	}
	if usage == nil || *usage != u || closed != 1 {
		t.Fatalf("usage %+v closed %d", usage, closed)
	}
}

// Adapter half of gate 1: the fake hears fixture C exactly, and the adapter
// delivers fixture M, sent as 100, 102, 101, ..., which the playout reorder
// buffer puts back in sequence order.
func TestRoundTripThroughPlayout(t *testing.T) {
	m := realtimetest.FixtureM(30, realtimetest.TOC20ms)
	seqs := make([]uint16, len(m))
	sendOrder := make([][]byte, len(m))
	for i := range m {
		j := i
		if i%3 == 1 && i+1 < len(m) {
			j = i + 1
		} else if i%3 == 2 {
			j = i - 1
		}
		seqs[i], sendOrder[i] = uint16(100+j), m[j]
	}
	h := newHarness(t, gptlivefake.Options{Output: sendOrder, OutputSeqs: seqs, OutputInterval: 5 * time.Millisecond}, Config{})
	s, f := h.open(t)
	if f != nil {
		t.Fatal(f)
	}
	c := realtimetest.FixtureC(40)
	for i, p := range c {
		s.WriteAudio(realtime.Packet{Payload: p, Seq: uint64(5000 + i), RTPTime: uint32(i * 960), Timing: true})
		time.Sleep(2 * time.Millisecond)
	}
	if !realtimetest.WaitFor(5*time.Second, func() bool { return len(h.fake.Received()) >= len(c) && len(h.sink.AudioPackets()) >= len(m) }) {
		t.Fatalf("fake heard %d, sink got %d", len(h.fake.Received()), len(h.sink.AudioPackets()))
	}
	if d := realtimetest.CompareHashes(h.fake.Received(), realtimetest.Hashes(c)); d != "" {
		t.Fatal("fake: " + d)
	}
	if d := realtimetest.CompareHashes(playOut(h.sink.AudioPackets(), true), realtimetest.Hashes(m)); d != "" {
		t.Fatal("caller: " + d)
	}
	t.Run("control/skip the reorder buffer", func(t *testing.T) {
		if d := realtimetest.CompareHashes(playOut(h.sink.AudioPackets(), false), realtimetest.Hashes(m)); d == "" {
			t.Fatal("arrival order matched without the reorder buffer; the control did not reach its precondition")
		}
	})
}

// playOut runs sink audio through the playout path on a deterministic clock.
func playOut(audio []realtimetest.Audio, reorder bool) [][32]byte {
	clock := time.Unix(1000, 0)
	p := realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRTP), scope.Generation, 0)
	var out [][]byte
	for _, a := range audio {
		pkt := a.Packet
		if !reorder {
			pkt.Timing = false
		}
		p.Push(clock, a.Scope.Generation, pkt)
	}
	for range 10000 {
		sends, next := p.Due(clock)
		for _, s := range sends {
			out = append(out, s.Payload)
		}
		if next.IsZero() {
			break
		}
		clock = next
	}
	return realtimetest.Hashes(out)
}

// Gate 9, adapter half: vendor errors become internal codes, unknown values
// become "unknown", and neither the key nor a code-shaped canary in the
// error type and code appears in logs, failures, events or errors.
func TestErrorsAndKey(t *testing.T) {
	const canary = "zq_canary_code_7731"
	cases := map[string]gptlivefake.Options{
		"http 400":            {Fault: gptlivefake.FaultStatus, Status: 400},
		"http 401":            {Fault: gptlivefake.FaultStatus, Status: 401},
		"http 500":            {Fault: gptlivefake.FaultStatus, Status: 500},
		"startup error":       {Fault: gptlivefake.FaultStartupError},
		"error after started": {Fault: gptlivefake.FaultErrorAfterStarted},
	}
	run := func(t *testing.T, opts gptlivefake.Options, copyCode bool) string {
		opts.ErrorType, opts.ErrorCode = canary, canary
		h := newHarness(t, opts, Config{})
		h.adapter.variant.copyVendorCode = copyCode
		s, f := h.open(t)
		var artifacts []string
		if f != nil {
			artifacts = append(artifacts, f.Error(), fmt.Sprintf("%+v %#v", f, f))
		} else {
			if !realtimetest.WaitFor(3*time.Second, func() bool { return len(h.sink.Events()) >= 2 }) {
				t.Fatal("no warning event")
			}
			s.Close()
			artifacts = append(artifacts, fmt.Sprintf("%+v", s.Result()))
		}
		for _, e := range h.sink.Events() {
			b, _ := json.Marshal(e.Event)
			artifacts = append(artifacts, fmt.Sprintf("%+v", e.Event), string(b))
		}
		cfg, _ := json.Marshal(h.adapter.cfg)
		artifacts = append(artifacts, h.logs.String(), string(cfg), fmt.Sprintf("%v %+v %#v %s", h.adapter.cfg, h.adapter.cfg, h.adapter.cfg.Key, h.adapter.cfg.Key))
		return strings.Join(artifacts, "\n")
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			all := run(t, opts, false)
			for _, secret := range []string{canary, canaryKey} {
				if strings.Contains(all, secret) {
					t.Fatalf("%q leaked:\n%s", secret, all)
				}
			}
			if !strings.Contains(all, realtime.CodeUnknown) && !strings.Contains(all, "http_") {
				t.Fatalf("no internal code recorded:\n%s", all)
			}
		})
	}
	t.Run("control/copy the vendor code through", func(t *testing.T) {
		if all := run(t, cases["http 400"], true); !strings.Contains(all, canary) {
			t.Fatal("copying the vendor code did not leak the canary; the check cannot see a leak")
		}
	})
	t.Run("known code maps to its internal code", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultStatus, Status: 400, ErrorCode: "invalid_model"}, Config{})
		if _, f := h.open(t); f == nil || f.Code != "rejected_model" || f.Reason != realtime.ReasonRejected {
			t.Fatalf("failure %+v", f)
		}
	})
}

// OpenAI checks the delegation settings after session.started. When it refuses
// them, the call goes on and the application gets a warning with its own code.
func TestBackendSettingsRejectedKeepsSession(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultErrorAfterStarted, ErrorCode: "responses_validation_failed"}, Config{})
	s, f := h.open(t)
	if f != nil {
		t.Fatalf("open: %+v", f)
	}
	var warnings []string
	if !realtimetest.WaitFor(3*time.Second, func() bool {
		warnings = nil
		for _, e := range h.sink.Events() {
			if e.Event.Kind == realtime.EventWarning {
				warnings = append(warnings, e.Event.Warning)
			}
		}
		return len(warnings) > 0
	}) {
		t.Fatal("no warning event")
	}
	if len(warnings) != 1 || warnings[0] != "rejected_backend_settings" {
		t.Fatalf("warnings %q", warnings)
	}
	audioReaches(t, h, s)
	s.Close()
	if r := s.Result(); r.Failure != nil || !r.Usage.Confirmed {
		t.Fatalf("result %+v", r)
	}
	all := h.logs.String()
	for _, e := range h.sink.Events() {
		all += fmt.Sprintf("%+v\n", e.Event)
	}
	if strings.Contains(all, "fake error") { // the fake's error.message
		t.Fatalf("the vendor's message leaked:\n%s", all)
	}
}

// OpenAI documents idle_timeout_s only for sessions with a speech wake policy,
// which the adapter never sends, so the option is refused before any create.
func TestIdleTimeoutRefused(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	for _, vendor := range []string{`{"idle_timeout_s":30}`, `{} {"idle_timeout_s":30}`} {
		s, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Vendor: json.RawMessage(vendor)}, h.sink)
		if err == nil {
			s.Close()
		}
		var f *realtime.Failure
		if !errors.As(err, &f) || f.Reason != realtime.ReasonRejected || f.Code != "vendor_settings" || h.fake.Requests() != 0 {
			t.Fatalf("%s: error %v, %d requests", vendor, err, h.fake.Requests())
		}
	}
}

// Gate 9: a hostile 307 to another host gets no request, so no key.
func TestHostileRedirectGetsNoKey(t *testing.T) {
	var hits atomic.Int32
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.Contains(r.Header.Get("Authorization"), canaryKey) {
			leaked.Store(true)
		}
	}))
	defer other.Close()
	h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultRedirect, RedirectTo: other.URL + gptlivefake.CreatePath}, Config{})
	_, f := h.open(t)
	if f == nil || f.Reason != realtime.ReasonRejected || f.Code != "redirect_refused" {
		t.Fatalf("failure %+v", f)
	}
	if hits.Load() != 0 || leaked.Load() {
		t.Fatalf("redirect target got %d requests (key leaked %v)", hits.Load(), leaked.Load())
	}
	if h.fake.Requests() != 1 {
		t.Fatalf("fake requests %d", h.fake.Requests())
	}
}

func TestAnswerCandidatesMustBePublic(t *testing.T) {
	answer := "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\ns=-\r\nt=0 0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\nc=IN IP4 0.0.0.0\r\na=rtpmap:111 opus/48000/2\r\n" +
		"a=candidate:1 1 udp 2130706431 10.0.0.5 4000 typ host\r\na=candidate:2 1 udp 2130706431 169.254.169.254 4000 typ host\r\na=candidate:3 1 udp 2130706431 127.0.0.1 4000 typ host\r\n"
	public, err := realtime.ParseEndpoint("https://model.example")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, f := checkAnswer(answer, public, nil); f == nil || f.Code != "no_allowed_candidate" {
		t.Fatalf("private candidates accepted: %+v", f)
	}
	withPublic := answer + "a=candidate:4 1 udp 2130706431 8.8.8.8 4000 typ host\r\n"
	out, _, f := checkAnswer(withPublic, public, nil)
	if f != nil || strings.Contains(out, "10.0.0.5") || strings.Contains(out, "169.254.169.254") || strings.Contains(out, "127.0.0.1") || !strings.Contains(out, "8.8.8.8") {
		t.Fatalf("filtered answer %v:\n%s", f, out)
	}
}

// Formatting or logging the adapter itself never shows the key.
func TestAdapterFormattingHidesKey(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	var logs bytes.Buffer
	for _, handler := range []slog.Handler{slog.NewTextHandler(&logs, nil), slog.NewJSONHandler(&logs, nil)} {
		slog.New(handler).Info("adapter", "adapter", h.adapter, "config", h.adapter.cfg, "value", *h.adapter)
	}
	all := fmt.Sprintf("%v %+v %#v %v %+v %#v", h.adapter, h.adapter, h.adapter, *h.adapter, *h.adapter, *h.adapter) + logs.String()
	if strings.Contains(all, canaryKey) {
		t.Fatalf("key leaked:\n%s", all)
	}
}

// A peer-reflexive candidate learned from an inbound check is
// filtered like an answer candidate. The answer names only an unreachable
// private address, so the fake is reachable only through its loopback
// inbound checks.
func TestPeerReflexiveCandidatesAreFiltered(t *testing.T) {
	answer := []string{"1 1 udp 2130706431 10.255.255.1 9 typ host"} // allowed by the loopback test option, unreachable
	t.Run("precondition: loopback filter connects through peer reflexive", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{AnswerCandidates: answer}, Config{})
		if _, f := h.open(t); f != nil {
			t.Fatalf("control did not reach its precondition: %v", f)
		}
	})
	t.Run("public-only filter refuses the loopback source", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{AnswerCandidates: answer}, Config{OpenTimeout: 2 * time.Second})
		api, err := newAPI(h.adapter.cfg, func(ip net.IP) bool {
			a, ok := netip.AddrFromSlice(ip)
			return ok && realtime.PublicUnicast(a)
		}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		h.adapter.api = api
		if s, f := h.open(t); f == nil || f.Reason != realtime.ReasonNetwork {
			t.Fatalf("open through a filtered peer-reflexive candidate: session %v failure %v", s != nil, f)
		}
	})
}

// A reply lost after the 201 headers may hide a billed session, also when
// a body without a declared length is cut short and ends at an ordinary
// EOF.
func TestLostReplyAfterHeaders(t *testing.T) {
	for name, fault := range map[string]gptlivefake.Fault{"after headers": gptlivefake.FaultLostReplyAfterHeaders, "mid body": gptlivefake.FaultLostReplyMidBody,
		"close-delimited": gptlivefake.FaultLostReplyCloseDelimited} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, gptlivefake.Options{Fault: fault}, Config{})
			assertOpenFailure(t, h, realtime.ReasonBillingUncertain, "reply_lost")
			if len(h.fake.Creates()) != 1 {
				t.Fatal("the fake did not start a session")
			}
		})
	}
}

// Session.closed without usage leaves usage unconfirmed.
func TestClosedWithoutUsageIsUnconfirmed(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{OmitUsage: true}, Config{})
	s, f := h.open(t)
	if f != nil {
		t.Fatal(f)
	}
	s.Close()
	if r := s.Result(); r.Failure != nil || r.Usage.Confirmed || h.fake.CloseRequests() != 1 {
		t.Fatalf("result %+v closes %d", r, h.fake.CloseRequests())
	}
}

// Creates share one pinned client and its connections.
func TestCreatesReuseOneClient(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	for range 2 {
		s, f := h.open(t)
		if f != nil {
			t.Fatal(f)
		}
		s.Close()
	}
	if n := h.fake.Connections(); n != 1 {
		t.Fatalf("two creates used %d connections", n)
	}
}

// A terminal event that reached the adapter before the vendor closed the
// transport is handled first, even when its message handler runs late.
func TestTerminalEventBeatsPeerClose(t *testing.T) {
	const delay = time.Second
	t.Run("startup error", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultStartupError, ErrorCode: "invalid_model"}, Config{})
		h.adapter.variant.handleDelay = delay
		assertOpenFailure(t, h, realtime.ReasonRejected, "rejected_model")
	})
	// The open handler has no order with the messages after it, so the close
	// can also come before the adapter knows that the channel opened.
	t.Run("startup error before the open handler", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{Fault: gptlivefake.FaultStartupError, ErrorCode: "invalid_model"}, Config{})
		h.adapter.variant.handleDelay, h.adapter.variant.openDelay = delay, 2*delay
		assertOpenFailure(t, h, realtime.ReasonRejected, "rejected_model")
	})
	t.Run("session.closed", func(t *testing.T) {
		h := newHarness(t, gptlivefake.Options{UsageSeconds: 42}, Config{})
		h.adapter.variant.handleDelay = delay
		s, f := h.open(t)
		if f != nil {
			t.Fatal(f)
		}
		s.Close()
		if r := s.Result(); r.Failure != nil || r.Usage != (realtime.Usage{Seconds: 42, Confirmed: true}) {
			t.Fatalf("result %+v failure %v", r.Usage, r.Failure)
		}
	})
}

// The host's last permit check runs after ICE gathering, immediately before
// the create; a refusal there sends nothing.
func TestAuthorizeRefusalSendsNoCreate(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	var calls atomic.Int32
	_, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Authorize: func() error {
		calls.Add(1)
		return errors.New("permit expired")
	}}, h.sink)
	var f *realtime.Failure
	if !errors.As(err, &f) {
		t.Fatalf("Open = %v, want a failure", err)
	}
	// The headers may reach the vendor, but the declared body never does:
	// the create handler never runs.
	time.Sleep(100 * time.Millisecond)
	if calls.Load() != 1 || len(h.fake.Creates()) != 0 {
		t.Fatalf("authorize calls %d, creates %d; want 1 and 0", calls.Load(), len(h.fake.Creates()))
	}
	h2 := newHarness(t, gptlivefake.Options{}, Config{})
	s, err := h2.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Authorize: func() error { calls.Add(1); return nil }}, h2.sink)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if calls.Load() != 2 || h2.fake.Requests() != 1 {
		t.Fatalf("authorize calls %d, vendor requests %d; want 2 and 1", calls.Load(), h2.fake.Requests())
	}
}

// A create whose connection never opened sent nothing: a network failure,
// without the permit check. Once the request may have been written, a lost
// reply is an ambiguous create ("lost create reply", TestLostReplyAfterHeaders).
func TestDialFailureIsNetwork(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	h.adapter.client = &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	}}}
	var calls atomic.Int32
	_, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Authorize: func() error {
		calls.Add(1)
		return nil
	}}, h.sink)
	var f *realtime.Failure
	if !errors.As(err, &f) || f.Reason != realtime.ReasonNetwork || f.Code != "connect" || calls.Load() != 0 {
		t.Fatalf("Open = %v with %d authorize calls; want network/connect and none", err, calls.Load())
	}
}

// heldDial holds the create's connection until release, and records whether
// a connection was made.
func heldDial(h *harness) (dialing chan struct{}, release chan struct{}, dialed *atomic.Bool) {
	dialing, release, dialed = make(chan struct{}, 1), make(chan struct{}), &atomic.Bool{}
	var d net.Dialer
	h.adapter.client = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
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
	}}}
	return dialing, release, dialed
}

// The host's last permit check runs on the create's connection, at the
// first read of the request body: a transport hold before the first request
// byte (here, the connection) comes before Authorize, so a fence placed
// during the hold refuses the create and the vendor never handles one.
func TestAuthorizeAfterConnection(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	dialing, release, dialed := heldDial(h)
	var fenced, onConnection atomic.Bool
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
	if len(h.fake.Creates()) != 0 {
		t.Fatalf("creates %d; want 0", len(h.fake.Creates()))
	}
}

// TestAuthorizedBodySealedAfterDo: the transport may read the create body
// after Do returns. A first read after seal must neither authorize (which
// would count a create the host already treats as failed) nor send bytes.
func TestAuthorizedBodySealedAfterDo(t *testing.T) {
	calls := 0
	b := &authorizedBody{r: strings.NewReader("{}"), authorize: func() error { calls++; return nil }}
	b.seal()
	if n, err := b.Read(make([]byte, 8)); !errors.Is(err, errNotAuthorized) || n != 0 || calls != 0 {
		t.Fatalf("read after seal = %d, %v, authorize calls %d; want 0, errNotAuthorized, 0", n, err, calls)
	}
	// Authorized before Do returned: seal changes nothing, the body drains.
	b = &authorizedBody{r: strings.NewReader("{}"), authorize: func() error { calls++; return nil }}
	if n, err := b.Read(make([]byte, 1)); err != nil || n != 1 {
		t.Fatalf("first read = %d, %v", n, err)
	}
	b.seal()
	if n, err := b.Read(make([]byte, 8)); err != nil || n != 1 || calls != 1 {
		t.Fatalf("read after seal = %d, %v, authorize calls %d; want 1, nil, 1", n, err, calls)
	}
}
