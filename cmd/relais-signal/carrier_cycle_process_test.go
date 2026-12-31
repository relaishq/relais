package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/turn/v5"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

const carrierSecret = "local-turn"

// No part of the cycle waits for the end of a function worker's lifetime.
const carrierLifetime = 5 * time.Minute

// carrierTURN is a local TURN server. A carrier refuses a caller without a
// public address, so its allocations show the loopback caller as callerIP.
// They drop every other peer. No packet leaves this machine.
type carrierTURN struct {
	turn.RelayAddressGeneratorStatic
	server          *turn.Server
	addr            string
	created, closed atomic.Int32
	provider        bool // a real provider instead, which nobody can ask for its allocations
}

var callerIP = net.IPv4(8, 8, 8, 8)

func startCarrierTURN(t *testing.T, secret string) *carrierTURN {
	t.Helper()
	return startCarrierTURNAt(t, "127.0.0.1:0", secret)
}

func startCarrierTURNAt(t *testing.T, addr, secret string) *carrierTURN {
	t.Helper()
	socket, err := net.ListenPacket("udp4", addr)
	require.NoError(t, err)
	c := &carrierTURN{addr: socket.LocalAddr().String(), RelayAddressGeneratorStatic: turn.RelayAddressGeneratorStatic{RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1"}}
	c.server, err = turn.NewServer(turn.ServerConfig{Realm: "local", AuthHandler: turn.LongTermTURNRESTAuthHandler(secret, nil),
		PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: socket, RelayAddressGenerator: c}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.server.Close() })
	return c
}

func (c *carrierTURN) AllocatePacketConn(config turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	conn, addr, err := c.RelayAddressGeneratorStatic.AllocatePacketConn(config)
	if err != nil {
		return nil, nil, err
	}
	c.created.Add(1)
	return &carrierAllocation{PacketConn: conn, turn: c}, addr, nil
}

type carrierAllocation struct {
	net.PacketConn
	turn    *carrierTURN
	callers sync.Map // by port, the local address of each caller
	closed  atomic.Bool
}

func (a *carrierAllocation) WriteTo(b []byte, to net.Addr) (int, error) {
	peer := to.(*net.UDPAddr)
	if !peer.IP.Equal(callerIP) {
		return len(b), nil
	}
	caller, ok := a.callers.Load(peer.Port)
	if !ok {
		caller = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: peer.Port}
	}
	return a.PacketConn.WriteTo(b, caller.(net.Addr))
}

func (a *carrierAllocation) ReadFrom(b []byte) (int, net.Addr, error) {
	n, from, err := a.PacketConn.ReadFrom(b)
	if err != nil {
		return n, from, err
	}
	port := from.(*net.UDPAddr).Port
	a.callers.Store(port, from)
	return n, &net.UDPAddr{IP: callerIP, Port: port}, nil
}

func (a *carrierAllocation) Close() error {
	if a.closed.CompareAndSwap(false, true) {
		a.turn.closed.Add(1)
	}
	return a.PacketConn.Close()
}

// publicCandidate adds the server-reflexive candidate of a caller behind a NAT
// to each of its offers.
type publicCandidate struct{ base http.RoundTripper }

var hostCandidate = regexp.MustCompile(`a=candidate:\S+ 1 udp \d+ 127\.0\.0\.1 (\d+) typ host[^\r\n]*\r\n`)

func (p publicCandidate) RoundTrip(r *http.Request) (*http.Response, error) {
	return withOffer(p.base, r, func(offer []byte) []byte {
		return hostCandidate.ReplaceAll(offer, []byte("${0}a=candidate:77 1 udp 1694498815 "+callerIP.String()+" ${1} typ srflx raddr 127.0.0.1 rport ${1}\r\n"))
	})
}

// withOffer sends a request. When it has an offer, rewrite changes it.
func withOffer(base http.RoundTripper, r *http.Request, rewrite func([]byte) []byte) (*http.Response, error) {
	if r.Method != http.MethodPost || r.URL.Path != "/calls" && !strings.HasSuffix(r.URL.Path, "/ice-restart") {
		return base.RoundTrip(r)
	}
	offer, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	offer = rewrite(offer)
	r = r.Clone(r.Context())
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(offer)), int64(len(offer))
	return base.RoundTrip(r)
}

// carrierHosts is the two-host layout with a cold carrier. The media host is off
// between calls, and connections to it hang. It starts to boot when a test lets
// it, so that each call begins on a TURN allocation.
type carrierHosts struct {
	*twoHosts
	turn    *carrierTURN
	options callharness.CallOptions
	store   *sessionstore.Redis
	release chan struct{} // lets one boot go on
	dialed  int
	hosted  int    // the dialed calls that never had an allocation
	booted  int    // boots that a test let go on
	stopped uint64 // tenure of the relay that the last idle stop ended
	// scrub takes out of a failure's text what the test must not log.
	scrub func(string) string
}

// carrierCall is one call, with the time that each step took: until it
// connected, until its first returned audio and until it was on the media host,
// all from the dial, and from its end to the committed idle stop.
type carrierCall struct {
	*callharness.Call
	id                              string
	started                         time.Time
	connected, audible, moved, idle time.Duration
	attempts                        []createAttempt
}

func startCarrierHosts(t *testing.T) *carrierHosts {
	t.Helper()
	return startCarrierHostsWith(t, nil, startCarrierTURN(t, carrierSecret))
}

// startCarrierHostsWith takes the rules of startTwoHostsWith.
func startCarrierHostsWith(t *testing.T, rules func(prefix string) map[string][]string, turn *carrierTURN) *carrierHosts {
	t.Helper()
	h := &carrierHosts{twoHosts: startTwoHostsWith(t, rules, turn), turn: turn, release: make(chan struct{}),
		scrub:   func(text string) string { return text },
		options: callharness.CallOptions{Worker: -1, RelayChange: true, MediaProgress: true}}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		logs, _ := filepath.Glob(filepath.Join(h.dir, "*.log"))
		for _, name := range logs {
			text, _ := os.ReadFile(name)
			t.Logf("%s:\n%s", filepath.Base(name), h.scrub(string(text)))
		}
	})
	h.beforeBoot = func() {
		select {
		case <-h.release:
		case <-h.ctx.Done():
		}
	}
	var err error
	h.store, err = sessionstore.NewRedis(h.ctx, storage.RedisConfig{Addr: h.addr, Prefix: h.prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.store.Close() })
	return h
}

// dial places a call and hears it on its allocation.
func (h *carrierHosts) dial(t *testing.T) *carrierCall {
	t.Helper()
	c := h.connect(t)
	for before := audioPackets(c.Call); audioPackets(c.Call) <= before; {
		require.Less(t, time.Since(c.started), 30*time.Second, "no returned audio on the carrier")
		require.NoError(t, c.SendMedia(h.ctx, 100*time.Millisecond))
	}
	c.audible = time.Since(c.started)
	return c
}

// connect places a call that is answered on the carrier.
func (h *carrierHosts) connect(t *testing.T) *carrierCall {
	t.Helper()
	c := &carrierCall{started: time.Now()}
	call, err := h.harness.Dial(h.ctx, h.options)
	c.Call, c.attempts = call, h.calls.take()
	if err != nil {
		t.Fatal(h.scrub(fmt.Sprintf("%v: %+v", err, c.attempts)))
	}
	c.id, c.connected = call.SessionID(), time.Since(c.started)
	h.dialed++
	require.True(t, sessionstore.IsCarrierCall(c.id))
	h.requireOneAllocation(t)
	return c
}

// requireOneAllocation is for a call on the carrier.
func (h *carrierHosts) requireOneAllocation(t *testing.T) {
	t.Helper()
	if h.turn.provider {
		return
	}
	require.EqualValues(t, h.dialed-h.hosted, h.turn.created.Load(), "one allocation for each call")
	require.Equal(t, 1, h.turn.server.AllocationCount())
}

// released reports that no allocation is left. A provider has no such answer.
// There it is control's record of this call: the worker closed its allocation. It
// is no proof that the provider ended it.
func (h *carrierHosts) released(call sessionstore.CarrierRecord) bool {
	if h.turn.provider {
		return call.Release == sessionstore.CarrierReleased
	}
	// The server forgets an allocation before it closes the socket.
	return h.turn.server.AllocationCount() == 0 && h.turn.closed.Load() == int32(h.dialed-h.hosted)
}

// boot lets the media host start. It stays off until control has cut off the
// relay that the last idle stop ended. The first call has none.
func (h *carrierHosts) boot(t *testing.T) {
	t.Helper()
	h.requireMachine(machineBooting, 20*time.Second)
	require.Eventually(t, func() bool {
		cutoff, _ := h.admin.HGet(h.ctx, h.prefix+"control:{control}", "record:relay-cutoff:"+h.slot).Uint64()
		return cutoff >= h.stopped
	}, 20*time.Second, 50*time.Millisecond, "control did not cut off the stopped relay")
	select {
	case h.release <- struct{}{}:
		h.booted++
	case <-time.After(20 * time.Second):
		t.Fatal("the media host did not get to its boot")
	}
}

// send keeps the caller's media going until the returned function runs.
func (h *carrierHosts) send(t *testing.T, c *carrierCall) (stop func()) {
	ctx, cancel := context.WithCancel(h.ctx)
	media := make(chan error, 1)
	go func() { media <- c.SendMedia(ctx, 5*time.Minute) }() // longer than every wait of one call
	return func() {
		t.Helper()
		cancel()
		require.ErrorIs(t, receive(t, media), context.Canceled)
	}
}

// requireMoved waits until the call is on the media host's relay and worker and
// its allocation is closed.
func (h *carrierHosts) requireMoved(t *testing.T, c *carrierCall) {
	t.Helper()
	require.Eventually(t, func() bool {
		call, at, err := h.store.Carrier(h.ctx, c.id)
		if err != nil || at.Slot != h.slot || at.Pending != "" {
			return false
		}
		lease, err := h.store.Get(h.ctx, c.id)
		return err == nil && slices.Contains(h.hostWorkers, lease.Worker.Name) && h.released(call)
	}, 45*time.Second, 50*time.Millisecond, "the call did not reach the media host and release its allocation")
	c.moved = time.Since(c.started)
}

// workers counts the worker processes of both hosts.
func (h *carrierHosts) workers(t *testing.T) int {
	return len(slices.DeleteFunc(deploymentProcesses(t, h.dir), func(name string) bool { return name != "relais-worker" }))
}

func (h *carrierHosts) requireFunctionGone(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return h.workers(t) == len(h.hostWorkers) }, 30*time.Second, 50*time.Millisecond, "the function worker outlived its work")
}

// requireIdle waits for the idle stop after the call ended, and requires that
// nothing of any call is left: no process, session or allocation.
func (h *carrierHosts) requireIdle(t *testing.T, c *carrierCall, ended time.Time) {
	t.Helper()
	c.idle = h.commit(45 * time.Second).Sub(ended) // the function worker has minutes left
	h.requireMachine(machineOff, h.linger+10*time.Second)
	require.Empty(t, h.admin.Keys(h.ctx, h.prefix+"lease:*").Val())
	require.Len(t, h.admin.Keys(h.ctx, h.prefix+"epoch:*").Val(), h.dialed, "sessions ever created")
	for _, left := range []string{"live", "cleanups"} {
		require.Zero(t, h.admin.HLen(h.ctx, h.prefix+"control:{control}:"+left).Val(), left)
	}
	require.Equal(t, []string{"relais-control activate", "relais-signal"}, deploymentProcesses(t, h.dir))
	lease, err := h.store.GetRelay(h.ctx, h.slot)
	require.NoError(t, err)
	require.Greater(t, lease.Epoch, h.stopped)
	h.stopped = lease.Epoch
	h.mu.Lock()
	runs := h.controlRuns
	h.mu.Unlock()
	for run := range runs {
		logged, err := os.ReadFile(filepath.Join(h.dir, fmt.Sprintf("control-%d.log", run)))
		require.NoError(t, err)
		// Never print the journal here: it is not scrubbed.
		require.True(t, strings.Contains(string(logged), "failure reporting on"), "control %d has no failure reporting", run)
		require.False(t, strings.Contains(string(logged), `"class":"relay_lost"`), "the relay stopped on purpose")
	}
	_, boots := h.state()
	require.Equal(t, h.booted, boots)
	if !h.turn.provider {
		require.EqualValues(t, h.dialed-h.hosted, h.turn.created.Load(), "one allocation for each call")
		require.EqualValues(t, h.dialed-h.hosted, h.turn.closed.Load(), "an allocation is open")
	}
	if h.turn.server != nil {
		require.Zero(t, h.turn.server.AllocationCount())
	}
	t.Logf("call %d: connected %v, audio on the carrier %v, on the media host %v, idle %v after its end, %d attempts", h.dialed, c.connected, c.audible, c.moved, c.idle, len(c.attempts))
}

// cycle is one whole call, from the media host off to the media host off.
func (h *carrierHosts) cycle(t *testing.T) *carrierCall {
	t.Helper()
	c := h.dial(t)
	h.boot(t)
	stop := h.send(t, c)
	h.requireMoved(t, c)
	if h.dialed%2 == 0 {
		// A longer call goes on without its function worker.
		h.requireFunctionGone(t)
	}
	stop()
	requireOwnMedia(t, h.ctx, c.Call)
	h.requireIdle(t, c, time.Now())
	return c
}

// Each call finds the media host off, and connections to it hang. A function
// worker answers the call on a TURN allocation, and the caller hears audio
// before the host starts to boot. The call changes to the deployment's own relay
// and moves to the host's worker, and the allocation closes during the call.
// After the call the deployment is idle again with the host off. The second cycle
// starts from what the first idle stop left: its retirement markers and a control
// that cuts the stopped relay off.
func TestCarrierCallsStartAndStopMediaHost(t *testing.T) {
	t.Parallel()
	h := startCarrierHosts(t)
	for range 2 {
		h.cycle(t)
	}
}
