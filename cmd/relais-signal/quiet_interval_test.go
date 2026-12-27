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

// finalPoll reports a store read by activation's supervisor. It polls once a
// second while a generation is desired, and stops at its first empty read.
func (e trafficEvent) finalPoll(wakeHash string) bool {
	switch e.place {
	case "activation":
		return strings.HasPrefix(e.what, "evalsha ") && strings.Contains(e.what, " "+wakeHash+" supervise ")
	case "store":
		return strings.Contains(e.what, ` "`+wakeHash+`" "supervise" `) ||
			strings.HasSuffix(e.what, ` lua] "HGETALL" "`+wakeHash+`"`) || strings.HasSuffix(e.what, ` lua] "HGET" "`+wakeHash+`" "generation"`)
	}
	return false
}

// requireQuietInterval watches a deployment from its committed idle on. It
// takes every address that the stopped participants kept, so a heartbeat, a
// relay-leg packet or a poll arrives here. It reads every store command with
// this deployment's prefix, and activation's own proxy records each of its
// connections and commands. Only activation and signaling may still run. The
// interval starts at activation's final poll, the only traffic allowed.
func requireQuietInterval(t *testing.T, ctx context.Context, traffic *trafficLog, admin *redis.Client, addr, activationStore, prefix, dir string, tcp, udp []string, launches func() int) {
	t.Helper()
	committed := time.Now()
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
	monitor, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer func() { _ = monitor.Close() }()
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

	launched := launches()
	want := []string{"relais-control activate", "relais-signal"}
	started := committed
	for time.Since(started) < quietInterval {
		require.Equal(t, want, deploymentProcesses(t, dir))
		for _, event := range traffic.since(started, "") {
			// One poll can be waiting and one attempt can take two seconds.
			require.True(t, event.finalPoll(prefix+"control:{control}:wake") && event.at.Before(committed.Add(10*time.Second)), "traffic after the committed idle: %+v", event)
			started = event.at
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.Equal(t, launched, launches(), "nothing was started during the interval")

	// Show that each observer was alive: exactly its own probe arrives.
	probed := time.Now()
	require.Empty(t, traffic.since(started, ""))
	require.NoError(t, admin.Exists(ctx, prefix+"probe").Err())
	places := []string{"store", "activation"}
	for _, address := range append(slices.Clone(tcp), activationStore) {
		conn, err := net.Dial("tcp", address)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	}
	for _, address := range tcp {
		places = append(places, "tcp "+address)
	}
	for _, address := range udp {
		conn, err := net.Dial("udp", address)
		require.NoError(t, err)
		_, err = conn.Write([]byte("probe"))
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		places = append(places, "udp "+address)
	}
	for _, place := range places {
		require.Eventually(t, func() bool { return len(traffic.since(probed, place)) == 1 }, 5*time.Second, 10*time.Millisecond, "the observer at %s missed its probe", place)
	}
	require.Contains(t, traffic.since(probed, "store")[0].what, prefix+"probe")
	t.Logf("QUIET_INTERVAL seconds=%.0f final_poll_after=%s processes=%q store_commands=0 connections=0 packets=0", quietInterval.Seconds(), started.Sub(committed).Round(time.Millisecond), want)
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
