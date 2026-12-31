package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/processrun"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/internal/workerprobe"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/workerapp"
	"github.com/stretchr/testify/require"
)

type processControlAgent struct{ IDs []agent.EventID }

func (a *processControlAgent) Handle(_ context.Context, e agent.Event) (agent.Effects, error) {
	if e.Kind == agent.Control {
		a.IDs = append(a.IDs, e.ID)
	}
	return agent.Effects{}, nil
}
func (a *processControlAgent) Save(context.Context) (agent.State, error) {
	b, err := json.Marshal(a.IDs)
	return agent.State{Version: 1, Bytes: b}, err
}
func (a *processControlAgent) Restore(_ context.Context, s agent.State) error {
	return json.Unmarshal(s.Bytes, &a.IDs)
}

// Extend the existing process-worker test pattern with a registered keyless
// Control agent. The child uses the shipped workerapp without a test HTTP shim.
func TestControlWorkerProcess(t *testing.T) {
	if os.Getenv("RELAIS_CONTROL_WORKER_HELPER") != "1" {
		return
	}
	ctx, cancel := processrun.Context()
	defer cancel()
	marker := 0
	for i, arg := range os.Args {
		if arg == "--" {
			marker = i + 1
			break
		}
	}
	if marker == 0 {
		t.Fatal("missing worker args")
	}
	workerprobe.SetCallbackTimeout(500 * time.Millisecond)
	err := workerapp.Run(ctx, os.Args[marker:], workerapp.Options{DefaultAgent: "control-process/v1", Agents: []workerapp.Registration{{Name: "control-process/v1", Factory: func(agent.FactoryArgs) agent.Agent { return &processControlAgent{} }}}})
	require.NoError(t, err)
}

type signalTestCluster struct {
	dir                   string // binaries and one <name>.log per process
	control               *clusterprocess.Child
	workers               []*clusterprocess.Child
	controlURL, signalURL string
	relayTwo              *clusterprocess.Child // set with a relay set
	relay, target         clusterprocess.Ready
	transport             *http.Transport
}

func startSignalTestCluster(t *testing.T, ctx context.Context, relaySet bool) signalTestCluster {
	t.Helper()
	return startSignalTestClusterStore(t, ctx, relaySet, nil)
}

// startSignalTestClusterStore lets a test place proxies between the processes
// and the dedicated Redis; store maps the Redis address to the one that the
// workers use and the one that control uses. The relays use Redis itself.
func startSignalTestClusterStore(t *testing.T, ctx context.Context, relaySet bool, store func(string) (workers, control string), controlArgs ...string) signalTestCluster {
	t.Helper()
	if testing.Short() {
		t.Skip("standalone signal/control/worker process gate")
	}
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	workersStore, controlStore := addr, addr
	if store != nil {
		workersStore, controlStore = store(addr)
	}

	dir := t.TempDir()
	for _, name := range []string{"relais-relay", "relais-control", "relais-signal"} {
		cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(dir, name), "./cmd/"+name)
		cmd.Dir = "../.."
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	manager := &clusterprocess.Manager{}
	t.Cleanup(func() { manager.Stop(false) })
	// Fresh namespace and synthetic encryption key belong to this test only.
	// Its failures are reported to the log, whatever this machine's settings are.
	env := append(os.Environ(), "RELAIS_FAILURE_REPORT=log", "RELAIS_FAILURE_REPORT_OFF_FILE="+filepath.Join(dir, "failure-report-off"),
		"RELAIS_REDIS_ADDR="+addr, "RELAIS_REDIS_PREFIX=control-process:"+filepath.Base(filepath.Dir(dir))+":", "RELAIS_WORKER_CREDENTIAL="+rand.Text(), "RELAIS_SESSIONSTORE_KEY="+strings.Repeat("00", 32))
	var extra []string // settings for the processes started next
	start := func(name string, args ...string) (*clusterprocess.Child, clusterprocess.Ready) {
		child, err := manager.Start(dir, name, append(env, extra...), args...)
		require.NoError(t, err)
		readyCtx, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		ready, err := child.Ready(readyCtx)
		require.NoError(t, err)
		return child, ready
	}
	relayArgs := []string{filepath.Join(dir, "relais-relay"), "-media", "127.0.0.1:0", "-leg", "127.0.0.1:0", "-http", "127.0.0.1:0"}
	primaryArgs := relayArgs
	if relaySet {
		primaryArgs = append(primaryArgs, "-relay-slot", "first", "-relay-lease", "first")
	}
	_, relay := start("relay", primaryArgs...)
	controlRelays := []string{"-relay", relay.HTTP}
	var relayTwo *clusterprocess.Child
	if relaySet {
		child, second := start("relay-two", append(relayArgs, "-relay-slot", "second", "-relay-lease", "second")...)
		relayTwo = child
		controlRelays = []string{"-relay", "first=" + relay.HTTP, "-relay", "second=" + second.HTTP}
	}
	controlAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	controlURL := "http://" + controlAddr
	executable, err := os.Executable()
	require.NoError(t, err)
	extra = []string{"RELAIS_CONTROL_WORKER_HELPER=1", "RELAIS_REDIS_ADDR=" + workersStore}
	sourceChild, source := start("source", executable, "-test.run=^TestControlWorkerProcess$", "--", "-name", "0", "-control", controlURL, "-media", "127.0.0.1:0", "-http", "127.0.0.1:0", "-relay-leg", relay.Leg, "-relay-media", relay.Media, "-frame-cache-off")
	targetChild, target := start("target", executable, "-test.run=^TestControlWorkerProcess$", "--", "-name", "1", "-control", controlURL, "-media", "127.0.0.1:0", "-http", "127.0.0.1:0", "-relay-leg", relay.Leg, "-relay-media", relay.Media, "-frame-cache-off")
	extra = []string{"RELAIS_REDIS_ADDR=" + controlStore}
	control, _ := start("control", append([]string{filepath.Join(dir, "relais-control"), "-http", controlAddr, "-worker", "0=" + source.HTTP, "-worker", "1=" + target.HTTP}, append(controlRelays, controlArgs...)...)...)
	signalAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	certFile := filepath.Join(dir, "signal.pem")
	signal, err := manager.Start(dir, "signal", append(env, "RELAIS_SIGNAL_TOKEN="+testToken), filepath.Join(dir, "relais-signal"), "-listen", signalAddr, "-control", controlURL, "-advertise-ips", "127.0.0.1", "-cert-out", certFile)
	require.NoError(t, err)
	readyCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	require.NoError(t, signal.WaitLog(readyCtx, "certificate_sha256="))
	pem, err := os.ReadFile(certFile)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pem))
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	t.Cleanup(transport.CloseIdleConnections)
	return signalTestCluster{dir: dir, relayTwo: relayTwo, control: control, workers: []*clusterprocess.Child{sourceChild, targetChild}, controlURL: controlURL, signalURL: "https://" + signalAddr, relay: relay, target: target, transport: transport}
}

func TestPublicHealthProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s := startSignalTestCluster(t, ctx, true)
	client := &http.Client{Transport: s.transport, Timeout: 5 * time.Second}
	require.Eventually(t, func() bool {
		resp, body := request(t, client, "GET", s.signalURL+"/health", "", "")
		return resp.StatusCode == http.StatusOK && strings.TrimSpace(body) == `{"state":"serving"}`
	}, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, privateapi.Do(ctx, http.DefaultClient, s.controlURL, "POST", "/relays/second/drain", nil, nil, controlplane.RemoteErrors))
	resp, body := request(t, client, "GET", s.signalURL+"/health", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.JSONEq(t, `{"state":"relay_redundancy_missing"}`, body)
	require.NoError(t, s.control.SignalGroup(syscall.SIGKILL))
	<-s.control.Done()
	resp, _ = request(t, client, "GET", s.signalURL+"/status", "", "")
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "the former ALB matcher accepts dead control")
	resp, body = request(t, client, "GET", s.signalURL+"/health", "", "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.JSONEq(t, `{"state":"control_unavailable"}`, body)
}

func TestRoutedControlRealProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s := startSignalTestCluster(t, ctx, false)
	client := &http.Client{Transport: authenticatedTransport{base: s.transport}, Timeout: 5 * time.Second}
	h, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: s.signalURL + "/calls", HTTPClient: client, RelayAddr: netip.MustParseAddrPort(s.relay.Media)}})
	require.NoError(t, err)
	defer h.Close()
	call, err := h.Dial(ctx, callharness.CallOptions{})
	require.NoError(t, err)
	message := agent.ControlMessage{ID: "press", Sequence: 1, Name: "ptt.start"}
	endpoint := s.signalURL + "/calls/" + call.SessionID() + "/agent/control"
	var receipt agent.ControlReceipt
	require.NoError(t, privateapi.Do(ctx, client, s.signalURL, http.MethodPost, "/calls/"+call.SessionID()+"/agent/control", message, &receipt, controlplane.RemoteErrors))
	require.NotEmpty(t, receipt.EventID)
	original := receipt.EventID
	var moved controlplane.MoveResult
	require.NoError(t, privateapi.Do(ctx, http.DefaultClient, s.controlURL, http.MethodPost, "/calls/"+call.SessionID()+"/move?to=1", nil, &moved, controlplane.RemoteErrors))
	require.Eventually(t, func() bool {
		return privateapi.Do(ctx, client, endpoint, http.MethodPost, "", message, &receipt, controlplane.RemoteErrors) == nil && receipt.Checkpointed
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, original, receipt.EventID)
	var status mediaworker.WorkerStatus
	require.NoError(t, privateapi.Do(ctx, http.DefaultClient, s.target.HTTP, http.MethodGet, "/status?agent-session="+call.SessionID(), nil, &status, mediaworker.RemoteErrors))
	require.NotNil(t, status.AgentSession)
	var ids []agent.EventID
	require.NoError(t, json.Unmarshal(status.AgentSession.App, &ids))
	require.Equal(t, []agent.EventID{original}, ids)
	_, err = call.Hangup(ctx)
	require.NoError(t, err)
}
