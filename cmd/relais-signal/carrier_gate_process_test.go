package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/processidentity"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// The tests of this file are the gate of the cold carrier (#697): ten whole
// cycles, and one test for each fault. They take minutes, so scale-to-zero-gates.yml
// runs them and the unit job does not.
func requireCarrierGate(t *testing.T) {
	t.Helper()
	if os.Getenv("RELAIS_TEST_CARRIER_GATE") != "1" {
		t.Skip("run make test-carrier-gate, or set RELAIS_TEST_CARRIER_GATE=1")
	}
}

func TestCarrierGateTenCycles(t *testing.T) {
	requireCarrierGate(t)
	h := startCarrierHosts(t)
	var calls []*carrierCall
	for range 10 {
		calls = append(calls, h.cycle(t))
	}
	report := func(name string, step func(*carrierCall) time.Duration) {
		var times []time.Duration
		for _, c := range calls {
			times = append(times, step(c).Round(time.Millisecond))
		}
		slices.Sort(times)
		t.Logf("%s: minimum %v, median %v, maximum %v", name, times[0], (times[4]+times[5])/2, times[9])
	}
	report("audio on the carrier", func(c *carrierCall) time.Duration { return c.audible })
	report("on the media host", func(c *carrierCall) time.Duration { return c.moved })
	report("idle after its end", func(c *carrierCall) time.Duration { return c.idle })
}

// lossyRelay is the network before the relay's public address. While blocked it
// drops all that callers send, so the relay never answers their checks.
type lossyRelay struct {
	blocked atomic.Bool
	dropped atomic.Int64
}

// loseChecks puts the relay on a new address behind a lossyRelay.
func (h *carrierHosts) loseChecks(t *testing.T) *lossyRelay {
	t.Helper()
	listen, err := clusterprocess.FreeUDP()
	require.NoError(t, err)
	for _, name := range []string{"relais-relay@a.service", "relais-relay@b.service"} {
		h.units[name].args = append(h.units[name].args, "-media="+listen, "-advertise-media="+h.relayMedia)
	}
	public, err := net.ListenPacket("udp4", h.relayMedia)
	require.NoError(t, err)
	t.Cleanup(func() { _ = public.Close() })
	l := &lossyRelay{}
	l.blocked.Store(true)
	go func() {
		callers := map[string]net.Conn{}
		packet := make([]byte, 2048)
		for {
			n, caller, err := public.ReadFrom(packet)
			if err != nil {
				for _, c := range callers {
					_ = c.Close()
				}
				return
			}
			if l.blocked.Load() {
				l.dropped.Add(1)
				continue
			}
			relay := callers[caller.String()]
			if relay == nil {
				if relay, err = net.Dial("udp4", listen); err != nil {
					continue
				}
				callers[caller.String()] = relay
				go func() {
					reply := make([]byte, 2048)
					for {
						n, err := relay.Read(reply)
						if err != nil {
							return
						}
						_, _ = public.WriteTo(reply[:n], caller)
					}
				}()
			}
			_, _ = relay.Write(packet[:n])
		}
	}()
	return l
}

// The media host is up, but its relay never answers the checks of the caller.
// ADR 0018: control aborts each change after 3 s and goes back to the same
// allocation, and tries again with a longer delay. The first call reaches the
// host when the checks pass again. For the second they never do: it stays on the
// carrier until one minute before the function's limit and then ends with a
// recorded reason. Neither call has a second allocation or owner.
func TestCarrierGateRelayDropsChecks(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	h := startCarrierHosts(t)
	network := h.loseChecks(t)

	c := h.dial(t)
	h.boot(t)
	stop := h.send(t, c)
	requireBackoff(t, h.follow(t, c, 40*time.Second, func(_ sessionstore.CarrierRecord, failed []failedChange) bool { return len(failed) == 1 }))
	require.Positive(t, network.dropped.Load())
	network.blocked.Store(false)
	h.requireMoved(t, c)
	stop()
	requireOwnMedia(t, h.ctx, c.Call)
	h.requireIdle(t, c, time.Now())

	network.blocked.Store(true)
	h.mu.Lock()
	h.functionLifetime = 105 * time.Second
	h.mu.Unlock()
	c = h.dial(t)
	h.boot(t)
	go func() { _ = c.SendMedia(h.ctx, 5*time.Minute) }() // ends with the call
	limit := h.functionLifetime - time.Minute
	var end string
	changes := h.follow(t, c, limit+20*time.Second, func(rec sessionstore.CarrierRecord, _ []failedChange) bool {
		end = rec.End
		return end != ""
	})
	ended := time.Now()
	require.Equal(t, sessionstore.CarrierFunctionLimit, end)
	require.Greater(t, ended.Sub(c.started), limit-5*time.Second)
	require.GreaterOrEqual(t, len(changes), 4)
	requireBackoff(t, changes)
	last := len(changes) - 1
	require.Greater(t, changes[last-1].back.atMost(changes[last].start), changes[0].back.atLeast(changes[1].start)+2*time.Second, "the wait did not grow")
	_, err := h.store.Get(h.ctx, c.SessionID())
	require.ErrorIs(t, err, sessionstore.ErrEnded)
	require.Contains(t, h.events(t, c), sessionstore.CarrierFunctionLimit, "the caller can read the reason")
	require.Eventually(t, func() bool { return h.turn.server.AllocationCount() == 0 }, 5*time.Second, 20*time.Millisecond, "the allocation outlived the call")
	t.Logf("ended %v after the dial and %d failed changes, allocation closed %v later", ended.Sub(c.started), len(changes), time.Since(ended))
	h.requireIdle(t, c, ended)
}

// onCarrier reads the call's record and requires that it is not on a relay.
func (h *carrierHosts) onCarrier(t *testing.T, c *carrierCall) (sessionstore.CarrierRecord, sessionstore.RelayAssignment) {
	t.Helper()
	rec, at, err := h.store.Carrier(h.ctx, c.SessionID())
	require.NoError(t, err)
	require.Equal(t, rec.Slot, at.Slot, "the call left the carrier")
	return rec, at
}

// span holds the moment of a change that polling saw: not before the last read
// without it began, and not after the first read with it ended.
type span struct{ earliest, latest time.Time }

// atLeast and atMost bound the time from one change to a later one. A slow poll
// makes them wider and never wrong.
func (from span) atLeast(to span) time.Duration { return to.earliest.Sub(from.latest) }
func (from span) atMost(to span) time.Duration  { return to.latest.Sub(from.earliest) }

// failedChange is one change to the relay that control rolled back. The caller's
// audio is counted when the call is settled on its allocation again, and at the
// last read before the next change or at the end of the call.
type failedChange struct {
	start, abort, back span
	audio, audioAfter  int
}

// follow reads the call on its carrier until done, and returns every failed
// change that is settled by then.
func (h *carrierHosts) follow(t *testing.T, c *carrierCall, within time.Duration, done func(sessionstore.CarrierRecord, []failedChange) bool) []failedChange {
	t.Helper()
	var settled []failedChange
	var open *failedChange
	last := time.Now()
	for deadline := last.Add(within); ; time.Sleep(20 * time.Millisecond) {
		began := time.Now()
		rec, at := h.onCarrier(t, c)
		now := span{last, time.Now()}
		last = began
		audio := audioPackets(c.Call)
		switch {
		case open == nil && at.Pending == h.slot:
			open = &failedChange{start: now}
		case open != nil && open.abort == (span{}) && at.Pending != h.slot:
			open.abort = now
		}
		if n := len(settled); n != 0 && open == nil {
			settled[n-1].audioAfter = audio
		}
		// Each failed change uses two generations: the change and its rollback.
		if open != nil && open.abort != (span{}) && at.Pending == "" && at.Generation == uint64(2*len(settled)+2) {
			open.back, open.audio, open.audioAfter = now, audio, audio
			settled = append(settled, *open)
			open = nil
			h.requireOneAllocation(t)
		}
		if done(rec, settled) {
			return settled
		}
		require.True(t, began.Before(deadline), "after %v: %+v at %+v", within, rec, at)
	}
}

// requireBackoff checks the times of ADR 0018: control aborts a change after 3 s,
// before the 5 s limit, and waits before the next one. The wait begins at 1 s
// after the caller confirmed the rollback, and doubles.
func requireBackoff(t *testing.T, changes []failedChange) {
	t.Helper()
	for i, change := range changes {
		t.Logf("change %d: aborted after %v, on the carrier again after %v", i+1, change.start.atMost(change.abort), change.start.atMost(change.back))
		// Control counts the 3 s from before it writes the change, so a slow
		// control makes the seen time shorter.
		require.GreaterOrEqual(t, change.start.atMost(change.abort), 2*time.Second, "change %d was aborted early", i+1)
		require.Less(t, change.start.atLeast(change.abort), 4500*time.Millisecond, "change %d was aborted late", i+1)
		if i == 0 {
			continue
		}
		back, wait := changes[i-1], time.Second<<(i-1)
		t.Logf("change %d: %v after the last one was rolled back, with %d audio packets", i+1, back.back.atMost(change.start), back.audioAfter-back.audio)
		require.GreaterOrEqual(t, back.back.atMost(change.start), wait, "change %d came too early", i+1)
		require.Less(t, back.back.atLeast(change.start), wait+8*time.Second, "change %d came too late", i+1)
		require.Greater(t, back.audioAfter, back.audio, "no audio between change %d and %d", i, i+1)
	}
}

// events reads the event stream of an ended call.
func (h *carrierHosts) events(t *testing.T, c *carrierCall) string {
	t.Helper()
	r, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.harness.SignalingURL()+"/"+c.SessionID()+"/events", nil)
	require.NoError(t, err)
	resp, err := h.caller.RoundTrip(r)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

// Control is killed at a chosen point while the call is on its allocation.
// Activation starts it again in the same generation. The function worker and the
// caller keep the call and its media, and the next control finishes the work of
// the first: the create, the move to the media host and the end of the function.
func TestCarrierGateControlCrash(t *testing.T) {
	requireCarrierGate(t)
	command := func(names ...string) func([]string) bool {
		return func(args []string) bool {
			for _, name := range names {
				if !slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, name) }) {
					return false
				}
			}
			return true
		}
	}
	created, retired := command("public_create"), command("retire_worker", "function-")
	for _, tc := range []struct {
		name  string
		match func([]string) bool // the store command at which control dies
		// With reply, control dies after the store ran the command with this
		// result, and before it has the reply. Otherwise the store never gets it.
		reply string
	}{
		{name: "on the carrier"},
		{name: "create not settled", match: created},
		{name: "create settled", match: created, reply: "*1\r\n$2\r\nok\r\n"},
		{name: "function not retired", match: retired},
		{name: "function retired", match: retired, reply: "*1\r\n:1\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := startCarrierHosts(t)
			h.stopFunctions(t)
			killed := make(chan string, 1) // the generation of the control that died
			if tc.match != nil {
				hook := commitHook{match: tc.match}
				if tc.reply == "" {
					hook.before = func([]string) bool { killed <- h.killControl(); return false }
				} else {
					hook.reply = func(got []byte) bool {
						if string(got) != tc.reply {
							t.Errorf("the store did not run the command: %q", got)
							killed <- ""
							return true
						}
						killed <- h.killControl()
						return false
					}
				}
				h.firstControlEnv = []string{"RELAIS_REDIS_ADDR=" + newCommitProxy(t, h.addr, hook).Addr()}
			}
			c := h.dial(t)
			if tc.match == nil {
				before := audioPackets(c.Call)
				killed <- h.killControl()
				require.NoError(t, c.SendMedia(h.ctx, 2*time.Second))
				got := audioPackets(c.Call) - before
				require.Greater(t, got, 80, "the caller lost audio with control")
				t.Logf("%d of 100 audio packets came back in the 2 s after the kill", got)
			}
			h.boot(t)
			stop := h.send(t, c)
			h.requireMoved(t, c)
			generation := receive(t, killed)
			require.NotEmpty(t, generation, "control was not killed")
			h.requireFunctionGone(t)
			stop()
			requireOwnMedia(t, h.ctx, c.Call)
			require.Equal(t, generation, h.generation())
			// After the idle commit, a start that read the old generation just before
			// it is possible. That control stops at once.
			h.mu.Lock()
			runs := h.controlRuns
			h.mu.Unlock()
			require.Equal(t, 2, runs)
			h.requireIdle(t, c, time.Now())
			for _, a := range c.attempts {
				require.Equal(t, c.attempts[0].id, a.id)
			}
		})
	}
}

// stopFunctions ends the function workers that a failed test leaves. The death
// of the control that started them takes them from the process manager. The
// identity is fixed before the command is read, and Fence checks it again right
// before the kill, so a reused PID is safe.
func (h *carrierHosts) stopFunctions(t *testing.T) {
	t.Cleanup(func() {
		if !t.Failed() {
			return // requireIdle found no process
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pids, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=", "-o", "command=").Output()
		if err != nil {
			t.Logf("function workers may be left: %v", err)
		}
		function := func(command string) bool {
			_, args, ok := strings.Cut(command, filepath.Join(h.dir, "relais-worker")+" ")
			return ok && strings.Contains(" "+args, " -connect=dial-out")
		}
		for line := range strings.Lines(string(pids)) {
			if !function(line) {
				continue
			}
			pid, _ := strconv.Atoi(strings.Fields(line)[0])
			id, err := processidentity.Observe(pid)
			if err != nil {
				continue // it has exited
			}
			command, _ := exec.CommandContext(ctx, "ps", "-ww", "-p", strconv.Itoa(pid), "-o", "command=").Output()
			if function(string(command)) {
				t.Logf("function worker %d stopped: %v", pid, processidentity.Fence(ctx, id))
			}
		}
	})
}

// Control answers the create and signaling never gets the answer. The caller
// repeats the create with its request ID, loses that answer too and repeats it
// again. It gets the first answer each time, for one session on one allocation.
func TestCarrierGateLostCreateReplies(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	h := startCarrierHosts(t)
	lost := h.loseAnswer(t)
	var got controlplane.ReservedAnswer // the one that the caller uses
	replayed := replayColdAnswer(h.caller)
	h.caller = signalTransportFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := replayed.RoundTrip(r)
		if err != nil || r.URL.Path != "/calls" || resp.StatusCode != http.StatusCreated {
			return resp, err
		}
		sdp, err := io.ReadAll(resp.Body)
		resp.Body = io.NopCloser(bytes.NewReader(sdp))
		got = controlplane.ReservedAnswer{ID: strings.TrimPrefix(resp.Header.Get("Location"), "/calls/"), Answer: string(sdp),
			RelayChange: resp.Header.Get("Relais-Relay-Change") == "true", MediaProgress: resp.Header.Get("Relais-Media-Progress") == "true"}
		return resp, err
	})
	c := h.dial(t)
	require.Equal(t, c.SessionID(), got.ID)
	require.NotEmpty(t, got.Answer)
	require.Equal(t, receive(t, lost), got, "the caller did not get the lost answer")
	var statuses []string
	for _, a := range c.attempts {
		require.Equal(t, c.attempts[0].id, a.id)
		statuses = append(statuses, fmt.Sprint(a.status, a.code))
	}
	require.Equal(t, []string{"503pending", "201"}, statuses)
	h.boot(t)
	stop := h.send(t, c)
	h.requireMoved(t, c)
	stop()
	requireOwnMedia(t, h.ctx, c.Call)
	h.requireIdle(t, c, time.Now())
}

// loseAnswer cuts the connection between signaling and control when control's
// first create answer is on it, and returns that answer.
func (h *carrierHosts) loseAnswer(t *testing.T) <-chan controlplane.ReservedAnswer {
	t.Helper()
	var err error
	h.controlHTTP, err = clusterprocess.FreeTCP()
	require.NoError(t, err)
	lost := make(chan controlplane.ReservedAnswer, 1)
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: h.controlHTTP})
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.URL.Path != "/private/reserved-calls" || resp.StatusCode != http.StatusOK {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var answer controlplane.ReservedAnswer
		if err := json.Unmarshal(body, &answer); err != nil {
			return err
		}
		select {
		case lost <- answer:
			return http.ErrAbortHandler
		default:
			return nil
		}
	}
	proxy.ErrorHandler = func(http.ResponseWriter, *http.Request, error) { panic(http.ErrAbortHandler) }
	server := &http.Server{Handler: proxy}
	t.Cleanup(func() { _ = server.Close() })
	go func() {
		// Signaling must find no listener before control has one.
		for h.ctx.Err() == nil {
			if conn, err := net.Dial("tcp", h.controlHTTP); err == nil {
				_ = conn.Close()
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		listener, err := net.Listen("tcp", h.control)
		if err != nil {
			t.Errorf("control proxy: %v", err)
			return
		}
		_ = server.Serve(listener)
	}()
	return lost
}

// The platform runs one launch twice. Both function workers have the name of the
// reservation. One serves the call, and the other exits while the call is still
// on its one allocation.
func TestCarrierGateDuplicateFunction(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	h := startCarrierHosts(t)
	h.stopFunctions(t)
	runs := filepath.Join(h.dir, "function-runs")
	h.functionProgram = filepath.Join(h.dir, "launch-twice")
	require.NoError(t, os.WriteFile(h.functionProgram, []byte(`#!/bin/sh
for _ in 1 2; do
	(echo "start $*" >>'`+runs+`'; '`+filepath.Join(h.dir, "relais-worker")+`' "$@"; echo "exit $?" >>'`+runs+`') &
done
wait
`), 0700))
	recorded := func(prefix string) (lines []string) {
		data, _ := os.ReadFile(runs)
		for line := range strings.Lines(string(data)) {
			if strings.HasPrefix(line, prefix) {
				lines = append(lines, strings.TrimSpace(line))
			}
		}
		return lines
	}
	c := h.dial(t)
	starts := recorded("start ")
	require.Len(t, starts, 2)
	require.Equal(t, starts[0], starts[1], "one reservation")
	stop := h.send(t, c)
	require.Eventually(t, func() bool { return len(recorded("exit ")) == 1 }, 10*time.Second, 20*time.Millisecond, "the second function worker kept running")
	alone := time.Since(c.started)
	h.requireOneAllocation(t)
	before := audioPackets(c.Call)
	require.Eventually(t, func() bool { return audioPackets(c.Call) > before+10 }, 3*time.Second, 20*time.Millisecond, "the call lost its worker")
	t.Logf("one function worker left %v after the dial", alone)
	h.boot(t)
	h.requireMoved(t, c)
	stop()
	requireOwnMedia(t, h.ctx, c.Call)
	h.requireIdle(t, c, time.Now())
	require.Equal(t, []string{"exit 0", "exit 0"}, recorded("exit "))
}

// The TURN server refuses the credential, or never answers. The function worker
// tries once and exits. The caller's request waits for the media host with its
// own ID, and the host answers it. The journal names the reason and no address.
func TestCarrierGateRefusedCredential(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	testCarrierFailure(t, startCarrierTURN(t, "another secret"), "carrier")
}

func TestCarrierGateSilentServer(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = socket.Close() })
	testCarrierFailure(t, &carrierTURN{addr: socket.LocalAddr().String()}, "carrier_timeout")
}

func testCarrierFailure(t *testing.T, turn *carrierTURN, reason string) {
	h := startCarrierHostsWith(t, nil, turn)
	h.stopFunctions(t)
	answer := h.dialHost(t)
	waiting := "cold call has no carrier and waits for the media host"
	require.Eventually(t, func() bool { return strings.Contains(h.controlLog(t), waiting) }, 20*time.Second, 20*time.Millisecond)
	// Signaling repeats a waiting create every 100 ms.
	time.Sleep(3 * time.Second)
	require.Zero(t, h.workers(t), "the function worker outlived its work")
	h.boot(t)
	c := answer()
	require.Less(t, c.connected, mediaworker.CreateRetryWindow)
	requireOwnMedia(t, h.ctx, c.Call)
	h.requireIdle(t, c, time.Now())
	logged := h.controlLog(t)
	require.Equal(t, 1, strings.Count(logged, "session create failed reason="), "the call went to the carrier again")
	require.Contains(t, logged, "session create failed reason="+reason+"\n")
	require.Equal(t, 1, strings.Count(logged, waiting))
	require.NotContains(t, logged, "call setup failed")
	require.NotContains(t, logged, turn.addr)
}

// dialHost places a call that the media host has to answer. The returned
// function waits for that answer.
func (h *carrierHosts) dialHost(t *testing.T) func() *carrierCall {
	c := &carrierCall{started: time.Now()}
	h.dialed++
	h.hosted++
	done := make(chan error, 1)
	go func() {
		var err error
		c.Call, err = h.harness.Dial(h.ctx, h.options)
		done <- err
	}()
	return func() *carrierCall {
		t.Helper()
		err := receive(t, done)
		c.connected, c.attempts = time.Since(c.started), h.calls.take()
		require.NoError(t, err, "%+v", c.attempts)
		require.False(t, sessionstore.IsCarrierCall(c.SessionID()))
		for _, a := range c.attempts {
			require.Equal(t, c.attempts[0].id, a.id)
		}
		return c
	}
}

// controlLog joins the journals of control and of its function workers.
func (h *carrierHosts) controlLog(t *testing.T) string {
	t.Helper()
	h.mu.Lock()
	runs := h.controlRuns
	h.mu.Unlock()
	var all strings.Builder
	for run := range runs {
		logged, err := os.ReadFile(filepath.Join(h.dir, fmt.Sprintf("control-%d.log", run)))
		require.NoError(t, err)
		all.Write(logged)
	}
	return all.String()
}

// The operator allows one cold call at once. The second caller waits for the
// media host while the first is on its allocation, also after a restart of
// control.
func TestCarrierGateCallLimit(t *testing.T) {
	requireCarrierGate(t)
	t.Parallel()
	h := startCarrierHosts(t)
	h.stopFunctions(t)
	h.carrierCalls = 1
	c := h.dial(t)
	stop := h.send(t, c)
	answer := h.dialHost(t)
	limited := func() {
		t.Helper()
		time.Sleep(3 * time.Second)
		require.EqualValues(t, 1, h.turn.created.Load(), "a second allocation")
		require.Equal(t, 1, h.workers(t), "a second function worker")
	}
	limited()
	h.killControl()
	require.Eventually(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.controlRuns == 2 }, 20*time.Second, 20*time.Millisecond, "control did not start again")
	limited()
	h.boot(t)
	h.requireMoved(t, c)
	over := answer()
	require.Less(t, over.connected, mediaworker.CreateRetryWindow)
	stop()
	requireOwnMedia(t, h.ctx, c.Call)
	requireOwnMedia(t, h.ctx, over.Call)
	h.requireIdle(t, c, time.Now())
}
