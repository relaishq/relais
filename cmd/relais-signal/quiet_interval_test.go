package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// quietInterval is longer than every periodic activity of a running
// deployment: the 34 s worker lease, the key scans, renewals and heartbeats.
const quietInterval = 40 * time.Second

type trafficEvent struct {
	at          time.Time
	place, what string
}

// trafficLog records everything that reached an observed place.
type trafficLog struct {
	mu   sync.Mutex
	seen []trafficEvent
}

func (l *trafficLog) add(place, what string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, trafficEvent{time.Now(), place, what})
}

// since returns the events at one place, or at every place, after a time.
func (l *trafficLog) since(at time.Time, place string) []trafficEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var events []trafficEvent
	for _, e := range l.seen {
		if e.at.After(at) && (place == "" || e.place == place) {
			events = append(events, e)
		}
	}
	return events
}

// requireQuietInterval watches a deployment after its committed idle. It takes
// every address that the stopped participants kept, so a heartbeat, a relay-leg
// packet or a poll arrives here. It reads every store command with this
// deployment's prefix, and activation's own proxy records each of its
// connections and commands. Only activation and signaling may still run.
//
// Activation's supervisor may first finish its last attempt and poll. Once it
// is silent, the interval starts, and no traffic of any kind is allowed.
func requireQuietInterval(t *testing.T, ctx context.Context, traffic *trafficLog, admin *redis.Client, addr, activationStore, prefix, dir string, tcp, udp []string, launches func() int) {
	t.Helper()
	observed := time.Now()
	require.NotEmpty(t, traffic.since(time.Time{}, "activation"), "activation uses the observed proxy")
	for _, address := range tcp {
		listener, err := net.Listen("tcp", address)
		require.NoError(t, err, "a stopped participant still holds %s", address)
		defer func() { _ = listener.Close() }()
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				traffic.add("tcp "+address, conn.RemoteAddr().String())
				_ = conn.Close()
			}
		}()
	}
	for _, address := range udp {
		socket, err := net.ListenPacket("udp", address)
		require.NoError(t, err, "a stopped participant still holds %s", address)
		defer func() { _ = socket.Close() }()
		go func() {
			buf := make([]byte, 2048)
			for {
				_, from, err := socket.ReadFrom(buf)
				if err != nil {
					return
				}
				traffic.add("udp "+address, from.String())
			}
		}()
	}
	watchStore(t, addr, prefix, traffic)

	launched := launches()
	want := []string{"relais-control activate", "relais-signal"}
	remains := func() {
		t.Helper()
		require.Equal(t, want, deploymentProcesses(t, dir))
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// A supervisor attempt takes at most two seconds, and polls are one second
	// apart, so four silent seconds show that it stopped.
	started := observed
	for time.Since(started) < 4*time.Second {
		remains()
		for _, event := range traffic.since(started, "") {
			require.Contains(t, []string{"activation", "store"}, event.place, "a retired participant sent traffic: %+v", event)
			require.Less(t, event.at.Sub(observed), 10*time.Second, "activation keeps polling: %+v", event)
			started = event.at
		}
	}
	started = time.Now()
	for time.Since(started) < quietInterval {
		remains()
		require.Empty(t, traffic.since(started, ""), "traffic during the quiet interval")
	}
	require.Equal(t, launched, launches(), "nothing was started during the interval")

	require.Empty(t, traffic.since(started, ""), "traffic during the quiet interval")

	// Show that each observer was alive: its own probe arrives.
	probed := time.Now()
	arrives := func(place, what string) {
		t.Helper()
		require.Eventually(t, func() bool {
			return slices.ContainsFunc(traffic.since(probed, place), func(e trafficEvent) bool { return strings.Contains(e.what, what) })
		}, 5*time.Second, 10*time.Millisecond, "the observer at %s missed its probe", place)
	}
	requireStoreObserved(t, admin, prefix, traffic)
	direct, err := net.Dial("tcp", activationStore)
	require.NoError(t, err)
	defer func() { _ = direct.Close() }()
	_, err = direct.Write([]byte("*1\r\n$4\r\nPING\r\n"))
	require.NoError(t, err)
	arrives("activation", "connect")
	arrives("activation", "PING")
	for _, address := range tcp {
		conn, err := net.Dial("tcp", address)
		require.NoError(t, err)
		arrives("tcp "+address, conn.LocalAddr().String())
		require.NoError(t, conn.Close())
	}
	for _, address := range udp {
		conn, err := net.Dial("udp", address)
		require.NoError(t, err)
		_, err = conn.Write([]byte("probe"))
		require.NoError(t, err)
		arrives("udp "+address, conn.LocalAddr().String())
		require.NoError(t, conn.Close())
	}
	t.Logf("QUIET_INTERVAL seconds=%.0f settled_after=%s processes=%q store_commands=0 connections=0 packets=0", quietInterval.Seconds(), started.Sub(observed).Round(time.Millisecond), want)
}

// watchStore records every store command with this deployment's prefix until
// the test ends.
func watchStore(t *testing.T, addr, prefix string, traffic *trafficLog) {
	t.Helper()
	monitor, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = monitor.Close() })
	_, err = monitor.Write([]byte("MONITOR\r\n"))
	require.NoError(t, err)
	commands := bufio.NewReader(monitor)
	reply, err := commands.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "+OK\r\n", reply)
	go func() {
		for {
			line, err := commands.ReadString('\n')
			if err != nil {
				return
			}
			if strings.Contains(line, prefix) {
				traffic.add("store", strings.TrimSpace(line))
			}
		}
	}()
}

// requireStoreObserved shows that watchStore still records: its probe arrives.
func requireStoreObserved(t *testing.T, admin *redis.Client, prefix string, traffic *trafficLog) {
	t.Helper()
	probed, probe := time.Now(), prefix+"probe"
	require.NoError(t, admin.Exists(t.Context(), probe).Err())
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(traffic.since(probed, "store"), func(e trafficEvent) bool { return strings.Contains(e.what, probe) })
	}, 5*time.Second, 10*time.Millisecond, "the store observer missed its probe")
}

// deploymentProcesses lists the running binaries of this test's own directory.
func deploymentProcesses(t *testing.T, dir string) []string {
	t.Helper()
	out, err := exec.Command("ps", "-axww", "-o", "command=").Output()
	require.NoError(t, err)
	var found []string
	for line := range strings.Lines(string(out)) {
		command, ok := strings.CutPrefix(strings.TrimSpace(line), dir+string(filepath.Separator))
		if !ok {
			continue
		}
		fields := strings.Fields(command)
		name := fields[0]
		if len(fields) > 1 && !strings.HasPrefix(fields[1], "-") {
			name += " " + fields[1]
		}
		found = append(found, name)
	}
	slices.Sort(found)
	return found
}

// requireRetainedPeak reads the usage peak with the shipped command and its
// documented read-only store user, while no control process exists.
func requireRetainedPeak(t *testing.T, ctx context.Context, admin *redis.Client, addr, prefix, dir string, want int) {
	t.Helper()
	user, password := "usage-"+rand.Text(), rand.Text()
	require.NoError(t, admin.Do(ctx, "ACL", "SETUSER", user, "on", ">"+password, "-@all", "+ping", "+time", "+eval_ro", "+hgetall", "~"+prefix+"control:{control}:usage").Err())
	defer func() { require.NoError(t, admin.Do(context.Background(), "ACL", "DELUSER", user).Err()) }()
	command := exec.CommandContext(ctx, filepath.Join(dir, "relais-control"), "usage", "-durable-store")
	command.Env = []string{"RELAIS_REDIS_ADDR=" + addr, "RELAIS_REDIS_PREFIX=" + prefix, "RELAIS_REDIS_USERNAME=" + user, "RELAIS_REDIS_PASSWORD=" + password}
	var out, failure bytes.Buffer
	command.Stdout, command.Stderr = &out, &failure
	require.NoError(t, command.Run(), failure.String())
	var report sessionstore.UsageReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report), out.String())
	require.True(t, report.Current.Complete, out.String())
	peak := *report.Current.Peak
	// The UTC reporting day can end between the call and this read.
	if report.Previous.Complete {
		peak = max(peak, *report.Previous.Peak)
	}
	require.Equal(t, want, peak, out.String())
}
