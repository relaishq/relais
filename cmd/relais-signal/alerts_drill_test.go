package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/controlplane"
)

// probeBound is how long each class's number may take to move in the probe's
// output after the fault. CloudWatch evaluation and notification come on top;
// the #532 paid drill measures those.
const probeBound = 30 * time.Second

// storeProxy sits between every process and the dedicated Redis, so a test
// can take the store away from the deployment without touching Redis itself.
type storeProxy struct {
	listener net.Listener
	target   string
	cut      atomic.Bool
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
}

func newStoreProxy(t *testing.T, target string) *storeProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &storeProxy{listener: listener, target: target, conns: map[net.Conn]struct{}{}}
	t.Cleanup(func() {
		_ = listener.Close()
		p.closeAll()
	})
	go p.serve()
	return p
}

func (p *storeProxy) serve() {
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		if p.cut.Load() {
			_ = client.Close()
			continue
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.track(client, server)
		go func() { _, _ = io.Copy(server, client); _ = server.Close() }()
		go func() { _, _ = io.Copy(client, server); _ = client.Close() }()
	}
}

func (p *storeProxy) track(conns ...net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range conns {
		p.conns[c] = struct{}{}
	}
}

func (p *storeProxy) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		_ = c.Close()
	}
	clear(p.conns)
}

// Cut refuses new store connections and closes the open ones.
func (p *storeProxy) Cut() {
	p.cut.Store(true)
	p.closeAll()
}

func (p *storeProxy) Restore() { p.cut.Store(false) }

type probeOutput map[string]float64

// runAlertProbe runs the shipped probe once, in dry-run mode, against control
// and returns its numbers. It fails the test on anything but numbers under the
// single Stack dimension.
func runAlertProbe(t *testing.T, ctx context.Context, controlURL, state string) probeOutput {
	t.Helper()
	parsed, err := url.Parse(controlURL)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(parsed.Host)
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, "python3", "-I", "../../deploy/aws/boot/alerts.py", "--dry-run")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "CONTROL_PRIVATE=" + host, "CONTROL_HTTP_PORT=" + port,
		"RELAIS_STACK=relais-drill", "AWS_REGION=us-east-1", "STATE_DIRECTORY=" + state}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	require.NoError(t, cmd.Run(), "the probe always exits 0: %s", stderr.String())
	require.NotContains(t, stdout.String(), host, "an address left the host")
	var payload struct {
		Namespace  string
		MetricData []struct {
			MetricName string
			Dimensions []map[string]string
			Value      float64
			Unit       string
		}
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &payload))
	require.Equal(t, "Relais", payload.Namespace)
	out := probeOutput{}
	for _, m := range payload.MetricData {
		require.Equal(t, []map[string]string{{"Name": "Stack", "Value": "relais-drill"}}, m.Dimensions)
		require.Equal(t, "Count", m.Unit)
		out[m.MetricName] = m.Value
	}
	require.Equal(t, 1.0, out["ProbeHeartbeat"])
	return out
}

// awaitProbe reruns the probe until want holds, within probeBound of the fault.
func awaitProbe(t *testing.T, ctx context.Context, controlURL, state, class string, fault time.Time, want func(probeOutput) bool) probeOutput {
	t.Helper()
	var last probeOutput
	for {
		last = runAlertProbe(t, ctx, controlURL, state)
		if want(last) {
			t.Logf("%s: probe signal after %v", class, time.Since(fault).Round(10*time.Millisecond))
			return last
		}
		require.Less(t, time.Since(fault), probeBound, "%s: probe output %v", class, last)
		time.Sleep(250 * time.Millisecond)
	}
}

// TestDefaultAlertSignalDrills drives one fault per default-alert class
// through real relay, worker, control and signal processes, and checks that
// the shipped probe's numbers move within probeBound. Failed activation is
// not part of the preview template and has no drill here.
func TestDefaultAlertSignalDrills(t *testing.T) {
	_, err := exec.LookPath("python3")
	require.NoError(t, err, "the probe drill runs the shipped Python probe")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	var proxy *storeProxy
	s := startSignalTestClusterStore(t, ctx, true, func(addr string) string {
		proxy = newStoreProxy(t, addr)
		return proxy.listener.Addr().String()
	})
	state := t.TempDir()
	start := time.Now()
	awaitProbe(t, ctx, s.controlURL, state, "baseline", start, func(o probeOutput) bool {
		return o["ControlServing"] == 1 && o["RelayRedundancy"] == 1 && o["PlaceableWorkers"] == 2 && o["StoreLeaseHealthy"] == 1
	})

	// Relay redundancy missing: one of the two relay slots stops taking calls.
	fault := time.Now()
	require.NoError(t, privateapi.Do(ctx, http.DefaultClient, s.controlURL, "POST", "/relays/second/drain", nil, nil, controlplane.RemoteErrors))
	awaitProbe(t, ctx, s.controlURL, state, "relay redundancy missing", fault, func(o probeOutput) bool {
		return o["RelayRedundancy"] == 0 && o["ControlServing"] == 1
	})

	// No placeable worker: both workers die.
	fault = time.Now()
	for _, worker := range s.workers {
		require.NoError(t, worker.SignalGroup(syscall.SIGKILL))
		<-worker.Done()
	}
	awaitProbe(t, ctx, s.controlURL, state, "no placeable worker", fault, func(o probeOutput) bool {
		return o["PlaceableWorkers"] == 0 && o["ControlServing"] == 0
	})

	// Repeated call setup failures: three offers with nowhere to go.
	baseline := runAlertProbe(t, ctx, s.controlURL, state)
	require.Equal(t, 0.0, baseline["CallSetupFailures"])
	for range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.controlURL+"/calls", strings.NewReader("v=0\r\n"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/sdp")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.GreaterOrEqual(t, resp.StatusCode, 400, "a refused call setup")
	}
	failed := runAlertProbe(t, ctx, s.controlURL, state)
	require.Equal(t, 3.0, failed["CallSetupFailures"])
	require.Equal(t, 0.0, failed["CallSetupSuccesses"])

	// Store requirement not met: the store stops answering control.
	fault = time.Now()
	proxy.Cut()
	awaitProbe(t, ctx, s.controlURL, state, "store unavailable", fault, func(o probeOutput) bool {
		v, ok := o["StoreLeaseHealthy"]
		return ok && v == 0
	})
	fault = time.Now()
	proxy.Restore()
	awaitProbe(t, ctx, s.controlURL, state, "store recovered", fault, func(o probeOutput) bool {
		return o["StoreLeaseHealthy"] == 1
	})

	// Control unavailable: only the heartbeat and ControlServing=0 remain.
	fault = time.Now()
	require.NoError(t, s.control.SignalGroup(syscall.SIGKILL))
	<-s.control.Done()
	gone := awaitProbe(t, ctx, s.controlURL, state, "control unavailable", fault, func(o probeOutput) bool {
		return o["ControlServing"] == 0
	})
	require.Equal(t, probeOutput{"ProbeHeartbeat": 1, "ControlServing": 0}, gone, "nothing else is known without control")
	client := &http.Client{Transport: s.transport, Timeout: 5 * time.Second}
	resp, body := request(t, client, "GET", s.signalURL+"/health", "", "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "the load-balancer alarm sees the same fault")
	require.JSONEq(t, `{"state":"control_unavailable"}`, body)
}
