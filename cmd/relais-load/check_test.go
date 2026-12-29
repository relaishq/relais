package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/internal/workerdriver"
	"github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

const checkToken = "check-test-token-0123456789abcdef"

var (
	checkAddress = regexp.MustCompile(`\d+\.\d+\.\d+\.\d+|\[?::1`)
	checkWord    = regexp.MustCompile(`^[a-z_]*$`)
)

// readCheck decodes the one result line and refuses any output that could
// carry an address, a token, a call ID or an error's text.
func readCheck(t *testing.T, stdout, stderr string, calls ...string) checkResult {
	t.Helper()
	require.Equal(t, 1, strings.Count(stdout, "\n"), "one line: %q", stdout)
	decoder := json.NewDecoder(strings.NewReader(stdout))
	decoder.DisallowUnknownFields()
	var result checkResult
	require.NoError(t, decoder.Decode(&result), stdout)
	require.Equal(t, 1, result.Version)
	for _, word := range []string{result.Result, result.Step, result.Reason, result.Expect, result.Media, result.Hangup} {
		require.Regexp(t, checkWord, word)
	}
	for step := range result.MS {
		require.Regexp(t, checkWord, step)
	}
	for _, output := range []string{stdout, stderr} {
		require.NotRegexp(t, checkAddress, output)
		require.NotContains(t, output, checkToken)
		for _, call := range calls {
			require.NotContains(t, output, strings.TrimPrefix(call, "/calls/"))
		}
	}
	return result
}

// checkFront is an HTTPS signaling address in front of an in-process system.
type checkFront struct {
	system *callharness.Harness
	url    string
	env    checkEnv

	mu      sync.Mutex
	calls   []string // every Location the system answered
	deletes int
}

func checkTestLimits() checkLimits {
	limits := defaultCheckLimits
	limits.media = 2 * time.Second // sends for one second
	return limits
}

// startCheckFront proxies to a new system. intercept, if set, answers a
// request itself by returning true; it gets the proxy to reach the system.
func startCheckFront(t *testing.T, opts callharness.Options, intercept func(f *checkFront, proxy http.Handler, w http.ResponseWriter, r *http.Request) bool) *checkFront {
	t.Helper()
	opts.Relay = true
	system, err := callharness.Start(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = system.Close() })
	target, err := url.Parse(strings.TrimSuffix(system.SignalingURL(), "/calls"))
	require.NoError(t, err)
	f := &checkFront{system: system}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(r *http.Response) error {
		if location := r.Header.Get("Location"); location != "" {
			f.mu.Lock()
			f.calls = append(f.calls, location)
			f.mu.Unlock()
		}
		return nil
	}
	cert, _ := testCallerCertificate(t, "127.0.0.1")
	f.url, f.env = startCheckServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+checkToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			f.mu.Lock()
			f.deletes++
			f.mu.Unlock()
		}
		if intercept == nil || !intercept(f, proxy, w, r) {
			proxy.ServeHTTP(w, r)
		}
	}))
	return f
}

// startCheckServer serves HTTPS and returns its calls URL and an environment
// that trusts its certificate.
func startCheckServer(t *testing.T, cert tls.Certificate, handler http.Handler) (string, checkEnv) {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	server.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes
	server.StartTLS()
	t.Cleanup(server.Close)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	env := systemCheckEnv()
	env.limits = checkTestLimits()
	env.roots = x509.NewCertPool()
	env.roots.AddCert(leaf)
	return server.URL + "/calls", env
}

func checkTokenFile(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(file, []byte(checkToken+"\n"), 0600))
	return file
}

func (f *checkFront) check(t *testing.T, expect string, flags ...string) (checkResult, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runCheck(append(flags, "-signaling="+f.url, "-bearer-token-file="+checkTokenFile(t), "-expect="+expect), &stdout, &stderr, f.env)
	require.Empty(t, stderr.String())
	if len(flags) == 0 {
		require.NotRegexp(t, "create_attempts|caller_wait_ms", stdout.String())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return readCheck(t, stdout.String(), stderr.String(), f.calls...), code
}

func requireNoCalls(t *testing.T, system *callharness.Harness) {
	t.Helper()
	status, err := system.Status(t.Context())
	require.NoError(t, err)
	require.Empty(t, status.Calls)
}

// TestCheckProcess is the released command: main, its exit code and its
// real standard output.
func TestCheckProcess(_ *testing.T) {
	if os.Getenv("RELAIS_CHECK_TEST") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{"relais-load"}, os.Args[i+1:]...)
			main()
			os.Exit(0)
		}
	}
	os.Exit(99)
}

func checkCommand(t *testing.T, stdout, stderr io.Writer, args ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestCheckProcess$", "--", "check"}, args...)...)
	cmd.Env = append(os.Environ(), "RELAIS_CHECK_TEST=1")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd
}

// TestCheckThroughSignalProcess runs the command against the released
// processes: signal, control, relay and worker.
func TestCheckThroughSignalProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("separate process topology")
	}
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	build := exec.CommandContext(ctx, "go", "build", "-o", dir+string(os.PathSeparator),
		"./cmd/relais-control", "./cmd/relais-relay", "./cmd/relais-signal", "./cmd/relais-worker")
	build.Dir = "../.."
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	manager := &clusterprocess.Manager{}
	t.Cleanup(func() { manager.Stop(false) })
	system, err := startConfiguredTopology(ctx, manager, dir, dir, 1, "", workerdriver.Options{}, false, addr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, system.close()) })
	control := strings.TrimSuffix(system.External.SignalingURL, "/calls")
	calls := func() int {
		var status controlplane.Status
		if err := privateapi.Do(ctx, http.DefaultClient, control, http.MethodGet, "/status", nil, &status, controlplane.RemoteErrors); err != nil {
			return -1
		}
		return len(status.Calls)
	}
	address, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	certFile := filepath.Join(dir, "signal.pem")
	signal, err := manager.Start(dir, "signal", os.Environ(), filepath.Join(dir, "relais-signal"), "-listen", address,
		"-control", control, "-advertise-ips", "127.0.0.1", "-cert-out", certFile, "-token-file", checkTokenFile(t))
	require.NoError(t, err)
	ready, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	require.NoError(t, signal.WaitLog(ready, "certificate_sha256="))
	command := func(t *testing.T, tokenFile string) (*exec.Cmd, func() (checkResult, int)) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		cmd := checkCommand(t, &stdout, &stderr, "-signaling=https://"+address+"/calls", "-signaling-cert="+certFile, "-bearer-token-file="+tokenFile)
		require.NoError(t, cmd.Start())
		return cmd, func() (checkResult, int) {
			_ = cmd.Wait()
			require.Empty(t, stderr.String())
			return readCheck(t, stdout.String(), stderr.String()), cmd.ProcessState.ExitCode()
		}
	}

	t.Run("healthy", func(t *testing.T) {
		_, wait := command(t, checkTokenFile(t))
		result, code := wait()
		require.Equal(t, 0, code, "%+v", result)
		require.Equal(t, checkPass, result.Result)
		require.Empty(t, result.Step)
		require.Equal(t, "ok", result.Media)
		require.Equal(t, "done", result.Hangup)
		require.Positive(t, result.SentPackets)
		require.GreaterOrEqual(t, 2*result.ReturnedPackets, result.SentPackets)
		for _, step := range []string{stepDNS, stepConnect, stepCertificate, stepCreate, stepUDPPath, stepEncryption, stepMedia, stepHangup, "first_audio"} {
			require.Contains(t, result.MS, step)
		}
		require.Zero(t, calls())
	})
	t.Run("wrong token", func(t *testing.T) {
		wrong := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(wrong, []byte("another-token-0123456789abcdef0123"), 0600))
		_, wait := command(t, wrong)
		result, code := wait()
		require.Equal(t, 1, code)
		require.Equal(t, checkFail, result.Result)
		require.Equal(t, stepCreate, result.Step)
		require.Equal(t, "unauthorized", result.Reason)
		require.Equal(t, http.StatusUnauthorized, result.HTTPStatus)
		require.Equal(t, "not_needed", result.Hangup)
	})
	t.Run("interrupted", func(t *testing.T) {
		cmd, wait := command(t, checkTokenFile(t))
		require.Eventually(t, func() bool { return calls() == 1 }, 30*time.Second, 10*time.Millisecond)
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		result, code := wait()
		require.Equal(t, 2, code, "%+v", result)
		require.Equal(t, "interrupted", result.Reason)
		require.Equal(t, "done", result.Hangup, "a scheduler's stop still ends the call")
		require.Zero(t, calls())
	})
}

func TestCheckFullPool(t *testing.T) {
	f := startCheckFront(t, callharness.Options{TakeoverConfig: controlplane.Config{WorkerCallCap: 1}}, nil)
	caller, err := f.system.Dial(t.Context(), callharness.CallOptions{Worker: -1})
	require.NoError(t, err)
	result, code := f.check(t, expectEcho)
	require.Equal(t, 3, code, "%+v", result)
	require.Equal(t, checkFull, result.Result)
	require.Equal(t, stepCreate, result.Step)
	require.Equal(t, "at_capacity", result.Reason)
	require.Equal(t, http.StatusServiceUnavailable, result.HTTPStatus)
	require.Equal(t, "not_needed", result.Hangup)
	_, err = caller.Hangup(t.Context())
	require.NoError(t, err)
	result, code = f.check(t, expectEcho)
	require.Equal(t, 0, code, "the refused check took no room: %+v", result)
}

// Only a reply that proves no call exists may say that no hang-up is needed.
func TestCheckCreateRefusals(t *testing.T) {
	cert, _ := testCallerCertificate(t, "127.0.0.1")
	for _, tc := range []struct {
		name, body, reason, hangup string
		status                     int
	}{
		{"nothing ready", `{"code":"startup_unavailable","message":"secret 192.0.2.7"}`, "startup_unavailable", "not_needed", http.StatusServiceUnavailable},
		{"outcome unknown", `{"code":"pending"}`, "http_error", "unknown_call", http.StatusServiceUnavailable},
		{"gateway error", "<html>192.0.2.7</html>", "http_error", "unknown_call", http.StatusBadGateway},
		{"full with another status", `{"code":"at_capacity"}`, "http_error", "unknown_call", http.StatusBadGateway},
		{"not a call", "ok", "http_error", "not_needed", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address, env := startCheckServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			result, code := (&checkFront{url: address, env: env}).check(t, expectEcho)
			require.Equal(t, 1, code)
			require.Equal(t, stepCreate, result.Step)
			require.Equal(t, tc.reason, result.Reason)
			require.Equal(t, tc.status, result.HTTPStatus)
			require.Equal(t, tc.hangup, result.Hangup)
		})
	}
}

func TestCheckNamesStepBeforeCreate(t *testing.T) {
	expired, _ := testSignedCallerCertificate(t, &x509.Certificate{
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
	}, nil, nil)
	otherName, _ := testCallerCertificate(t, "127.0.0.2")
	var requests atomic.Int64
	count := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) })
	expiredURL, expiredEnv := startCheckServer(t, expired, count)
	nameURL, nameEnv := startCheckServer(t, otherName, count)
	// Accepts connections in its backlog and never answers a handshake.
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	noName, slowName, plain, slowTLS := systemCheckEnv(), systemCheckEnv(), systemCheckEnv(), systemCheckEnv()
	noName.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "calls.invalid", Server: "192.0.2.1:53", IsNotFound: true}
	}
	slowName.limits.dns = 50 * time.Millisecond
	slowName.resolve = func(ctx context.Context, _ string) ([]netip.Addr, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	slowTLS.limits.certificate = 100 * time.Millisecond

	for _, tc := range []struct {
		name, url, step, reason string
		env                     checkEnv
	}{
		{"unknown name", "https://calls.invalid/calls", stepDNS, "not_found", noName},
		{"name server silent", "https://calls.invalid/calls", stepDNS, "timeout", slowName},
		{"closed port", "https://127.0.0.1:1/calls", stepConnect, "refused", plain},
		{"expired certificate", expiredURL, stepCertificate, "expired", expiredEnv},
		{"certificate for another name", nameURL, stepCertificate, "name_mismatch", nameEnv},
		{"no handshake", "https://" + silent.Addr().String() + "/calls", stepCertificate, "timeout", slowTLS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &checkFront{url: tc.url, env: tc.env}
			result, code := f.check(t, expectEcho)
			require.Equal(t, 1, code)
			require.Equal(t, checkFail, result.Result)
			require.Equal(t, tc.step, result.Step)
			require.Equal(t, tc.reason, result.Reason)
			require.Equal(t, "not_needed", result.Hangup, "no create was sent")
			require.Contains(t, result.MS, tc.step)
		})
	}
	require.Zero(t, requests.Load(), "no request, and so no token, reaches a server whose certificate failed")
}

// One unusable address of a load balancer must not fail the check, because it
// does not fail a browser. This host has no IPv4 route to the first one.
func TestCheckTriesEveryAddress(t *testing.T) {
	f := startCheckFront(t, callharness.Options{}, nil)
	f.env.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("127.0.0.1")}, nil
	}
	result, code := f.check(t, expectConnected)
	require.Equal(t, 0, code, "%+v", result)
}

// checkSocket is the check's media socket. With stunOnly it loses every packet
// that is not STUN, so ICE connects and DTLS never finishes. With mediaLimit
// it closes after that many media packets. onClose runs when the caller gives
// up.
type checkSocket struct {
	net.PacketConn
	stunOnly   bool
	mediaLimit int64
	media      atomic.Int64
	once       sync.Once
	onClose    func()
}

func (s *checkSocket) WriteTo(p []byte, addr net.Addr) (int, error) {
	if s.stunOnly && (len(p) < 20 || p[0] > 3) {
		return len(p), nil
	}
	if s.mediaLimit > 0 && p[0]>>6 == 2 && s.media.Add(1) > s.mediaLimit {
		return 0, io.ErrClosedPipe
	}
	return s.PacketConn.WriteTo(p, addr)
}

func (s *checkSocket) Close() error {
	if s.onClose != nil {
		s.once.Do(s.onClose)
	}
	return s.PacketConn.Close()
}

func TestCheckNamesStepAfterCreate(t *testing.T) {
	t.Run("dropped UDP", func(t *testing.T) {
		silent, err := net.ListenPacket("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = silent.Close() })
		_, port, err := net.SplitHostPort(silent.LocalAddr().String())
		require.NoError(t, err)
		f := startCheckFront(t, callharness.Options{}, func(f *checkFront, proxy http.Handler, w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost {
				return false
			}
			recorded := httptest.NewRecorder()
			proxy.ServeHTTP(recorded, r)
			relayPort := strconv.Itoa(int(f.system.RelayAddr().Port()))
			answer := strings.ReplaceAll(recorded.Body.String(), " "+relayPort+" typ", " "+port+" typ")
			w.Header().Set("Location", recorded.Header().Get("Location"))
			w.Header().Set("Content-Type", "application/sdp")
			w.WriteHeader(recorded.Code)
			_, _ = io.WriteString(w, answer)
			return true
		})
		f.env.limits.path = time.Second
		result, code := f.check(t, expectEcho)
		require.Equal(t, 1, code)
		require.Equal(t, stepUDPPath, result.Step, "%+v", result)
		require.Equal(t, "no_answer", result.Reason)
		require.Equal(t, "done", result.Hangup)
		require.Equal(t, "not_checked", result.Media)
		requireNoCalls(t, f.system)
	})
	t.Run("stalled DTLS", func(t *testing.T) {
		f := startCheckFront(t, callharness.Options{}, nil)
		f.env.limits.path = 5 * time.Second
		f.env.socket = func(conn net.PacketConn) net.PacketConn {
			return &checkSocket{PacketConn: conn, stunOnly: true}
		}
		result, code := f.check(t, expectEcho)
		require.Equal(t, 1, code)
		require.Equal(t, stepEncryption, result.Step, "%+v", result)
		require.Equal(t, "stalled", result.Reason)
		require.Equal(t, "done", result.Hangup)
		requireNoCalls(t, f.system)
	})
	// Signaling confirms a hang-up with 200 only.
	for _, status := range []int{http.StatusBadGateway, http.StatusAccepted} {
		t.Run("hang-up answered "+strconv.Itoa(status), func(t *testing.T) {
			f := startCheckFront(t, callharness.Options{}, func(_ *checkFront, _ http.Handler, w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodDelete {
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "refused 192.0.2.7")
					return true
				}
				return false
			})
			result, code := f.check(t, expectConnected)
			require.Equal(t, 1, code)
			require.Equal(t, stepHangup, result.Step, "%+v", result)
			require.Equal(t, "http_error", result.Reason)
			require.Equal(t, status, result.HTTPStatus)
			require.Equal(t, "failed", result.Hangup)
			require.Equal(t, 1, f.deletes)
		})
	}
	// The media that did come back must not hide that sending stopped.
	t.Run("failed send", func(t *testing.T) {
		f := startCheckFront(t, callharness.Options{}, nil)
		f.env.socket = func(conn net.PacketConn) net.PacketConn {
			return &checkSocket{PacketConn: conn, mediaLimit: 10}
		}
		result, code := f.check(t, expectEcho)
		require.Equal(t, 2, code, "%+v", result)
		require.Equal(t, stepMedia, result.Step)
		require.Equal(t, "local_network", result.Reason)
		require.Equal(t, "done", result.Hangup)
		requireNoCalls(t, f.system)
	})
	t.Run("unusable answer", func(t *testing.T) {
		f := startCheckFront(t, callharness.Options{}, func(_ *checkFront, proxy http.Handler, w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost {
				return false
			}
			recorded := httptest.NewRecorder()
			proxy.ServeHTTP(recorded, r)
			w.Header().Set("Location", recorded.Header().Get("Location"))
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusCreated)
			return true
		})
		result, code := f.check(t, expectEcho)
		require.Equal(t, 1, code)
		require.Equal(t, stepCreate, result.Step, "%+v", result)
		require.Equal(t, "bad_answer", result.Reason)
		require.Equal(t, "done", result.Hangup)
		requireNoCalls(t, f.system)
	})
}

// The create's reply decides whether a call can be ended. A late one still
// does; a lost one leaves the call to the worker's 30 s consent limit.
func TestCheckHangsUpAfterCreateFailure(t *testing.T) {
	t.Run("late reply", func(t *testing.T) {
		gaveUp := make(chan struct{})
		f := startCheckFront(t, callharness.Options{}, func(_ *checkFront, proxy http.Handler, w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost {
				return false
			}
			recorded := httptest.NewRecorder()
			proxy.ServeHTTP(recorded, r)
			<-gaveUp
			w.Header().Set("Location", recorded.Header().Get("Location"))
			w.WriteHeader(recorded.Code)
			return true
		})
		f.env.limits.create = 500 * time.Millisecond
		f.env.socket = func(conn net.PacketConn) net.PacketConn {
			return &checkSocket{PacketConn: conn, onClose: func() { close(gaveUp) }}
		}
		result, code := f.check(t, expectEcho)
		require.Equal(t, 1, code)
		require.Equal(t, stepCreate, result.Step, "%+v", result)
		require.Equal(t, "timeout", result.Reason)
		require.Equal(t, "done", result.Hangup)
		require.Equal(t, 1, f.deletes)
		requireNoCalls(t, f.system)
	})
	t.Run("interrupted before the reply", func(t *testing.T) {
		ctx, interrupt := context.WithCancel(t.Context())
		defer interrupt()
		gaveUp := make(chan struct{})
		f := startCheckFront(t, callharness.Options{}, func(_ *checkFront, proxy http.Handler, w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost {
				return false
			}
			recorded := httptest.NewRecorder()
			proxy.ServeHTTP(recorded, r)
			interrupt()
			<-gaveUp
			w.Header().Set("Location", recorded.Header().Get("Location"))
			w.WriteHeader(recorded.Code)
			return true
		})
		f.env.socket = func(conn net.PacketConn) net.PacketConn {
			return &checkSocket{PacketConn: conn, onClose: func() { close(gaveUp) }}
		}
		c := &checker{env: f.env, result: checkResult{MS: map[string]int64{}}}
		require.NoError(t, c.configure([]string{"-signaling=" + f.url, "-bearer-token-file=" + checkTokenFile(t)}, io.Discard))
		c.run(ctx)
		require.Equal(t, checkError, c.result.Result)
		require.Equal(t, stepCreate, c.result.Step)
		require.Equal(t, "interrupted", c.result.Reason)
		require.Equal(t, "done", c.result.Hangup)
		requireNoCalls(t, f.system)
	})
	t.Run("reply stops after its headers", func(t *testing.T) {
		deleted := make(chan struct{})
		f := startCheckFront(t, callharness.Options{}, func(_ *checkFront, proxy http.Handler, w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPost {
				defer close(deleted)
				proxy.ServeHTTP(w, r)
				return true
			}
			recorded := httptest.NewRecorder()
			proxy.ServeHTTP(recorded, r)
			w.Header().Set("Location", recorded.Header().Get("Location"))
			w.WriteHeader(recorded.Code)
			_, _ = io.WriteString(w, "v=0\r\n")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-deleted:
			case <-r.Context().Done():
			}
			return true
		})
		f.env.limits.create, f.env.limits.hangup = 500*time.Millisecond, 5*time.Second
		result, code := f.check(t, expectEcho)
		require.Equal(t, 1, code)
		require.Equal(t, stepCreate, result.Step, "%+v", result)
		require.Equal(t, "timeout", result.Reason)
		require.Equal(t, "done", result.Hangup)
		requireNoCalls(t, f.system)
	})
	// Exit code 3 is often ignored, so a late refusal must not hide a timeout.
	t.Run("late refusal", func(t *testing.T) {
		gaveUp := make(chan struct{})
		cert, _ := testCallerCertificate(t, "127.0.0.1")
		address, env := startCheckServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-gaveUp
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"at_capacity"}`)
		}))
		env.limits.create = 200 * time.Millisecond
		c := &checker{result: checkResult{MS: map[string]int64{}}}
		env.socket = func(conn net.PacketConn) net.PacketConn {
			return &checkSocket{PacketConn: conn, onClose: func() {
				close(gaveUp)
				<-c.exchange.known // the refusal is here before the verdict
			}}
		}
		c.env = env
		require.NoError(t, c.configure([]string{"-signaling=" + address, "-bearer-token-file=" + checkTokenFile(t)}, io.Discard))
		c.run(t.Context())
		require.Equal(t, checkFail, c.result.Result)
		require.Equal(t, stepCreate, c.result.Step)
		require.Equal(t, "timeout", c.result.Reason)
		require.Zero(t, c.result.HTTPStatus)
		require.Empty(t, c.result.Hangup, "the late reply proves that no call exists")
	})
	t.Run("lost reply", func(t *testing.T) {
		f := startCheckFront(t, callharness.Options{}, func(_ *checkFront, proxy http.Handler, w http.ResponseWriter, r *http.Request) bool {
			proxy.ServeHTTP(httptest.NewRecorder(), r)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return true
		})
		result, code := f.check(t, expectEcho)
		require.Equal(t, 1, code)
		require.Equal(t, stepCreate, result.Step, "%+v", result)
		require.Equal(t, "no_reply", result.Reason)
		require.Equal(t, "unknown_call", result.Hangup)
	})
	t.Run("never replies", func(t *testing.T) {
		release := make(chan struct{})
		cert, _ := testCallerCertificate(t, "127.0.0.1")
		address, env := startCheckServer(t, cert, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-release
		}))
		t.Cleanup(func() { close(release) }) // before the server waits for its handlers
		env.limits.create, env.limits.hangup = 200*time.Millisecond, 200*time.Millisecond
		started := time.Now()
		result, code := (&checkFront{url: address, env: env}).check(t, expectEcho)
		require.Less(t, time.Since(started), 10*time.Second)
		require.Equal(t, 1, code)
		require.Equal(t, stepCreate, result.Step)
		require.Equal(t, "timeout", result.Reason)
		require.Equal(t, "unknown_call", result.Hangup)
	})
	t.Run("hang-up never sent", func(t *testing.T) {
		c := &checker{env: systemCheckEnv(), result: checkResult{MS: map[string]int64{}}}
		require.NoError(t, c.configure([]string{"-signaling=https://calls.invalid/calls"}, io.Discard))
		c.judgeHangup()
		require.Equal(t, "failed", c.result.Hangup, "only a confirmed DELETE counts as done")
	})
}

// coldFront is signaling of a deployment that starts. It gives each create the
// next answer: "proxy" makes the call, "lost" makes it and closes the connection,
// "silent" never answers, and any other word is a refusal with that code. The
// last answer repeats.
type coldFront struct {
	*checkFront
	id      string
	answers []string

	bodies, ids []string // of each create
}

func startColdFront(t *testing.T, opts callharness.Options, answers ...string) *coldFront {
	t.Helper()
	c := &coldFront{id: "create:k1.secret~id", answers: answers}
	c.checkFront = startCheckFront(t, opts, func(f *checkFront, proxy http.Handler, w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.mu.Lock()
		answer := c.answers[min(len(c.ids), len(c.answers)-1)]
		c.bodies, c.ids = append(c.bodies, string(body)), append(c.ids, r.Header.Get(checkRequestID))
		f.mu.Unlock()
		switch answer {
		case "proxy":
			return false
		case "silent":
			<-r.Context().Done()
			return true
		case "lost":
			proxy.ServeHTTP(httptest.NewRecorder(), r)
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return true
		}
		status := map[string]int{"unauthorized": http.StatusUnauthorized, "create_expired": http.StatusConflict, "gateway": http.StatusBadGateway}[answer]
		w.Header().Set(checkRequestID, c.id)
		w.WriteHeader(cmp.Or(status, http.StatusServiceUnavailable))
		_, _ = io.WriteString(w, `{"code":"`+answer+`","message":"secret 192.0.2.7"}`)
		return true
	})
	c.calls = []string{c.id}
	return c
}

// requireOneCreate checks that every create after the first one repeated it.
func (c *coldFront) requireOneCreate(t *testing.T, attempts int) {
	t.Helper()
	require.Len(t, c.ids, attempts)
	require.Empty(t, c.ids[0])
	for i := range attempts - 1 {
		require.Equal(t, c.id, c.ids[i+1])
		require.Equal(t, c.bodies[0], c.bodies[i+1])
	}
	requireNoCalls(t, c.system)
}

func TestCheckColdStart(t *testing.T) {
	const flag = "-cold-start"
	for name, expect := range map[string]string{"echo": expectEcho, "audio": expectAudio, "connected": expectConnected} {
		t.Run("waits for "+name, func(t *testing.T) {
			f := startColdFront(t, callharness.Options{}, "startup_unavailable", "pending", "proxy")
			result, code := f.check(t, expect, flag)
			require.Equal(t, 0, code, "%+v", result)
			require.Equal(t, 3, result.CreateAttempts)
			require.Equal(t, "done", result.Hangup)
			require.Equal(t, 1, f.deletes)
			require.GreaterOrEqual(t, result.MS[stepCreate], int64(2000), "the step has every attempt and pause")
			wait := result.MS[stepCreate] + result.MS[stepUDPPath] + result.MS[stepEncryption]
			if expect != expectConnected {
				wait += result.MS["first_audio"]
			}
			require.InDelta(t, wait, result.CallerWaitMS, 200, "%+v", result)
			f.requireOneCreate(t, 3)
		})
	}
	// The agent speaks before it echoes. Its own words are no echo.
	t.Run("counts only an echo", func(t *testing.T) {
		f := startColdFront(t, callharness.Options{Agent: func(string) mediaworker.AgentConfig {
			return mediaworker.AgentConfig{Factory: func(string) agent.Agent { return &checkAgent{reply: []byte{0xf8, 0xff, 0xfe}, echoAfter: 20} }}
		}}, "proxy")
		result, code := f.check(t, expectEcho, flag)
		require.Equal(t, 0, code, "%+v", result)
		require.Equal(t, 1, result.CreateAttempts)
		first := result.MS[stepCreate] + result.MS[stepUDPPath] + result.MS[stepEncryption] + result.MS["first_audio"]
		require.Greater(t, result.CallerWaitMS, first+200, "%+v", result)
	})
	for _, tc := range []struct {
		name, reason, hangup string
		answers              []string
		status, code         int
	}{
		{"full", "at_capacity", "not_needed", []string{"pending", "at_capacity"}, 503, 3},
		// These say nothing about the call that the first answer left open.
		{"token refused", "unauthorized", "unknown_call", []string{"pending", "unauthorized"}, 401, 1},
		{"gateway error", "http_error", "unknown_call", []string{"pending", "gateway"}, 502, 1},
		{"expired", "timeout", "unknown_call", []string{"startup_unavailable", "create_expired"}, 409, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startColdFront(t, callharness.Options{}, tc.answers...)
			result, code := f.check(t, expectEcho, flag)
			require.Equal(t, tc.code, code, "%+v", result)
			require.Equal(t, stepCreate, result.Step)
			require.Equal(t, tc.reason, result.Reason)
			require.Equal(t, tc.status, result.HTTPStatus)
			require.Equal(t, tc.hangup, result.Hangup)
			require.Equal(t, len(tc.answers), result.CreateAttempts)
			require.Zero(t, result.CallerWaitMS)
			f.requireOneCreate(t, len(tc.answers))
		})
	}
	for _, tc := range []struct {
		name, hangup string
		answers      []string
		status       int
	}{
		{"pending", "unknown_call", []string{"pending"}, http.StatusServiceUnavailable},
		{"startup_unavailable", "not_needed", []string{"startup_unavailable"}, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name+" until the ID expires", func(t *testing.T) {
			var end atomic.Value
			f := startColdFront(t, callharness.Options{}, tc.answers...)
			f.env.idLifetime = 2500 * time.Millisecond
			f.env.limits.create, f.env.limits.hangup = time.Second, 200*time.Millisecond
			f.env.socket = func(conn net.PacketConn) net.PacketConn { return deadlineSocket{conn, &end} }
			started := time.Now()
			result, code := f.check(t, expectEcho, flag)
			require.Less(t, time.Since(started), 5*time.Second)
			require.Equal(t, 1, code, "%+v", result)
			require.Equal(t, stepCreate, result.Step)
			require.Equal(t, "timeout", result.Reason)
			require.Equal(t, tc.status, result.HTTPStatus)
			require.Equal(t, tc.hangup, result.Hangup)
			require.Greater(t, result.CreateAttempts, 1)
			require.LessOrEqual(t, result.CreateAttempts, 3)
			f.requireOneCreate(t, result.CreateAttempts)
			require.WithinDuration(t, started.Add(f.env.limits.work()+f.env.idLifetime), end.Load().(time.Time), 2*time.Second)
		})
	}
	t.Run("lost first reply", func(t *testing.T) {
		f := startColdFront(t, callharness.Options{}, "lost", "proxy")
		result, code := f.check(t, expectEcho, flag)
		require.Equal(t, 1, code, "%+v", result)
		require.Equal(t, "no_reply", result.Reason)
		require.Equal(t, "unknown_call", result.Hangup)
		require.Equal(t, []string{""}, f.ids, "without the ID a second create is a second call")
	})
	for answer, reason := range map[string]string{"lost": "no_reply", "silent": "timeout"} {
		t.Run(answer+" reply to a repeat", func(t *testing.T) {
			f := startColdFront(t, callharness.Options{}, "startup_unavailable", answer, "proxy")
			f.env.limits.create, f.env.limits.hangup = 2*time.Second, 200*time.Millisecond
			result, code := f.check(t, expectEcho, flag)
			require.Equal(t, 1, code, "%+v", result)
			require.Equal(t, reason, result.Reason)
			require.Zero(t, result.HTTPStatus)
			require.Equal(t, "unknown_call", result.Hangup)
			require.Equal(t, 2, result.CreateAttempts)
			require.Len(t, f.ids, 2)
		})
	}
	t.Run("interrupted", func(t *testing.T) {
		ctx, interrupt := context.WithCancel(t.Context())
		defer interrupt()
		f := startColdFront(t, callharness.Options{}, "pending")
		// The answer sits on the wire or the pause has begun: no other create follows.
		time.AfterFunc(0, func() {
			for ctx.Err() == nil {
				f.mu.Lock()
				creates := len(f.ids)
				f.mu.Unlock()
				if creates > 0 {
					time.Sleep(checkPause / 2)
					interrupt()
				}
				time.Sleep(time.Millisecond)
			}
		})
		c := &checker{env: f.env, result: checkResult{MS: map[string]int64{}}}
		require.NoError(t, c.configure([]string{flag, "-signaling=" + f.url, "-bearer-token-file=" + checkTokenFile(t)}, io.Discard))
		started := time.Now()
		c.run(ctx)
		require.Less(t, time.Since(started), 5*time.Second)
		require.Equal(t, checkError, c.result.Result)
		require.Equal(t, stepCreate, c.result.Step)
		require.Equal(t, "interrupted", c.result.Reason)
		require.Equal(t, "unknown_call", c.result.Hangup)
		require.Equal(t, 1, c.result.CreateAttempts)
	})
	t.Run("without the flag", func(t *testing.T) {
		f := startColdFront(t, callharness.Options{}, "pending", "proxy")
		result, code := f.check(t, expectEcho)
		require.Equal(t, 1, code)
		require.Equal(t, "http_error", result.Reason)
		require.Equal(t, http.StatusServiceUnavailable, result.HTTPStatus)
		require.Equal(t, "unknown_call", result.Hangup)
		f.requireOneCreate(t, 1)
	})
}

// blockedTransport stands for work of the caller that has no limit of its own.
type blockedTransport struct{}

func (blockedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestCheckHasOneDeadline(t *testing.T) {
	require.LessOrEqual(t, defaultCheckLimits.work()+defaultCheckLimits.hangup, time.Minute)
	require.LessOrEqual(t, defaultCheckLimits.work()+defaultCheckLimits.hangup+systemCheckEnv().idLifetime, 2*time.Minute)
	c := &checker{env: systemCheckEnv(), result: checkResult{MS: map[string]int64{}}}
	c.env.limits = checkLimits{dns: 100 * time.Millisecond, connect: 100 * time.Millisecond, hangup: 100 * time.Millisecond}
	c.env.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	require.NoError(t, c.configure([]string{"-signaling=https://calls.invalid/calls"}, io.Discard))
	c.client.Transport = blockedTransport{}
	finished := make(chan struct{})
	go func() { defer close(finished); c.run(t.Context()) }()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the check has no deadline of its own")
	}
	require.Equal(t, checkFail, c.result.Result)
	require.Equal(t, "timeout", c.result.Reason)
}

type deadlineSocket struct {
	net.PacketConn
	writes *atomic.Value
}

func (s deadlineSocket) SetWriteDeadline(at time.Time) error {
	s.writes.Store(at)
	return s.PacketConn.SetWriteDeadline(at)
}

// Go sends a create again by itself when an HTTP/2 server refuses it with
// GOAWAY. HTTP/1.1 sends it once, so no call can start behind the check's back.
func TestCheckSendsCreateOnce(t *testing.T) {
	cert, _ := testCallerCertificate(t, "127.0.0.1")
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	var protocol atomic.Value
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocol.Store(r.Proto)
		w.WriteHeader(http.StatusBadGateway)
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	pinned := filepath.Join(t.TempDir(), "cert.pem")
	require.NoError(t, os.WriteFile(pinned, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}), 0600))
	var writesEnd atomic.Value
	for name, args := range map[string][]string{"trusted roots": nil, "pinned certificate": {"-signaling-cert=" + pinned}} {
		t.Run(name, func(t *testing.T) {
			env := systemCheckEnv()
			env.socket = func(conn net.PacketConn) net.PacketConn { return deadlineSocket{conn, &writesEnd} }
			if args == nil {
				env.roots = roots
			}
			var out bytes.Buffer
			code := runCheck(append(args, "-signaling="+server.URL+"/calls"), &out, io.Discard, env)
			require.Equal(t, 1, code, out.String())
			require.Contains(t, out.String(), `"step":"create","reason":"http_error","http_status":502`)
			require.Equal(t, "HTTP/1.1", protocol.Swap(""))
			// A blocked media write ends with the work, so the hang-up still runs.
			require.WithinDuration(t, time.Now(), writesEnd.Swap(time.Time{}).(time.Time), env.limits.work())
		})
	}
}

func TestCheckTokenStaysAtSignaling(t *testing.T) {
	var received atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Add(1) }))
	defer other.Close()
	cert, _ := testCallerCertificate(t, "127.0.0.1")
	for name, target := range map[string]string{"redirect": other.URL + "/calls", "redirect at the same origin": "/elsewhere"} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int64
			address, env := startCheckServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Redirect(w, r, target, http.StatusFound)
			}))
			result, code := (&checkFront{url: address, env: env}).check(t, expectEcho)
			require.Equal(t, 1, code)
			require.Equal(t, stepCreate, result.Step)
			require.Equal(t, "http_error", result.Reason)
			require.Equal(t, http.StatusFound, result.HTTPStatus)
			require.Equal(t, "not_needed", result.Hangup)
			require.EqualValues(t, 1, requests.Load())
		})
	}
	t.Run("call at another origin", func(t *testing.T) {
		address, env := startCheckServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", other.URL+"/calls/elsewhere")
			w.Header().Set("Content-Type", "application/sdp")
			w.WriteHeader(http.StatusCreated)
		}))
		result, code := (&checkFront{url: address, env: env, calls: []string{"elsewhere"}}).check(t, expectEcho)
		require.Equal(t, 1, code)
		require.Equal(t, "bad_answer", result.Reason)
		require.Equal(t, "failed", result.Hangup)
	})
	require.Zero(t, received.Load())
}

// checkAgent answers every caller packet with reply; nil stays silent. With
// repeat it answers with the first packet it heard, again and again. After
// echoAfter packets, if set, it echoes.
type checkAgent struct {
	agent.Echo
	reply     []byte
	repeat    bool
	echoAfter int
	heard     int
}

func (a *checkAgent) Process(_ context.Context, in agent.Input) (agent.Output, error) {
	if a.repeat && a.reply == nil {
		a.reply = in.Payload
	}
	if a.heard++; a.echoAfter > 0 && a.heard > a.echoAfter {
		return agent.Output{Audio: in.Payload}, nil
	}
	return agent.Output{Audio: a.reply}, nil
}

func TestCheckExpectations(t *testing.T) {
	custom := func(reply []byte) func(string) mediaworker.AgentConfig {
		return func(string) mediaworker.AgentConfig {
			return mediaworker.AgentConfig{Factory: func(string) agent.Agent { return &checkAgent{reply: reply} }}
		}
	}
	silent, speaking := custom(nil), custom([]byte{0xf8, 0xff, 0xfe})
	repeating := func(string) mediaworker.AgentConfig {
		return mediaworker.AgentConfig{Factory: func(string) agent.Agent { return &checkAgent{repeat: true} }}
	}
	for _, tc := range []struct {
		name, expect, reason, media string
		agent                       func(string) mediaworker.AgentConfig
	}{
		{"silent as echo", expectEcho, "no_media", "failed", silent},
		{"silent as audio", expectAudio, "no_media", "failed", silent},
		{"silent as connected", expectConnected, "", "not_checked", silent},
		{"speaking as echo", expectEcho, "not_echo", "failed", speaking},
		{"repeating as echo", expectEcho, "not_echo", "failed", repeating},
		{"speaking as audio", expectAudio, "", "ok", speaking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startCheckFront(t, callharness.Options{Agent: tc.agent}, nil)
			result, code := f.check(t, tc.expect)
			require.Equal(t, tc.reason, result.Reason, "%+v", result)
			require.Equal(t, tc.media, result.Media)
			require.Equal(t, "done", result.Hangup)
			require.Equal(t, 1, f.deletes)
			if tc.reason == "" {
				require.Equal(t, 0, code)
				require.Equal(t, checkPass, result.Result)
			} else {
				require.Equal(t, 1, code)
				require.Equal(t, stepMedia, result.Step)
			}
			requireNoCalls(t, f.system)
		})
	}
}

func TestCheckRefusesBadConfiguration(t *testing.T) {
	token, absent := checkTokenFile(t), filepath.Join(t.TempDir(), "absent")
	const typed = "typed-by-operator"
	for _, tc := range []struct {
		name, reason string
		args         []string
	}{
		{"nothing", "signaling_url", nil},
		{"plain HTTP", "signaling_url", []string{"-signaling=http://192.0.2.1/calls"}},
		{"token over loopback HTTP", "signaling_url", []string{"-signaling=http://127.0.0.1:1/calls", "-bearer-token-file=" + token}},
		{"credentials in the URL", "signaling_url", []string{"-signaling=https://" + typed + "@calls.invalid/calls"}},
		{"not the calls path", "signaling_url", []string{"-signaling=https://calls.invalid/" + typed}},
		{"unreadable token file", "token_file", []string{"-signaling=https://calls.invalid/calls", "-bearer-token-file=" + absent}},
		{"unreadable certificate", "certificate_file", []string{"-signaling=https://calls.invalid/calls", "-signaling-cert=" + absent}},
		{"unknown expectation", "flags", []string{"-signaling=https://calls.invalid/calls", "-expect=" + typed}},
		{"extra argument", "flags", []string{"-signaling=https://calls.invalid/calls", typed}},
		{"unknown flag", "flags", []string{"-callers=1"}},
		{"malformed flag", "flags", []string{"---signaling=https://calls.invalid/" + typed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := systemCheckEnv()
			env.resolve = func(context.Context, string) ([]netip.Addr, error) {
				t.Error("looked up a name with a bad configuration")
				return nil, context.Canceled
			}
			var stdout, stderr bytes.Buffer
			require.Equal(t, 2, runCheck(tc.args, &stdout, &stderr, env))
			result := readCheck(t, stdout.String(), stderr.String(), typed, absent)
			require.Equal(t, checkError, result.Result)
			require.Equal(t, tc.reason, result.Reason)
			require.Equal(t, "not_needed", result.Hangup)
			if tc.reason == "flags" {
				require.Equal(t, "relais-load check: wrong flags; -h lists them\n", stderr.String())
			} else {
				require.Empty(t, stderr.String())
			}
		})
	}
	var stdout, stderr bytes.Buffer
	require.Zero(t, runCheck([]string{"-h"}, &stdout, &stderr, systemCheckEnv()))
	require.Empty(t, stdout.String())
	require.Contains(t, stderr.String(), "-expect")
}

// Scripts depend on the documented words, so the page must name them all.
func TestCheckContractIsDocumented(t *testing.T) {
	data, err := os.ReadFile("../../docs/check-calls.md")
	require.NoError(t, err)
	page := string(data)
	_, example, found := strings.Cut(page, "```json\n")
	require.True(t, found)
	example, _, _ = strings.Cut(example, "```")
	require.Equal(t, stepUDPPath, readCheck(t, example, "").Step)
	for result, code := range checkExitCodes {
		require.Contains(t, page, "| "+strconv.Itoa(code)+" | `"+result+"` |")
	}
	for _, step := range []string{stepDNS, stepConnect, stepCertificate, stepCreate, stepUDPPath, stepEncryption, stepMedia, stepHangup} {
		require.Contains(t, page, "\n| `"+step+"` |")
	}
	for i := range reflect.TypeFor[checkResult]().NumField() {
		name, _, _ := strings.Cut(reflect.TypeFor[checkResult]().Field(i).Tag.Get("json"), ",")
		require.Contains(t, page, "`"+name+"`")
	}
	// Every fixed word in the code is a reason, step or state on the page.
	source, err := os.ReadFile("check.go")
	require.NoError(t, err)
	for _, match := range regexp.MustCompile(`(?:finish\(check\w+, [^,]+, |failureReason\(err, |reason(?:: | = )|return )"([a-z_]+)"`).FindAllStringSubmatch(string(source), -1) {
		require.Contains(t, page, "`"+match[1]+"`")
	}
}
