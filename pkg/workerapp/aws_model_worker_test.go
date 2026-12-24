package workerapp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// The AWS template's own boot scripts start the model-bridge example from an
// owner secret. The boot smoke call opens no model session, which the vendor
// would bill, and a caller's audio then reaches the model over TCP.
func TestAWSTemplateStartsModelBridge(t *testing.T) {
	if testing.Short() {
		t.Skip("real worker process")
	}
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	fake, err := gptlivefake.New(gptlivefake.Options{Key: canaryModelKey, ICETCP: true, NoUDP: true})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	prefix := fmt.Sprintf("aws-model:%d:", time.Now().UnixNano())
	store, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	plane := controlplane.NewWithConfig(r, store, controlplane.Config{})
	configureProcessCredential(t, plane)
	control := httptest.NewServer(plane.ProcessHandler())
	t.Cleanup(control.Close)
	controlURL, err := url.Parse(control.URL)
	require.NoError(t, err)

	// prepare.py writes worker.env from the generated secrets and the owner's.
	dir := t.TempDir()
	write := func(name string, value any) string {
		data, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o600))
		return filepath.Join(dir, name)
	}
	owner, err := json.Marshal(map[string]string{"RELAIS_MODEL_API_KEY": canaryModelKey, "RELAIS_MODEL_ENDPOINT": fake.URL, "RELAIS_MODEL_ICE_TCP": "1"})
	require.NoError(t, err)
	zeros := strings.Repeat("0", 64)
	config := write("node.json", map[string]any{"components": []string{"worker"}, "workerSecret": "owner",
		"secrets": map[string]string{"worker": "generated", "registration": "generated", "snapshot": "generated"}})
	prepare := exec.CommandContext(ctx, "python3", "../../deploy/aws/boot/prepare.py", config, dir)
	prepare.Env = processEnv(t, "RELAIS_TEST_SECRET_FILE="+write("secrets.json", map[string]string{"owner": string(owner), "generated": zeros}))
	out, err := prepare.CombinedOutput()
	require.NoError(t, err, "%s", out)
	workerEnv, err := os.ReadFile(filepath.Join(dir, "worker.env"))
	require.NoError(t, err)

	// run.sh starts the worker with node.env's names, then worker.env.
	require.NoError(t, os.Rename(buildStatic(t, "../../examples/model-bridge"), filepath.Join(dir, "relais-worker")))
	worker := exec.CommandContext(ctx, "bash", "../../deploy/aws/boot/run.sh", "worker")
	settings := []string{"RELAIS_REDIS_ADDR=" + addr, "RELAIS_REDIS_PREFIX=" + prefix, "WORKER_NAME=0", "WORKER_AGENT=model",
		"NODE_PRIVATE=127.0.0.1", "WORKER_HTTP_PORT=0", "WORKER_MEDIA_PORT=0",
		"RELAY_PRIVATE=127.0.0.1", fmt.Sprint("RELAY_LEG_PORT=", r.WorkerAddr().Port()),
		"RELAY_PUBLIC=127.0.0.1", fmt.Sprint("RELAY_MEDIA_PORT=", r.PublicAddr().Port()),
		"CONTROL_PRIVATE=127.0.0.1", "CONTROL_HTTP_PORT=" + controlURL.Port()}
	worker.Env = processEnv(t, append(settings, strings.Fields(string(workerEnv))...)...)
	// Test fixture only: this Redis has no password, control has its own
	// credential, and the fake model is on loopback.
	worker.Env = append(worker.Env, "RELAIS_BIN_DIR="+dir, "RELAIS_REDIS_USERNAME=", "RELAIS_REDIS_PASSWORD=",
		"RELAIS_WORKER_CREDENTIAL="+os.Getenv("RELAIS_WORKER_CREDENTIAL"), "RELAIS_MODEL_LOOPBACK_TEST=1")
	worker.Stderr = t.Output()
	stdout, err := worker.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, worker.Start())
	t.Cleanup(func() { cancel(); _ = worker.Wait() })
	var ready struct{ HTTP, Media string }
	lines := bufio.NewScanner(stdout)
	for ready.HTTP == "" && lines.Scan() {
		_ = json.Unmarshal(lines.Bytes(), &ready)
	}
	require.NotEmpty(t, ready.HTTP, "the worker exited before it was ready")
	registerProcessWorker(t, ctx, plane, r, "0", netip.MustParseAddrPort(ready.Media), plane.HTTPWorker("0", ready.HTTP, nil))
	planeDone := make(chan struct{})
	go func() { defer close(planeDone); _ = plane.Run(ctx) }()
	defer func() { cancel(); <-planeDone }()

	workerURL, err := url.Parse(ready.HTTP)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(workerURL.Host)
	require.NoError(t, err)
	smokeEnv := filepath.Join(dir, "node.env")
	require.NoError(t, os.WriteFile(smokeEnv, []byte(strings.Replace(strings.Join(settings, "\n"), "WORKER_HTTP_PORT=0", "WORKER_HTTP_PORT="+port, 1)), 0o600))
	out, err = exec.CommandContext(ctx, "python3", "../../deploy/aws/boot/worker_smoke.py", smokeEnv).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "answered the Opus offer with agent model")

	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: control.URL + "/calls", RelayAddr: r.PublicAddr()}})
	require.NoError(t, err)
	defer h.Close()
	call, err := h.Dial(ctx, callharness.CallOptions{})
	require.NoError(t, err)
	audio := realtimetest.FixtureC(25)
	require.NoError(t, call.SendAudioPayloads(ctx, audio, 20*time.Millisecond))
	require.True(t, realtimetest.WaitFor(15*time.Second, func() bool { return len(fake.Received()) > 0 }), "the caller's audio reaches the model")
	require.Equal(t, "prflx tcp", fake.Path(1), "the model leg uses TCP")
	require.Equal(t, 1, fake.Requests(), "only the caller's call opened a model session, not the smoke call")
}
