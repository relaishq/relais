package main

import (
	"bytes"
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
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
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
	h.requireRollbacks(t, c, 1)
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
	h.requireRollbacks(t, c, 2)
	limit := h.functionLifetime - time.Minute
	rec, at := h.onCarrier(t, c)
	for ; rec.End == ""; rec, at = h.onCarrier(t, c) {
		require.Less(t, time.Since(c.started), limit+20*time.Second, "the call outlived its function's limit")
		time.Sleep(50 * time.Millisecond)
	}
	ended := time.Now()
	require.Equal(t, sessionstore.CarrierFunctionLimit, rec.End)
	require.Greater(t, ended.Sub(c.started), limit-5*time.Second)
	_, err := h.store.Get(h.ctx, c.SessionID())
	require.ErrorIs(t, err, sessionstore.ErrEnded)
	require.Contains(t, h.events(t, c), sessionstore.CarrierFunctionLimit, "the caller can read the reason")
	require.Eventually(t, func() bool { return h.turn.server.AllocationCount() == 0 }, 5*time.Second, 20*time.Millisecond, "the allocation outlived the call")
	t.Logf("ended %v after the dial at generation %d, allocation closed %v later", ended.Sub(c.started), at.Generation, time.Since(ended))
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

// requireRollbacks waits until count changes to the relay failed and the caller
// again hears the call on its one allocation.
func (h *carrierHosts) requireRollbacks(t *testing.T, c *carrierCall, count int) {
	t.Helper()
	// Each failed attempt uses two generations: the change and its rollback.
	var silent time.Duration
	last, heard := audioPackets(c.Call), time.Now()
	for waiting := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if now := audioPackets(c.Call); now > last {
			last, heard = now, time.Now()
		}
		silent = max(silent, time.Since(heard))
		if _, at := h.onCarrier(t, c); at.Pending == "" && at.Generation >= uint64(2*count) {
			break
		}
		require.Less(t, time.Since(waiting), 40*time.Second, "the change to a silent relay was not rolled back")
	}
	before := audioPackets(c.Call)
	require.Eventually(t, func() bool { return audioPackets(c.Call) > before }, 3*time.Second, 20*time.Millisecond, "no audio after the rollback")
	h.requireOneAllocation(t)
	t.Logf("%d failed changes, %v without audio at most, %v after the dial", count, silent, time.Since(c.started))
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
		ran   bool                // after the store ran it, and before control has its reply
	}{
		{name: "on the carrier"},
		{name: "create not settled", match: created},
		{name: "create settled", match: created, ran: true},
		{name: "function not retired", match: retired},
		{name: "function retired", match: retired, ran: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := startCarrierHosts(t)
			h.stopFunctions(t)
			killed := make(chan struct{})
			if tc.match != nil {
				kill := func() bool { h.killControl(); close(killed); return false }
				hook := commitHook{match: tc.match}
				if tc.ran {
					hook.reply = func([]byte) bool { return kill() }
				} else {
					hook.before = func([]string) bool { return kill() }
				}
				h.firstControlEnv = []string{"RELAIS_REDIS_ADDR=" + newCommitProxy(t, h.addr, hook).Addr()}
			}
			c := h.dial(t)
			generation := h.generation()
			if tc.match == nil {
				before := audioPackets(c.Call)
				h.killControl()
				require.NoError(t, c.SendMedia(h.ctx, 2*time.Second))
				got := audioPackets(c.Call) - before
				require.Greater(t, got, 80, "the caller lost audio with control")
				t.Logf("%d of 100 audio packets came back in the 2 s after the kill", got)
				close(killed)
			}
			h.boot(t)
			stop := h.send(t, c)
			h.requireMoved(t, c)
			receive(t, killed)
			h.requireFunctionGone(t)
			stop()
			requireOwnMedia(t, h.ctx, c.Call)
			require.Equal(t, generation, h.generation())
			h.requireIdle(t, c, time.Now())
			require.Equal(t, 2, h.controlRuns)
			for _, a := range c.attempts {
				require.Equal(t, c.attempts[0].id, a.id)
			}
		})
	}
}

// stopFunctions ends the function workers that a failed test leaves. The death
// of the control that started them takes them from the process manager.
func (h *carrierHosts) stopFunctions(t *testing.T) {
	t.Cleanup(func() {
		out, _ := exec.Command("ps", "-axww", "-o", "pid=", "-o", "command=").Output()
		for line := range strings.Lines(string(out)) {
			pid, command, _ := strings.Cut(strings.TrimSpace(line), " ")
			if strings.HasPrefix(strings.TrimSpace(command), filepath.Join(h.dir, "relais-worker")+" -connect=dial-out") {
				if n, err := strconv.Atoi(pid); err == nil {
					_ = syscall.Kill(n, syscall.SIGKILL)
				}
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
	h.caller = replayColdAnswer(h.caller)
	lost := h.loseAnswer(t)
	c := h.dial(t)
	require.Contains(t, receive(t, lost), c.SessionID(), "the lost answer was another session's")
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
func (h *carrierHosts) loseAnswer(t *testing.T) <-chan string {
	t.Helper()
	var err error
	h.controlHTTP, err = clusterprocess.FreeTCP()
	require.NoError(t, err)
	lost := make(chan string, 1)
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
		select {
		case lost <- string(body):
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
