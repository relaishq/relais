package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
	t         *testing.T
	ctx       context.Context
	dir       string
	addr      string
	prefix    string
	env       []string
	wake      string // the wake hash
	admin     *redis.Client
	manager   *clusterprocess.Manager
	harness   *callharness.Harness
	calls     attemptLog
	hostUser  string              // the idle host program's store user
	hostEnv   []string            // its store settings and the media host's systemctl
	runtime   string              // the relays' state directory, which survives a poweroff
	memberEnv map[string][]string // by unit name; d.env for other units
	password  string              // of every store user
	slot      string              // the relay slot
	// control and relayMedia are the addresses that signaling and callers use.
	control, relayMedia string

	// Set these before the first call.
	linger    time.Duration
	bootTime  time.Duration
	hostStore string // the store address that the idle host program uses
	// hostStart answers the ingress systemctl for the host unit, with the lock
	// held. The default runs the operator's command and reports success.
	hostStart func() string
	// atRequest runs after the poweroff request. Until it returns, the machine
	// still starts units. atPoweroff runs once the machine refuses new units,
	// before it stops them.
	atRequest, atPoweroff func()
	// beforeBoot can hold a starting machine. It runs after bootTime.
	beforeBoot func()
	// Control listens on controlHTTP, by default the control address. Its first
	// process also gets firstControlEnv.
	controlHTTP     string
	firstControlEnv []string
	// functionProgram is the cold carrier's worker, with functionLifetime.
	functionProgram  string
	functionLifetime time.Duration
	// carrierCalls is the limit of cold calls at once. Zero keeps the default.
	carrierCalls int
	// hostWorkers names the workers that the idle host program starts.
	hostWorkers []string
	// Every control process also gets controlArgs and controlEnv.
	controlArgs, controlEnv []string
	// caller sends every request of the callers. callerSocket opens the media
	// socket of each one, on loopback by default.
	caller       http.RoundTripper
	callerSocket func() (net.PacketConn, error)
	// With silent, connections to an address of the media host that has no
	// process hang without an answer, as to a cloud machine that is off. On one
	// test machine they are otherwise refused at once.
	silent         []string
	listeners      []net.Listener
	refusePoweroff bool

	mu       sync.Mutex
	controls map[string]*clusterprocess.Child
	// controlRuns counts control's processes. Each has its own log.
	controlRuns int
	units       map[string]*idleUnit
	idleHost    *clusterprocess.Child
	machine     machineState
	poweroff    string      // systemd's state of the poweroff unit
	requests    []time.Time // for the poweroff
	idleRuns    int
	boots       int
	asked       time.Time // the operator's command last ran
	refused     int       // its runs while the machine was stopping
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
	return startTwoHostsWith(t, nil, nil)
}

func startTwoHostsAs(t *testing.T, rules func(prefix string) map[string][]string) *twoHosts {
	t.Helper()
	return startTwoHostsWith(t, rules, nil)
}

// startTwoHostsWith can give every program its own store user: rules returns the
// access rules of each user for a store prefix. With a cold carrier, a call that
// finds the media host off is answered on that TURN server.
func startTwoHostsWith(t *testing.T, rules func(prefix string) map[string][]string, carrier *carrierTURN) *twoHosts {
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
	d := &twoHosts{t: t, dir: t.TempDir(), addr: addr, hostStore: addr, prefix: "two-hosts:" + rand.Text() + ":", slot: "default", hostWorkers: []string{"0"},
		linger: 5 * time.Second, bootTime: time.Second, controls: map[string]*clusterprocess.Child{}, machine: machineOff, poweroff: "inactive"}
	d.hostStart = func() string { d.askForHost(); return "0" }
	d.wake = d.prefix + "control:{control}:wake"
	var cancel context.CancelFunc
	limit := 4 * time.Minute
	if carrier != nil {
		limit = 15 * time.Minute
	}
	d.ctx, cancel = context.WithTimeout(t.Context(), limit)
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
	d.control, d.controlHTTP = control, control
	relayHTTP, workerHTTP := port(clusterprocess.FreeTCP), port(clusterprocess.FreeTCP)
	relayMedia, relayLeg, workerMedia := port(clusterprocess.FreeUDP), port(clusterprocess.FreeUDP), port(clusterprocess.FreeUDP)
	d.relayMedia = relayMedia
	var err error
	d.runtime, err = os.MkdirTemp("", "th-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(d.runtime)) })
	bin := func(name string) string { return filepath.Join(d.dir, name) }
	relayURL := "http://" + relayHTTP
	var relaySlot, coldEnv []string
	if carrier != nil {
		d.silent = []string{relayHTTP, workerHTTP}
		d.silence()
		t.Cleanup(func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			for _, l := range d.listeners {
				_ = l.Close()
			}
		})
		relayURL, relaySlot = d.slot+"="+relayURL, []string{"-relay-slot=" + d.slot}
		coldEnv = []string{"RELAIS_TURN_SHARED_SECRET=" + carrierSecret, "RELAIS_RELAY_LEG=" + relayLeg, "RELAIS_RELAY_MEDIA=" + relayMedia, "RELAIS_WORKER_MEDIA=127.0.0.1:0"}
		d.functionProgram, d.functionLifetime = bin("relais-worker"), carrierLifetime
	}
	relayStop := "relais-relay-stop@" + d.slot + ".service"
	relay := func(name string, extra ...string) *idleUnit {
		return &idleUnit{args: append([]string{bin("relais-relay"), "-idle-managed", "-runtime-socket", filepath.Join(d.runtime, name), "-host-id", "media-host", "-http", relayHTTP, "-media", relayMedia, "-leg", relayLeg}, append(relaySlot, extra...)...)}
	}
	d.units = map[string]*idleUnit{
		"relais-relay@a.service": relay("a"),
		"relais-relay@b.service": relay("b", "-standby"),
		relayStop: {args: []string{bin("relais-control"), "idle-relay-stop", "-slot=" + d.slot,
			"-member=" + filepath.Join(d.runtime, "a"), "-member=" + filepath.Join(d.runtime, "b")}},
		"relais-worker@0.service": {args: []string{bin("relais-worker"), "-name=0", "-control=http://" + control, "-http=" + workerHTTP, "-media=" + workerMedia,
			"-relay-leg=" + relayLeg, "-relay-media=" + relayMedia, "-frame-cache-off", "-scale-to-zero-store", "-idle-managed"}},
	}

	users := map[string][]string{
		"wake":      {"~" + d.wake, "+ping", "+hello", "+eval", "+evalsha", "+time", "+hgetall", "+hget", "+hmget", "+hset", "+hsetnx", "+hdel", "(+hexists ~" + d.prefix + "control:{control}:creates)"},
		"idle-host": {"%R~" + d.wake, "+ping", "+hmget"},
	}
	if rules != nil {
		users = rules(d.prefix)
	}
	d.password = rand.Text()
	for name, access := range users {
		args := []any{"ACL", "SETUSER", d.storeUser(name), "on", ">" + d.password}
		for _, rule := range access {
			args = append(args, rule)
		}
		require.NoError(t, d.admin.Do(d.ctx, args...).Err(), name)
		t.Cleanup(func() { _ = d.admin.Do(context.Background(), "ACL", "DELUSER", d.storeUser(name)).Err() })
	}
	as := func(user string) []string {
		if users[user] == nil {
			return nil
		}
		return []string{"RELAIS_REDIS_USERNAME=" + d.storeUser(user), "RELAIS_REDIS_PASSWORD=" + d.password}
	}
	d.memberEnv = map[string][]string{"relais-relay@a.service": as("relay"), "relais-relay@b.service": as("relay"), relayStop: as("relay-stop"), "relais-worker@0.service": as("worker")}
	controlEnv := slices.Concat(d.env, as("control"), coldEnv)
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
		args := []string{bin("relais-control"), "-http=" + d.controlHTTP, "-relay=" + relayURL, "-worker=0=http://" + workerHTTP,
			"-scale-to-zero-store", "-idle-quiet-interval=2s", "-generation=" + generation}
		if carrier != nil {
			args = append(args, "-cold-carrier-worker=function", "-cold-carrier-server="+carrier.addr, "-cold-carrier-process="+d.functionProgram,
				"-cold-carrier-max-lifetime="+d.functionLifetime.String())
			if d.carrierCalls != 0 {
				args = append(args, fmt.Sprintf("-cold-carrier-max-calls=%d", d.carrierCalls))
			}
		}
		args = append(args, d.controlArgs...)
		env := slices.Concat(controlEnv, d.controlEnv)
		if d.controlRuns == 0 {
			env = append(env, d.firstControlEnv...)
		}
		child, err := d.manager.Start(d.dir, fmt.Sprintf("control-%d", d.controlRuns), env, args...)
		if err != nil {
			return "1"
		}
		d.controls[generation] = child
		d.controlRuns++
		return "0"
	})
	d.hostUser = d.storeUser("idle-host")
	d.hostEnv = append(as("idle-host"), "PATH="+d.serviceManager("media", d.startMember), "RELAIS_REDIS_PREFIX="+d.prefix)
	sockets, err := os.MkdirTemp("", "tw-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(sockets)) })
	socket := filepath.Join(sockets, "wake.sock")
	_, err = d.manager.Start(d.dir, "activate", append(append([]string{"PATH=" + ingress}, as("wake")...), store...),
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
	d.caller = authenticatedTransport{base: transport}
	if carrier != nil {
		d.caller = publicCandidate{d.caller}
	}
	send := signalTransportFunc(func(r *http.Request) (*http.Response, error) { return d.caller.RoundTrip(r) })
	d.callerSocket = func() (net.PacketConn, error) { return net.ListenPacket("udp4", "127.0.0.1:0") }
	d.harness, err = callharness.Start(callharness.Options{External: &callharness.ExternalTopology{
		SignalingURL: "https://" + signalAddr + "/calls", RelayAddr: netip.MustParseAddrPort(relayMedia),
		CallerSocket: func() (net.PacketConn, error) { return d.callerSocket() },
		HTTPClient:   &http.Client{Transport: d.calls.retryCreate(send)}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.harness.Close()) })
	return d
}

// storeUser is the name of a store user that only this deployment has.
func (d *twoHosts) storeUser(name string) string {
	return name + "-" + strings.TrimSuffix(strings.TrimPrefix(d.prefix, "two-hosts:"), ":")
}

// serviceManager stands in for one host's systemd. It returns a PATH whose
// systemctl asks start for each named unit, continues after a refused one and
// exits with the first failure, as systemctl does. "hang" never returns. Only the
// poweroff unit answers a question for its state and a start that waits.
func (d *twoHosts) serviceManager(host string, start func(unit string) string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, d.poweroff)
			return
		}
		_, _ = fmt.Fprint(w, start(strings.TrimPrefix(r.URL.Path, "/")))
	}))
	d.t.Cleanup(server.Close)
	path := filepath.Join(d.dir, host)
	require.NoError(d.t, os.Mkdir(path, 0700))
	require.NoError(d.t, os.WriteFile(filepath.Join(path, "systemctl"), []byte(`#!/bin/sh
set -eu
case "$*" in
  "show --property=ActiveState --value -- relais-poweroff.service") exec curl --noproxy '*' --silent --fail "`+server.URL+`" ;;
  "start --no-ask-password -- relais-poweroff.service") shift 3 ;;
  "start --no-block --no-ask-password -- "*) shift 4 ;;
  *) exit 2 ;;
esac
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
		time.AfterFunc(d.bootTime, func() {
			if d.beforeBoot != nil {
				d.beforeBoot()
			}
			d.boot()
		})
	case machineStopping:
		// A machine cannot start until it has stopped.
		d.refused++
	}
}

// boot starts the one unit that a media host enables at boot.
func (d *twoHosts) boot() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, l := range d.listeners {
		_ = l.Close()
	}
	d.listeners = nil
	if d.startIdleHost() == nil {
		d.machine = machineOn
	}
}

func (d *twoHosts) startIdleHost() error {
	d.idleRuns++
	args := []string{filepath.Join(d.dir, "relais-control"), "idle-host", "-linger=" + d.linger.String(), "-idle-relay=a", "-idle-relay=b", "-idle-relay-stop=" + d.slot}
	for _, name := range d.hostWorkers {
		args = append(args, "-idle-worker="+name)
	}
	child, err := d.manager.Start(d.dir, fmt.Sprintf("idle-host-%d", d.idleRuns), append(slices.Clone(d.hostEnv), "RELAIS_REDIS_ADDR="+d.hostStore), args...)
	if err != nil {
		return err
	}
	d.idleHost = child
	return nil
}

// startMember is the media host's systemd. A stopping machine refuses starts.
func (d *twoHosts) startMember(name string) string {
	if d.machine != machineOn {
		return "1"
	}
	if name == "relais-poweroff.service" {
		d.requests = append(d.requests, time.Now())
		if d.refusePoweroff {
			d.poweroff = "failed"
			return "1"
		}
		if d.poweroff != "active" {
			d.poweroff = "active"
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
		if err := unit.start(d.manager, d.dir, name, append(slices.Clone(d.env), d.memberEnv[name]...)); err != nil {
			return "1"
		}
	}
	return "0"
}

// stopMachine ends every process of the media host. SIGKILL is a power loss. The
// next boot has no state of the poweroff unit.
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
	d.machine, d.poweroff = machineOff, "inactive"
	d.silence()
	d.mu.Unlock()
}

// silence accepts connections for the powered-off host and never reads them.
// The caller holds the lock, or no process runs yet.
func (d *twoHosts) silence() {
	for _, addr := range d.silent {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			d.t.Errorf("silent media host: %v", err)
			return
		}
		d.listeners = append(d.listeners, l)
	}
}

func (d *twoHosts) state() (machineState, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.machine, d.boots
}

// killControl ends the control process of the desired generation and returns
// that generation. Activation starts it again.
func (d *twoHosts) killControl() string {
	generation := d.generation()
	d.mu.Lock()
	child := d.controls[generation]
	d.mu.Unlock()
	_ = child.Signal(syscall.SIGKILL)
	<-child.Done()
	return generation
}

func (d *twoHosts) idleHostProcess() *clusterprocess.Child {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.idleHost
}

func (d *twoHosts) memberStarts() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	starts := 0
	for _, unit := range d.units {
		starts += unit.starts
	}
	return starts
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

type coldCheck struct {
	Result         string `json:"result"`
	Step           string `json:"step"`
	Reason         string `json:"reason"`
	HTTPStatus     int    `json:"http_status"`
	Hangup         string `json:"hangup"`
	CreateAttempts int    `json:"create_attempts"`
	CallerWaitMS   int64  `json:"caller_wait_ms"`
	exit           int
}

// check places one test call with relais-load check -cold-start.
func (d *twoHosts) check() coldCheck {
	d.t.Helper()
	load, token := filepath.Join(d.dir, "relais-load"), filepath.Join(d.dir, "token")
	build := exec.CommandContext(d.ctx, "go", "build", "-o", load, "./cmd/relais-load")
	build.Dir = "../.."
	out, err := build.CombinedOutput()
	require.NoError(d.t, err, "%s", out)
	require.NoError(d.t, os.WriteFile(token, []byte(testToken), 0600))
	command := exec.CommandContext(d.ctx, load, "check", "-cold-start", "-signaling="+d.harness.SignalingURL(),
		"-signaling-cert="+filepath.Join(d.dir, "signal.pem"), "-bearer-token-file="+token)
	out, _ = command.Output() // the exit code has the error
	d.t.Logf("%s", out)
	result := coldCheck{exit: command.ProcessState.ExitCode()}
	require.NoError(d.t, json.Unmarshal(out, &result), "%s", out)
	return result
}

// commit waits for the committed idle stop after the last call.
func (d *twoHosts) commit(within time.Duration) time.Time {
	d.t.Helper()
	require.Eventually(d.t, func() bool { return d.admin.HExists(d.ctx, d.wake, "sequence").Val() && d.generation() == "" }, within, 10*time.Millisecond, "idle did not commit")
	return time.Now()
}

// The first call finds the media host off. It is the operator's check. Control
// starts at once, the host takes 12 s, longer than one attempt, and the check
// makes one call over several attempts. After the call everything stops, the
// host powers off, and no process of either host uses the store. The next call
// boots the host again. Its relays then settle the stop of their predecessors
// with the names that the disk kept.
func TestCallsStartAndStopMediaHost(t *testing.T) {
	t.Parallel() // with the check below, so that its 60 s cost little
	d := startTwoHosts(t)
	d.bootTime = 12 * time.Second
	result := d.check()
	require.Equal(t, "pass", result.Result, "%+v", result)
	require.Equal(t, "done", result.Hangup)
	require.Greater(t, result.CreateAttempts, 1)
	require.GreaterOrEqual(t, result.CallerWaitMS, d.bootTime.Milliseconds())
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
	call, _ := d.call()
	requireOwnMedia(t, d.ctx, call)
	_, boots = d.state()
	require.Equal(t, 2, boots)
	requireNoStrandedSession(t, d.ctx, d.admin, d.prefix, 2)
}

// The start command succeeds and the media host never comes up. The check ends
// with its request ID and leaves no call.
func TestCheckEndsWhenMediaHostNeverStarts(t *testing.T) {
	t.Parallel()
	d := startTwoHosts(t)
	d.hostStart = func() string { return "0" }
	started := time.Now()
	result := d.check()
	require.GreaterOrEqual(t, time.Since(started), 55*time.Second, "the check used the lifetime of the ID")
	require.Equal(t, 1, result.exit)
	require.Equal(t, "fail", result.Result, "%+v", result)
	require.Equal(t, "create", result.Step)
	require.Equal(t, "timeout", result.Reason)
	require.NotZero(t, result.HTTPStatus)
	require.GreaterOrEqual(t, result.CreateAttempts, 5)
	require.Zero(t, result.CallerWaitMS)
	requireNoStrandedSession(t, d.ctx, d.admin, d.prefix, 0)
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

// The next call reserves after the idle host's last read. The machine is asked to
// power off by then, but it still starts units for a long time: members started
// now would admit the call and die with the machine. A new idle host program on
// the same boot must not start them either. After that the machine shuts down. It
// cannot start before it is off, so the ingress host asks again. The same user
// action then connects on the next boot.
func TestCallDuringMediaHostShutdown(t *testing.T) {
	d := startTwoHosts(t)
	requested, restarted, release := make(chan struct{}), make(chan error, 1), make(chan struct{})
	started := make(chan int, 1)
	d.atRequest = func() {
		close(requested)
		for d.ctx.Err() == nil && d.generation() == "" {
			time.Sleep(5 * time.Millisecond)
		}
		first := d.idleHostProcess()
		_ = first.Signal(syscall.SIGKILL)
		<-first.Done()
		d.mu.Lock()
		restarted <- d.startIdleHost()
		d.mu.Unlock()
		time.Sleep(15 * time.Second)
		started <- d.memberStarts()
	}
	d.atPoweroff = func() { <-release }
	call, _ := d.call()
	requireOwnMedia(t, d.ctx, call)
	d.commit(20 * time.Second)
	receive(t, requested)
	d.atRequest = nil
	before := d.memberStarts()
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
	require.NoError(t, receive(t, restarted))
	require.Equal(t, before, receive(t, started), "a host that powers off started members")
	requireOwnMedia(t, d.ctx, call)
	_, boots := d.state()
	require.Equal(t, 2, boots)
	requireNoStrandedSession(t, d.ctx, d.admin, d.prefix, 2)
}

// The machine refuses to power off. The next call connects on the running host,
// and the host asks again only after another linger time without a call.
func TestCallAfterFailedPoweroff(t *testing.T) {
	d := startTwoHosts(t)
	d.linger, d.refusePoweroff = 3*time.Second, true
	requests := func(n int) []time.Time {
		t.Helper()
		var out []time.Time
		require.Eventually(t, func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			out = slices.Clone(d.requests)
			return len(out) >= n
		}, 15*time.Second, 5*time.Millisecond)
		return out
	}
	call, _ := d.call()
	requireOwnMedia(t, d.ctx, call)
	d.commit(20 * time.Second)
	failed := requests(1)[0]
	call, _ = d.call()
	require.Less(t, time.Since(failed), 10*time.Second)
	requireOwnMedia(t, d.ctx, call)
	committed := d.commit(20 * time.Second)
	asked := requests(3)
	require.Len(t, asked, 3)
	require.GreaterOrEqual(t, asked[1].Sub(committed), d.linger-time.Second)
	require.GreaterOrEqual(t, asked[2].Sub(asked[1]), d.linger)
	d.mu.Lock()
	d.refusePoweroff = false
	d.mu.Unlock()
	d.requireMachine(machineOff, d.linger+10*time.Second)
	_, boots := d.state()
	require.Equal(t, 1, boots)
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
	// The repair waits until both new members serve and a later attempt has still
	// got no call. The caller must not wait for it, so it runs beside the call.
	repaired := make(chan error, 1)
	go func() { repaired <- d.repairRelayNames() }()
	call, attempts := d.call()
	require.NoError(t, receive(t, repaired))
	require.Greater(t, len(attempts), 1)
	requireOwnMedia(t, d.ctx, call)
}

// repairRelayNames is the documented repair of a lost relay list.
func (d *twoHosts) repairRelayNames() error {
	wait := func(what string, done func() bool) error {
		for end := time.Now().Add(30 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
			if d.ctx.Err() != nil || time.Now().After(end) {
				return fmt.Errorf("no %s", what)
			}
		}
		return nil
	}
	if err := wait("serving members", func() bool {
		for _, name := range []string{"a", "b"} {
			conn, err := net.Dial("unix", filepath.Join(d.runtime, name))
			if err != nil {
				return false
			}
			_ = conn.Close()
		}
		return true
	}); err != nil {
		return err
	}
	serving := time.Now()
	if err := wait("later attempt", func() bool {
		d.calls.mu.Lock()
		defer d.calls.mu.Unlock()
		n := len(d.calls.attempts)
		return n != 0 && d.calls.attempts[n-1].sent.After(serving)
	}); err != nil {
		return err
	}
	reply, err := d.admin.HGet(d.ctx, d.prefix+"control:{control}:retirement", "relay:default").Bytes()
	if err != nil {
		return err
	}
	var targets map[string]string
	if err := json.Unmarshal(reply, &targets); err != nil {
		return err
	}
	if len(targets) == 0 {
		return errors.New("no stopped relay in the store")
	}
	d.mu.Lock()
	stopped := []*clusterprocess.Child{d.idleHost, d.units["relais-relay@b.service"].child}
	d.mu.Unlock()
	for _, child := range stopped {
		if err := child.Signal(syscall.SIGTERM); err != nil {
			return err
		}
		<-child.Done()
	}
	file, err := os.OpenFile(filepath.Join(d.runtime, "b.lock"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	for name := range targets {
		if _, err := file.WriteString("\n" + name); err != nil {
			return errors.Join(err, file.Close())
		}
	}
	if err := file.Close(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startIdleHost()
}
