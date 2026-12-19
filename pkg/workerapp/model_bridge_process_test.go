package workerapp_test

// ADR 0021 slice 1 gates 9 and 10 as a real process: the model-bridge
// example, built with CGO_ENABLED=0, runs against each loopback fake behind
// an in-test relay and control on a dedicated Redis, with a Pion caller.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/componentcodec"
	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/opusws/opuswsfake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Gate 9 canaries: a planted key, and a vendor error whose type and code are
// each shaped like a plausible code (lowercase letters, digits, underscores).
const (
	canaryModelKey  = "sk-canary-model-key-7f3a9c41e2b8"
	canaryErrorType = "canary_type_9a2c4f71"
	canaryErrorCode = "canary_code_5e1d7b03"
)

var gate9Canaries = []string{canaryModelKey, canaryErrorType, canaryErrorCode}

// buildStatic builds a package with CGO_ENABLED=0, as a release does.
func buildStatic(t *testing.T, pkg string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), filepath.Base(pkg))
	build := exec.Command("go", "build", "-o", binary, pkg)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return binary
}

func TestModelBridgeProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("real-process model-bridge gates")
	}
	example := buildStatic(t, "../../examples/model-bridge")
	t.Run("startup-refusals", func(t *testing.T) {
		pcm := buildStatic(t, "./testdata/pcm-model-worker")
		refused := func(binary string, args []string, env []string, want string) {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, append([]string{"-name", "w0", "-control", "http://127.0.0.1:9", "-redis", "127.0.0.1:9", "-frame-cache-off"}, args...)...)
			cmd.Env = append(os.Environ(), env...)
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "startup must fail: %s", out)
			require.NotErrorIs(t, ctx.Err(), context.DeadlineExceeded, "the worker started instead of refusing: %s", out)
			require.Contains(t, string(out), want)
		}
		// Gate 10: a PCM adapter fails with codec_unsupported at startup.
		refused(pcm, []string{"-agent-split-checkpoints"}, nil, "codec_unsupported")
		// Gate 10: a model bridge without split checkpoints fails at startup.
		refused(example, nil, []string{"RELAIS_MODEL_API_KEY=" + canaryModelKey, "RELAIS_MODEL_ENDPOINT=http://127.0.0.1:9", "RELAIS_MODEL_LOOPBACK_TEST=1"},
			"model bridge requires split checkpoints")
	})
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	c := realtimetest.FixtureC(25)
	t.Run("gptlive", func(t *testing.T) {
		m := realtimetest.FixtureM(20, realtimetest.TOC20ms)
		fake, err := gptlivefake.New(gptlivefake.Options{Key: canaryModelKey, Output: m, Fault: gptlivefake.FaultErrorAfterStarted,
			ErrorType: canaryErrorType, ErrorCode: canaryErrorCode})
		require.NoError(t, err)
		t.Cleanup(fake.Close)
		runModelProcess(t, example, addr, "openai-gpt-live/v1", fake.URL, fake.Received, c, m)
	})
	t.Run("opusws", func(t *testing.T) {
		m := realtimetest.FixtureM(30, realtimetest.TOC10ms)
		fake := opuswsfake.New(opuswsfake.Options{Key: canaryModelKey, Output: m, BurstPackets: 10, BurstInterval: 50 * time.Millisecond,
			Fault: opuswsfake.FaultErrorAfterUpdated, ErrorType: canaryErrorType, ErrorCode: canaryErrorCode})
		t.Cleanup(fake.Close)
		runModelProcess(t, example, addr, "raw-opus-ws/v1", fake.URL, fake.Received, c, m)
	})
}

// lockedBuffer collects lines written from several goroutines.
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

// runModelProcess runs gate 10 (gate 1 through the process) and then
// collects every gate 9 sink and checks it for the canaries.
func runModelProcess(t *testing.T, example, addr, adapter, fakeURL string, received func() [][32]byte, c, m [][]byte) {
	token := make([]byte, 16)
	_, err := rand.Read(token)
	require.NoError(t, err)
	prefix := "model-process:" + hex.EncodeToString(token) + ":"
	storeKey := hex.EncodeToString(make([]byte, 32))
	store, err := sessionstore.NewRedis(context.Background(), storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	reports := &lockedBuffer{}
	reporter := failurereport.New(failurereport.Config{Log: log.New(reports, "", 0)})
	plane := controlplane.NewWithConfig(r, store, controlplane.Config{Failures: reporter})
	configureProcessCredential(t, plane)
	control := httptest.NewServer(plane.ProcessHandler())
	t.Cleanup(control.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	go reporter.Run(ctx)

	// The worker's whole output is its log, laid out as start.sh does so
	// the support bundle collects it.
	state := t.TempDir()
	for _, dir := range []string{"logs", "secrets"} {
		require.NoError(t, os.Mkdir(filepath.Join(state, dir), 0o700))
	}
	logPath := filepath.Join(state, "logs", "worker.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logFile.Close() })
	cmd := exec.CommandContext(ctx, example, "-name", "0", "-control", control.URL, "-relay-leg", r.WorkerAddr().String(), "-relay-media", r.PublicAddr().String(),
		"-redis", addr, "-redis-prefix", prefix, "-frame-cache-off", "-agent-split-checkpoints")
	cmd.Env = append(os.Environ(), "RELAIS_SESSIONSTORE_KEY="+storeKey, "RELAIS_MODEL_API_KEY="+canaryModelKey,
		"RELAIS_MODEL_ADAPTER="+adapter, "RELAIS_MODEL_ENDPOINT="+fakeURL, "RELAIS_MODEL_LOOPBACK_TEST=1")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = logFile
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	ready := make(chan map[string]string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			_, _ = logFile.Write(append(scanner.Bytes(), '\n'))
			var value struct{ HTTP, Media string }
			if json.Unmarshal(scanner.Bytes(), &value) == nil && value.HTTP != "" {
				ready <- map[string]string{"http": value.HTTP, "media": value.Media}
			}
		}
	}()
	go func() { done <- cmd.Wait() }()
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = cmd.Process.Kill()
			<-done
		}
	})
	var workerURL string
	select {
	case value := <-ready:
		workerURL = value["http"]
		registerProcessWorker(t, ctx, plane, r, "0", netip.MustParseAddrPort(value["media"]), plane.HTTPWorker("0", value["http"], nil))
	case err := <-done:
		stopped = true
		t.Fatalf("model-bridge exited before ready: %v", err)
	case <-ctx.Done():
		t.Fatal("model-bridge readiness timeout")
	}
	runCtx, stop := context.WithCancel(ctx)
	planeDone := make(chan struct{})
	go func() { defer close(planeDone); _ = plane.Run(runCtx) }()
	defer func() { stop(); <-planeDone }()
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: control.URL + "/calls", RelayAddr: r.PublicAddr()}})
	require.NoError(t, err)
	defer h.Close()
	call, err := h.Dial(ctx, callharness.CallOptions{RecordAudioHashes: true})
	require.NoError(t, err)
	id := call.SessionID()

	get := func(url string) []byte {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return body
	}
	model := func() *mediaworker.ModelBridgeStatus {
		var status mediaworker.WorkerStatus
		if json.Unmarshal(get(workerURL+"/status?agent-session="+id), &status) != nil || status.AgentSession == nil {
			return nil
		}
		return status.AgentSession.Model
	}

	// Gate 10: gate 1 through the process. Fixture C reaches the fake in
	// order; fixture M reaches the caller exactly.
	require.True(t, realtimetest.WaitFor(15*time.Second, func() bool { s := model(); return s != nil && s.Live }), "model session live")
	require.NoError(t, call.SendAudioPayloads(ctx, c, 20*time.Millisecond))
	wantC := realtimetest.Hashes(c)
	require.True(t, realtimetest.WaitFor(5*time.Second, func() bool { return len(received()) >= len(wantC) }), "fixture C at the fake")
	require.Empty(t, realtimetest.CompareHashes(received(), wantC), "fixture C at the fake")
	wantM := realtimetest.Hashes(m)
	require.True(t, realtimetest.WaitFor(10*time.Second, func() bool { return len(call.ReceivedAudio()) >= len(wantM) }), "fixture M at the caller")
	time.Sleep(200 * time.Millisecond)
	require.Empty(t, realtimetest.CompareHashes(call.ReceivedAudio(), wantM), "fixture M at the caller")
	status := model()
	require.NotNil(t, status)
	require.Equal(t, uint64(1), status.Generation)
	// Precondition: the canary-carrying vendor error arrived. Gate 9 checks
	// below that status shows it only as an internal code.
	require.NotEmpty(t, status.Warning, "precondition: the vendor error reached status")
	assert.Equal(t, "unknown", status.Warning)

	// Gate 9 sinks, collected while the call is live.
	sinks := map[string][]byte{}
	sinks["worker /status"] = append(get(workerURL+"/status"), get(workerURL+"/status?agent-session="+id)...)
	sinks["control /status"] = get(control.URL + "/status")
	sinks["checkpoint (decrypted)"] = checkpointBytes(t, ctx, store, id)
	sinks["store (raw Redis)"] = rawStore(t, ctx, addr, prefix)
	bundle, probe := supportBundle(t, ctx, example, state, control.URL, storeKey, cmd.Process.Pid)
	sinks["support bundle"] = bundle
	sinks["child environment"] = probe

	// A crash gives control something to report.
	stopped = true
	require.NoError(t, cmd.Process.Kill())
	<-done
	require.True(t, realtimetest.WaitFor(10*time.Second, func() bool { return strings.Contains(reports.String(), "worker_declared_dead") }), "a failure report")
	sinks["failure reports"] = []byte(reports.String())
	logs, err := os.ReadFile(logPath)
	require.NoError(t, err)
	sinks["logs"] = logs
	require.Contains(t, string(logs), "model warning", "precondition: the vendor error was logged")

	for sink, data := range sinks {
		t.Logf("gate 9 sink %s: %d bytes", sink, len(data))
		assert.NotEmpty(t, data, "gate 9: %s collected nothing", sink)
		for _, canary := range gate9Canaries {
			assert.NotContains(t, string(data), canary, "gate 9: canary in %s", sink)
		}
	}
}

// checkpointBytes reads the call's stored checkpoint through the store's
// own decryption: every component, and the host envelope decoded from the
// transport.
func checkpointBytes(t *testing.T, ctx context.Context, store sessionstore.Store, id string) []byte {
	t.Helper()
	tuple, err := store.(sessionstore.ComponentStore).ReadComponents(ctx, id)
	require.NoError(t, err)
	c := tuple.Components
	value, _, err := componentcodec.UnmarshalTransport(c.Transport)
	require.NoError(t, err)
	require.Contains(t, string(value.Host), `"model_bridge/v1"`, "precondition: the checkpoint holds the bridge state")
	return bytes.Join([][]byte{c.Setup, c.Transport, c.Work, c.History, value.Host, []byte(fmt.Sprintf("%+v", value))}, []byte("\n"))
}

// rawStore reads every value under the run's prefix as Redis holds it.
func rawStore(t *testing.T, ctx context.Context, addr, prefix string) []byte {
	t.Helper()
	client := goredis.NewClient(&goredis.Options{Addr: addr})
	defer func() { _ = client.Close() }()
	var out bytes.Buffer
	iter := client.Scan(ctx, 0, prefix+"*", 0).Iterator()
	for iter.Next(ctx) {
		key := iter.Val()
		out.WriteString(key + "\n")
		kind, err := client.Type(ctx, key).Result()
		require.NoError(t, err)
		var value any
		switch kind {
		case "string":
			value, err = client.Get(ctx, key).Result()
		case "hash":
			value, err = client.HGetAll(ctx, key).Result()
		case "set":
			value, err = client.SMembers(ctx, key).Result()
		case "zset":
			value, err = client.ZRangeWithScores(ctx, key, 0, -1).Result()
		case "list":
			value, err = client.LRange(ctx, key, 0, -1).Result()
		case "stream":
			value, err = client.XRange(ctx, key, "-", "+").Result()
		default:
			err = fmt.Errorf("unexpected type %s", kind)
		}
		require.NoError(t, err)
		fmt.Fprintf(&out, "%v\n", value)
	}
	require.NoError(t, iter.Err())
	return out.Bytes()
}

// supportBundle lays out a local topology state directory around the
// running worker and collects a bundle with the example binary in another
// process. Its environment carries the model key, as an operator shell
// might. worker_bin is a probe the bundle runs with -version as its child;
// the probe writes its environment.
func supportBundle(t *testing.T, ctx context.Context, example, state, controlURL, storeKey string, pid int) (bundle, probeEnv []byte) {
	t.Helper()
	probeOut := filepath.Join(state, "probe.env")
	probe := filepath.Join(state, "probe")
	require.NoError(t, os.WriteFile(probe, []byte("#!/bin/sh\nenv > '"+probeOut+"'\necho probe-version\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(state, "config"), []byte("port_base=25700\nagent=model\nworker_bin="+probe+"\n"), 0o600))
	for name, value := range map[string]string{"sessionstore.key": storeKey, "worker.credential": os.Getenv("RELAIS_WORKER_CREDENTIAL"), "signal.token": "gate9-signal-token"} {
		require.NoError(t, os.WriteFile(filepath.Join(state, "secrets", name), []byte(value), 0o600))
	}
	started, err := exec.CommandContext(ctx, "ps", "-p", fmt.Sprint(pid), "-o", "lstart=").Output()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(state, "pids"), []byte(fmt.Sprintf("worker|%d|%s|%s\n", pid, strings.TrimSpace(string(started)), example)), 0o600))
	out := filepath.Join(state, "bundle.txt")
	cmd := exec.CommandContext(ctx, example, "support-bundle", "-state", state, "-control", controlURL, "-o", out)
	cmd.Env = append(os.Environ(), "RELAIS_MODEL_API_KEY="+canaryModelKey)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	bundle, err = os.ReadFile(out)
	require.NoError(t, err)
	require.Contains(t, string(bundle), "model warning", "precondition: the bundle holds the worker log")
	require.Contains(t, string(bundle), "worker pid=", "precondition: the bundle read the worker's arguments")
	probeEnv, err = os.ReadFile(probeOut)
	require.NoError(t, err, "the bundle ran its child")
	require.Contains(t, string(probeEnv), "LC_ALL=C", "precondition: the probe ran as the bundle's child")
	return append(bundle, output...), probeEnv
}
