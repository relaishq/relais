package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/supportbundle"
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
	flow     sync.RWMutex // held for writing while the proxy forwards nothing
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
		go p.forward(server, client)
		go p.forward(client, server)
	}
}

func (p *storeProxy) forward(dst, src net.Conn) {
	defer func() { _ = dst.Close() }()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			p.flow.RLock()
			_, writeErr := dst.Write(buf[:n])
			p.flow.RUnlock()
			err = errors.Join(err, writeErr)
		}
		if err != nil {
			return
		}
	}
}

// Stall keeps every connection open and forwards nothing until resume, as a
// firewall that drops packets does: held bytes arrive later, like retransmits.
// Only the first call of resume acts, so a test can also defer it.
func (p *storeProxy) Stall() (resume func()) {
	p.flow.Lock()
	return sync.OnceFunc(p.flow.Unlock)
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

// drillBundle writes a support bundle from the processes' real logs, their
// recorded process IDs and control's live status, and returns it.
func drillBundle(t *testing.T, ctx context.Context, s signalTestCluster) string {
	t.Helper()
	state := t.TempDir()
	files := map[string]string{"config": "bin=" + s.dir + "\n", "pids": fmt.Sprintf("control|%d|\n", s.control.PID()),
		"secrets/sessionstore.key": "key-value", "secrets/worker.credential": "credential-value", "secrets/signal.token": testToken}
	for _, name := range []string{"control.log", "source.log", "target.log"} {
		logged, err := os.ReadFile(filepath.Join(s.dir, name))
		require.NoError(t, err)
		files["logs/"+name] = string(logged)
	}
	for path, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(state, path)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(state, path), []byte(content), 0o600))
	}
	out := filepath.Join(state, "bundle.txt")
	_, err := supportbundle.Write(ctx, supportbundle.Config{Role: "control", State: state, Control: s.controlURL, Since: time.Hour, Output: out})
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

// placeCall posts offer as a caller that follows the API: on pending it sends
// the identical message again with the same request ID.
func placeCall(t *testing.T, client *http.Client, s signalTestCluster, offer, id string) (*http.Response, string) {
	t.Helper()
	for range 20 {
		resp, body := postOffer(t, client, s, offer, id)
		if !strings.Contains(body, `"pending"`) {
			return resp, body
		}
		id = resp.Header.Get(requestIDHeader)
		time.Sleep(100 * time.Millisecond)
	}
	require.Fail(t, "the call never settled")
	return nil, ""
}

// postOffer sends one create and does not come back for a pending result.
func postOffer(t *testing.T, client *http.Client, s signalTestCluster, offer, id string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.signalURL+"/calls", strings.NewReader(offer))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/sdp")
	if id != "" {
		req.Header.Set(requestIDHeader, id)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp, string(body)
}

// TestDefaultAlertSignalDrills drives one real fault per default-alert class
// through relay, worker, control and signal processes. For each fault the
// shipped probe's numbers must reach exactly the expected set within
// probeBound, and the support bundle must name the cause. Some faults also
// belong to the control alarm, because calls cannot start: a lost store and no
// placeable worker. Two classes have no drill here: a stopped probe needs systemd, so
// deploy/aws/tests/boot-test.py stops the shipped timer, and failed activation
// is not part of the preview template.
func TestDefaultAlertSignalDrills(t *testing.T) {
	_, err := exec.LookPath("python3")
	require.NoError(t, err, "the probe drill runs the shipped Python probe")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	var workersStore, controlStore *storeProxy
	s := startSignalTestClusterStore(t, ctx, true, func(addr string) (workers, control string) {
		workersStore, controlStore = newStoreProxy(t, addr), newStoreProxy(t, addr)
		return workersStore.listener.Addr().String(), controlStore.listener.Addr().String()
	}, "-worker-call-cap", "1")
	state := t.TempDir()
	// numbers is what the probe must publish now. Each fault changes only its
	// own numbers in it.
	numbers := probeOutput{"ProbeHeartbeat": 1, "ControlServing": 1, "RelayRedundancy": 1, "PlaceableWorkers": 2, "StoreLeaseHealthy": 1, "CallSetupCountKnown": 0}
	await := func(class string, fault time.Time) {
		t.Helper()
		awaitProbe(t, ctx, s.controlURL, state, class, fault, func(o probeOutput) bool { return maps.Equal(o, numbers) })
	}
	// named waits, because control writes its failure reports after the fact.
	named := func(lines ...string) {
		t.Helper()
		for deadline := time.Now().Add(probeBound); ; time.Sleep(100 * time.Millisecond) {
			bundle := drillBundle(t, ctx, s)
			missing := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return strings.Contains(bundle, line) })
			if len(missing) == 0 {
				return
			}
			require.True(t, time.Now().Before(deadline), "the support bundle does not have %q", missing)
		}
	}
	await("baseline", time.Now())

	offerSDP, err := os.ReadFile("../../pkg/callharness/testdata/chrome-offer.sdp")
	require.NoError(t, err)
	offer := string(offerSDP)
	caller := &http.Client{Transport: authenticatedTransport{base: s.transport}, Timeout: 10 * time.Second}

	// Repeated call setup failures: the workers alone lose the store. In the
	// first call its packets are dropped: control's request to the worker times
	// out as the worker's own store timeout ends, so the caller can get pending.
	// It never comes back, and its failure counts all the same. In the others the
	// connections are closed and the first answer is final. A replay is not
	// counted again.
	fault := time.Now()
	resumeWorkers := workersStore.Stall()
	defer resumeWorkers()
	resp, body := postOffer(t, caller, s, offer, "")
	t.Logf("the caller that never comes back got %d: %s", resp.StatusCode, body)
	require.Regexp(t, `"(pending|create_failed)"`, body)
	resumeWorkers()
	workersStore.Cut()
	for range 4 {
		resp, body := placeCall(t, caller, s, offer, "")
		require.Equal(t, http.StatusConflict, resp.StatusCode, body)
		require.Contains(t, body, `"create_failed"`)
		id := resp.Header.Get(requestIDHeader)
		require.NotEmpty(t, id)
		resp, body = placeCall(t, caller, s, offer, id)
		require.Equal(t, http.StatusConflict, resp.StatusCode, body)
		require.Contains(t, body, `"create_failed"`, "a replay gets the first answer")
		require.Equal(t, id, resp.Header.Get(requestIDHeader))
	}
	numbers["CallSetupFailures15m"] = 5
	await("call setup failures", fault)
	named("warning: call setup failed reason=create_failed worker=", "warning: session create failed reason=store")
	workersStore.Restore()

	// Every worker full: two calls through the public signal path take both
	// slots and the third is refused. The saved refusal period is 15 minutes
	// old, so the real refusal takes the number to the alarm's threshold.
	var calls []string
	for range 2 {
		resp, body := placeCall(t, caller, s, offer, "")
		require.Equal(t, http.StatusCreated, resp.StatusCode, body)
		calls = append(calls, resp.Header.Get("Location"))
	}
	healthy := state
	state = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(state, "refusals.json"), fmt.Appendf(nil,
		`{"at": %d, "start": 0, "refused": 0, "placed": 2, "active": 1, "since_first": 900, "since_last": 60, "room": 0}`, time.Now().Unix()), 0o600))
	require.True(t, runAlertProbe(t, ctx, s.controlURL, state).is("CapacityRefusalMinutes", 14))
	fault = time.Now()
	resp, body = placeCall(t, caller, s, offer, "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, body)
	require.Contains(t, body, `"at_capacity"`)
	numbers["CapacityRefusalMinutes"] = 15
	await("every worker full", fault)
	named(`"class":"call_refused_at_capacity"`, `"demand": 2`, `"worker_call_cap": 1`)
	state = healthy
	delete(numbers, "CapacityRefusalMinutes")
	for _, call := range calls {
		resp, body := request(t, caller, http.MethodDelete, s.signalURL+call, "", "")
		require.Less(t, resp.StatusCode, 300, body)
	}

	// Relay redundancy missing: one of the two relays stops.
	fault = time.Now()
	s.relayTwo.Stop()
	numbers["RelayRedundancy"] = 0
	await("relay redundancy missing", fault)
	named(`"class":"relay_lost"`, `"lost": true`)

	// Store requirement not met: control alone loses the store, with dropped
	// packets. It also stops serving, and what it knows of workers and relays
	// is stale: those numbers are left out, which their alarms ignore.
	fault = time.Now()
	resumeControl := controlStore.Stall()
	defer resumeControl()
	numbers["StoreLeaseHealthy"], numbers["ControlServing"] = 0, 0
	delete(numbers, "PlaceableWorkers")
	delete(numbers, "RelayRedundancy")
	await("store unavailable", fault)
	named(`"class":"control_store_unavailable"`)
	fault = time.Now()
	resumeControl()
	numbers["StoreLeaseHealthy"], numbers["ControlServing"] = 1, 1
	numbers["PlaceableWorkers"], numbers["RelayRedundancy"] = 2, 0
	await("store recovered", fault)

	// One of two workers dies: this adds no number that reaches a threshold.
	fault = time.Now()
	require.NoError(t, s.workers[0].SignalGroup(syscall.SIGKILL))
	<-s.workers[0].Done()
	numbers["PlaceableWorkers"] = 1
	await("one worker lost", fault)
	named(`"class":"worker_declared_dead"`, `"dead": true`)

	// No placeable worker: the last one is stopped, as systemctl stop does.
	// Control reports only this, so relay redundancy is left out.
	fault = time.Now()
	s.workers[1].Stop()
	numbers["PlaceableWorkers"], numbers["ControlServing"] = 0, 0
	delete(numbers, "RelayRedundancy")
	await("no placeable worker", fault)
	named(`"ready_workers": 0`)

	// Retryable refusals are not setup failures: three valid offers through
	// the public signal path find no worker, and the count stays at 5.
	for range 3 {
		resp, body := request(t, caller, http.MethodPost, s.signalURL+"/calls", offer, "")
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "a refused call setup: %s", body)
		require.Contains(t, body, "startup_unavailable")
	}
	require.True(t, runAlertProbe(t, ctx, s.controlURL, state).is("CallSetupFailures15m", 5))

	// Control unavailable: only the heartbeat, ControlServing=0 and the unknown
	// setup count remain.
	fault = time.Now()
	s.control.Stop()
	numbers = probeOutput{"ProbeHeartbeat": 1, "ControlServing": 0, "CallSetupCountKnown": 0}
	await("control unavailable", fault)
	named(fmt.Sprintf("control pid=%d: not running", s.control.PID()))
	client := &http.Client{Transport: s.transport, Timeout: 5 * time.Second}
	resp, body = request(t, client, "GET", s.signalURL+"/health", "", "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "the load-balancer alarm sees the same fault")
	require.JSONEq(t, `{"state":"control_unavailable"}`, body)
}
