package gptlive

// ADR 0021 slice 5: the model leg from a network that opens only TCP out.

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
)

const canaryCredential = "turn-canary-credential-83bd1f"

func blockedUDP(t *testing.T) *realtimetest.BlockedUDP {
	t.Helper()
	n, err := realtimetest.NewBlockedUDP()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func turnServer(t *testing.T) *realtimetest.TURNServer {
	t.Helper()
	s, err := realtimetest.NewTURNServer("worker", canaryCredential)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func turnConfig(t *testing.T, url, credential string, roots *x509.CertPool) realtime.TURN {
	t.Helper()
	c, err := realtime.LoopbackTestTURN(url, "worker", credential, roots)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// mediaBothWays checks caller audio and H.264 at the fake and model audio at
// the sink.
func mediaBothWays(t *testing.T, h *harness, s *session, spoken [][]byte) {
	t.Helper()
	video := fixturePackets(t, 10, 1)
	sendVideo(s, video)
	audioReaches(t, h, s)
	if !realtimetest.WaitFor(5*time.Second, func() bool { return len(received(h)) >= len(video) && len(h.sink.AudioPackets()) >= len(spoken) }) {
		t.Fatalf("the fake received %d of %d video packets, the sink %d of %d audio packets", len(received(h)), len(video), len(h.sink.AudioPackets()), len(spoken))
	}
	if d := realtimetest.CompareHashes(hashes(received(h)), hashes(video)); d != "" {
		t.Fatal("video: " + d)
	}
	if d := realtimetest.CompareHashes(playOut(h.sink.AudioPackets(), true), realtimetest.Hashes(spoken)); d != "" {
		t.Fatal("model audio: " + d)
	}
}

// With UDP blocked, a session works over ICE-TCP when the vendor offers a
// passive TCP candidate, and through a TURN server on TLS whatever it offers.
func TestUDPBlockedPaths(t *testing.T) {
	spoken := realtimetest.FixtureM(20, realtimetest.TOC20ms)
	t.Run("TURN over TLS", func(t *testing.T) {
		n, server := blockedUDP(t), turnServer(t)
		h := newHarness(t, gptlivefake.Options{Output: spoken}, Config{Net: n, TURN: turnConfig(t, server.URL, canaryCredential, server.Roots)})
		s, f := h.openVideo(t, callVideo)
		if f != nil {
			t.Fatal(f)
		}
		mediaBothWays(t, h, s, spoken)
		if n.Sockets.Load() != 0 || server.Allocations.Load() != 1 {
			t.Fatalf("%d UDP sockets, %d allocations; want 0 and 1", n.Sockets.Load(), server.Allocations.Load())
		}
	})
	t.Run("ICE-TCP", func(t *testing.T) {
		n := blockedUDP(t)
		h := newHarness(t, gptlivefake.Options{Output: spoken, ICETCP: true}, Config{Net: n, ICETCP: true})
		s, f := h.openVideo(t, callVideo)
		if f != nil {
			t.Fatal(f)
		}
		mediaBothWays(t, h, s, spoken)
	})
}

// Each way to have no path has its own code. Only a vendor that cannot be
// reached at all costs a create.
func TestUDPBlockedFailures(t *testing.T) {
	t.Parallel()
	server := turnServer(t)
	for _, tc := range []struct {
		name    string
		cfg     func(*testing.T, *realtimetest.BlockedUDP) Config
		fake    gptlivefake.Options
		code    string
		creates int
	}{
		{name: "UDP dropped", code: "ice_timeout", creates: 1},
		{name: "UDP dropped, ICE-TCP not offered", cfg: func(*testing.T, *realtimetest.BlockedUDP) Config { return Config{ICETCP: true} }, code: "ice_timeout", creates: 1},
		{name: "UDP dropped, ICE-TCP not enabled", fake: gptlivefake.Options{ICETCP: true}, code: "ice_timeout", creates: 1},
		{name: "UDP refused", cfg: func(_ *testing.T, n *realtimetest.BlockedUDP) Config { n.Refuse = true; return Config{} }, code: "no_local_candidate"},
		{name: "wrong credential", cfg: func(t *testing.T, _ *realtimetest.BlockedUDP) Config {
			return Config{TURN: turnConfig(t, server.URL, "wrong", server.Roots)}
		}, code: "turn_allocation"},
		{name: "untrusted certificate", cfg: func(t *testing.T, _ *realtimetest.BlockedUDP) Config {
			return Config{TURN: turnConfig(t, server.URL, canaryCredential, nil)}
		}, code: "turn_certificate"},
		{name: "no TURN server", cfg: func(t *testing.T, _ *realtimetest.BlockedUDP) Config {
			return Config{TURN: turnConfig(t, "turns:127.0.0.1:1", canaryCredential, server.Roots)}
		}, code: "turn_connect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := blockedUDP(t)
			var cfg Config
			if tc.cfg != nil {
				cfg = tc.cfg(t, n)
			}
			cfg.Net, cfg.OpenTimeout = n, 1500*time.Millisecond
			h := newHarness(t, tc.fake, cfg)
			assertOpenFailure(t, h, realtime.ReasonNetwork, tc.code)
			if got := len(h.fake.Creates()); got != tc.creates {
				t.Fatalf("%d creates, want %d", got, tc.creates)
			}
			if tc.code == "ice_timeout" && n.Dropped.Load() == 0 {
				t.Fatal("precondition: no check was sent into the block")
			}
		})
	}
	t.Cleanup(func() {
		if n := server.Allocations.Load(); n != 0 {
			t.Errorf("%d allocations for refused legs", n)
		}
	})
}

// turnProxy forwards TCP to a TURN server until stall, when it reads nothing
// more and keeps the connections open, or cut, when it closes them.
type turnProxy struct {
	net.Listener
	stall func()
	cut   func()
}

func newTURNProxy(t *testing.T, server *realtimetest.TURNServer) *turnProxy {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	to := strings.TrimSuffix(strings.TrimPrefix(server.URL, "turns:"), "?transport=tcp")
	stalled, done := make(chan struct{}), make(chan struct{})
	p := &turnProxy{Listener: l, stall: sync.OnceFunc(func() { close(stalled) }), cut: sync.OnceFunc(func() { close(done) })}
	var wg sync.WaitGroup
	forward := func(dst, src net.Conn) {
		buf := make([]byte, 4096)
		for {
			select {
			case <-stalled:
				<-done
				return
			default:
			}
			n, err := src.Read(buf)
			if err != nil {
				_ = dst.Close()
				return
			}
			_, _ = dst.Write(buf[:n])
		}
	}
	wg.Go(func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp4", to)
			if err != nil {
				_ = in.Close()
				continue
			}
			wg.Go(func() { forward(out, in) })
			wg.Go(func() { forward(in, out) })
			wg.Go(func() { <-done; _ = in.Close(); _ = out.Close() })
		}
	})
	t.Cleanup(func() { _ = l.Close(); p.cut(); wg.Wait() })
	return p
}

func (p *turnProxy) url() string { return "turns:" + p.Addr().String() }

// A TURN server that takes the connection and answers nothing cannot hold the
// open past its deadline.
func TestSilentTURNServerEndsAtTheOpenDeadline(t *testing.T) {
	t.Parallel()
	server := turnServer(t)
	l, err := tls.Listen("tcp4", "127.0.0.1:0", server.TLSConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c) }()
		}
	}()
	h := newHarness(t, gptlivefake.Options{}, Config{OpenTimeout: time.Second, Net: blockedUDP(t), TURN: turnConfig(t, "turns:"+l.Addr().String(), canaryCredential, server.Roots)})
	start := time.Now()
	_, f := h.open(t)
	took := time.Since(start)
	t.Logf("ended after %s", took)
	if f == nil || f.Code != "turn_allocation" || took > 1500*time.Millisecond {
		t.Fatalf("failure %v after %s", f, took)
	}
}

// A TURN connection that stops taking data mid-session does not hold the
// session's end.
func TestStalledTURNConnectionCannotHoldClose(t *testing.T) {
	t.Parallel()
	server := turnServer(t)
	proxy := newTURNProxy(t, server)
	h := newHarness(t, gptlivefake.Options{}, Config{CloseTimeout: 500 * time.Millisecond, Net: blockedUDP(t), TURN: turnConfig(t, proxy.url(), canaryCredential, server.Roots)})
	s, f := h.openVideo(t, callVideo)
	if f != nil {
		t.Fatal(f)
	}
	proxy.stall()
	var wrote atomic.Int64
	writing := make(chan struct{})
	go func() {
		defer close(writing)
		payload := append([]byte{0x65}, make([]byte, 1199)...)
		for i := range 20_000 {
			if !s.WriteVideo(realtime.Packet{Payload: payload, Seq: uint64(i)}) {
				return
			}
			wrote.Add(1)
		}
	}()
	quiet := func() bool { before := wrote.Load(); time.Sleep(200 * time.Millisecond); return wrote.Load() == before }
	if !realtimetest.WaitFor(10*time.Second, quiet) || wrote.Load() == 20_000 {
		t.Fatal("precondition: the video writer blocks")
	}
	start := time.Now()
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
		t.Logf("closed after %s, %d packets written before the stall held the writer", time.Since(start), wrote.Load())
	case <-time.After(20 * time.Second):
		t.Fatal("Close is held by the stalled connection")
	}
	<-writing
}

// pionTrace turns on every Pion log, as an operator can, and returns a reader
// of what Pion's default logger writes: it goes to standard error.
func pionTrace(t *testing.T) func() string {
	t.Helper()
	t.Setenv("PION_LOG_TRACE", "all")
	f, err := os.Create(filepath.Join(t.TempDir(), "pion.log"))
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = stderr; _ = f.Close() })
	return func() string {
		b, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

// A TURN connection that breaks ends the session at once, so the host can open
// the next one.
func TestLostTURNConnectionEndsTheSession(t *testing.T) {
	t.Parallel()
	server := turnServer(t)
	proxy := newTURNProxy(t, server)
	h := newHarness(t, gptlivefake.Options{}, Config{Net: blockedUDP(t), TURN: turnConfig(t, proxy.url(), canaryCredential, server.Roots)})
	s, f := h.open(t)
	if f != nil {
		t.Fatal(f)
	}
	proxy.cut()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session outlives its TURN connection")
	}
	if f := s.Result().Failure; f == nil || f.Reason != realtime.ReasonConnectionLost {
		t.Fatalf("failure %v", f)
	}
}

// The TURN credential follows the key's rules: it is in no log, Pion's most
// verbose ones included, nor in a failure, event or formatted value.
func TestTURNCredentialStaysSecret(t *testing.T) {
	server := turnServer(t)
	for name, tc := range map[string]struct {
		credential string
		roots      *x509.CertPool
	}{"accepted": {canaryCredential, server.Roots}, "refused": {canaryCredential + "x", server.Roots}, "untrusted": {canaryCredential, nil}} {
		t.Run(name, func(t *testing.T) {
			pion := pionTrace(t)
			cfg := Config{TURN: turnConfig(t, server.URL, tc.credential, tc.roots), OpenTimeout: 1500 * time.Millisecond, Net: blockedUDP(t)}
			h := newHarness(t, gptlivefake.Options{}, cfg)
			s, f := h.open(t)
			if (f == nil) != (name == "accepted") {
				t.Fatalf("failure %v", f)
			}
			if f == nil {
				audioReaches(t, h, s)
				s.Close()
			}
			all := fmt.Sprintf("%s\n%s\n%v %+v %#v\n%v %+v %#v\n%v %+v\n%+v", h.logs, pion(), h.adapter.cfg, h.adapter.cfg, h.adapter.cfg, *h.adapter, h.adapter, *h.adapter, f, f, h.sink.Events())
			if !strings.Contains(all, "turn") || !strings.Contains(all, "ice TRACE") {
				t.Fatal("precondition: Pion wrote its trace logs")
			}
			if strings.Contains(all, canaryCredential) {
				t.Fatal("the TURN credential leaked")
			}
		})
	}
}
