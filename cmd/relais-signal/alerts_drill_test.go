package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/supportbundle"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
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
		if err != nil || !p.admit(client, server) {
			_ = client.Close()
			if server != nil {
				_ = server.Close()
			}
			continue
		}
		go func() { _, _ = io.Copy(server, client); _ = server.Close() }()
		go func() { _, _ = io.Copy(client, server); _ = client.Close() }()
	}
}

// admit tracks a dialed pair unless a cut began during the dial. The check is
// under the same lock as Cut's close, so no pair outlives a cut.
func (p *storeProxy) admit(conns ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cut.Load() {
		return false
	}
	for _, c := range conns {
		p.conns[c] = struct{}{}
	}
	return true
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
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut.Store(true)
	for c := range p.conns {
		_ = c.Close()
	}
	clear(p.conns)
}

func (p *storeProxy) Restore() { p.cut.Store(false) }

type probeOutput map[string]float64

// is reports whether the probe published name with exactly want. A missing
// number is unknown, never zero.
func (o probeOutput) is(name string, want float64) bool {
	got, ok := o[name]
	return ok && got == want
}

// runAlertProbe runs the shipped probe once, in dry-run mode, against control
// and returns its numbers. It fails the test on anything but numbers under the
// single Stack dimension.
func runAlertProbe(t *testing.T, ctx context.Context, controlURL, state string) probeOutput {
	t.Helper()
	parsed, err := url.Parse(controlURL)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(parsed.Host)
	require.NoError(t, err)
	// A dry run never writes its history in state, so the call setup count is
	// the total since control started. Control is minutes old here, so the
	// 15-minute count is incomplete: it appears only at the alarm's threshold.
	cmd := exec.CommandContext(ctx, "python3", "-I", "-B", "../../deploy/aws/boot/alerts.py", "--dry-run")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "CONTROL_PRIVATE=" + host, "CONTROL_HTTP_PORT=" + port,
		"RELAIS_STACK=relais-drill", "AWS_REGION=us-east-1", "STATE_DIRECTORY=" + state, "RELAY_TWO_PRIVATE=" + host}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	require.NoError(t, cmd.Run(), "the probe always exits 0: %s", stderr.String())
	require.NotContains(t, stdout.String(), host, "an address left the host")
	var payload struct {
		Namespace  string
		MetricData []struct {
			MetricName string
			Dimensions []map[string]string
			Value      *float64 // nil when the probe left Value out
			Unit       string
		}
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &payload))
	require.Equal(t, "Relais", payload.Namespace)
	out := probeOutput{}
	for _, m := range payload.MetricData {
		require.Equal(t, []map[string]string{{"Name": "Stack", "Value": "relais-drill"}}, m.Dimensions)
		require.Equal(t, "Count", m.Unit)
		require.NotNil(t, m.Value, "%s has no value", m.MetricName)
		out[m.MetricName] = *m.Value
	}
	require.True(t, out.is("ProbeHeartbeat", 1))
	return out
}

// pollProbe reruns the probe until want holds. A sample that finishes after
// bound does not count, even when it matches.
func pollProbe(run func() probeOutput, want func(probeOutput) bool, fault time.Time, bound, interval time.Duration) (probeOutput, bool) {
	for {
		last := run()
		if time.Since(fault) > bound {
			return last, false
		}
		if want(last) {
			return last, true
		}
		time.Sleep(interval)
	}
}

// awaitProbe requires want to hold within probeBound of the fault.
func awaitProbe(t *testing.T, ctx context.Context, controlURL, state, class string, fault time.Time, want func(probeOutput) bool) probeOutput {
	t.Helper()
	last, ok := pollProbe(func() probeOutput { return runAlertProbe(t, ctx, controlURL, state) }, want, fault, probeBound, 250*time.Millisecond)
	require.True(t, ok, "%s: no matching probe output within %v; last %v", class, probeBound, last)
	t.Logf("%s: probe signal after %v", class, time.Since(fault).Round(10*time.Millisecond))
	return last
}

// controlBundle writes a support bundle from control's real log and returns it.
func controlBundle(t *testing.T, ctx context.Context, s signalTestCluster) string {
	t.Helper()
	logged, err := os.ReadFile(filepath.Join(s.dir, "control.log"))
	require.NoError(t, err)
	state := t.TempDir()
	for path, content := range map[string]string{"config": "bin=" + s.dir + "\n", "logs/control.log": string(logged),
		"secrets/sessionstore.key": "key-value", "secrets/worker.credential": "credential-value", "secrets/signal.token": testToken} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(state, path)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(state, path), []byte(content), 0o600))
	}
	out := filepath.Join(state, "bundle.txt")
	_, err = supportbundle.Write(ctx, supportbundle.Config{Role: "control", State: state, Control: s.controlURL, Since: time.Hour, Output: out})
	require.NoError(t, err)
	bundle, err := os.ReadFile(out)
	require.NoError(t, err)
	return string(bundle)
}

// The drill's checks fail on a missing number and on a late match.
func TestAlertProbeChecksNeedPresenceAndTime(t *testing.T) {
	require.False(t, probeOutput{}.is("RelayRedundancy", 0), "missing is not zero")
	require.True(t, probeOutput{"RelayRedundancy": 0}.is("RelayRedundancy", 0))
	missing := func() probeOutput { return probeOutput{"ProbeHeartbeat": 1, "ControlServing": 1} }
	zero := func(o probeOutput) bool { return o.is("PlaceableWorkers", 0) }
	_, ok := pollProbe(missing, zero, time.Now(), 50*time.Millisecond, time.Millisecond)
	require.False(t, ok, "a phase whose number is missing fails")
	late := func() probeOutput { time.Sleep(20 * time.Millisecond); return probeOutput{"PlaceableWorkers": 0} }
	_, ok = pollProbe(late, zero, time.Now(), 10*time.Millisecond, time.Millisecond)
	require.False(t, ok, "a match after the bound fails")
	_, ok = pollProbe(late, zero, time.Now(), time.Second, time.Millisecond)
	require.True(t, ok)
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
	}, "-worker-call-cap", "1")
	state := t.TempDir()
	start := time.Now()
	baseline := awaitProbe(t, ctx, s.controlURL, state, "baseline", start, func(o probeOutput) bool {
		return o.is("ControlServing", 1) && o.is("RelayRedundancy", 1) && o.is("PlaceableWorkers", 2) && o.is("StoreLeaseHealthy", 1) &&
			o.is("CallSetupCountKnown", 0)
	})
	require.Len(t, baseline, 6, "every state is known, and an incomplete setup count is left out: %v", baseline)

	// Every worker full: two calls through the public signal path take both
	// slots and the third is refused. The saved refusal period is 15 minutes
	// old, so the real refusal takes the number to the alarm's threshold. No
	// other class's number moves.
	offer, err := os.ReadFile("../../pkg/callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	caller := &http.Client{Transport: authenticatedTransport{base: s.transport}, Timeout: 10 * time.Second}
	var calls []string
	for range 2 {
		resp, body := request(t, caller, http.MethodPost, s.signalURL+"/calls", string(offer), "")
		require.Equal(t, http.StatusCreated, resp.StatusCode, body)
		calls = append(calls, resp.Header.Get("Location"))
	}
	full := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(full, "refusals.json"), fmt.Appendf(nil,
		`{"at": %d, "start": 0, "refused": 0, "placed": 2, "active": 1, "since_first": 900, "since_last": 60, "room": 0}`, time.Now().Unix()), 0o600))
	require.True(t, runAlertProbe(t, ctx, s.controlURL, full).is("CapacityRefusalMinutes", 14))
	fault := time.Now()
	resp, body := request(t, caller, http.MethodPost, s.signalURL+"/calls", string(offer), "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, body)
	require.Contains(t, body, `"at_capacity"`)
	refused := awaitProbe(t, ctx, s.controlURL, full, "every worker full", fault, func(o probeOutput) bool {
		return o.is("CapacityRefusalMinutes", 15)
	})
	delete(refused, "CapacityRefusalMinutes")
	require.Equal(t, baseline, refused, "no other alarm sees a full deployment")
	for _, call := range calls {
		resp, body := request(t, caller, http.MethodDelete, s.signalURL+call, "", "")
		require.Less(t, resp.StatusCode, 300, body)
	}

	// Repeated call setup failures: refusals stored as each call's outcome.
	// Signal rejects an offer no worker supports before control sees it, so
	// these go to control's reserved-call API, the hop signal itself uses. A
	// same-ID retry replays the stored refusal and is not counted again.
	fault = time.Now()
	for range 5 {
		call := controlplane.ReservedCall{Key: mediaworker.NewCreateKey(), Input: controlplane.CreateInput{Caller: "drill", Offer: "v=0\r\n"}, Deadline: time.Now().Add(10 * time.Second)}
		for range 2 {
			err := privateapi.Do(ctx, http.DefaultClient, s.controlURL, http.MethodPost, "/private/reserved-calls", call, nil, controlplane.RemoteErrors)
			require.ErrorIs(t, err, mediaworker.ErrUnsupportedOffer)
		}
	}
	awaitProbe(t, ctx, s.controlURL, state, "call setup failures", fault, func(o probeOutput) bool {
		return o.is("CallSetupFailures15m", 5)
	})
	require.Contains(t, controlBundle(t, ctx, s), "warning: call setup failed reason=unsupported worker=", "the support bundle names the cause")

	// Relay redundancy missing: one of the two relay slots stops taking calls.
	fault = time.Now()
	require.NoError(t, privateapi.Do(ctx, http.DefaultClient, s.controlURL, "POST", "/relays/second/drain", nil, nil, controlplane.RemoteErrors))
	awaitProbe(t, ctx, s.controlURL, state, "relay redundancy missing", fault, func(o probeOutput) bool {
		return o.is("RelayRedundancy", 0) && o.is("ControlServing", 1)
	})

	// No placeable worker: both workers die.
	fault = time.Now()
	for _, worker := range s.workers {
		require.NoError(t, worker.SignalGroup(syscall.SIGKILL))
		<-worker.Done()
	}
	awaitProbe(t, ctx, s.controlURL, state, "no placeable worker", fault, func(o probeOutput) bool {
		return o.is("PlaceableWorkers", 0) && o.is("ControlServing", 0)
	})

	// Retryable refusals are not setup failures: three valid offers through
	// the public signal path find no worker, and the count stays at 5.
	for range 3 {
		resp, body := request(t, caller, http.MethodPost, s.signalURL+"/calls", string(offer), "")
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "a refused call setup: %s", body)
		require.Contains(t, body, "startup_unavailable")
	}
	require.True(t, runAlertProbe(t, ctx, s.controlURL, state).is("CallSetupFailures15m", 5))

	// Store requirement not met: the store stops answering control.
	fault = time.Now()
	proxy.Cut()
	awaitProbe(t, ctx, s.controlURL, state, "store unavailable", fault, func(o probeOutput) bool {
		return o.is("StoreLeaseHealthy", 0)
	})
	fault = time.Now()
	proxy.Restore()
	awaitProbe(t, ctx, s.controlURL, state, "store recovered", fault, func(o probeOutput) bool {
		return o.is("StoreLeaseHealthy", 1)
	})

	// Control unavailable: only the heartbeat, ControlServing=0 and the unknown
	// setup count remain.
	fault = time.Now()
	require.NoError(t, s.control.SignalGroup(syscall.SIGKILL))
	<-s.control.Done()
	gone := awaitProbe(t, ctx, s.controlURL, state, "control unavailable", fault, func(o probeOutput) bool {
		return o.is("ControlServing", 0)
	})
	require.Equal(t, probeOutput{"ProbeHeartbeat": 1, "ControlServing": 0, "CallSetupCountKnown": 0}, gone, "nothing else is known without control")
	client := &http.Client{Transport: s.transport, Timeout: 5 * time.Second}
	resp, body = request(t, client, "GET", s.signalURL+"/health", "", "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "the load-balancer alarm sees the same fault")
	require.JSONEq(t, `{"state":"control_unavailable"}`, body)
}
