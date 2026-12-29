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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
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

// Eight callers reserve their first call before control starts. They share one
// control process, and each gets its own call with media.
func TestSimultaneousColdFirstCalls(t *testing.T) {
	testColdFirstCall(t, "cold-crowd")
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

// The worker and one relay member stop under the proposal. The next public
// call relaunches both at their retained addresses before admission reopens.
func TestPublicCallAfterIdleStandbyRelayStop(t *testing.T) {
	testColdFirstCall(t, "retire-standby")
}

// Both relay members stop. A fresh forwarder takes the slot at a later epoch.
// The runtime is interrupted before it marks the slot released, so control
// keeps the proposal open without committing.
func TestPublicCallAfterIdleForwardingRelayStop(t *testing.T) {
	testColdFirstCall(t, "retire-forwarder")
}

// Control commits idle after the worker and both relay members stopped: every
// participant process exits and the desired generation is retired. The next
// public call starts a new generation that relaunches the same members.
func TestPublicCallAfterIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit")
}

// The same commit retires a worker that only dials out.
func TestPublicCallAfterDialOutIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-dial-out")
}

// A mixed pool commits after both workers exit: one with a private listener
// and one that only dials out. The next call relaunches both.
func TestPublicCallAfterMixedPoolIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-mixed")
}

// Eight callers reserve at once after everything stopped. They share one new
// control process, one relaunch of each member, and each gets its own media.
func TestSimultaneousCallsAfterIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-crowd")
}

// Activation is killed while control's commit waits at the proxy. The commit
// needs no activation and applies. The restarted activation starts nothing on
// its own, and the next call starts a new generation.
func TestActivationCrashDuringIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-activation-crash")
}

// The usage queue is full and its destination never answers, before and after
// the idle commit. The commit still happens, the next call has media while its
// control still waits for the destination, and the queue keeps the newest facts.
func TestPublicCallAfterIdleCommitWithBlockedUsageSink(t *testing.T) {
	testColdFirstCall(t, "commit-usage")
}

// After the commit, the deployment stays silent for longer than every periodic
// activity: no participant process, store command, heartbeat, poll or relay-leg
// packet. The retained peak stays readable, and the next call still connects.
func TestCommittedIdleStaysQuiet(t *testing.T) {
	testColdFirstCall(t, "commit-quiet")
}

// A public create reserves immediately before control's commit reaches the
// primary. The commit is refused, control declines and keeps its tenure, and
// the call relaunches every stopped participant in the same generation.
func TestPublicCreateWinsImmediatelyBeforeIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-before")
}

// A public create reserves immediately after the commit, before control
// receives its reply. It starts a new generation and a new control.
func TestPublicCreateImmediatelyAfterIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-after")
}

// The commit applies but its reply is lost. Control rereads the primary after
// its cutoff, exits cleanly, and the next call starts a new generation. A late
// stop for a retired relay member reaches its successor and is refused.
func TestIdleCommitReplyLost(t *testing.T) {
	testColdFirstCall(t, "commit-lost")
}

// Control is killed while its commit waits at the proxy; the command never
// reaches the primary. The service manager restarts control for the same
// generation, which serves the next call after the retirement lease lapses.
func TestControlCrashBeforeIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-crash")
}

// Control is killed as above, and nobody calls. The restarted control finds the
// proposal of its predecessor and no relay. The deployment must still go idle:
// a media host stays on for as long as the generation remains.
func TestControlCrashBeforeIdleCommitWithoutCall(t *testing.T) {
	testColdFirstCall(t, "commit-crash-alone")
}

// The worker dies after control recorded its stop and before its receipt, and
// nobody calls. Control withdraws the proposal and a later one completes.
func TestWorkerCrashDuringIdleStopWithoutCall(t *testing.T) {
	testColdFirstCall(t, "commit-worker-crash-alone")
}

// A relay dies while the slot stops, and nobody calls. Its receipt can never
// arrive, so control withdraws the proposal and a later one completes.
func TestRelayCrashDuringIdleStopWithoutCall(t *testing.T) {
	testColdFirstCall(t, "commit-relay-crash-alone")
}

// Control is killed after its commit applied, before the reply arrives. The
// generation is retired; the next call starts a new generation and control.
func TestControlCrashAfterIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-crash-after")
}

// The commit applies, its reply is lost and every reread fails, so control
// declines with the outcome unknown. A create meanwhile reserves a new
// generation. The old control must not adopt it after its reclaim: it exits
// and the new generation's control serves the call.
func TestIdleCommitUnknownOutcomeYieldsToNewGeneration(t *testing.T) {
	testColdFirstCall(t, "commit-unknown")
}

// Control is killed after its commit applied, a create reserves a new
// generation, and the service manager restarts the old generation's unit
// (Restart=on-failure). That control exits before it binds its listener or
// claims, so the create is refused rather than reset and needs no retry.
// The new generation's own control then serves the call.
func TestRestartedControlRefusesNewGeneration(t *testing.T) {
	testColdFirstCall(t, "commit-crash-restart")
}

// A public create reserves while control's commit waits at the proxy, and
// relais-signal is killed with the create in flight. The commit is
// refused and control keeps its tenure. After signal restarts, the next
// create connects in the same generation; the abandoned one never publishes
// a call.
func TestSignalCrashBeforeIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-signal-crash-before")
}

// The commit applies, a public create reserves a new generation before
// control receives the reply, and relais-signal is killed before the create
// reaches the new control. After signal restarts, the next create connects
// in the new generation; the abandoned one never publishes a call.
func TestSignalCrashAfterIdleCommit(t *testing.T) {
	testColdFirstCall(t, "commit-signal-crash-after")
}

// A public create reserves after the slot's stop program stopped the standby,
// before it stops the forwarder. The store refuses the forwarder's stop. The
// forwarder keeps its process and the slot, and only the standby relaunches.
func TestPublicCreateDuringRelayStop(t *testing.T) {
	testColdFirstCall(t, "commit-stop-race")
}

// The store records the forwarder as a stop target, then a public create
// withdraws the proposal before the stop command reaches the forwarder. The
// forwarder refuses the command, but its record fences dispatch, so it exits
// and relaunches by itself and the call connects.
func TestPublicCreateBetweenRelayTargetAndStop(t *testing.T) {
	testColdFirstCall(t, "commit-stop-fenced")
}

// The same, but the stop program is killed before it sends the command.
func TestRelayStopCrashBetweenRelayTargetAndStop(t *testing.T) {
	testColdFirstCall(t, "commit-stop-fenced-crash")
}

// The slot's stop program ends with status 0 while the proposal is open. The
// service manager does not restart it. Activation does, and idle commits.
func TestRelayStopTerminatedUnderProposal(t *testing.T) {
	testColdFirstCall(t, "commit-stop-terminated")
}

// The slot's stop program is killed before its first change reaches the store.
// It is started again under the same proposal and idle commits.
func TestRelayStopCrashBeforeRelaysStop(t *testing.T) {
	testColdFirstCall(t, "commit-stop-crash-before")
}

// The slot's stop program is killed after both relays stopped and the slot's
// tenure ended, before it marks the slot released. The restarted program
// finishes the same stop and idle commits.
func TestRelayStopCrashAfterRelaysStop(t *testing.T) {
	testColdFirstCall(t, "commit-stop-crash-after")
}

// The store is blocked on activation's connection when the first public
// create arrives, for longer than the 10 s request budget. The caller gets a
// typed startup_unavailable within the budget. The held reservation commits
// late, expires undispatched and is reclaimed, so it keeps nothing awake:
// the next create connects and the worker still retires after it.
func TestColdCreateWhileStoreBlocked(t *testing.T) {
	testColdFirstCall(t, "wake-store-blocked")
}

// The service manager fails to start control for the first public create.
// The caller gets a typed startup_unavailable at once, activation abandons
// its reservation, and the next create connects once starts succeed again.
func TestColdCreateWhileUnitStartFails(t *testing.T) {
	testColdFirstCall(t, "wake-driver-failed")
}

// The store blocks for control and activation just after a cold wake has
// reserved and activation has asked to start control. Activation cannot
// confirm or abandon its reservation, so the caller gets a typed, retryable
// pending within the budget. Once the store returns, control starts, the
// next create connects and the stale reservation keeps nothing awake.
func TestColdCreateWhileStoreBlocksDuringStartup(t *testing.T) {
	testColdFirstCall(t, "wake-store-blocked-startup")
}

func testColdFirstCall(t *testing.T, mode string) {
	dialOut := mode == "retire-dial-out" || mode == "commit-dial-out"
	// Fault modes make a dependency unavailable for the first public create.
	fault := strings.HasPrefix(mode, "wake-")
	// Nobody calls after the crash in these modes until the deployment is idle.
	alone := strings.HasSuffix(mode, "-alone")
	// Commit modes stop every participant; the variants race the commit itself.
	commit := strings.HasPrefix(mode, "commit")
	refused := mode == "commit-before" || mode == "commit-signal-crash-before" || mode == "commit-stop-race" || strings.HasPrefix(mode, "commit-stop-fenced")
	committed := commit && !refused && mode != "commit-crash" && !alone
	// In these modes a create reserves the next generation before the old
	// control has exited.
	raced := mode == "commit-after" || mode == "commit-unknown" || mode == "commit-crash-restart" || mode == "commit-signal-crash-after"
	relayIdle := mode == "retire-standby" || mode == "retire-forwarder" || commit
	export, idle := mode == "usage", mode == "retire-worker" || dialOut || relayIdle || fault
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
	limit := 2 * time.Minute
	if idle {
		limit = 4 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), limit)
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
	// The test also signs worker commands as control does.
	t.Setenv("RELAIS_WORKER_CREDENTIAL", rand.Text())
	credential, err := workerauth.Load()
	require.NoError(t, err)
	env := append(os.Environ(), "RELAIS_REDIS_ADDR="+addr, "RELAIS_REDIS_PREFIX="+prefix, "RELAIS_SESSIONSTORE_KEY="+strings.Repeat("00", 32))
	start := func(name string, args ...string) clusterprocess.Ready {
		proc, err := manager.Start(dir, name, env, args...)
		require.NoError(t, err)
		ready, err := proc.Ready(ctx)
		require.NoError(t, err)
		return ready
	}
	var relay clusterprocess.Ready
	units := map[string]*idleUnit{}
	var relaySockets string
	if relayIdle {
		// Activation starts both slot members on demand at fixed addresses.
		httpAddr, err := clusterprocess.FreeTCP()
		require.NoError(t, err)
		relay.HTTP = "http://" + httpAddr
		relay.Media, err = clusterprocess.FreeUDP()
		require.NoError(t, err)
		relay.Leg, err = clusterprocess.FreeUDP()
		require.NoError(t, err)
		relaySockets, err = os.MkdirTemp("", "rr-")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, os.RemoveAll(relaySockets)) })
		for _, name := range []string{"a", "b"} {
			args := []string{filepath.Join(dir, "relais-relay"), "-idle-managed", "-runtime-socket", filepath.Join(relaySockets, name), "-host-id", "wake-host",
				"-http", httpAddr, "-media", relay.Media, "-leg", relay.Leg}
			if name == "b" {
				args = append(args, "-standby")
			}
			units["relais-relay@"+name+".service"] = &idleUnit{args: args}
		}
		if commit {
			units[relayStopUnit] = &idleUnit{args: []string{filepath.Join(dir, "relais-control"), "idle-relay-stop", "-slot=default",
				"-member=" + filepath.Join(relaySockets, "a"), "-member=" + filepath.Join(relaySockets, "b")}}
		}
	} else {
		relay = start("relay", filepath.Join(dir, "relais-relay"), "-http", "127.0.0.1:0", "-media", "127.0.0.1:0", "-leg", "127.0.0.1:0")
	}
	control, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	target, err := url.Parse("http://" + control)
	require.NoError(t, err)
	workerArgs := []string{filepath.Join(dir, "relais-worker"), "-name", "0", "-control", target.String(), "-http", "127.0.0.1:0", "-media", "127.0.0.1:0", "-relay-leg", relay.Leg, "-relay-media", relay.Media, "-frame-cache-off"}
	if export || idle || mode == "cold-crowd" {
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
	if mode == "cold-crowd" {
		controlArgs = []string{"-scale-to-zero-store"}
	}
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
	var sink *unansweredSink
	if mode == "commit-usage" {
		sink = newUnansweredSink(t, addr, prefix, admin)
		controlArgs = append(controlArgs, "-durable-store", "-usage-sink", sink.url)
	}
	user, password := "wake-"+rand.Text(), rand.Text()
	wakeHash := prefix + "control:{control}:wake"
	require.NoError(t, admin.Do(ctx, "ACL", "SETUSER", user, "on", ">"+password, "~"+wakeHash, "+ping", "+hello", "+eval", "+evalsha", "+time", "+hgetall", "+hget", "+hmget", "+hset", "+hsetnx", "+hdel", "(+hexists ~"+prefix+"control:{control}:creates)").Err())
	defer func() { require.NoError(t, admin.Do(context.Background(), "ACL", "DELUSER", user).Err()) }()
	// Stand in for systemd's idempotent start-unit operation on hosts without
	// a service manager. A launch for an unreserved generation must fail.
	var starts atomic.Int32
	// strayStarts counts start requests from the restarted activation while no
	// generation was reserved. A late request of the killed one is harmless.
	var strayStarts atomic.Int32
	// holdControls queues control starts without running them, as systemd
	// queues a start job; the supervisor's next start request runs it.
	var holdControls atomic.Bool
	// failStarts fails every control unit start, as a broken unit would.
	var failStarts atomic.Bool
	var unitMu sync.Mutex
	controls := map[string]*clusterprocess.Child{}
	launches := 0
	// controlEnv reaches Redis through the commit proxy. Only the first
	// generation's control uses it, so an injected reread failure never
	// reaches a later generation's startup check.
	controlEnv := env
	proxied := ""
	// Hooks at control's first idle commit. Each signals the test, which
	// places the racing create or crash and then releases the hook.
	atCommit, commitReply := make(chan []string, 1), make(chan []byte, 1)
	release := make(chan struct{})
	waitRelease := func() bool {
		select {
		case <-release:
			return true
		case <-time.After(30 * time.Second):
			return false
		}
	}
	var hook commitHook
	switch mode {
	case "commit-before", "commit-signal-crash-before", "commit-activation-crash":
		hook.before = func(args []string) bool { atCommit <- args; return waitRelease() }
	case "commit-crash", "commit-crash-alone":
		hook.before = func(args []string) bool { atCommit <- args; waitRelease(); return false }
	case "commit-worker-crash-alone":
		hook.match = func(args []string) bool { return slices.Contains(args, "worker_idle") }
		hook.reply = func(reply []byte) bool { commitReply <- reply; return waitRelease() }
	case "commit-after", "commit-signal-crash-after":
		hook.reply = func(reply []byte) bool { commitReply <- reply; return waitRelease() }
	case "commit-lost":
		hook.reply = func(reply []byte) bool { commitReply <- reply; return false }
	case "commit-crash-after", "commit-crash-restart":
		hook.reply = func(reply []byte) bool { commitReply <- reply; waitRelease(); return false }
	case "commit-unknown":
		hook.unknown = true
		hook.reply = func(reply []byte) bool { commitReply <- reply; return false }
	}
	if hook.before != nil || hook.reply != nil {
		if hook.reply == nil {
			hook.reply = func(reply []byte) bool { commitReply <- reply; return true }
		}
		proxy := newCommitProxy(t, addr, hook)
		controlEnv = append(slices.Clone(env), "RELAIS_REDIS_ADDR="+proxy.Addr())
	}
	// The slot's first stop program reaches Redis through a proxy that holds
	// one of its commands, by default its first change. The test then places
	// its action and releases the proxy or ends the program.
	atStop := make(chan []string, 1)
	var stopProxy *commitProxy
	if commit && mode != "commit-worker-crash-alone" {
		stopHook := commitHook{held: atStop, applied: strings.HasPrefix(mode, "commit-stop-fenced")}
		switch {
		case mode == "commit-stop-race" || stopHook.applied:
			// A receipt request names the member's epoch before the last
			// argument. Only the forwarder has one.
			stopHook.match = func(args []string) bool { return slices.Contains(args, "prepare") && args[len(args)-2] != "0" }
		case mode == "commit-stop-crash-after":
			stopHook.match = func(args []string) bool { return slices.Contains(args, "complete") }
		default:
			stopHook.match = func(args []string) bool { return slices.Contains(args, "freeze") }
		}
		stopProxy = newCommitProxy(t, addr, stopHook)
		units[relayStopUnit].firstEnv = []string{"RELAIS_REDIS_ADDR=" + stopProxy.Addr()}
	}
	// storeProxy stands for the store in the store fault modes. Before a
	// cold wake reserves, only activation uses the store; once it has
	// reserved, control does too.
	activationStore := addr
	var storeProxy *commitProxy
	var blockAtStart atomic.Bool
	if mode == "wake-store-blocked" || mode == "wake-store-blocked-startup" {
		storeProxy = newCommitProxy(t, addr, commitHook{})
		activationStore = storeProxy.Addr()
	}
	var traffic trafficLog
	if mode == "commit-quiet" || mode == "commit-activation-crash" {
		activationStore = newObservedProxy(t, addr, commitHook{}, func(what string) { traffic.add("activation", what) }).Addr()
	}
	if mode == "wake-store-blocked-startup" {
		controlEnv = append(slices.Clone(env), "RELAIS_REDIS_ADDR="+storeProxy.Addr())
		blockAtStart.Store(true)
	}
	if idle {
		units["relais-worker@0.service"] = &idleUnit{args: workerArgs}
		if mode == "commit-mixed" {
			media, err := clusterprocess.FreeUDP()
			require.NoError(t, err)
			units["relais-worker@1.service"] = &idleUnit{args: []string{workerArgs[0], "-name", "1", "-control", target.String(), "-media=" + media, "-relay-leg", relay.Leg, "-relay-media", relay.Media, "-frame-cache-off", "-scale-to-zero-store", "-idle-managed", "-connect=dial-out"}}
			controlArgs = append(controlArgs, "-worker", "1=dial-out")
		}
	}
	unitAt := func(name string) (*clusterprocess.Child, int) {
		unitMu.Lock()
		defer unitMu.Unlock()
		return units[name].child, units[name].starts
	}
	workerAt := func() (*clusterprocess.Child, int) { return unitAt("relais-worker@0.service") }
	// The template passes its instance, the generation, as -generation=%i.
	controlUnit := func(generation string) []string {
		args := append([]string{filepath.Join(dir, "relais-control"), "-http", control, "-relay", relay.HTTP, "-worker", "0=" + fixedEndpoint}, controlArgs...)
		if idle {
			args = append(args, "-generation="+generation)
		}
		return args
	}
	supervisor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generation, err := admin.HGet(r.Context(), wakeHash, "generation").Result()
		if err != nil || generation == "" || r.Method != "POST" {
			if (err == nil || errors.Is(err, redis.Nil)) && r.Header.Get("X-Activation") == "activate-restarted" {
				strayStarts.Add(1)
			}
			http.Error(w, "unreserved start", http.StatusConflict)
			return
		}
		if unit := units[strings.TrimPrefix(r.URL.Path, "/")]; unit != nil {
			// Like systemd, an active unit coalesces the start.
			unitMu.Lock()
			defer unitMu.Unlock()
			if unit.child != nil {
				select {
				case <-unit.child.Done():
				default:
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			if err := unit.start(manager, dir, r.URL.Path[1:], env); err != nil {
				http.Error(w, "unit start failed", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/relais-control@"+generation+".service" {
			http.Error(w, "unknown unit", http.StatusConflict)
			return
		}
		if failStarts.Load() {
			http.Error(w, "unit start failed", http.StatusServiceUnavailable)
			return
		}
		if holdControls.Load() {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Like systemd, one unit per generation coalesces repeated starts,
		// and a start request for an exited unit starts it again.
		unitMu.Lock()
		defer unitMu.Unlock()
		if child := controls[generation]; child == nil || exited(child) {
			if child == nil {
				starts.Add(1)
			}
			launches++
			if proxied == "" {
				proxied = generation
			}
			if blockAtStart.CompareAndSwap(true, false) {
				// The store blocks once the reservation has committed.
				storeProxy.hold()
			}
			unitEnv := env
			if generation == proxied {
				unitEnv = controlEnv
			}
			child, err := manager.Start(dir, fmt.Sprintf("control-%d", launches), unitEnv, controlUnit(generation)...)
			if err != nil {
				http.Error(w, "control start failed", http.StatusServiceUnavailable)
				return
			}
			controls[generation] = child
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer supervisor.Close()
	// Keep the socket path under the platform sockaddr_un size limit.
	sockDir, err := os.MkdirTemp("", "rw-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.Remove(sockDir)) })
	socket := filepath.Join(sockDir, "wake.sock")
	activateArgs := []string{filepath.Join(dir, "relais-control"), "activate", "-socket", socket}
	if idle {
		activateArgs = append(activateArgs, "-idle-worker=0")
		if mode == "commit-mixed" {
			activateArgs = append(activateArgs, "-idle-worker=1")
		}
	}
	if relayIdle {
		activateArgs = append(activateArgs, "-idle-relay=a", "-idle-relay=b")
		if commit {
			activateArgs = append(activateArgs, "-idle-relay-stop=default")
		}
	}
	startActivation := func(name string) *clusterprocess.Child {
		launcher := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(launcher, "systemctl"), []byte(`#!/bin/sh
set -eu
[ "$1" = start ] && [ "$2" = --no-block ] && [ "$3" = --no-ask-password ] && [ "$4" = -- ]
shift 4
for unit do
  # Like systemctl, a refused unit exits 5.
  curl --noproxy '*' --silent --fail --request POST --header "X-Activation: `+name+`" "`+supervisor.URL+`/$unit" || exit 5
done
`), 0700))
		child, err := manager.Start(dir, name, []string{"PATH=" + launcher + ":" + os.Getenv("PATH"), "RELAIS_REDIS_ADDR=" + activationStore, "RELAIS_REDIS_PREFIX=" + prefix, "RELAIS_REDIS_USERNAME=" + user, "RELAIS_REDIS_PASSWORD=" + password}, activateArgs...)
		require.NoError(t, err)
		require.Eventually(t, func() bool { _, err := os.Stat(socket); return err == nil }, 5*time.Second, 20*time.Millisecond)
		return child
	}
	activator := startActivation("activate")
	signalAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	roots := x509.NewCertPool()
	// Each run generates a certificate; the caller trusts every run's.
	startSignal := func(name string) *clusterprocess.Child {
		certPath := filepath.Join(dir, name+".pem")
		signal, err := manager.Start(dir, name, []string{"RELAIS_SIGNAL_TOKEN=" + testToken}, filepath.Join(dir, "relais-signal"),
			"-listen", signalAddr, "-control", target.String(), "-activation-socket", socket, "-advertise-ips", "127.0.0.1", "-cert-out", certPath)
		require.NoError(t, err)
		require.NoError(t, signal.WaitLog(ctx, "certificate_sha256="))
		cert, err := os.ReadFile(certPath)
		require.NoError(t, err)
		require.True(t, roots.AppendCertsFromPEM(cert))
		return signal
	}
	signal := startSignal("signal")
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}}
	defer transport.CloseIdleConnections()
	var signalTransport http.RoundTripper = authenticatedTransport{base: transport}
	var refusals coldRefusals
	signalTransport = refusals.observe(signalTransport)
	if mode == "commit-after" || mode == "commit-unknown" {
		// The old generation's control is still running when signal sends
		// it the create, and can accept the connection and exit before
		// serving it.
		signalTransport = retryPending(signalTransport, nil)
	}
	// The startup fault's caller retries its pending create with the same
	// request ID once the store is back.
	storeBack := make(chan struct{})
	if mode == "wake-store-blocked-startup" {
		signalTransport = retryPending(signalTransport, storeBack)
	}
	client := &http.Client{Transport: replayColdAnswer(signalTransport)}
	publicURL := "https://" + signalAddr
	// With the real launcher reachable, health cannot reserve a wake or start a unit.
	requireHealth := func(state string, status int) {
		t.Helper()
		health, body := request(t, &http.Client{Transport: transport, Timeout: 5 * time.Second}, "GET", publicURL+"/health", "", "")
		require.Equal(t, status, health.StatusCode, body)
		require.JSONEq(t, `{"state":"`+state+`"}`, body)
	}
	requireHealth("control_unavailable", http.StatusServiceUnavailable)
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
	var abandoned []string
	// retried is the startup fault's first create after its retry connects.
	var retried *callharness.Call
	if fault {
		switch mode {
		case "wake-store-blocked":
			storeProxy.hold()
		case "wake-driver-failed":
			failStarts.Store(true)
		}
		sent := time.Now()
		dialed := make(chan error, 1)
		go func() {
			c, err := h.Dial(ctx, callharness.CallOptions{})
			retried = c
			dialed <- err
		}()
		var refusal coldRefusal
		require.Eventually(t, func() bool { refusal = refusals.last(); return refusal.at.After(sent) }, 15*time.Second, 5*time.Millisecond)
		t.Logf("%s refused after %v", mode, refusal.at.Sub(sent))
		// A typed, retryable outcome for an undispatched first request,
		// well inside the 10 s request budget.
		require.Equal(t, http.StatusServiceUnavailable, refusal.status)
		switch mode {
		case "wake-store-blocked":
			// The 3 s store read timeout.
			require.Equal(t, "startup_unavailable", refusal.code)
			require.Less(t, refusal.at.Sub(sent), 6*time.Second)
		case "wake-store-blocked-startup":
			// Activation reserved and started control, but cannot read the
			// generation (3 s) or abandon its reservation (3 s): the outcome
			// is uncertain.
			require.Equal(t, "pending", refusal.code)
			require.Less(t, refusal.at.Sub(sent), requestTimeout)
		case "wake-driver-failed":
			require.Equal(t, "startup_unavailable", refusal.code)
			require.Less(t, refusal.at.Sub(sent), 2*time.Second)
		}
		require.NotEmpty(t, refusal.id)
		key, _, _ := strings.Cut(refusal.id, "~")
		if mode != "wake-store-blocked-startup" {
			require.Error(t, receive(t, dialed))
			abandoned = append(abandoned, key)
		}
		if storeProxy != nil {
			// Keep the store blocked past the request budget, then deliver
			// the held commands: the reservation commits after its caller
			// was answered.
			time.Sleep(time.Until(sent.Add(requestTimeout + time.Second)))
			storeProxy.release(t)
			if mode == "wake-store-blocked-startup" {
				// The same request ID, retried as the pending reply asks,
				// creates the call once.
				close(storeBack)
				require.NoError(t, receive(t, dialed))
				require.True(t, admin.HExists(ctx, prefix+"control:{control}:creates", "record:"+key).Val(), "the retry created under the original request ID")
			}
			if mode == "wake-store-blocked" {
				require.Eventually(t, func() bool { return admin.HExists(ctx, wakeHash, "request:"+key).Val() }, 5*time.Second, 5*time.Millisecond, "the held reservation commits late")
			}
		} else {
			// Activation abandoned its reservation; supervision keeps
			// retrying the reserved generation until a start succeeds.
			require.False(t, admin.HExists(ctx, wakeHash, "request:"+key).Val())
			require.NotEmpty(t, admin.HGet(ctx, wakeHash, "generation").Val())
			require.Zero(t, starts.Load())
			requireHealth("cannot_activate", http.StatusServiceUnavailable)
			failStarts.Store(false)
		}
	}
	dialLimit := 12 * time.Second
	if mode == "cold-crowd" {
		dialLimit = 20 * time.Second
	}
	dialCtx, stop := context.WithTimeout(ctx, dialLimit)
	defer stop()
	call := retried
	var crowd []*callharness.Call
	// dialCrowd starts control only after all eight callers have reserved.
	dialCrowd := func(ctx context.Context) []*callharness.Call {
		unitMu.Lock()
		before := launches
		unitMu.Unlock()
		holdControls.Store(true)
		reserved := make(chan int, 1)
		go func() {
			count := 0
			for count < 8 && ctx.Err() == nil {
				time.Sleep(20 * time.Millisecond)
				count = 0
				for _, field := range admin.HKeys(ctx, wakeHash).Val() {
					if strings.HasPrefix(field, "request:") {
						count++
					}
				}
			}
			holdControls.Store(false)
			reserved <- count
		}()
		calls := dialTogether(t, ctx, h, 8)
		require.Equal(t, 8, receive(t, reserved))
		unitMu.Lock()
		defer unitMu.Unlock()
		require.Equal(t, before+1, launches, "one control process served every first caller")
		return calls
	}
	if mode == "cold-crowd" {
		crowd = dialCrowd(dialCtx)
		call, crowd = crowd[0], crowd[1:]
	}
	if call == nil {
		call, err = h.Dial(dialCtx, callharness.CallOptions{})
		require.NoError(t, err)
	}
	dialComplete := time.Now()
	require.EqualValues(t, 1, starts.Load())
	mediaCtx := ctx
	if export {
		mediaCtx = dialCtx
	}
	require.NoError(t, call.SendMedia(mediaCtx, 300*time.Millisecond))
	// Record what is about to stop.
	var serving servingState
	if idle {
		serving = readServingState(t, ctx, admin, prefix)
	}
	var relays []stoppedRelay
	if commit {
		relays = relayMembers(t, relaySockets, unitAt)
	}
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.Len(t, report.Tracks, 1)
	require.Equal(t, "audio", report.Tracks[0].Kind)
	require.Positive(t, report.Tracks[0].Packets)
	require.Zero(t, report.Tracks[0].UnmatchedPayloads)
	require.Zero(t, report.DecryptionFailures.Total())
	for _, other := range crowd {
		requireOwnMedia(t, ctx, other)
	}
	if checkUsage != nil {
		checkUsage(dialComplete)
	}
	if sink != nil {
		sink.delivery(t)
	}
	if idle {
		first, count := workerAt()
		require.Equal(t, 1, count)
		// A reservation that committed late keeps the deployment awake only
		// until it expires undispatched, about 10 s after it commits.
		exitWait := 10 * time.Second
		if storeProxy != nil {
			exitWait = 25 * time.Second
		}
		if mode == "commit-worker-crash-alone" {
			receive(t, commitReply)
			require.NoError(t, first.Signal(syscall.SIGKILL))
			close(release)
		}
		select {
		case <-first.Done():
			if mode != "commit-worker-crash-alone" {
				require.NoError(t, first.Err())
			}
		case <-time.After(exitWait):
			t.Fatal("worker did not exit after the first call")
		}
		for _, key := range abandoned {
			require.False(t, admin.HExists(ctx, wakeHash, "request:"+key).Val(), "the failed create's reservation was reclaimed")
		}
		retirement := prefix + "control:{control}:retirement"
		require.True(t, admin.HExists(ctx, retirement, "worker:0").Val())
		var dialer *clusterprocess.Child
		if mode == "commit-mixed" {
			dialer, count = unitAt("relais-worker@1.service")
			require.Equal(t, 1, count)
			select {
			case <-dialer.Done():
				require.NoError(t, dialer.Err())
			case <-time.After(exitWait):
				t.Fatal("the dial-out worker did not exit after the first call")
			}
			require.True(t, admin.HExists(ctx, retirement, "worker:1").Val())
		}
		generation := serving.generation
		// The stop control sent this worker, with control's authority then.
		var retired mediaworker.IdleWorkerRecord
		require.NoError(t, json.Unmarshal([]byte(admin.HGet(ctx, prefix+"control:{control}", "record:idle-worker:0").Val()), &retired))
		lateWorkerStop := mediaworker.IdleWorkerCommand{Target: retired.Target, Authority: serving.control}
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
		// The budget also covers the stop phase below, with about 2x margin
		// for loaded CI hosts.
		wakeTimeout := 30 * time.Second
		if relayIdle {
			wakeTimeout = 45 * time.Second
		}
		if commit {
			// Also covers the commit attempt and, after a crash, the retirement lease.
			wakeTimeout = 75 * time.Second
			if mode == "commit-quiet" {
				wakeTimeout += quietInterval + 15*time.Second
			}
			if alone {
				wakeTimeout += 75 * time.Second // the limit of a stop
			}
		}
		wakeCtx, stopWake := context.WithTimeout(ctx, wakeTimeout)
		defer stopWake()
		type dialed struct {
			call *callharness.Call
			err  error
		}
		nextCall := make(chan dialed, 1)
		dialing := false
		dialNext := func() {
			dialing = true
			go func() { c, err := h.Dial(wakeCtx, callharness.CallOptions{}); nextCall <- dialed{c, err} }()
		}
		requireIdleAlone := func() {
			t.Helper()
			require.Eventually(t, func() bool {
				exists, err := admin.HExists(ctx, wakeHash, "generation").Result()
				return err == nil && !exists
			}, 90*time.Second, 50*time.Millisecond, "the deployment never went idle")
			require.EqualValues(t, 1, starts.Load())
			dialNext()
			next := receive(t, nextCall)
			require.NoError(t, next.err)
			require.NotEqual(t, generation, admin.HGet(ctx, wakeHash, "generation").Val())
			requireOwnMedia(t, wakeCtx, next.call)
		}
		if mode == "commit-worker-crash-alone" {
			requireIdleAlone()
			return
		}
		var stopped []stoppedRelay
		var plan relayruntime.Slot
		if relayIdle {
			if commit {
				stopper, count := unitAt(relayStopUnit)
				require.Equal(t, 1, count)
				receive(t, atStop)
				// Activation can start an ended program at once, so each mode
				// checks the state of the held command first.
				end := func(signal syscall.Signal) {
					require.NoError(t, stopper.Signal(signal))
					<-stopper.Done()
				}
				switch mode {
				case "commit-relay-crash-alone":
					standby, _ := unitAt("relais-relay@b.service")
					require.NoError(t, standby.Signal(syscall.SIGKILL))
					<-standby.Done()
					stopProxy.release(t)
					requireIdleAlone()
					return
				case "commit-stop-race", "commit-stop-fenced", "commit-stop-fenced-crash":
					stopped, plan = joinedRelays(t, ctx, admin, prefix, relays, serving)
					require.Len(t, stopped, 1, "only the standby stopped")
					var targets map[string]string
					// The call's relaunch clears this fence again.
					require.NoError(t, json.Unmarshal([]byte(admin.HGet(ctx, retirement, "relay:default").Val()), &targets))
					if mode == "commit-stop-race" {
						require.NotContains(t, targets, plan.Forwarder)
					} else {
						require.Contains(t, targets, plan.Forwarder)
						stopped = relays // The forwarder must relaunch too.
					}
					dialNext()
					sequence := strconv.FormatUint(plan.Sequence, 10)
					require.Eventually(t, func() bool { return admin.HGet(ctx, wakeHash, "sequence").Val() != sequence }, 10*time.Second, 5*time.Millisecond)
					if mode == "commit-stop-fenced-crash" {
						end(syscall.SIGKILL)
					} else {
						stopProxy.release(t)
					}
				case "commit-stop-terminated":
					end(syscall.SIGTERM)
					require.NoError(t, stopper.Err())
				case "commit-stop-crash-before":
					require.Zero(t, admin.Exists(ctx, prefix+"control:{control}:idle-relays").Val(), "nothing was frozen")
					end(syscall.SIGKILL)
				case "commit-stop-crash-after":
					stopped, _ = joinedRelays(t, ctx, admin, prefix, relays, serving)
					require.Len(t, stopped, 2, "both relays stopped")
					require.False(t, relaySlotReleased(ctx, admin, prefix))
					end(syscall.SIGKILL)
				default:
					stopProxy.release(t)
				}
				if !strings.HasPrefix(mode, "commit-stop-fenced") && mode != "commit-stop-race" {
					// Activation starts an ended program again.
					require.Eventually(t, func() bool { return relaySlotReleased(ctx, admin, prefix) }, 20*time.Second, 5*time.Millisecond, "the shipped program stopped the slot")
					stopped, plan = joinedRelays(t, ctx, admin, prefix, relays, serving)
					require.Len(t, stopped, 2)
					require.True(t, admin.HExists(ctx, retirement, "relay:default").Val())
				}
			} else {
				stopped, plan = stopIdleRelays(t, addr, prefix, relaySockets, mode, unitAt)
				require.True(t, admin.HExists(ctx, retirement, "relay:default").Val())
			}
		}
		unitMu.Lock()
		firstControl := controls[generation]
		unitMu.Unlock()
		requireBeforeCutoff := func(cutoff string) {
			t.Helper()
			now, err := admin.Time(ctx).Result()
			require.NoError(t, err)
			limit, err := strconv.ParseInt(cutoff, 10, 64)
			require.NoError(t, err)
			require.Less(t, now.UnixMilli(), limit, "the held commit is released before its cutoff")
		}
		// crashSignal sends a create, waits until it has reserved (ready
		// reports the store state), kills signal with the create in flight
		// and returns the create's request ID.
		crashSignal := func(ready func() bool) string {
			before := admin.HKeys(ctx, wakeHash).Val()
			failed := make(chan error, 1)
			go func() { _, err := h.Dial(wakeCtx, callharness.CallOptions{}); failed <- err }()
			var request string
			require.Eventually(t, func() bool {
				for _, field := range admin.HKeys(ctx, wakeHash).Val() {
					if strings.HasPrefix(field, "request:") && !slices.Contains(before, field) {
						request = strings.TrimPrefix(field, "request:")
					}
				}
				return request != "" && ready()
			}, 10*time.Second, 5*time.Millisecond)
			require.NoError(t, signal.Signal(syscall.SIGKILL))
			<-signal.Done()
			require.Error(t, receive(t, failed), "the in-flight create ends with signal")
			return request
		}
		switch mode {
		case "commit-before":
			commitGeneration, sequence, cutoff := commitArgs(receive(t, atCommit))
			require.Equal(t, generation, commitGeneration)
			dialNext()
			// The create reserves while the commit waits at the proxy.
			require.Eventually(t, func() bool { return admin.HGet(ctx, wakeHash, "sequence").Val() != sequence }, 10*time.Second, 5*time.Millisecond)
			// Released before its cutoff, the commit can be refused only by
			// the admitted work, not by the primary clock.
			requireBeforeCutoff(cutoff)
			close(release)
			require.False(t, commitApplied(receive(t, commitReply)), "the reservation refused the commit")
		case "commit-signal-crash-before":
			_, sequence, _ := commitArgs(receive(t, atCommit))
			abandoned = append(abandoned, crashSignal(func() bool { return admin.HGet(ctx, wakeHash, "sequence").Val() != sequence }))
			close(release)
			require.False(t, commitApplied(receive(t, commitReply)), "the reservation refused the commit")
			startSignal("signal-restarted")
		case "commit-signal-crash-after":
			require.True(t, commitApplied(receive(t, commitReply)))
			abandoned = append(abandoned, crashSignal(func() bool {
				g := admin.HGet(ctx, wakeHash, "generation").Val()
				return g != "" && g != generation
			}))
			close(release)
			startSignal("signal-restarted")
		case "commit-activation-crash":
			_, _, cutoff := commitArgs(receive(t, atCommit))
			require.NoError(t, activator.Signal(syscall.SIGKILL))
			<-activator.Done()
			requireBeforeCutoff(cutoff)
			close(release)
			require.True(t, commitApplied(receive(t, commitReply)), "the commit needs no activation")
			// The service manager clears the runtime directory of the dead unit.
			require.NoError(t, os.Remove(socket))
			restarted := time.Now()
			startActivation("activate-restarted")
			// Its supervisor reads the desired generation and finds none.
			require.Eventually(t, func() bool {
				return slices.ContainsFunc(traffic.since(restarted, "activation"), func(e trafficEvent) bool { return strings.Contains(e.what, " supervise ") })
			}, 5*time.Second, 10*time.Millisecond)
		case "commit-crash":
			receive(t, atCommit)
			require.NoError(t, firstControl.Signal(syscall.SIGKILL))
			<-firstControl.Done()
			close(release)
			require.Equal(t, generation, admin.HGet(ctx, wakeHash, "generation").Val(), "the commit never reached the primary")
			dialNext()
		case "commit-crash-alone":
			receive(t, atCommit)
			require.NoError(t, firstControl.Signal(syscall.SIGKILL))
			<-firstControl.Done()
			close(release)
			require.Equal(t, generation, admin.HGet(ctx, wakeHash, "generation").Val(), "the commit never reached the primary")
			requireIdleAlone()
			return
		case "commit-after":
			require.True(t, commitApplied(receive(t, commitReply)))
			dialNext()
			// The create reserves a new generation before control learns the outcome.
			require.Eventually(t, func() bool {
				g := admin.HGet(ctx, wakeHash, "generation").Val()
				return g != "" && g != generation
			}, 10*time.Second, 5*time.Millisecond)
			close(release)
		case "commit-lost":
			require.True(t, commitApplied(receive(t, commitReply)))
		case "commit-crash-after":
			require.True(t, commitApplied(receive(t, commitReply)))
			require.NoError(t, firstControl.Signal(syscall.SIGKILL))
			<-firstControl.Done()
			close(release)
		case "commit-unknown":
			require.True(t, commitApplied(receive(t, commitReply)))
			dialNext()
			// The create reserves a new generation while the old control
			// still retires with its reread failing.
			require.Eventually(t, func() bool {
				g := admin.HGet(ctx, wakeHash, "generation").Val()
				return g != "" && g != generation
			}, 10*time.Second, 5*time.Millisecond)
		case "commit-crash-restart":
			require.True(t, commitApplied(receive(t, commitReply)))
			holdControls.Store(true)
			require.NoError(t, firstControl.Signal(syscall.SIGKILL))
			<-firstControl.Done()
			close(release)
			dialNext()
			require.Eventually(t, func() bool {
				g := admin.HGet(ctx, wakeHash, "generation").Val()
				return g != "" && g != generation
			}, 10*time.Second, 5*time.Millisecond)
			// Restart=on-failure restarts the killed unit for its own generation
			// before the new generation's unit starts.
			restarted, err := manager.Start(dir, "control-restarted", controlEnv, controlUnit(generation)...)
			require.NoError(t, err)
			select {
			case <-restarted.Done():
				require.NoError(t, restarted.Err())
			case <-time.After(15 * time.Second):
				t.Fatal("the restarted control adopted the new generation")
			}
			holdControls.Store(false)
		}
		if committed {
			// Control commits, or settles its lost reply from the primary, and
			// exits cleanly; so does every stopped member.
			participants := []*clusterprocess.Child{stopped[0].child, stopped[1].child}
			if mode != "commit-crash-after" && mode != "commit-crash-restart" {
				participants = append(participants, firstControl)
			}
			if !raced {
				// Its next poll can read a raced create's generation instead.
				stopper, _ := unitAt(relayStopUnit)
				participants = append(participants, stopper)
			}
			for _, child := range participants {
				select {
				case <-child.Done():
					require.NoError(t, child.Err())
				case <-time.After(15 * time.Second):
					t.Fatal("a participant kept running after the idle commit")
				}
			}
		}
		if sink != nil {
			require.Empty(t, sink.deliveries, "the stopped control tried once")
		}
		if committed && !raced {
			require.Zero(t, admin.HExists(ctx, wakeHash, "generation").Val(), "the commit retired the generation")
			lease := admin.HMGet(ctx, prefix+"control:{control}", "holder", "epoch").Val()
			require.Equal(t, "", lease[0], "the commit released the exact tenure")
			require.NotNil(t, lease[1], "epoch history remains")
			requireHealth("intentionally_idle", http.StatusOK)
			require.Zero(t, admin.HExists(ctx, wakeHash, "generation").Val(), "health reserved a wake")
			require.EqualValues(t, 1, starts.Load())
			// A delayed start for the retired generation binds nothing.
			stale, err := manager.Start(dir, "delayed-after-commit", env, workerArgs...)
			require.NoError(t, err)
			select {
			case <-stale.Done():
				require.NoError(t, stale.Err())
			case <-time.After(3 * time.Second):
				t.Fatal("a delayed start resurrected a worker after the commit")
			}
			if mode == "commit-quiet" {
				requireQuietInterval(t, ctx, &traffic, admin, addr, activationStore, prefix, dir,
					[]string{control, strings.TrimPrefix(workerURL, "http://"), strings.TrimPrefix(relay.HTTP, "http://")},
					[]string{workerMedia, relay.Media, relay.Leg},
					func() int {
						unitMu.Lock()
						defer unitMu.Unlock()
						total := launches
						for _, unit := range units {
							total += unit.starts
						}
						return total
					})
				requireRetainedPeak(t, ctx, admin, addr, prefix, dir, 1)
				require.EqualValues(t, 1, starts.Load())
			}
		}
		var next *callharness.Call
		if mode == "commit-crowd" {
			crowd = dialCrowd(wakeCtx)
			next, crowd = crowd[0], crowd[1:]
		} else {
			if !dialing {
				dialNext()
			}
			select {
			case d := <-nextCall:
				require.NoError(t, d.err)
				next = d.call
			case <-wakeCtx.Done():
				t.Fatal("the next call did not connect")
			}
		}
		if sink != nil {
			ended := sink.delivery(t)
			require.NoError(t, next.SendMedia(wakeCtx, 300*time.Millisecond))
			require.Eventually(t, func() bool { return audioPackets(next) > 0 }, 10*time.Second, 5*time.Millisecond)
			select {
			case <-ended:
				t.Fatal("media did not flow before the usage delivery ended")
			default:
			}
		}
		second, count := workerAt()
		require.Equal(t, 2, count)
		require.NotEqual(t, first.PID(), second.PID())
		ready, err := second.Ready(ctx)
		require.NoError(t, err)
		require.Equal(t, workerURL, ready.HTTP)
		require.Equal(t, workerMedia, ready.Media)
		if committed {
			require.NotEqual(t, generation, admin.HGet(ctx, wakeHash, "generation").Val())
			require.EqualValues(t, 2, starts.Load())
		} else {
			require.Equal(t, generation, admin.HGet(ctx, wakeHash, "generation").Val())
		}
		require.Eventually(t, func() bool { return admin.HLen(ctx, retirement).Val() == 0 }, 15*time.Second, 20*time.Millisecond)
		if dialer != nil {
			// The settled retirement shows that the new process rejoined.
			relaunched, count := unitAt("relais-worker@1.service")
			require.Equal(t, 2, count)
			require.NotEqual(t, dialer.PID(), relaunched.PID())
			require.False(t, exited(relaunched))
		}
		for _, member := range stopped {
			// Each stopped member exited and a fresh instance took its socket.
			child, count := unitAt(member.unit)
			require.Equal(t, 2, count, member.unit)
			require.NotEqual(t, member.child.PID(), child.PID())
			require.NoError(t, member.child.Err())
			require.NotEqual(t, member.instance, runtimeInstance(t, member.socket))
		}
		if mode == "commit-stop-race" {
			for _, member := range relays {
				if member.instance != plan.Forwarder {
					continue
				}
				child, count := unitAt(member.unit)
				require.Equal(t, 1, count)
				require.Equal(t, member.child.PID(), child.PID())
				require.False(t, exited(child), "the forwarder kept serving")
			}
		}
		if commit {
			// One stop program serves each generation.
			want := 1
			if strings.Contains(mode, "crash") && strings.HasPrefix(mode, "commit-stop-") || mode == "commit-stop-terminated" {
				want++
			}
			if committed {
				want++
			}
			require.Eventually(t, func() bool {
				child, count := unitAt(relayStopUnit)
				return !exited(child) && (raced || count == want)
			}, 10*time.Second, 20*time.Millisecond, "the next idle has a stop program")
		}
		if commit {
			// One authoritative controller: a commit or a crash hands control
			// to exactly one successor tenure; a refused commit keeps it.
			want := plan.Control.Epoch + 1
			switch {
			case refused:
				want--
			case mode == "commit-unknown":
				// The old generation's control claims once more, finds the
				// new generation and releases its claim before exiting. A
				// restarted unit exits before it claims.
				want++
			}
			lease := admin.HMGet(ctx, prefix+"control:{control}", "holder", "epoch").Val()
			require.NotEmpty(t, lease[0])
			require.Equal(t, strconv.FormatUint(want, 10), lease[1])
			// A late stop for each retired member reaches the successor that
			// now owns its runtime socket and is refused.
			for _, member := range stopped {
				cmd := relayruntime.Stop{Identity: relayruntime.Identity{Slot: plan.Slot, Instance: member.instance, Generation: plan.Generation}, Sequence: plan.Sequence}
				if member.instance == plan.Forwarder {
					cmd.Epoch = plan.Epoch
				}
				require.Equal(t, relayruntime.WrongIdentity, lateStop(t, member.socket, cmd).Refused, member.unit)
			}
		}
		if relayIdle {
			// The slot's forwarder serves the retained addresses.
			status, err := (&controlplane.RemoteRelay{URL: relay.HTTP}).Status(ctx)
			require.NoError(t, err)
			require.Equal(t, relay.Media, status.Public.String())
			for _, member := range stopped {
				require.NotEqual(t, member.instance, status.Instance)
			}
		}
		if !dialOut {
			// The stop for the retired worker, and its close, arrive late at
			// the relaunched process on the same name and addresses. Both are
			// refused, and that process keeps serving the call.
			workerClient := credential.WorkerClient(&http.Client{}, "0")
			for _, closing := range []bool{false, true} {
				cmd := lateWorkerStop
				cmd.Close = closing
				var got mediaworker.IdleWorkerTarget
				err := privateapi.Do(ctx, workerClient, workerURL, http.MethodPost, "/idle-retirement", cmd, &got, mediaworker.RemoteErrors)
				require.ErrorIs(t, err, mediaworker.ErrStaleTenure, "close=%v", closing)
			}
			require.False(t, exited(second), "a late stop stopped the relaunched worker")
		}
		for _, c := range append(crowd, next) {
			requireOwnMedia(t, wakeCtx, c)
		}
		requireNoStrandedSession(t, ctx, admin, prefix, 2+len(crowd), abandoned...)
		if sink != nil {
			sink.requireRetained(t)
		}
		require.Zero(t, strayStarts.Load(), "the restarted activation asked for a start without a reservation")

		manager.Stop(false)
		<-second.Done()
		listener, err := net.Listen("tcp", strings.TrimPrefix(workerURL, "http://"))
		require.NoError(t, err)
		require.NoError(t, listener.Close())
		packet, err := net.ListenPacket("udp", workerMedia)
		require.NoError(t, err)
		require.NoError(t, packet.Close())
		if relayIdle {
			listener, err := net.Listen("tcp", strings.TrimPrefix(relay.HTTP, "http://"))
			require.NoError(t, err)
			require.NoError(t, listener.Close())
			for _, addr := range []string{relay.Media, relay.Leg} {
				packet, err := net.ListenPacket("udp", addr)
				require.NoError(t, err)
				require.NoError(t, packet.Close())
			}
			for _, name := range []string{"a", "b"} {
				_, err := os.Stat(filepath.Join(relaySockets, name))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		}
		_, err = os.Stat(socket)
		require.ErrorIs(t, err, os.ErrNotExist)
		return
	}
	require.Equal(t, []string{"generation"}, admin.HKeys(ctx, wakeHash).Val(), "control settled the wake")
}

const relayStopUnit = "relais-relay-stop@default.service"

type idleUnit struct {
	args []string
	// firstEnv applies only to the unit's first process.
	firstEnv []string
	child    *clusterprocess.Child
	starts   int
}

func (u *idleUnit) start(manager *clusterprocess.Manager, dir, name string, env []string) error {
	if u.starts == 0 {
		env = append(slices.Clone(env), u.firstEnv...)
	}
	child, err := manager.Start(dir, fmt.Sprintf("%s-%d", name, u.starts), env, u.args...)
	if err == nil {
		u.child = child
		u.starts++
	}
	return err
}

// servingState is the generation and control tenure that served the first call.
type servingState struct {
	generation string
	control    sessionstore.ControlLease
}

func readServingState(t *testing.T, ctx context.Context, admin *redis.Client, prefix string) servingState {
	t.Helper()
	generation, err := admin.HGet(ctx, prefix+"control:{control}:wake", "generation").Result()
	require.NoError(t, err)
	lease := admin.HMGet(ctx, prefix+"control:{control}", "holder", "epoch").Val()
	holder, ok := lease[0].(string)
	require.True(t, ok, "control holder")
	epoch, ok := lease[1].(string)
	require.True(t, ok, "control epoch")
	authority, err := strconv.ParseUint(epoch, 10, 64)
	require.NoError(t, err)
	return servingState{generation, sessionstore.ControlLease{Holder: holder, Epoch: authority}}
}

type stoppedRelay struct {
	unit, socket, instance string
	child                  *clusterprocess.Child
}

func relayMembers(t *testing.T, sockets string, unitAt func(string) (*clusterprocess.Child, int)) []stoppedRelay {
	t.Helper()
	var members []stoppedRelay
	for _, name := range []string{"a", "b"} {
		member := stoppedRelay{unit: "relais-relay@" + name + ".service", socket: filepath.Join(sockets, name)}
		member.child, _ = unitAt(member.unit)
		member.instance = runtimeInstance(t, member.socket)
		members = append(members, member)
	}
	return members
}

func relaySlotReleased(ctx context.Context, admin *redis.Client, prefix string) bool {
	var state struct {
		Released bool `json:"released"`
	}
	raw := admin.HGet(ctx, prefix+"control:{control}:idle-relays", "state:default").Val()
	return json.Unmarshal([]byte(raw), &state) == nil && state.Released
}

// joinedRelays returns the members that joined the stop program's stop, and
// the plan that the program derived.
func joinedRelays(t *testing.T, ctx context.Context, admin *redis.Client, prefix string, relays []stoppedRelay, serving servingState) ([]stoppedRelay, relayruntime.Slot) {
	t.Helper()
	fields := admin.HGetAll(ctx, prefix+"control:{control}:idle-relays").Val()
	require.Equal(t, serving.generation, fields["generation"])
	plan := relayruntime.Slot{Slot: "default", Generation: serving.generation, Control: serving.control}
	var err error
	plan.Sequence, err = strconv.ParseUint(fields["sequence"], 10, 64)
	require.NoError(t, err)
	var roster map[string]string
	require.NoError(t, json.Unmarshal([]byte(fields["roster:default"]), &roster))
	var state struct {
		Joined map[string]bool `json:"joined"`
	}
	require.NoError(t, json.Unmarshal([]byte(fields["state:default"]), &state))
	require.Len(t, roster, len(relays), "the exact roster")
	var members []stoppedRelay
	for _, relay := range relays {
		epoch, err := strconv.ParseUint(roster[relay.instance], 10, 64)
		require.NoError(t, err, "%s is in the frozen roster", relay.unit)
		if epoch != 0 {
			plan.Forwarder, plan.Epoch = relay.instance, epoch
		}
		if state.Joined[relay.instance] {
			members = append(members, relay)
		}
	}
	require.NotEmpty(t, plan.Forwarder)
	require.Len(t, state.Joined, len(members), "one receipt per stopped member and no other")
	return members, plan
}

func runtimeInstance(t *testing.T, socket string) string {
	t.Helper()
	var id relayruntime.Identity
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			return false
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		return json.NewDecoder(conn).Decode(&id) == nil
	}, 10*time.Second, 20*time.Millisecond)
	return id.Instance
}

// skipComplete interrupts the runtime after release, before it marks the slot released.
type skipComplete struct{ *sessionstore.Redis }

var errNotCompleted = errors.New("runtime interrupted before marking the slot released")

func (skipComplete) CompleteRelayIdle(context.Context, sessionstore.ControlLease, sessionstore.RelayIdleRoster) error {
	return errNotCompleted
}

// skipForwarder interrupts the runtime after the standby joined.
type skipForwarder struct {
	*sessionstore.Redis
	forwarder string
}

var errInterrupted = errors.New("runtime interrupted before the forwarder stop")

func (s skipForwarder) PrepareRelayIdleStop(ctx context.Context, guard sessionstore.ControlLease, r sessionstore.RelayIdleReceipt) error {
	if r.Instance == s.forwarder {
		return errInterrupted
	}
	return s.Redis.PrepareRelayIdleStop(ctx, guard, r)
}

// stopIdleRelays plays the slot's stop program under control's open proposal
// and interrupts it at a place where the shipped program would continue.
// It returns the members that joined their stop.
func stopIdleRelays(t *testing.T, addr, prefix, sockets, mode string, unitAt func(string) (*clusterprocess.Child, int)) ([]stoppedRelay, relayruntime.Slot) {
	forwarder := mode != "retire-standby"
	t.Helper()
	ctx := t.Context()
	db, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	admin := redis.NewClient(&redis.Options{Addr: addr})
	defer func() { _ = admin.Close() }()
	control := admin.HMGet(ctx, prefix+"control:{control}", "holder", "epoch").Val()
	epoch, err := strconv.ParseUint(control[1].(string), 10, 64)
	require.NoError(t, err)
	guard := sessionstore.ControlLease{Holder: control[0].(string), Epoch: epoch}
	gate := admin.HMGet(ctx, prefix+"control:{control}:wake", "generation", "sequence", "proposed").Val()
	require.Equal(t, "1", gate[2], "control keeps the idle proposal open")
	sequence, err := strconv.ParseUint(gate[1].(string), 10, 64)
	require.NoError(t, err)
	lease, err := db.GetRelay(ctx, "default")
	require.NoError(t, err)
	plan := relayruntime.Slot{Slot: "default", Generation: gate[0].(string), Sequence: sequence, Control: guard, Forwarder: lease.Forwarder.Owner, Epoch: lease.Epoch}
	var members []stoppedRelay
	for _, member := range relayMembers(t, sockets, unitAt) {
		plan.Members = append(plan.Members, relayruntime.Member{Instance: member.instance, Socket: member.socket})
		if forwarder || member.instance != lease.Forwarder.Owner {
			members = append(members, member)
		}
	}
	require.Len(t, members, map[bool]int{true: 2, false: 1}[forwarder])
	if forwarder {
		_, err = relayruntime.StopSlot(ctx, skipComplete{db}, plan)
		require.ErrorIs(t, err, errNotCompleted)
	} else {
		_, err = relayruntime.StopSlot(ctx, skipForwarder{db, lease.Forwarder.Owner}, plan)
		require.ErrorIs(t, err, errInterrupted)
	}
	state := admin.HGet(ctx, prefix+"control:{control}:idle-relays", "state:default").Val()
	var joined struct {
		Joined map[string]bool `json:"joined"`
	}
	require.NoError(t, json.Unmarshal([]byte(state), &joined))
	for _, member := range members {
		require.True(t, joined.Joined[member.instance], "%s joined its stop", member.unit)
	}
	return members, plan
}

// dialTogether offers count calls at once and returns them with distinct IDs.
func dialTogether(t *testing.T, ctx context.Context, h *callharness.Harness, count int) []*callharness.Call {
	t.Helper()
	calls, errs := make([]*callharness.Call, count), make([]error, count)
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			<-begin
			calls[i], errs[i] = h.Dial(ctx, callharness.CallOptions{})
		})
	}
	close(begin)
	wg.Wait()
	ids := make(map[string]bool, count)
	for i := range count {
		require.NoError(t, errs[i], "caller %d", i)
		ids[calls[i].SessionID()] = true
	}
	require.Len(t, ids, count)
	return calls
}

func audioPackets(c *callharness.Call) int {
	if audio := c.RelaySnapshot().Track("audio"); audio != nil {
		return int(audio.Packets)
	}
	return 0
}

// requireOwnMedia sends media, ends the call and requires new packets back,
// all of them its own.
func requireOwnMedia(t *testing.T, ctx context.Context, c *callharness.Call) {
	t.Helper()
	before := audioPackets(c)
	require.NoError(t, c.SendMedia(ctx, 300*time.Millisecond))
	report, err := c.Hangup(ctx)
	require.NoError(t, err)
	require.Len(t, report.Tracks, 1)
	require.Greater(t, int(report.Tracks[0].Packets), before)
	require.Zero(t, report.Tracks[0].UnmatchedPayloads)
	require.Zero(t, report.DecryptionFailures.Total())
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatal("the expected event did not arrive")
		panic("unreachable")
	}
}

func exited(c *clusterprocess.Child) bool {
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}
