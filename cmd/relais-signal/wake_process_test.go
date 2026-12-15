package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/stretchr/testify/require"
)

// Replay a successful create as if the caller had retained only its retry
// identity. The Pion caller consumes the answer returned by that second POST.
func replayColdAnswer(base http.RoundTripper) http.RoundTripper {
	return signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		first, err := base.RoundTrip(r)
		if err != nil || r.Method != "POST" || r.URL.Path != "/calls" || first.StatusCode != http.StatusCreated {
			return first, err
		}
		key := first.Header.Get(requestIDHeader)
		original, err := io.ReadAll(first.Body)
		_ = first.Body.Close()
		if err != nil {
			return nil, err
		}
		if key == "" {
			return nil, errors.New("missing cold retry identity")
		}
		retry := r.Clone(r.Context())
		retry.Body, err = r.GetBody()
		if err != nil {
			return nil, err
		}
		retry.Header.Set(requestIDHeader, key)
		second, err := base.RoundTrip(retry)
		if err != nil {
			return nil, err
		}
		recovered, err := io.ReadAll(second.Body)
		_ = second.Body.Close()
		if err != nil {
			return nil, err
		}
		if second.StatusCode != http.StatusCreated || second.Header.Get(requestIDHeader) != key || first.Header.Get("Location") != second.Header.Get("Location") || !bytes.Equal(original, recovered) {
			return nil, errors.New("cold retry did not recover the original call and answer")
		}
		for _, name := range []string{"Content-Type", "Relais-Relay-Change", "Relais-Media-Progress", "Relais-Retry-Deadline"} {
			if !slices.Equal(first.Header.Values(name), second.Header.Values(name)) {
				return nil, errors.New("cold retry changed " + name)
			}
		}

		second.Body = io.NopCloser(bytes.NewReader(recovered))
		return second, nil
	})
}

// The test service manager starts the real control executable on the local
// driver's request. All signaling, store and media legs are live.
func TestColdFirstCallThroughPublicSignal(t *testing.T) {
	testColdFirstCall(t, "cold")
}

func TestColdFirstCallWithBlockedUsageSink(t *testing.T) {
	testColdFirstCall(t, "usage")
}

func TestPublicCallAfterIdleWorkerExit(t *testing.T) {
	testColdFirstCall(t, "retire-worker")
}

func TestPublicCallAfterDialOutWorkerExit(t *testing.T) {
	testColdFirstCall(t, "retire-dial-out")
}

func testColdFirstCall(t *testing.T, mode string) {
	dialOut := mode == "retire-dial-out"
	export, idle := mode == "usage", mode == "retire-worker" || dialOut
	if testing.Short() {
		t.Skip("standalone activation and control processes")
	}
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("requires dedicated Redis")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	dir := t.TempDir()
	for _, name := range []string{"relais-relay", "relais-worker", "relais-control", "relais-signal"} {
		build := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(dir, name), "./cmd/"+name)
		build.Dir = "../.."
		out, err := build.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	manager := &clusterprocess.Manager{}
	defer manager.Stop(false)
	prefix := "public-wake:" + rand.Text() + ":"
	env := append(os.Environ(), "RELAIS_REDIS_ADDR="+addr, "RELAIS_REDIS_PREFIX="+prefix, "RELAIS_WORKER_CREDENTIAL="+rand.Text(), "RELAIS_SESSIONSTORE_KEY="+strings.Repeat("00", 32))
	start := func(name string, args ...string) clusterprocess.Ready {
		proc, err := manager.Start(dir, name, env, args...)
		require.NoError(t, err)
		ready, err := proc.Ready(ctx)
		require.NoError(t, err)
		return ready
	}
	relay := start("relay", filepath.Join(dir, "relais-relay"), "-http", "127.0.0.1:0", "-media", "127.0.0.1:0", "-leg", "127.0.0.1:0")
	control, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	target, err := url.Parse("http://" + control)
	require.NoError(t, err)
	workerArgs := []string{filepath.Join(dir, "relais-worker"), "-name", "0", "-control", target.String(), "-http", "127.0.0.1:0", "-media", "127.0.0.1:0", "-relay-leg", relay.Leg, "-relay-media", relay.Media, "-frame-cache-off"}
	if export || idle {
		workerArgs = append(workerArgs, "-scale-to-zero-store")
	}
	var workerURL, workerMedia string
	if idle {
		httpAddr, err := clusterprocess.FreeTCP()
		require.NoError(t, err)
		workerMedia, err = clusterprocess.FreeUDP()
		require.NoError(t, err)
		workerURL = "http://" + httpAddr
		workerArgs = append(workerArgs, "-idle-managed", "-http="+httpAddr, "-media="+workerMedia)
	} else {
		workerURL = start("worker", workerArgs...).HTTP
	}
	fixedEndpoint := workerURL
	if dialOut {
		fixedEndpoint = "dial-out"
		workerArgs = append(workerArgs, "-connect=dial-out")
	}
	var controlArgs []string
	var checkUsage func(time.Time)
	admin := redis.NewClient(&redis.Options{Addr: addr})
	defer func() { _ = admin.Close() }()
	if export {
		var sinkURL string
		fixedEndpoint, sinkURL, checkUsage = blockedUsageSink(t, addr, prefix, admin, workerURL)
		controlArgs = []string{"-scale-to-zero-store", "-durable-store", "-usage-sink", sinkURL}
	}
	if idle {
		controlArgs = []string{"-scale-to-zero-store", "-idle-quiet-interval=300ms"}
	}
	user, password := "wake-"+rand.Text(), rand.Text()
	wakeHash := prefix + "control:{control}:wake"
	require.NoError(t, admin.Do(ctx, "ACL", "SETUSER", user, "on", ">"+password, "~"+wakeHash, "+ping", "+hello", "+eval", "+evalsha", "+time", "+hgetall", "+hget", "+hmget", "+hset", "+hsetnx", "+hdel", "(+hexists ~"+prefix+"control:{control}:creates)").Err())
	defer func() { require.NoError(t, admin.Do(context.Background(), "ACL", "DELUSER", user).Err()) }()
	// Stand in for systemd's idempotent start-unit operation on hosts without
	// a service manager. A launch for an unreserved generation must fail.
	var starts atomic.Int32
	var startUnit sync.Once
	var startErr error
	var workerMu sync.Mutex
	var workerChild *clusterprocess.Child
	var workerStarts int
	workerAt := func() (*clusterprocess.Child, int) {
		workerMu.Lock()
		defer workerMu.Unlock()
		return workerChild, workerStarts
	}
	supervisor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generation, err := admin.HGet(r.Context(), wakeHash, "generation").Result()
		if err != nil || generation == "" || r.Method != "POST" {
			http.Error(w, "unreserved start", http.StatusConflict)
			return
		}
		if idle && r.URL.Path == "/relais-worker@0.service" {
			workerMu.Lock()
			defer workerMu.Unlock()
			if workerChild != nil {
				select {
				case <-workerChild.Done():
				default:
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			child, err := manager.Start(dir, fmt.Sprintf("worker-%d", workerStarts), env, workerArgs...)
			if err != nil {
				http.Error(w, "worker start failed", http.StatusServiceUnavailable)
				return
			}
			workerChild = child
			workerStarts++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/relais-control@"+generation+".service" {
			http.Error(w, "unknown unit", http.StatusConflict)
			return
		}
		startUnit.Do(func() {
			starts.Add(1)
			args := []string{filepath.Join(dir, "relais-control"), "-http", control, "-relay", relay.HTTP, "-worker", "0=" + fixedEndpoint}
			_, startErr = manager.Start(dir, "control", env, append(args, controlArgs...)...)
		})
		if startErr != nil {
			http.Error(w, "control start failed", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer supervisor.Close()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte(`#!/bin/sh
set -eu
[ "$1" = start ] && [ "$2" = --no-block ] && [ "$3" = --no-ask-password ] && [ "$4" = -- ]
shift 4
for unit do
  curl --noproxy '*' --silent --fail --request POST "`+supervisor.URL+`/$unit"
done
`), 0700))
	// Keep the socket path under the platform sockaddr_un size limit.
	sockDir, err := os.MkdirTemp("", "rw-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.Remove(sockDir)) })
	socket := filepath.Join(sockDir, "wake.sock")
	activateArgs := []string{filepath.Join(dir, "relais-control"), "activate", "-socket", socket}
	if idle {
		activateArgs = append(activateArgs, "-idle-worker=0")
	}
	_, err = manager.Start(dir, "activate", []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "RELAIS_REDIS_ADDR=" + addr, "RELAIS_REDIS_PREFIX=" + prefix, "RELAIS_REDIS_USERNAME=" + user, "RELAIS_REDIS_PASSWORD=" + password}, activateArgs...)
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, err := os.Stat(socket); return err == nil }, 5*time.Second, 20*time.Millisecond)
	signalAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	certPath := filepath.Join(dir, "signal.pem")
	signal, err := manager.Start(dir, "signal", []string{"RELAIS_SIGNAL_TOKEN=" + testToken}, filepath.Join(dir, "relais-signal"),
		"-listen", signalAddr, "-control", target.String(), "-activation-socket", socket, "-advertise-ips", "127.0.0.1", "-cert-out", certPath)
	require.NoError(t, err)
	require.NoError(t, signal.WaitLog(ctx, "certificate_sha256="))
	cert, err := os.ReadFile(certPath)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(cert))
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: replayColdAnswer(authenticatedTransport{base: transport})}
	publicURL := "https://" + signalAddr
	// With the real launcher reachable, health cannot reserve a wake or start a unit.
	health, body := request(t, &http.Client{Transport: transport, Timeout: 5 * time.Second}, "GET", publicURL+"/health", "", "")
	require.Equal(t, http.StatusServiceUnavailable, health.StatusCode)
	require.JSONEq(t, `{"state":"control_unavailable"}`, body)
	// A ready relay and worker already send maintenance traffic to stopped control.
	// Raw media to the actual relay and non-call HTTP must also leave Redis empty.
	packet, err := net.Dial("udp4", relay.Media)
	require.NoError(t, err)
	_, err = packet.Write([]byte("unrecognized media"))
	require.NoError(t, err)
	require.NoError(t, packet.Close())
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/status", 502}, {"POST", "/private/workers/0/heartbeat", 404}, {"GET", "/usage", 404}, {"POST", "/usage", 404}, {"GET", "/calls", 405}, {"POST", "/calls?bad=1", 400},
	} {
		resp, _ := request(t, client, tc.method, publicURL+tc.path, "", testToken)
		require.Equal(t, tc.status, resp.StatusCode, tc.path)
	}
	require.Zero(t, admin.Exists(ctx, wakeHash).Val())
	require.Zero(t, starts.Load())
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: publicURL + "/calls", HTTPClient: client, RelayAddr: netip.MustParseAddrPort(relay.Media)}})
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()
	dialCtx, stop := context.WithTimeout(ctx, 12*time.Second)
	defer stop()
	call, err := h.Dial(dialCtx, callharness.CallOptions{})
	dialComplete := time.Now()
	require.NoError(t, err)
	require.EqualValues(t, 1, starts.Load())
	mediaCtx := ctx
	if export {
		mediaCtx = dialCtx
	}
	require.NoError(t, call.SendMedia(mediaCtx, 300*time.Millisecond))
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.Len(t, report.Tracks, 1)
	require.Equal(t, "audio", report.Tracks[0].Kind)
	require.Positive(t, report.Tracks[0].Packets)
	require.Zero(t, report.Tracks[0].UnmatchedPayloads)
	require.Zero(t, report.DecryptionFailures.Total())
	if checkUsage != nil {
		checkUsage(dialComplete)
	}
	if idle {
		first, count := workerAt()
		require.Equal(t, 1, count)
		select {
		case <-first.Done():
			require.NoError(t, first.Err())
		case <-time.After(10 * time.Second):
			t.Fatal("worker did not exit after the first call")
		}
		retirement := prefix + "control:{control}:retirement"
		require.True(t, admin.HExists(ctx, retirement, "worker:0").Val())
		generation, err := admin.HGet(ctx, wakeHash, "generation").Result()
		require.NoError(t, err)
		// Deliver an already queued start after the old unit has exited. It
		// must exit without binding either retained address under this proposal.
		stale, err := manager.Start(dir, "delayed-start", env, workerArgs...)
		require.NoError(t, err)
		select {
		case <-stale.Done():
			require.NoError(t, stale.Err())
		case <-time.After(3 * time.Second):
			t.Fatal("queued start resurrected an idle worker")
		}
		wakeCtx, stopWake := context.WithTimeout(ctx, 12*time.Second)
		defer stopWake()
		next, err := h.Dial(wakeCtx, callharness.CallOptions{})
		require.NoError(t, err)
		second, count := workerAt()
		require.Equal(t, 2, count)
		require.NotEqual(t, first.PID(), second.PID())
		ready, err := second.Ready(ctx)
		require.NoError(t, err)
		require.Equal(t, workerURL, ready.HTTP)
		require.Equal(t, workerMedia, ready.Media)
		require.Equal(t, generation, admin.HGet(ctx, wakeHash, "generation").Val())
		require.Zero(t, admin.HLen(ctx, retirement).Val())
		require.NoError(t, next.SendMedia(wakeCtx, 300*time.Millisecond))
		returned, err := next.Hangup(wakeCtx)
		require.NoError(t, err)
		require.Len(t, returned.Tracks, 1)
		require.Positive(t, returned.Tracks[0].Packets)
		require.Zero(t, returned.Tracks[0].UnmatchedPayloads)
		require.Zero(t, returned.DecryptionFailures.Total())

		manager.Stop(false)
		<-second.Done()
		listener, err := net.Listen("tcp", strings.TrimPrefix(workerURL, "http://"))
		require.NoError(t, err)
		require.NoError(t, listener.Close())
		packet, err := net.ListenPacket("udp", workerMedia)
		require.NoError(t, err)
		require.NoError(t, packet.Close())
		_, err = os.Stat(socket)
		require.ErrorIs(t, err, os.ErrNotExist)
		return
	}
	require.Equal(t, []string{"generation"}, admin.HKeys(ctx, wakeHash).Val(), "control settled the wake")
}
