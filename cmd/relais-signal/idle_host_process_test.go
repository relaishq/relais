package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/stretchr/testify/require"
)

// twoHosts runs the documented two-host layout with real processes. The
// ingress host has signaling, activation and control and is always on. The
// media host has the idle host program, two relay members, the slot stop
// program and a worker, and can be off. Only the service managers, the
// operator's start command and the machine itself are test code.
type twoHosts struct {
	t        *testing.T
	ctx      context.Context
	dir      string
	addr     string
	prefix   string
	env      []string
	wake     string // the wake hash
	admin    *redis.Client
	manager  *clusterprocess.Manager
	harness  *callharness.Harness
	calls    attemptLog
	hostUser string   // the idle host program's store user
	hostEnv  []string // its store settings and the media host's systemctl
	runtime  string   // the relays' state directory, which survives a poweroff

	// Set these before the first call.
	linger    time.Duration
	bootTime  time.Duration
	hostStore string // the store address that the idle host program uses
	// hostStart answers the ingress systemctl for the host unit, with the lock
	// held. The default runs the operator's command and reports success.
	hostStart func() string
	// atRequest runs after the poweroff is queued. Until it returns, the machine
	// still starts units. atPoweroff runs once the machine refuses new units,
	// before it stops them.
	atRequest, atPoweroff func()

	mu       sync.Mutex
	controls map[string]*clusterprocess.Child
	units    map[string]*idleUnit
	idleHost *clusterprocess.Child
	machine  machineState
	queued   bool // the poweroff is requested, and the machine still runs
	boots    int
	asked    time.Time // the operator's command last ran
	refused  int       // its runs while the machine was stopping
}

type machineState string

const (
	machineOff      machineState = "off"
	machineBooting  machineState = "booting"
	machineOn       machineState = "on"
	machineStopping machineState = "stopping"
)

type createAttempt struct {
	status   int
	code     string
	id       string
	deadline time.Time
	sent     time.Time
}

type attemptLog struct {
	mu       sync.Mutex
	attempts []createAttempt
}

func (l *attemptLog) take() []createAttempt {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.attempts
	l.attempts = nil
	return out
}

// retryCreate is the documented caller: it repeats the identical create with
// the same request ID, one second apart, until the create key expires.
func (l *attemptLog) retryCreate(base http.RoundTripper) http.RoundTripper {
	return signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != "/calls" {
			return base.RoundTrip(r)
		}
		for {
			sent := time.Now()
			resp, err := base.RoundTrip(r)
			if err != nil {
				return nil, err
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return nil, err
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			var failure privateapi.Failure
			_ = json.Unmarshal(body, &failure)
			a := createAttempt{status: resp.StatusCode, code: failure.Code, id: resp.Header.Get(requestIDHeader), sent: sent}
			a.deadline, _ = time.Parse(time.RFC3339Nano, resp.Header.Get("Relais-Retry-Deadline"))
			l.mu.Lock()
			l.attempts = append(l.attempts, a)
			l.mu.Unlock()
			if resp.StatusCode != http.StatusServiceUnavailable || a.id == "" {
				return resp, nil
			}
			select {
			case <-r.Context().Done():
				return resp, nil
			case <-time.After(time.Second):
			}
			retry := r.Clone(r.Context())
			if retry.Body, err = r.GetBody(); err != nil {
				return nil, err
			}
			retry.Header.Set(requestIDHeader, a.id)
			r = retry
		}
	})
}

func startTwoHosts(t *testing.T) *twoHosts {
	t.Helper()
	if testing.Short() {
		t.Skip("two hosts of real processes")
	}
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("requires dedicated Redis")
	}
	d := &twoHosts{t: t, dir: t.TempDir(), addr: addr, hostStore: addr, prefix: "two-hosts:" + rand.Text() + ":",
		linger: 5 * time.Second, bootTime: time.Second, controls: map[string]*clusterprocess.Child{}, machine: machineOff}
	d.hostStart = func() string { d.askForHost(); return "0" }
	d.wake = d.prefix + "control:{control}:wake"
	var cancel context.CancelFunc
	d.ctx, cancel = context.WithTimeout(t.Context(), 4*time.Minute)
	t.Cleanup(cancel)
	for _, name := range []string{"relais-relay", "relais-worker", "relais-control", "relais-signal"} {
		build := exec.CommandContext(d.ctx, "go", "build", "-o", filepath.Join(d.dir, name), "./cmd/"+name)
		build.Dir = "../.."
		out, err := build.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	d.manager = &clusterprocess.Manager{}
	t.Cleanup(func() { d.manager.Stop(false) })
	d.admin = redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = d.admin.Close() })
	store := []string{"RELAIS_REDIS_ADDR=" + addr, "RELAIS_REDIS_PREFIX=" + d.prefix}
	d.env = append(append(os.Environ(), store...), "RELAIS_WORKER_CREDENTIAL="+rand.Text(), "RELAIS_SESSIONSTORE_KEY="+strings.Repeat("00", 32))
	port := func(free func() (string, error)) string {
		a, err := free()
		require.NoError(t, err)
		return a
	}
	control := port(clusterprocess.FreeTCP)
	relayHTTP, workerHTTP := port(clusterprocess.FreeTCP), port(clusterprocess.FreeTCP)
	relayMedia, relayLeg, workerMedia := port(clusterprocess.FreeUDP), port(clusterprocess.FreeUDP), port(clusterprocess.FreeUDP)
	var err error
	d.runtime, err = os.MkdirTemp("", "th-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(d.runtime)) })
	bin := func(name string) string { return filepath.Join(d.dir, name) }
	relay := func(name string, extra ...string) *idleUnit {
		return &idleUnit{args: append([]string{bin("relais-relay"), "-idle-managed", "-runtime-socket", filepath.Join(d.runtime, name), "-host-id", "media-host", "-http", relayHTTP, "-media", relayMedia, "-leg", relayLeg}, extra...)}
	}
	d.units = map[string]*idleUnit{
		"relais-relay@a.service": relay("a"),
		"relais-relay@b.service": relay("b", "-standby"),
		relayStopUnit: {args: []string{bin("relais-control"), "idle-relay-stop", "-slot=default",
			"-member=" + filepath.Join(d.runtime, "a"), "-member=" + filepath.Join(d.runtime, "b")}},
		"relais-worker@0.service": {args: []string{bin("relais-worker"), "-name=0", "-control=http://" + control, "-http=" + workerHTTP, "-media=" + workerMedia,
			"-relay-leg=" + relayLeg, "-relay-media=" + relayMedia, "-frame-cache-off", "-scale-to-zero-store", "-idle-managed"}},
	}

	user, password := "wake-"+rand.Text(), rand.Text()
	require.NoError(t, d.admin.Do(d.ctx, "ACL", "SETUSER", user, "on", ">"+password, "~"+d.wake, "+ping", "+hello", "+eval", "+evalsha", "+time", "+hgetall", "+hget", "+hmget", "+hset", "+hsetnx", "+hdel", "(+hexists ~"+d.prefix+"control:{control}:creates)").Err())
	t.Cleanup(func() { _ = d.admin.Do(context.Background(), "ACL", "DELUSER", user).Err() })
	ingress := d.serviceManager("ingress", func(unit string) string {
		if unit == "relais-host@media.service" {
			return d.hostStart()
		}
		generation, ok := strings.CutPrefix(unit, "relais-control@")
		generation, isUnit := strings.CutSuffix(generation, ".service")
		if !ok || !isUnit {
			return "5"
		}
		if child := d.controls[generation]; child != nil && !exited(child) {
			return "0"
		}
		child, err := d.manager.Start(d.dir, fmt.Sprintf("control-%d", len(d.controls)), d.env, bin("relais-control"), "-http="+control, "-relay=http://"+relayHTTP, "-worker=0=http://"+workerHTTP,
			"-scale-to-zero-store", "-idle-quiet-interval=2s", "-generation="+generation)
		if err != nil {
			return "1"
		}
		d.controls[generation] = child
		return "0"
	})
	d.hostUser = "idle-host-" + rand.Text()
	require.NoError(t, d.admin.Do(d.ctx, "ACL", "SETUSER", d.hostUser, "on", ">"+password, "%R~"+d.wake, "+ping", "+hmget").Err())
	t.Cleanup(func() { _ = d.admin.Do(context.Background(), "ACL", "DELUSER", d.hostUser).Err() })
	d.hostEnv = []string{"PATH=" + d.serviceManager("media", d.startMember), "RELAIS_REDIS_USERNAME=" + d.hostUser, "RELAIS_REDIS_PASSWORD=" + password, "RELAIS_REDIS_PREFIX=" + d.prefix}
	sockets, err := os.MkdirTemp("", "tw-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(sockets)) })
	socket := filepath.Join(sockets, "wake.sock")
	_, err = d.manager.Start(d.dir, "activate", append([]string{"PATH=" + ingress, "RELAIS_REDIS_USERNAME=" + user, "RELAIS_REDIS_PASSWORD=" + password}, store...),
		bin("relais-control"), "activate", "-socket="+socket, "-idle-host=media")
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, err := os.Stat(socket); return err == nil }, 5*time.Second, 20*time.Millisecond)
	signalAddr, cert := port(clusterprocess.FreeTCP), filepath.Join(d.dir, "signal.pem")
	signal, err := d.manager.Start(d.dir, "signal", []string{"RELAIS_SIGNAL_TOKEN=" + testToken}, bin("relais-signal"),
		"-listen="+signalAddr, "-control=http://"+control, "-activation-socket="+socket, "-advertise-ips=127.0.0.1", "-cert-out="+cert)
	require.NoError(t, err)
	require.NoError(t, signal.WaitLog(d.ctx, "certificate_sha256="))
	pem, err := os.ReadFile(cert)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(pem))
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	t.Cleanup(transport.CloseIdleConnections)
	d.harness, err = callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: "https://" + signalAddr + "/calls", RelayAddr: netip.MustParseAddrPort(relayMedia),
		HTTPClient: &http.Client{Transport: d.calls.retryCreate(authenticatedTransport{base: transport})}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.harness.Close()) })
	return d
}

// serviceManager stands in for one host's systemd. It returns a PATH whose
// systemctl asks start for each named unit, continues after a refused one and
// exits with the first failure, as systemctl does. "hang" never returns.
func (d *twoHosts) serviceManager(host string, start func(unit string) string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, _ = fmt.Fprint(w, start(strings.TrimPrefix(r.URL.Path, "/")))
	}))
	d.t.Cleanup(server.Close)
	path := filepath.Join(d.dir, host)
	require.NoError(d.t, os.Mkdir(path, 0700))
	require.NoError(d.t, os.WriteFile(filepath.Join(path, "systemctl"), []byte(`#!/bin/sh
set -eu
[ "$1 $2 $3 $4" = "start --no-block --no-ask-password --" ]
shift 4
result=0
for unit do
  code=$(curl --noproxy '*' --silent --fail --request POST "`+server.URL+`/$unit") || code=1
  if [ "$code" = hang ]; then exec sleep 60; fi
  if [ "$result" = 0 ]; then result=$code; fi
done
exit "$result"
`), 0700))
	return path + ":" + os.Getenv("PATH")
}

// askForHost is the operator's start command in relais-host@.service. The
// template keeps a run active for a while, and systemd joins starts to it.
func (d *twoHosts) askForHost() {
	if time.Since(d.asked) < time.Second {
		return
	}
	d.asked = time.Now()
	switch d.machine {
	case machineOff:
		d.machine = machineBooting
		d.boots++
		time.AfterFunc(d.bootTime, d.boot)
	case machineStopping:
		// A machine cannot start until it has stopped.
		d.refused++
	}
}

// boot starts the one unit that a media host enables at boot.
func (d *twoHosts) boot() {
	d.mu.Lock()
	defer d.mu.Unlock()
	child, err := d.manager.Start(d.dir, fmt.Sprintf("idle-host-%d", d.boots), append(slices.Clone(d.hostEnv), "RELAIS_REDIS_ADDR="+d.hostStore),
		filepath.Join(d.dir, "relais-control"), "idle-host", "-linger="+d.linger.String(), "-idle-relay=a", "-idle-relay=b", "-idle-relay-stop=default", "-idle-worker=0")
	if err != nil {
		return // The test has ended.
	}
	d.idleHost, d.machine = child, machineOn
}

// startMember is the media host's systemd. A stopping machine refuses starts.
func (d *twoHosts) startMember(name string) string {
	if d.machine != machineOn {
		return "1"
	}
	if name == "relais-poweroff.service" {
		if !d.queued {
			d.queued = true
			go func() {
				if d.atRequest != nil {
					d.atRequest()
				}
				d.mu.Lock()
				d.machine = machineStopping
				d.mu.Unlock()
				if d.atPoweroff != nil {
					d.atPoweroff()
				}
				d.stopMachine(syscall.SIGTERM)
			}()
		}
		return "0"
	}
	unit := d.units[name]
	if unit == nil {
		return "5"
	}
	if unit.child == nil || exited(unit.child) {
		if err := unit.start(d.manager, d.dir, name, d.env); err != nil {
			return "1"
		}
	}
	return "0"
}

// stopMachine ends every process of the media host. SIGKILL is a power loss.
func (d *twoHosts) stopMachine(sig syscall.Signal) {
	d.mu.Lock()
	d.machine = machineStopping
	running := []*clusterprocess.Child{d.idleHost}
	for _, unit := range d.units {
		if unit.child != nil {
			running = append(running, unit.child)
		}
	}
	d.mu.Unlock()
	for _, child := range running {
		_ = child.Signal(sig)
	}
	for _, child := range running {
		<-child.Done()
	}
	d.mu.Lock()
	d.machine, d.queued = machineOff, false
	d.mu.Unlock()
}

func (d *twoHosts) state() (machineState, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.machine, d.boots
}

func (d *twoHosts) idleHostProcess() *clusterprocess.Child {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.idleHost
}

func (d *twoHosts) requireMachine(want machineState, within time.Duration) {
	d.t.Helper()
	require.Eventually(d.t, func() bool { got, _ := d.state(); return got == want }, within, 5*time.Millisecond, "the media host is not %s", want)
}

func (d *twoHosts) generation() string { return d.admin.HGet(d.ctx, d.wake, "generation").Val() }

// call dials as one user action and returns every attempt it took. All of
// them carry one request ID, and the last one within the key's lifetime wins.
func (d *twoHosts) call() (*callharness.Call, []createAttempt) {
	d.t.Helper()
	call, err := d.harness.Dial(d.ctx, callharness.CallOptions{})
	attempts := d.calls.take()
	require.NoError(d.t, err, "%+v", attempts)
	for _, a := range attempts {
		require.Equal(d.t, attempts[0].id, a.id)
		require.True(d.t, a.sent.Before(a.deadline))
	}
	return call, attempts
}

// commit waits for the committed idle stop after the last call.
func (d *twoHosts) commit(within time.Duration) time.Time {
	d.t.Helper()
	require.Eventually(d.t, func() bool { return d.admin.HExists(d.ctx, d.wake, "sequence").Val() && d.generation() == "" }, within, 10*time.Millisecond, "idle did not commit")
	return time.Now()
}

// The first call finds the media host off. Control starts at once, the host
// takes 15 s, and one user action makes one call over several attempts. After
// the call everything stops, the host powers off, and no process of either
// host uses the store. The next call boots the host again. Its relays then
// settle the stop of their predecessors with the names that the disk kept.
func TestCallsStartAndStopMediaHost(t *testing.T) {
	d := startTwoHosts(t)
	d.bootTime = 15 * time.Second
	call, attempts := d.call()
	require.Greater(t, len(attempts), 1)
	for _, a := range attempts[:len(attempts)-1] {
		require.Contains(t, []string{"pending", "startup_unavailable"}, a.code)
	}
	require.GreaterOrEqual(t, time.Since(attempts[0].sent), d.bootTime)
	requireOwnMedia(t, d.ctx, call)
	committed := d.commit(20 * time.Second)
	d.requireMachine(machineOff, d.linger+10*time.Second)
	require.GreaterOrEqual(t, time.Since(committed), d.linger-time.Second)
	requireNoStrandedSession(t, d.ctx, d.admin, d.prefix, 1)

	// Activation finishes its last poll. Then the store gets no command.
	time.Sleep(3 * time.Second)
	var traffic trafficLog
	watchStore(t, d.addr, d.prefix, &traffic)
	time.Sleep(5 * time.Second)
	require.Empty(t, traffic.since(time.Time{}, ""), "a stopped deployment used the store")
	requireStoreObserved(t, d.admin, d.prefix, &traffic)
	require.Equal(t, []string{"relais-control activate", "relais-signal"}, deploymentProcesses(t, d.dir))
	_, boots := d.state()
	require.Equal(t, 1, boots)

	d.bootTime = time.Second
	call, _ = d.call()
	requireOwnMedia(t, d.ctx, call)
	_, boots = d.state()
	require.Equal(t, 2, boots)
	requireNoStrandedSession(t, d.ctx, d.admin, d.prefix, 2)
}

// A call that arrives during the linger time uses the running host, and the
// whole linger time starts again after it.
func TestCallDuringMediaHostLinger(t *testing.T) {
	d := startTwoHosts(t)
	call, _ := d.call()
	requireOwnMedia(t, d.ctx, call)
	d.commit(20 * time.Second)
	time.Sleep(d.linger / 2)
	first := d.idleHostProcess()
	call, attempts := d.call()
	require.Len(t, attempts, 1)
	requireOwnMedia(t, d.ctx, call)
	committed := d.commit(20 * time.Second)
	machine, boots := d.state()
	require.Equal(t, machineOn, machine)
	require.Equal(t, 1, boots)
	require.False(t, exited(first))
	d.requireMachine(machineOff, d.linger+10*time.Second)
	require.GreaterOrEqual(t, time.Since(committed), d.linger-time.Second)
	requireNoStrandedSession(t, d.ctx, d.admin, d.prefix, 2)
}

// The next call reserves after the idle host's last read. The poweroff is only
// queued then, and the machine still starts units for some seconds: members
// started now would admit the call and die with the machine. After that the
// machine shuts down. It cannot start before it is off, so the ingress host asks
// again. The same user action then connects on the next boot.
func TestCallDuringMediaHostShutdown(t *testing.T) {
	d := startTwoHosts(t)
	requested, release := make(chan struct{}), make(chan struct{})
	d.atRequest = func() { close(requested); time.Sleep(5 * time.Second) }
	d.atPoweroff = func() { <-release }
	call, _ := d.call()
	requireOwnMedia(t, d.ctx, call)
	d.commit(20 * time.Second)
	receive(t, requested)
	d.atRequest = nil
	go func() {
		defer close(release)
		for d.ctx.Err() == nil {
			d.mu.Lock()
			refused := d.refused
			d.mu.Unlock()
			if refused >= 3 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	call, _ = d.call()
	requireOwnMedia(t, d.ctx, call)
	_, boots := d.state()
	require.Equal(t, 2, boots)
	requireNoStrandedSession(t, d.ctx, d.admin, d.prefix, 2)
}

// The host start is refused, loses its reply or never returns. Control starts
// at once in each case, activation keeps the reservation, and the first user
// action connects when the host comes up.
func TestControlStartsBesideFailedHostStart(t *testing.T) {
	for name, outcome := range map[string]string{"refused": "5", "reply lost": "1", "slow": "hang"} {
		t.Run(name, func(t *testing.T) {
			d := startTwoHosts(t)
			began := time.Now()
			attempts := 0
			d.hostStart = func() string {
				attempts++
				switch {
				case outcome == "hang" && attempts == 1:
					// It hangs before it asks for anything. Only a later
					// attempt can boot the host.
					return outcome
				case outcome == "hang":
					d.askForHost()
					return "0"
				case outcome != "5" || time.Since(began) > 8*time.Second:
					// A refused start asks for nothing until the operator
					// repairs it, so late that the first attempt ends without
					// a call.
					d.askForHost()
				}
				return outcome
			}
			d.bootTime = 4 * time.Second
			started := make(chan time.Duration, 1)
			go func() {
				for d.ctx.Err() == nil {
					d.mu.Lock()
					count := len(d.controls)
					d.mu.Unlock()
					if count != 0 {
						started <- time.Since(began)
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			call, creates := d.call()
			require.Less(t, receive(t, started), 2*time.Second)
			if len(creates) > 1 {
				// A failed launch would answer at once, before the host is up.
				require.Greater(t, creates[1].sent.Sub(creates[0].sent), d.bootTime)
			}
			requireOwnMedia(t, d.ctx, call)
			d.commit(20 * time.Second)
			requireNoStrandedSession(t, d.ctx, d.admin, d.prefix, 1)
		})
	}
}

// A media host that boots without a call waits the linger time. The store then
// refuses each read, and after that it does not answer. However long that
// lasts, the host stays on, and it powers off after the next successful read.
func TestStoreOutageKeepsMediaHostOn(t *testing.T) {
	d := startTwoHosts(t)
	d.linger = 3 * time.Second
	var reads trafficLog
	proxy := newObservedProxy(t, d.addr, commitHook{}, func(what string) { reads.add("idle-host", what) })
	d.hostStore = proxy.Addr()
	d.mu.Lock()
	d.askForHost()
	d.mu.Unlock()
	d.requireMachine(machineOn, 10*time.Second)
	require.Eventually(t, func() bool { return len(reads.since(time.Time{}, "idle-host")) > 3 }, 10*time.Second, 5*time.Millisecond)
	readable := func(rule string) {
		require.NoError(t, d.admin.Do(d.ctx, "ACL", "SETUSER", d.hostUser, rule).Err())
	}
	requireOn := func() {
		time.Sleep(2 * d.linger)
		machine, _ := d.state()
		require.Equal(t, machineOn, machine)
		require.False(t, exited(d.idleHostProcess()))
	}
	readable("-hmget")
	requireOn()
	proxy.hold()
	readable("+hmget")
	requireOn()
	proxy.release(t)
	d.requireMachine(machineOff, 10*time.Second)
	require.Empty(t, d.generation())
}

// The media host loses power during a call, or after a relay was recorded as a
// stop target. The generation is still desired, so the ingress host boots it
// again, and it stays on. The relays' names survived on the disk. The next call
// connects and the deployment becomes idle again.
func TestCallAfterMediaHostPowerLoss(t *testing.T) {
	t.Run("during a call", func(t *testing.T) {
		d := startTwoHosts(t)
		lost, _ := d.call()
		require.NoError(t, lost.SendMedia(d.ctx, 300*time.Millisecond))
		generation := d.generation()
		d.stopMachine(syscall.SIGKILL)
		d.requireMachine(machineOn, 10*time.Second)
		call, _ := d.call()
		require.Equal(t, generation, d.generation())
		requireOwnMedia(t, d.ctx, call)
		d.commit(60 * time.Second)
		d.requireMachine(machineOff, d.linger+10*time.Second)
	})
	t.Run("during a stop", func(t *testing.T) {
		d := startTwoHosts(t)
		d.linger = 2 * time.Second
		held := make(chan []string, 1)
		// Hold the reply that records the forwarder as a target.
		proxy := newCommitProxy(t, d.addr, commitHook{held: held, applied: true,
			match: func(args []string) bool { return slices.Contains(args, "prepare") && args[len(args)-2] != "0" }})
		d.units[relayStopUnit].firstEnv = []string{"RELAIS_REDIS_ADDR=" + proxy.Addr()}
		call, _ := d.call()
		requireOwnMedia(t, d.ctx, call)
		receive(t, held)
		generation := d.generation()
		d.stopMachine(syscall.SIGKILL)
		d.requireMachine(machineOn, 10*time.Second)
		// The open proposal keeps its generation, so the host stays on.
		time.Sleep(2 * d.linger)
		machine, boots := d.state()
		require.Equal(t, machineOn, machine)
		require.Equal(t, 2, boots)
		require.Equal(t, "1", d.admin.HGet(d.ctx, d.wake, "proposed").Val())
		call, _ = d.call()
		require.Equal(t, generation, d.generation())
		requireOwnMedia(t, d.ctx, call)
		d.commit(20 * time.Second)
		d.requireMachine(machineOff, d.linger+10*time.Second)
	})
}

// A media host with a new disk has no names of the stopped relays, so dispatch
// stays closed. The documented repair gives them to one member, and the same
// waiting call connects.
func TestMediaHostWithoutRelayNames(t *testing.T) {
	d := startTwoHosts(t)
	call, _ := d.call()
	requireOwnMedia(t, d.ctx, call)
	d.commit(20 * time.Second)
	d.requireMachine(machineOff, d.linger+10*time.Second)
	entries, err := os.ReadDir(d.runtime)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	for _, entry := range entries {
		require.NoError(t, os.Remove(filepath.Join(d.runtime, entry.Name())))
	}
	repaired := make(chan time.Time, 1)
	began := time.Now()
	go func() {
		time.Sleep(12 * time.Second)
		var targets map[string]string
		_ = json.Unmarshal([]byte(d.admin.HGet(d.ctx, d.prefix+"control:{control}:retirement", "relay:default").Val()), &targets)
		file, err := os.OpenFile(filepath.Join(d.runtime, "b.lock"), os.O_APPEND|os.O_WRONLY, 0)
		if err == nil {
			for name := range targets {
				_, _ = file.WriteString("\n" + name)
			}
			_ = file.Close()
		}
		d.mu.Lock()
		standby := d.units["relais-relay@b.service"].child
		d.mu.Unlock()
		repaired <- time.Now()
		_ = standby.Signal(syscall.SIGTERM)
	}()
	call, attempts := d.call()
	require.True(t, time.Now().After(receive(t, repaired)))
	require.Greater(t, time.Since(began), 12*time.Second)
	require.Greater(t, len(attempts), 1)
	requireOwnMedia(t, d.ctx, call)
}
