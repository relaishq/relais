//go:build !windows

package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// The manager restarts activation after a crash. Every control process starts
// only in response to a real driver request from that activation service.
func TestSupervisedControlProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("supervised control and media processes")
	}
	addr := standaloneRestartRedis(t)
	bin := restartBinaries(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	sys := newRestartProcesses(t, ctx, bin, addr, false)
	f := newSupervisedRuntime(t, sys, addr)
	// Hold the lease-fenced rebuild read while control renews independently.
	// A delayed response from a worker can instead be classified as a dead worker.
	records, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	controlProxy := observeStoreReplies(t, addr, func(args []string, reply []byte) bool {
		if len(args) > 5 && (args[0] == "evalsha" || args[0] == "eval") &&
			args[3] == f.key && args[4] == f.key+":creates" && args[5] == "records" && reply[0] != '-' {
			once.Do(func() { close(records) })
			select {
			case <-release:
			case <-ctx.Done():
				return false
			}
		}
		return true
	})
	f.controlEnv = append(slices.Clone(sys.env), "RELAIS_REDIS_ADDR="+controlProxy)
	nextStart := f.nextControl
	// Install the activation service's restart policy before the first request.
	// Both direct and background starts from its first instance stall before launch.
	// Count all commands on activation's connection, including pool traffic.
	var commands atomic.Int64
	var startupRead atomic.Bool
	proxy := observeStoreReplies(t, addr, func(args []string, reply []byte) bool {
		commands.Add(1)
		if slices.Contains(args, "supervise") && reply[0] != '-' {
			startupRead.Store(true)
		}
		return true
	})
	f.env = append(f.env, "RELAIS_REDIS_ADDR="+proxy)
	ingress := f.startActivation(true)
	require.Eventually(t, startupRead.Load, 3*time.Second, 10*time.Millisecond)
	initial := commands.Load()
	require.Never(t, func() bool { return commands.Load() != initial }, 3*time.Second, 50*time.Millisecond)
	wake := activation.Request{Request: sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}, Deadline: time.Now().Add(10 * time.Second)}
	reply := make(chan error, 1)
	go func() { reply <- f.wake(wake) }()
	unitPath := filepath.Join(sys.dir, "ingress-unit")
	require.Eventually(t, func() bool { b, err := os.ReadFile(unitPath); return err == nil && len(b) > 0 }, 5*time.Second, 10*time.Millisecond)
	unit, err := os.ReadFile(unitPath)
	require.NoError(t, err)
	generation, err := f.admin.HGet(ctx, f.key+":wake", "generation").Result()
	require.NoError(t, err)
	require.Equal(t, "relais-control@"+generation+".service", strings.TrimSpace(string(unit)))
	sys.kill(ingress)
	require.Error(t, <-reply)

	// No replay, new reservation, or signal is needed. Also lose the first
	// launched process during startup, before waiting for admission.
	first := nextStart()
	require.True(t, time.Now().Before(wake.Deadline), "redelivered while the abandoned reservation was valid")
	select {
	case <-records:
	case <-time.After(5 * time.Second):
		t.Fatal("starting controller never read the journal under its lease")
	}
	before := f.lease()
	require.NotEmpty(t, before.Holder)
	firstExpiry := before.ExpiresAt
	require.Eventually(t, func() bool {
		expires, err := f.admin.HGet(ctx, f.key, "expires").Int64()
		return err == nil && expires > firstExpiry.Add(400*time.Millisecond).UnixMilli()
	}, 3*time.Second, 10*time.Millisecond)
	before = f.lease()
	require.Equal(t, http.StatusServiceUnavailable, admissionStatus(sys.control))
	sys.kill(first)
	close(release)
	control := nextStart()
	require.Eventually(t, func() bool {
		state, err := sys.status()
		holder, leaseErr := f.admin.HGet(ctx, f.key, "holder").Result()
		return err == nil && leaseErr == nil && state.Rebuild != nil && state.Rebuild.Phase == "waiting_lease" &&
			!state.Ready && holder == before.Holder
	}, 2*time.Second, 10*time.Millisecond)
	sys.waitReady()
	afterStartup := f.lease()
	require.NotEqual(t, before.Holder, afterStartup.Holder)
	require.Greater(t, afterStartup.Epoch, before.Epoch)
	rebuilt, err := sys.status()
	require.NoError(t, err)
	require.False(t, rebuilt.Rebuild.ReadyAt.Before(before.ExpiresAt), "opened admission during dead holder's lease")

	// Neither a caller nor a controller lists or settles the abandoned wake.
	// Observe physical reclamation before exercising the live-call restart.
	require.Eventually(t, func() bool {
		fields, err := f.admin.HKeys(ctx, f.key+":wake").Result()
		return err == nil && len(fields) == 1 && fields[0] == "generation"
	}, 4*time.Second+max(0, time.Until(wake.Deadline)), 50*time.Millisecond)

	h := sys.harness(t)
	call, err := h.Dial(ctx, callharness.CallOptions{Worker: 0})
	require.NoError(t, err)
	flow, stop := context.WithCancel(ctx)
	sent := make(chan error, 1)
	go func() { sent <- call.SendMedia(flow, 40*time.Second) }()
	defer func() { stop(); <-sent }()
	packets := func() int {
		if track := call.RelaySnapshot().Track("audio"); track != nil {
			return track.Packets
		}
		return 0
	}
	require.Eventually(t, func() bool { return packets() >= 10 }, 4*time.Second, 20*time.Millisecond)
	sys.kill(control)
	down := time.Now()
	control = nextStart()
	sys.waitReady()
	status, err := sys.status()
	require.NoError(t, err)
	require.Len(t, status.Calls, 1)
	require.Equal(t, call.SessionID(), status.Calls[0].ID)
	require.Equal(t, "0", status.Calls[0].Owner)
	require.Empty(t, status.Takeovers)
	require.NotNil(t, status.Rebuild)
	ready := status.Rebuild.ReadyAt
	snapshot := call.RelaySnapshot()
	arrivals := 0
	for _, offset := range snapshot.Track("audio").Arrivals {
		at := snapshot.StartedAt.Add(offset)
		if at.After(down) && at.Before(ready) {
			arrivals++
		}
	}
	require.GreaterOrEqual(t, arrivals, 5, "decrypted packets between process death and successor readiness")

	sys.kill(sys.workerChildren[0])
	require.Eventually(t, func() bool {
		s, err := sys.status()
		return err == nil && len(s.Calls) == 1 && s.Calls[0].Owner == "1" && s.Calls[0].TakeoverCount == 1 && s.LostCount == 0
	}, 6*time.Second, 20*time.Millisecond)
	after := packets()
	require.Eventually(t, func() bool { return packets() >= after+10 }, 4*time.Second, 20*time.Millisecond)
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.True(t, report.ConnectedThroughout())
	require.Zero(t, report.DecryptionFailures.Total())
	require.Zero(t, report.ICERestarts)
	require.Zero(t, report.Renegotiations)

	// A clean exit after the last call, before committed idle, also needs
	// service. A manager that restarts only failed exits cannot prove this.
	control.Stop()
	require.NoError(t, control.Err(), "control must have exited cleanly before idle commit")
	nextStart()
	sys.waitReady()
}

// The manager models RuntimeDirectory cleanup and Restart=on-failure for the
// activation service. A control child can start only on an actual systemctl RPC.
type supervisedRuntime struct {
	t                   *testing.T
	sys                 *restartProcesses
	admin               *redis.Client
	prefix, key, socket string
	env                 []string
	controlEnv          []string
	relayArgs           []string
	started             chan *clusterprocess.Child
	launch              func(http.ResponseWriter, *http.Request)
}

func newSupervisedRuntime(t *testing.T, sys *restartProcesses, addr string) *supervisedRuntime {
	t.Helper()
	f := &supervisedRuntime{t: t, sys: sys, started: make(chan *clusterprocess.Child, 8)}
	for _, env := range sys.env {
		if prefix, ok := strings.CutPrefix(env, "RELAIS_REDIS_PREFIX="); ok {
			f.prefix = prefix
		}
	}
	require.NotEmpty(t, f.prefix)
	f.key = f.prefix + "control:{control}"
	f.admin = redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { require.NoError(t, f.admin.Close()) })
	user, password := "wake-"+rand.Text(), rand.Text()
	require.NoError(t, f.admin.Do(sys.ctx, "ACL", "SETUSER", user, "on", ">"+password, "~"+f.key+":wake",
		"+ping", "+hello", "+eval", "+evalsha", "+time", "+hgetall", "+hget", "+hmget", "+hset", "+hsetnx", "+hdel", "(+hexists ~"+f.key+":creates)").Err())
	t.Cleanup(func() { require.NoError(t, f.admin.Do(context.Background(), "ACL", "DELUSER", user).Err()) })
	f.env = []string{"RELAIS_REDIS_ADDR=" + addr, "RELAIS_REDIS_PREFIX=" + f.prefix, "RELAIS_REDIS_USERNAME=" + user, "RELAIS_REDIS_PASSWORD=" + password}
	dir, err := os.MkdirTemp("", "sw-") // Unix socket paths are length-limited on Darwin.
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	f.socket = filepath.Join(dir, "wake.sock")
	sys.ports.handover(t, []string{"-http", sys.control})
	var mu sync.Mutex
	var child *clusterprocess.Child
	starts := 0
	f.launch = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if child != nil {
			select {
			case <-child.Done():
			default:
				return
			}
		}
		starts++
		child = f.launchControl(w, sys.control, starts)
	}
	f.controlEnv = sys.env
	f.relayArgs = []string{"-relay", "http://" + sys.relay}
	return f
}

func (f *supervisedRuntime) launchControl(w http.ResponseWriter, addr string, index int) *clusterprocess.Child {
	s := f.sys
	args := []string{filepath.Join(s.bin, "relais-control"), "-http", addr, "-worker", "0=" + s.workerURLs[0], "-worker", "1=" + s.workerURLs[1]}
	child, err := s.manager.Start(s.dir, fmt.Sprintf("supervised-%d", index), f.controlEnv, append(args, f.relayArgs...)...)
	if err != nil {
		http.Error(w, "control start failed", http.StatusServiceUnavailable)
		return nil
	}
	f.started <- child
	return child
}

func (f *supervisedRuntime) nextControl() *clusterprocess.Child {
	f.t.Helper()
	select {
	case p := <-f.started:
		return p
	case <-time.After(8 * time.Second):
		f.t.Fatal("activation did not start control")
		return nil
	}
}

func (f *supervisedRuntime) startActivation(interruptFirst bool) *clusterprocess.Child {
	f.t.Helper()
	manager := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generation, err := f.admin.HGet(r.Context(), f.key+":wake", "generation").Result()
		if err != nil || generation == "" || r.URL.Path != "/relais-control@"+generation+".service" {
			http.Error(w, "unreserved generation", http.StatusConflict)
			return
		}
		f.launch(w, r)
	}))
	f.t.Cleanup(manager.Close)
	setup := func(script string) []string {
		dir := f.t.TempDir()
		require.NoError(f.t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\nset -eu\n"+script), 0700))
		return append([]string{"PATH=" + dir + ":" + os.Getenv("PATH")}, f.env...)
	}
	normal := setup("exec curl --noproxy '*' --silent --fail -X POST '" + manager.URL + "/'\"$5\"\n")
	start := func(name string, env []string) (*clusterprocess.Child, error) {
		return f.sys.manager.Start(f.sys.dir, name, env, filepath.Join(f.sys.bin, "relais-control"), "activate", "-socket", f.socket)
	}
	env := normal
	if interruptFirst {
		env = setup("echo \"$5\" > ingress-unit\nexec sleep 30\n")
	}
	first, err := start("activate", env)
	require.NoError(f.t, err)
	if interruptFirst {
		done := make(chan struct{})
		go func() {
			defer close(done)
			select {
			case <-first.Done():
			case <-f.sys.ctx.Done():
				return
			}
			if first.Err() == nil || f.sys.ctx.Err() != nil {
				return
			}
			if err := os.Remove(f.socket); err != nil && !os.IsNotExist(err) {
				f.t.Errorf("clean activation socket: %v", err)
				return
			}
			restarted, err := start("activate-restarted", normal)
			if err != nil {
				f.t.Errorf("restart activation service: %v", err)
				return
			}
			<-f.sys.ctx.Done()
			restarted.Stop()
		}()
		f.t.Cleanup(func() { <-done })
	}
	f.t.Cleanup(first.Stop)
	require.Eventually(f.t, func() bool { _, err := os.Stat(f.socket); return err == nil }, 5*time.Second, 10*time.Millisecond)
	return first
}

func (f *supervisedRuntime) wake(request activation.Request) error {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", f.socket)
	}}
	defer tr.CloseIdleConnections()
	return privateapi.Do(f.sys.ctx, &http.Client{Transport: tr}, "http://activation", http.MethodPost, "/private/wake", request, nil, nil)
}

func (f *supervisedRuntime) firstWake() {
	f.t.Helper()
	f.startActivation(false)
	require.NoError(f.t, f.wake(activation.Request{Request: sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}, Deadline: time.Now().Add(8 * time.Second)}))
}

func (f *supervisedRuntime) lease() sessionstore.ControlLease {
	f.t.Helper()
	fields, err := f.admin.HGetAll(f.sys.ctx, f.key).Result()
	require.NoError(f.t, err)
	epoch, err := strconv.ParseUint(fields["epoch"], 10, 64)
	require.NoError(f.t, err)
	expiry, err := strconv.ParseInt(fields["expires"], 10, 64)
	require.NoError(f.t, err)
	return sessionstore.ControlLease{Holder: fields["holder"], Epoch: epoch, ExpiresAt: time.UnixMilli(expiry)}
}

func admissionStatus(addr string) int {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Head("http://" + addr + "/private/admission")
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// Both launch requests wait at the manager before either process can bind.
// Give them distinct private listeners so both can serve status and contend
// for the same Redis lease. Workers retain one stable heartbeat address.
func TestSupervisedLaunchersRaceProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("two control processes racing for admission")
	}
	addr := standaloneRestartRedis(t)
	bin := restartBinaries(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	sys := newRestartProcesses(t, ctx, bin, addr, false)
	f := newSupervisedRuntime(t, sys, addr)
	addrs := [2]string{sys.ports.reserve(t, "tcp"), sys.ports.reserve(t, "tcp")}
	for _, address := range addrs {
		sys.ports.handover(t, []string{"-http", address})
	}
	var target atomic.Pointer[httputil.ReverseProxy]
	l, err := net.Listen("tcp", sys.control)
	require.NoError(t, err)
	heartbeats := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if proxy := target.Load(); proxy != nil {
			proxy.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	go func() { _ = heartbeats.Serve(l) }()
	t.Cleanup(func() { _ = heartbeats.Close() })

	var requests atomic.Int32
	both := make(chan struct{})
	f.launch = func(w http.ResponseWriter, r *http.Request) {
		index := int(requests.Add(1))
		switch index {
		case 1:
			select {
			case <-both:
			case <-r.Context().Done():
				return
			}
		case 2:
			close(both)
		default:
			return
		}
		f.launchControl(w, addrs[index-1], index)
	}
	f.firstWake()
	f.nextControl()
	f.nextControl()
	status := func(addr string) (controlplane.Status, error) {
		var s controlplane.Status
		err := privateapi.Do(ctx, http.DefaultClient, "http://"+addr, http.MethodGet, "/status", nil, &s, controlplane.RemoteErrors)
		return s, err
	}
	var winner, contender string
	require.Eventually(t, func() bool {
		for i, address := range addrs {
			if s, err := status(address); err == nil && s.Rebuild != nil && s.Rebuild.LeaseWait > 0 {
				winner, contender = address, addrs[1-i]
				return true
			}
		}
		return false
	}, 4*time.Second, 10*time.Millisecond)
	target.Store(httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: winner}))
	require.Eventually(t, func() bool { return admissionStatus(winner) == http.StatusNoContent }, 5*time.Second, 20*time.Millisecond)
	lease := f.lease()
	require.NotEmpty(t, lease.Holder)
	require.EqualValues(t, 1, lease.Epoch)
	require.Never(t, func() bool {
		s, err := status(contender)
		return err != nil || s.Rebuild == nil || s.Rebuild.Phase != "waiting_lease" || s.Rebuild.LeaseWait != 0 ||
			admissionStatus(contender) != http.StatusServiceUnavailable || admissionStatus(winner) != http.StatusNoContent
	}, controlplane.ControlLeaseTTL+500*time.Millisecond, 50*time.Millisecond)
	renewed := f.lease()
	require.Equal(t, lease.Holder, renewed.Holder)
	require.Equal(t, lease.Epoch, renewed.Epoch)
	require.True(t, renewed.ExpiresAt.After(lease.ExpiresAt))
}

func TestSupervisionWithOccupiedActivationSocketProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("activation and control processes")
	}
	addr := standaloneRestartRedis(t)
	bin := restartBinaries(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	sys := newRestartProcesses(t, ctx, bin, addr, false)
	f := newSupervisedRuntime(t, sys, addr)
	require.NoError(t, f.admin.HSet(ctx, f.key+":wake", "generation", rand.Text()).Err())
	require.NoError(t, os.WriteFile(f.socket, []byte("occupied"), 0600))
	f.startActivation(false)
	control := f.nextControl()
	sys.waitReady()
	sys.kill(control)
	f.nextControl()
	sys.waitReady()

	data, err := os.ReadFile(f.socket)
	require.NoError(t, err)
	require.Equal(t, "occupied", string(data))
	require.NoError(t, os.Remove(f.socket))
	require.Eventually(t, func() bool {
		st, err := os.Stat(f.socket)
		return err == nil && st.Mode()&os.ModeSocket != 0
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, f.wake(activation.Request{Request: sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}, Deadline: time.Now().Add(8 * time.Second)}))
}
