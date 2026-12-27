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
	"regexp"
	"strconv"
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

// trafficLog records what reached one observed place during the interval.
type trafficLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *trafficLog) add(what string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, what)
}
func (l *trafficLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = nil
}
func (l *trafficLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.seen...)
}

// requireQuietInterval watches a deployment after its committed idle. It takes
// every address that the stopped participants kept, so a heartbeat, a relay-leg
// packet or a poll would arrive here, and it reads every store command. Only
// activation and signaling may still run, and both must stay silent.
func requireQuietInterval(t *testing.T, ctx context.Context, admin *redis.Client, addr, prefix, activationUser, dir string, tcp, udp []string) {
	t.Helper()
	var traffic trafficLog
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
				traffic.add("tcp " + address)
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
				if _, _, err := socket.ReadFrom(buf); err != nil {
					return
				}
				traffic.add("udp " + address)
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
				traffic.add("store " + strings.TrimSpace(line))
			}
		}
	}()

	// Activation polls once a second while a generation is desired. Its last
	// poll finds none, and then it waits for a local request.
	time.Sleep(2 * time.Second)
	traffic.reset()
	started := time.Now()
	want := []string{"relais-control activate", "relais-signal"}
	for time.Since(started) < quietInterval {
		require.Equal(t, want, deploymentProcesses(t, dir))
		require.Empty(t, traffic.all())
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// Commands without a key, such as PING, do not carry the prefix.
	// Activation has its own store user, so its connections show them.
	for line := range strings.Lines(admin.ClientList(ctx).Val()) {
		if !strings.Contains(line, " user="+activationUser+" ") {
			continue
		}
		idle, err := strconv.Atoi(regexp.MustCompile(` idle=(\d+) `).FindStringSubmatch(line)[1])
		require.NoError(t, err)
		require.GreaterOrEqual(t, time.Duration(idle+1)*time.Second, quietInterval, "activation used the store: %s", line)
	}
	require.Empty(t, traffic.all())

	// Show that each observer was alive: one probe of each kind arrives.
	require.NoError(t, admin.Exists(ctx, prefix+"probe").Err())
	for _, address := range tcp {
		conn, err := net.Dial("tcp", address)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	}
	for _, address := range udp {
		conn, err := net.Dial("udp", address)
		require.NoError(t, err)
		_, err = conn.Write([]byte("probe"))
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	}
	require.Eventually(t, func() bool { return len(traffic.all()) == 1+len(tcp)+len(udp) }, 5*time.Second, 10*time.Millisecond)
	t.Logf("QUIET_INTERVAL seconds=%.0f processes=%q store_commands=0 connections=0 packets=0", quietInterval.Seconds(), want)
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
	if len(found) == 2 && found[0] > found[1] {
		found[0], found[1] = found[1], found[0]
	}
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
