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
}

var callerIP = net.IPv4(8, 8, 8, 8)

func startCarrierTURN(t *testing.T) *carrierTURN {
	t.Helper()
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	c := &carrierTURN{addr: socket.LocalAddr().String(), RelayAddressGeneratorStatic: turn.RelayAddressGeneratorStatic{RelayAddress: net.IPv4(127, 0, 0, 1), Address: "127.0.0.1"}}
	c.server, err = turn.NewServer(turn.ServerConfig{Realm: "local", AuthHandler: turn.LongTermTURNRESTAuthHandler(carrierSecret, nil),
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
	turn   *carrierTURN
	closed atomic.Bool
}

func (a *carrierAllocation) WriteTo(b []byte, to net.Addr) (int, error) {
	peer := to.(*net.UDPAddr)
	if !peer.IP.Equal(callerIP) {
		return len(b), nil
	}
	return a.PacketConn.WriteTo(b, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: peer.Port})
}

func (a *carrierAllocation) ReadFrom(b []byte) (int, net.Addr, error) {
	n, from, err := a.PacketConn.ReadFrom(b)
	if err != nil {
		return n, from, err
	}
	return n, &net.UDPAddr{IP: callerIP, Port: from.(*net.UDPAddr).Port}, nil
}

func (a *carrierAllocation) Close() error {
	if a.closed.CompareAndSwap(false, true) {
		a.turn.closed.Add(1)
	}
	return a.PacketConn.Close()
}

// publicCandidate adds the server-reflexive candidate of a caller behind a NAT.
type publicCandidate struct{ base http.RoundTripper }

var hostCandidate = regexp.MustCompile(`a=candidate:\S+ 1 udp \d+ 127\.0\.0\.1 (\d+) typ host[^\r\n]*\r\n`)

func (p publicCandidate) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost || r.URL.Path != "/calls" {
		return p.base.RoundTrip(r)
	}
	offer, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	offer = hostCandidate.ReplaceAll(offer, []byte("${0}a=candidate:77 1 udp 1694498815 "+callerIP.String()+" ${1} typ srflx raddr 127.0.0.1 rport ${1}\r\n"))
	r = r.Clone(r.Context())
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(offer)), int64(len(offer))
	return p.base.RoundTrip(r)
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
	carrier := startCarrierTURN(t)
	d := startTwoHostsWith(t, nil, carrier)
	heard := make(chan struct{})
	d.beforeBoot = func() {
		select {
		case <-heard:
		case <-d.ctx.Done():
		}
	}
	store, err := sessionstore.NewRedis(d.ctx, storage.RedisConfig{Addr: d.addr, Prefix: d.prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	var stopped uint64 // tenure of the relay that the last idle stop ended
	for cycle := 1; cycle <= 2; cycle++ {
		started := time.Now()
		call, err := d.harness.Dial(d.ctx, callharness.CallOptions{Worker: -1, RelayChange: true, MediaProgress: true})
		attempts := d.calls.take()
		require.NoError(t, err, "%+v", attempts)
		connected := time.Since(started)
		require.True(t, sessionstore.IsCarrierCall(call.SessionID()))
		require.EqualValues(t, cycle, carrier.created.Load())
		require.Equal(t, 1, carrier.server.AllocationCount())
		for before := audioPackets(call); audioPackets(call) <= before; {
			require.Less(t, time.Since(started), 30*time.Second, "no returned audio on the carrier")
			require.NoError(t, call.SendMedia(d.ctx, 100*time.Millisecond))
		}
		answered := time.Since(started)
		d.requireMachine(machineBooting, 20*time.Second)
		// The media host stays off until control has cut off the relay that the
		// last idle stop ended. The first cycle has none.
		require.Eventually(t, func() bool {
			cutoff, _ := d.admin.HGet(d.ctx, d.prefix+"control:{control}", "record:relay-cutoff:r1").Uint64()
			return cutoff >= stopped
		}, 20*time.Second, 50*time.Millisecond, "control did not cut off the stopped relay")
		select {
		case heard <- struct{}{}:
		case <-time.After(20 * time.Second):
			t.Fatal("the media host did not get to its boot")
		}

		mediaCtx, stopMedia := context.WithCancel(d.ctx)
		media := make(chan error, 1)
		go func() { media <- call.SendMedia(mediaCtx, 2*time.Minute) }() // longer than both waits below
		require.Eventually(t, func() bool {
			_, at, err := store.Carrier(d.ctx, call.SessionID())
			if err != nil || at.Slot != d.slot || at.Pending != "" {
				return false
			}
			lease, err := store.Get(d.ctx, call.SessionID())
			return err == nil && lease.Worker.Name == "0" && carrier.server.AllocationCount() == 0
		}, 45*time.Second, 50*time.Millisecond, "the call did not reach the media host and release its allocation")
		moved := time.Since(started)
		require.EqualValues(t, cycle, carrier.closed.Load())
		if cycle == 2 {
			// A longer call goes on without its function worker.
			require.Eventually(t, func() bool {
				workers := slices.DeleteFunc(deploymentProcesses(t, d.dir), func(name string) bool { return name != "relais-worker" })
				return len(workers) == 1 // the media host's
			}, 30*time.Second, 50*time.Millisecond, "the function worker outlived its work")
		}
		stopMedia()
		require.ErrorIs(t, receive(t, media), context.Canceled)
		requireOwnMedia(t, d.ctx, call)

		hungUp := time.Now()
		idle := d.commit(45 * time.Second).Sub(hungUp) // the function worker has minutes left
		d.requireMachine(machineOff, d.linger+10*time.Second)
		require.Empty(t, d.admin.Keys(d.ctx, d.prefix+"lease:*").Val())
		require.Len(t, d.admin.Keys(d.ctx, d.prefix+"epoch:*").Val(), cycle, "sessions ever created")
		for _, left := range []string{"live", "cleanups"} {
			require.Zero(t, d.admin.HLen(d.ctx, d.prefix+"control:{control}:"+left).Val(), left)
		}
		require.Equal(t, []string{"relais-control activate", "relais-signal"}, deploymentProcesses(t, d.dir))
		lease, err := store.GetRelay(d.ctx, "r1")
		require.NoError(t, err)
		require.Greater(t, lease.Epoch, stopped)
		stopped = lease.Epoch
		logged, err := os.ReadFile(filepath.Join(d.dir, fmt.Sprintf("control-%d.log", cycle-1)))
		require.NoError(t, err)
		require.Contains(t, string(logged), "failure reporting on")
		require.NotContains(t, string(logged), `"class":"relay_lost"`, "the relay stopped on purpose")
		_, boots := d.state()
		require.Equal(t, cycle, boots)
		require.EqualValues(t, cycle, carrier.created.Load(), "one allocation for each call")
		t.Logf("cycle %d: connected %v, audio on the carrier %v, on the media host %v, idle %v after the hangup, all %v, %d attempts", cycle, connected, answered, moved, idle, time.Since(started), len(attempts))
	}
}
