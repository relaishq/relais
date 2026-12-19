package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/testowner"

	"github.com/pion/stun/v4"
	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/relay"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/processidentity"
	"github.com/relaishq/relais/internal/relaylease"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

func TestRelayCommandHelper(t *testing.T) {
	if os.Getenv("RELAIS_W43_COMMAND_HELPER") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
			break
		}
	}
	flag.CommandLine = flag.NewFlagSet("relay", flag.ExitOnError)
	acquire := acquireLease
	if os.Getenv("RELAIS_W43_NO_MACHINE_ID") == "1" {
		acquire = func(ctx context.Context, standby bool, hostID string, cfg relaylease.Config) (commandGuard, error) {
			return acquireLeaseWithIdentity(ctx, standby, hostID, cfg, func(override string) (processidentity.Identity, error) {
				id, err := processidentity.CurrentWithHostID(override)
				if strings.TrimSpace(override) == "" {
					id.Host = processidentity.UnknownHost
				}
				return id, err
			})
		}
	}
	if os.Getenv("RELAIS_W43_HOLD_ACTIVATION") == "1" {
		next := acquire
		acquire = func(ctx context.Context, standby bool, hostID string, cfg relaylease.Config) (commandGuard, error) {
			cfg.Store = commandActivationHold{cfg.Store}
			return next(ctx, standby, hostID, cfg)
		}
	}
	if os.Getenv("RELAIS_TEST_HOLD_CLAIM_UNTIL_STOP") == "1" {
		next := acquire
		acquire = func(ctx context.Context, standby bool, host string, cfg relaylease.Config) (commandGuard, error) {
			cfg.Store = heldCommandClaim{cfg.Store, cfg.StopObserving}
			return next(ctx, standby, host, cfg)
		}
	}
	err := runWithLease(acquire)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(exitCode(err))
}

type heldCommandClaim struct {
	sessionstore.RelayLeases
	stop <-chan struct{}
}

func (s heldCommandClaim) ClaimRelay(ctx context.Context, key string, p sessionstore.RelayProcess, ttl time.Duration) (sessionstore.RelayLease, error) {
	l, err := s.RelayLeases.ClaimRelay(ctx, key, p, ttl)
	if err == nil {
		fmt.Fprintln(os.Stderr, "HOLD_CLAIM_REPLY")
		<-s.stop
	}
	return l, err
}

type commandActivationHold struct{ sessionstore.RelayLeases }

func (commandActivationHold) ActivateRelay(ctx context.Context, _ sessionstore.RelayLease) (sessionstore.RelayLease, error) {
	fmt.Fprintln(os.Stdout, "TEST_BEFORE_RELAY_ACTIVATION")
	<-ctx.Done()
	return sessionstore.RelayLease{}, ctx.Err()
}

func TestCommandPlainRecoveryAfterUnknownClaimBeforeActivation(t *testing.T) {
	t.Setenv("RELAIS_W43_NO_MACHINE_ID", "0")
	for _, signal := range []syscall.Signal{syscall.SIGKILL, syscall.SIGSTOP} {
		t.Run(signal.String(), func(t *testing.T) {
			s, addr, prefix := commandStore(t)
			target, err := clusterprocess.Start(t.TempDir(), "unknown-target", os.Environ(), "sleep", "30")
			require.NoError(t, err)
			t.Cleanup(target.Stop)
			unknown := commandIdentity(t, "A", target.PID(), "unverifiable")
			unknown.Host = processidentity.UnknownHost
			l, err := s.ClaimRelay(context.Background(), "default", unknown, time.Second)
			require.NoError(t, err)
			_, err = s.ActivateRelay(context.Background(), l)
			require.NoError(t, err)
			_, err = s.RenewRelay(context.Background(), l, time.Millisecond)
			require.NoError(t, err)
			time.Sleep(3 * time.Millisecond)
			t.Setenv("RELAIS_W43_HOLD_ACTIVATION", "1")
			pending := startCommand(t, addr, prefix, "-host-id", "recover-host", "-relay-lease-ttl", "90ms", "-relay-lease-renew", "20ms")
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			require.NoError(t, pending.WaitLog(ctx, "TEST_BEFORE_RELAY_ACTIVATION"))
			claimed, err := s.GetRelay(ctx, "default")
			require.NoError(t, err)
			require.Equal(t, "host-id:recover-host", claimed.Holder.Host)
			require.Equal(t, unknown, claimed.Forwarder)
			require.Equal(t, unknown, claimed.PreviousHolder)
			require.NoError(t, pending.SignalGroup(signal))
			t.Cleanup(func() { _ = pending.SignalGroup(syscall.SIGKILL) })
			require.Eventually(t, func() bool {
				current, err := s.GetRelay(ctx, "default")
				return err == nil && current.Expired
			}, time.Second, 5*time.Millisecond)
			t.Setenv("RELAIS_W43_HOLD_ACTIVATION", "0")
			next := startCommand(t, addr, prefix, "-host-id", "recover-host")
			readyCommand(t, next)
			current, err := s.GetRelay(ctx, "default")
			require.NoError(t, err)
			require.Equal(t, claimed.Epoch+1, current.Epoch)
			require.Equal(t, current.Holder, current.Forwarder)
			select {
			case <-pending.Done():
			case <-time.After(100 * time.Millisecond):
				t.Fatal("known pending claimant survived replacement readiness")
			}
			require.NoError(t, target.SignalGroup(0), "unknown identity must not be signalled")
		})
	}
}

func TestCommandWithoutMachineIDPlainRestartAndStandbyRefusal(t *testing.T) {
	t.Setenv("RELAIS_W43_NO_MACHINE_ID", "1")
	t.Setenv("RELAIS_HOST_ID", "")
	s, addr, prefix := commandStore(t)
	httpAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	unresolved := startCommand(t, addr, prefix, "-standby", "-media", freeUDP(t), "-leg", freeUDP(t), "-http", httpAddr)
	err = failedCommand(t, unresolved)
	require.ErrorContains(t, err, "standby requires a host identity; set -host-id or RELAIS_HOST_ID")
	require.ErrorContains(t, unresolved.Err(), "status 78", "a permanent configuration error must not restart")
	_, err = s.GetRelay(context.Background(), "default")
	require.ErrorIs(t, err, sessionstore.ErrNotFound, "unresolved standby must not create a lease")
	active := startCommand(t, addr, prefix, "-relay-lease-ttl", "90ms", "-relay-lease-renew", "20ms")
	ready := readyCommand(t, active)
	old, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Equal(t, processidentity.UnknownHost, old.Holder.Host)
	standbyArgs := []string{"-standby", "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://")}
	standby := startCommand(t, addr, prefix, standbyArgs...)
	err = failedCommand(t, standby)
	require.ErrorContains(t, err, "standby requires a host identity; set -host-id or RELAIS_HOST_ID")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, active.SignalGroup(syscall.SIGKILL))
	select {
	case <-active.Done():
	case <-ctx.Done():
		t.Fatal("owned unknown-host relay was not reaped")
	}
	time.Sleep(100 * time.Millisecond)
	// Even a resolved standby cannot interpret an unknown holder's PID.
	resolved := startCommand(t, addr, prefix, append(standbyArgs, "-host-id", "container-host")...)
	err = failedCommand(t, resolved)
	require.ErrorContains(t, err, "host or PID namespace is unverifiable")
	require.ErrorContains(t, resolved.Err(), "status 78", "a foreign lease scope must not restart")
	current, err := s.GetRelay(ctx, "default")
	require.NoError(t, err)
	require.Equal(t, old.Epoch, current.Epoch)
	next := startCommand(t, addr, prefix, "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
	readyCommand(t, next)
	current, err = s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Greater(t, current.Epoch, old.Epoch)
	require.Equal(t, processidentity.UnknownHost, current.Holder.Host)
}

func TestCommandHostIDFlagAndEnvironment(t *testing.T) {
	t.Setenv("RELAIS_W43_NO_MACHINE_ID", "1")
	t.Setenv("RELAIS_HOST_ID", "env-host")
	for _, flagID := range []string{"", "flag-host"} {
		t.Run(flagID, func(t *testing.T) {
			s, addr, prefix := commandStore(t)
			args := []string{"-standby", "-media", freeUDP(t), "-leg", freeUDP(t)}
			httpAddr, err := clusterprocess.FreeTCP()
			require.NoError(t, err)
			args = append(args, "-http", httpAddr)
			want := "env-host"
			if flagID != "" {
				args = append(args, "-host-id", flagID)
				want = flagID
			}
			readyCommand(t, startCommand(t, addr, prefix, args...))
			l, err := s.GetRelay(context.Background(), "default")
			require.NoError(t, err)
			require.Equal(t, "host-id:"+want, l.Holder.Host)
		})
	}
}

func TestCommandUnknownHolderIsNotFenced(t *testing.T) {
	s, addr, prefix := commandStore(t)
	target, err := clusterprocess.Start(t.TempDir(), "target", os.Environ(), "sleep", "30")
	require.NoError(t, err)
	t.Cleanup(target.Stop)
	p := commandIdentity(t, "unknown", target.PID(), "unverifiable-start")
	p.Host = processidentity.UnknownHost
	l, err := s.ClaimRelay(context.Background(), "default", p, time.Second)
	require.NoError(t, err)
	_, err = s.ActivateRelay(context.Background(), l)
	require.NoError(t, err)
	_, err = s.RenewRelay(context.Background(), l, time.Millisecond)
	require.NoError(t, err)
	time.Sleep(3 * time.Millisecond)
	readyCommand(t, startCommand(t, addr, prefix))
	require.NoError(t, target.SignalGroup(0), "unknown-host PID must not be killed")
	current, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Greater(t, current.Epoch, l.Epoch)
}

func failedCommand(t *testing.T, c *clusterprocess.Child) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	select {
	case <-c.Done():
	case <-ctx.Done():
		t.Fatal("expected command refusal did not exit")
	}
	// Read the final log after exit; Ready may otherwise capture an empty log
	// just before its select observes exit.
	_, err := c.Ready(ctx)
	require.Error(t, err)
	return err
}
func commandStore(t *testing.T) (*sessionstore.RedisOwners, string, string) {
	t.Helper()
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	prefix := "relay-command-test:" + rand.Text() + ":"
	s, err := sessionstore.NewRedisOwners(context.Background(), storage.RedisConfig{Addr: addr, Prefix: prefix})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s, addr, prefix
}
func startCommand(t *testing.T, addr, prefix string, args ...string) *clusterprocess.Child {
	t.Helper()
	binary, err := os.Executable()
	require.NoError(t, err)
	return startCommandBinary(t, binary, addr, prefix, args...)
}
func startCommandBinary(t *testing.T, binary, addr, prefix string, args ...string) *clusterprocess.Child {
	t.Helper()
	// The race runtime otherwise adds a 1s successful-exit sleep, obscuring
	// the real command's graceful release and shutdown budget.
	env := append(os.Environ(), "RELAIS_W43_COMMAND_HELPER=1", "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	command := []string{binary, "-test.run=^TestRelayCommandHelper$", "--", "-redis", addr, "-redis-prefix", prefix}
	c, err := clusterprocess.Start(t.TempDir(), "relay", env, append(command, args...)...)
	require.NoError(t, err)
	t.Cleanup(c.Stop)
	return c
}

func TestCommandUpgradedStandbyFencesStoppedRelay(t *testing.T) {
	s, addr, prefix := commandStore(t)
	binary, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(binary)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "relay")
	require.NoError(t, os.WriteFile(path, data, 0700))
	active := startCommandBinary(t, path, addr, prefix, "-host-id", "upgrade-host")
	ready := readyCommand(t, active)
	old, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.NotEmpty(t, old.Holder.Host)
	require.NotEmpty(t, old.Holder.Namespace)
	require.NotEmpty(t, old.Holder.Executable)
	require.NoError(t, active.SignalGroup(syscall.SIGSTOP))
	t.Cleanup(func() { _ = active.SignalGroup(syscall.SIGKILL) })
	require.NoError(t, os.WriteFile(path+".new", data, 0700))
	require.NoError(t, os.Rename(path+".new", path))
	next := startCommandBinary(t, path, addr, prefix, "-standby", "-host-id", "upgrade-host", "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
	readyCommand(t, next)
	current, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.NotEqual(t, old.Holder.Executable, current.Holder.Executable)
	require.Greater(t, current.Epoch, old.Epoch)
	select {
	case <-active.Done():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("stopped old executable was not reaped after replacement readiness")
	}
}
func TestCommandForeignScopeRefusesClaim(t *testing.T) {
	for _, field := range []string{"host", "namespace"} {
		t.Run(field, func(t *testing.T) {
			s, addr, prefix := commandStore(t)
			target, err := clusterprocess.Start(t.TempDir(), "target", os.Environ(), "sleep", "30")
			require.NoError(t, err)
			t.Cleanup(target.Stop)
			p := commandIdentity(t, "foreign", target.PID(), "unseen-start")
			if field == "host" {
				p.Host = "another-host"
			} else {
				p.Namespace = "another-namespace"
			}
			l, err := s.ClaimRelay(context.Background(), "default", p, time.Millisecond)
			require.NoError(t, err)
			time.Sleep(3 * time.Millisecond)
			c := startCommand(t, addr, prefix)
			err = failedCommand(t, c)
			require.Error(t, err)
			require.ErrorContains(t, err, "configuration_error configuration_errors_total=1")
			current, err := s.GetRelay(context.Background(), "default")
			require.NoError(t, err)
			require.Equal(t, l.Epoch, current.Epoch)
			require.Equal(t, p, current.Holder)
			require.NoError(t, target.SignalGroup(0))
		})
	}
}
func readyCommand(t *testing.T, c *clusterprocess.Child) clusterprocess.Ready {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := c.Ready(ctx)
	require.NoError(t, err)
	return r
}
func freeUDP(t *testing.T) string {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	a := c.LocalAddr().String()
	require.NoError(t, c.Close())
	return a
}
func TestCommandMismatchedIdentityRecoversWithoutSignalling(t *testing.T) {
	s, addr, prefix := commandStore(t)
	target, err := clusterprocess.Start(t.TempDir(), "target", os.Environ(), "sleep", "30")
	require.NoError(t, err)
	t.Cleanup(target.Stop)
	// Activate under a long TTL, then expire by renewal: a 30 ms claim could
	// expire before activation on a loaded runner (#796).
	l, err := s.ClaimRelay(context.Background(), "default", commandIdentity(t, "target", target.PID(), "mismatched-start"), time.Hour)
	require.NoError(t, err)
	_, err = s.ActivateRelay(context.Background(), l)
	require.NoError(t, err)
	_, err = s.RenewRelay(context.Background(), l, 30*time.Millisecond)
	require.NoError(t, err)
	time.Sleep(40 * time.Millisecond)
	public, leg := freeUDP(t), freeUDP(t)
	httpAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	c := startCommand(t, addr, prefix, "-standby", "-media", public, "-leg", leg, "-http", httpAddr)

	readyCommand(t, c)
	require.NoError(t, target.SignalGroup(0), "reused PID must not be signalled")
	current, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Equal(t, c.PID(), current.Forwarder.PID)
	require.Greater(t, current.Epoch, l.Epoch)

}
func TestCommandSelfFencesOnObservedSuccessor(t *testing.T) {
	s, addr, prefix := commandStore(t)
	c := startCommand(t, addr, prefix)
	r := readyCommand(t, c)
	remote := &controlplane.RemoteRelay{URL: r.HTTP}
	status, err := remote.Status(context.Background())
	require.NoError(t, err)
	l, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Equal(t, status.Instance, l.Holder.Owner)
	_, err = s.TransferRelay(context.Background(), l, commandIdentity(t, "successor", 42, "test-start"), time.Second)
	require.NoError(t, err)
	select {
	case <-c.Done():
		require.Error(t, c.Err())
	case <-time.After(time.Second):
		t.Fatal("active did not exit on observed lease loss")
	}
	for _, addr := range []string{r.Media, r.Leg} {
		socket, err := net.ListenPacket("udp", addr)
		require.NoError(t, err)
		require.NoError(t, socket.Close())
	}
}

// redisProxy cuts all existing Redis transports and refuses future ones. It
// isolates the outage test without stopping or changing the shared test Redis.
type redisProxy struct {
	listener    net.Listener
	target      string
	mu          sync.Mutex
	replyFilter func() bool
	offline     bool
	closed      bool
	conns       []net.Conn
	wg          sync.WaitGroup
}

func newRedisProxy(t *testing.T, target string) *redisProxy {
	return newRedisReplyProxy(t, target, nil)
}

func newRedisReplyProxy(t *testing.T, target string, dropReply func() bool) *redisProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &redisProxy{listener: listener, target: target, replyFilter: dropReply}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			in, err := listener.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go p.forward(in)
		}
	}()
	t.Cleanup(func() {
		p.mu.Lock()
		p.closed = true
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		_ = listener.Close()
		p.wg.Wait()
	})
	return p
}
func (p *redisProxy) forward(in net.Conn) {
	defer p.wg.Done()
	defer func() { _ = in.Close() }()
	out, err := net.DialTimeout("tcp", p.target, time.Second)
	if err != nil {
		return
	}
	defer func() { _ = out.Close() }()
	p.mu.Lock()
	if p.offline || p.closed {
		p.mu.Unlock()
		return
	}
	p.conns = append(p.conns, in, out)
	p.mu.Unlock()
	done := make(chan struct{})
	go func() { _, _ = io.Copy(out, in); _ = out.Close(); close(done) }()
	var replies io.Writer = in
	if p.replyFilter != nil {
		replies = filteredRedisReplies{in, p.replyFilter}
	}
	_, _ = io.Copy(replies, out)
	_ = in.Close()
	<-done
}
func (p *redisProxy) recover() { p.mu.Lock(); p.offline = false; p.mu.Unlock() }
func (p *redisProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.offline = true
	for _, c := range p.conns {
		_ = c.Close()
	}
}
func TestRedisUnavailableNoStandbyTakeover(t *testing.T) {
	_, addr, prefix := commandStore(t)
	p := newRedisProxy(t, addr)
	proxyAddr := p.listener.Addr().String()
	active := startCommand(t, proxyAddr, prefix)
	r := readyCommand(t, active)
	standby := startCommand(t, proxyAddr, prefix, "-standby", "-media", r.Media, "-leg", r.Leg, "-http", strings.TrimPrefix(r.HTTP, "http://"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, standby.WaitLog(ctx, "STANDBY_WAIT"))
	remote := &controlplane.RemoteRelay{URL: r.HTTP}
	before, err := remote.Status(ctx)
	require.NoError(t, err)
	p.cut()
	time.Sleep(900 * time.Millisecond) // beyond the 600 ms lease lifetime
	after, err := remote.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, before.Instance, after.Instance)
	require.Zero(t, after.Stats.SelfFences, "expiry alone cannot self-fence during Redis outage")
	select {
	case <-active.Done():
		t.Fatal("active exited during Redis outage")
	default:
	}
	select {
	case <-standby.Done():
		t.Fatal("waiting standby exited during Redis outage")
	default:
	}
	require.NotEqual(t, active.PID(), standby.PID())
	p.recover()
	time.Sleep(2 * relaylease.DefaultTTL)
	recovered, err := remote.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, before.Instance, recovered.Instance)
	require.Zero(t, recovered.Stats.SelfFences)

	// All three original addresses still belong to the active relay, which
	// cannot be fenced because the standby has no confirmed lease decision.
	for _, addr := range []string{r.Media, r.Leg} {
		socket, err := net.ListenPacket("udp", addr)
		if socket != nil {
			_ = socket.Close()
		}
		require.Error(t, err)
	}
	listener, err := net.Listen("tcp", strings.TrimPrefix(r.HTTP, "http://"))
	if listener != nil {
		_ = listener.Close()
	}
	require.Error(t, err)
}

func TestValidateAddressesBeforeFencing(t *testing.T) {
	advertised, err := validateAddresses(false, "127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0", "192.0.2.10:24780")
	require.NoError(t, err)
	require.Equal(t, netip.MustParseAddrPort("192.0.2.10:24780"), advertised)
	_, err = validateAddresses(true, "127.0.0.1:5000", "127.0.0.1:5001", "127.0.0.1:5002", "")
	require.NoError(t, err)
	_, err = validateAddresses(false, "127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0", "")
	require.NoError(t, err)
	for _, addrs := range [][3]string{
		{"127.0.0.1:0", "127.0.0.1:5001", "127.0.0.1:5002"},
		{"0.0.0.0:5000", "127.0.0.1:5001", "127.0.0.1:5002"},
		{"127.0.0.1:5000", "127.0.0.1:5001", "0.0.0.0:5002"},
		{"127.0.0.1:5000", "127.0.0.1:5001", "127.0.0.1:65536"},
	} {
		_, err := validateAddresses(true, addrs[0], addrs[1], addrs[2], "")
		require.Error(t, err)
	}
}

func TestCommandWaitsForSocketRelease(t *testing.T) {
	for _, blocked := range []string{"public", "leg", "http"} {
		t.Run(blocked, func(t *testing.T) {
			_, addr, prefix := commandStore(t)
			public, leg := freeUDP(t), freeUDP(t)
			httpAddr, err := clusterprocess.FreeTCP()
			require.NoError(t, err)
			var held io.Closer
			if blocked == "http" {
				held, err = net.Listen("tcp", httpAddr)
			} else {
				udpAddr := public
				if blocked == "leg" {
					udpAddr = leg
				}
				held, err = net.ListenPacket("udp", udpAddr)
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = held.Close() })
			c := startCommand(t, addr, prefix, "-standby", "-media", public, "-leg", leg, "-http", httpAddr)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := c.WaitLog(ctx, "STANDBY_WAIT"); err != nil {
				_, details := c.Ready(ctx)
				require.NoError(t, err, "startup details: %v", details)
			}
			select {
			case <-c.Done():
				t.Fatalf("relay exited instead of waiting for %s release: %v", blocked, c.Err())
			case <-time.After(100 * time.Millisecond):
			}
			require.NoError(t, held.Close())
			r := readyCommand(t, c)
			status, err := (&controlplane.RemoteRelay{URL: r.HTTP}).Status(ctx)
			require.NoError(t, err)
			// Bind wait must be reported in the actual HTTP status response.
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.HTTP+"/status", nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			var wire struct {
				Continuity struct {
					BindWait time.Duration `json:"bind_wait_ns"`
				} `json:"continuity"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&wire))
			require.Positive(t, wire.Continuity.BindWait)
			require.GreaterOrEqual(t, status.Continuity.BindRestore, wire.Continuity.BindWait)
		})
	}
}

func TestCommandBindBudgetFailsClosed(t *testing.T) {
	for _, blocked := range []string{"public", "leg", "http"} {
		t.Run(blocked, func(t *testing.T) {
			_, addr, prefix := commandStore(t)
			public, leg := freeUDP(t), freeUDP(t)
			httpAddr, err := clusterprocess.FreeTCP()
			require.NoError(t, err)
			var held io.Closer
			if blocked == "http" {
				held, err = net.Listen("tcp", httpAddr)
			} else {
				udpAddr := public
				if blocked == "leg" {
					udpAddr = leg
				}
				held, err = net.ListenPacket("udp", udpAddr)
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = held.Close() })
			c := startCommand(t, addr, prefix, "-standby", "-media", public, "-leg", leg, "-http", httpAddr, "-relay-bind-timeout", "80ms")
			select {
			case <-c.Done():
				require.Error(t, c.Err())
			case <-time.After(3 * time.Second):
				t.Fatal("bind budget did not stop the candidate")
			}
			_, details := c.Ready(context.Background())
			require.ErrorContains(t, details, "bind_failures=1")
			require.ErrorContains(t, details, "context deadline exceeded")
			require.NotContains(t, details.Error(), `"instance":`, "failed candidate must never become ready")
			for name, a := range map[string]string{"public": public, "leg": leg} {
				if name == blocked {
					continue
				}
				socket, err := net.ListenPacket("udp", a)
				require.NoError(t, err, "partial UDP bind must be released")
				require.NoError(t, socket.Close())
			}
			if blocked != "http" {
				listener, err := net.Listen("tcp", httpAddr)
				require.NoError(t, err, "partial HTTP bind must be released")
				require.NoError(t, listener.Close())
			}
		})
	}
}

func TestCommandLeaseLossCancelsBindWait(t *testing.T) {
	s, addr, prefix := commandStore(t)
	held, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = held.Close() }()
	httpAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	c := startCommand(t, addr, prefix, "-standby", "-media", held.LocalAddr().String(), "-leg", freeUDP(t), "-http", httpAddr, "-relay-bind-timeout", "5s")
	var l sessionstore.RelayLease
	require.Eventually(t, func() bool {
		l, err = s.GetRelay(context.Background(), "default")
		return err == nil && l.Forwarder == l.Holder
	}, time.Second, 10*time.Millisecond)
	_, err = s.TransferRelay(context.Background(), l, commandIdentity(t, "successor", 42, "test-start"), time.Second)
	require.NoError(t, err)
	select {
	case <-c.Done():
		require.Error(t, c.Err())
	case <-time.After(time.Second):
		t.Fatal("lease loss did not cancel the five-second bind wait")
	}
	listener, err := net.Listen("tcp", httpAddr)
	require.NoError(t, err)
	require.NoError(t, listener.Close())
}

// Real command, Redis DELETE, and bidirectional UDP forwarding: HTTP liveness
// alone would miss the regression where the packet loops self-fence.
func TestCommandMissingLeaseKeepsForwarding(t *testing.T) {
	s, addr, prefix := commandStore(t)
	c := startCommand(t, addr, prefix)
	ready := readyCommand(t, c)
	remote := &controlplane.RemoteRelay{URL: ready.HTTP}
	worker, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = worker.Close() }()
	caller, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = caller.Close() }()
	session := "leasehashsession"
	sessions, err := sessionstore.NewRedis(context.Background(), storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	defer func() { _ = sessions.Close() }()
	_, err = sessions.Claim(context.Background(), session, testowner.ID("worker"), time.Minute)
	require.NoError(t, err)
	require.NoError(t, remote.RegisterOwner(context.Background(), testowner.ID("worker"), worker.LocalAddr().(*net.UDPAddr).AddrPort()))
	public := netip.MustParseAddrPort(ready.Media)
	leg := netip.MustParseAddrPort(ready.Leg)
	bind := stun.MustBuild(stun.TransactionID, stun.BindingRequest, stun.NewUsername(session+":caller"))
	_, err = caller.WriteToUDPAddrPort(bind.Raw, public)
	require.NoError(t, err)
	receive := func(conn *net.UDPConn) []byte {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
		buf := make([]byte, 2048)
		n, _, err := conn.ReadFromUDPAddrPort(buf)
		require.NoError(t, err)
		return buf[:n]
	}
	routedCaller, payload, err := relay.ParseHeader(receive(worker))
	require.NoError(t, err)
	require.Equal(t, bind.Raw, payload)
	success := stun.MustBuild(stun.NewTransactionIDSetter(bind.TransactionID), stun.BindingSuccess)
	_, err = worker.WriteToUDPAddrPort(append(relay.AppendHeader(nil, routedCaller), success.Raw...), leg)
	require.NoError(t, err)
	require.Equal(t, success.Raw, receive(caller))
	before, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	client := redis.NewClient(&redis.Options{Protocol: 2, DisableIdentity: true, ContextTimeoutEnabled: true, DialerRetries: 1, PipelinePoolSize: -1, Addr: addr})
	defer func() { _ = client.Close() }()
	key := prefix + "relay:{relay:" + base64.RawURLEncoding.EncodeToString([]byte("default")) + "}"
	require.NoError(t, client.Del(context.Background(), key).Err())
	time.Sleep(350 * time.Millisecond)
	after, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Equal(t, before.Holder, after.Holder)
	require.Equal(t, before.Epoch, after.Epoch)
	media := []byte{0x80, 0x60, 0, 1, 1, 2, 3, 4}
	_, err = caller.WriteToUDPAddrPort(media, public)
	require.NoError(t, err)
	_, payload, err = relay.ParseHeader(receive(worker))
	require.NoError(t, err)
	require.Equal(t, media, payload)
	_, err = worker.WriteToUDPAddrPort(append(relay.AppendHeader(nil, routedCaller), media...), leg)
	require.NoError(t, err)
	require.Equal(t, media, receive(caller))
	status, err := remote.Status(context.Background())
	require.NoError(t, err)
	require.Zero(t, status.Stats.SelfFences)
}
func TestCommandSIGTERMReleasesLeaseBeforeTTL(t *testing.T) {
	s, addr, prefix := commandStore(t)
	c := startCommand(t, addr, prefix, "-relay-lease-ttl", "3s")
	ready := readyCommand(t, c)
	before, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.NoError(t, c.SignalGroup(syscall.SIGTERM))
	select {
	case <-c.Done():
		require.NoError(t, c.Err())
	case <-time.After(time.Second):
		t.Fatal("SIGTERM did not finish")
	}
	released, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Empty(t, released.Holder.Owner)
	require.Empty(t, released.Forwarder.Owner)
	require.True(t, released.Expired)
	next := startCommand(t, addr, prefix, "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
	started := time.Now()
	readyCommand(t, next)
	require.Less(t, time.Since(started), time.Second)
	current, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Greater(t, current.Epoch, before.Epoch)
}

func TestCommandSIGKILLClaimsBeforeTTL(t *testing.T) {
	for _, standby := range []bool{false, true} {
		t.Run(fmt.Sprintf("standby=%t", standby), func(t *testing.T) {
			s, addr, prefix := commandStore(t)
			active := startCommand(t, addr, prefix, "-relay-lease-ttl", "3s")
			ready := readyCommand(t, active)
			old, err := s.GetRelay(context.Background(), "default")
			require.NoError(t, err)
			args := []string{"-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"), "-relay-lease-ttl", "3s"}
			var next *clusterprocess.Child
			if standby {
				next = startCommand(t, addr, prefix, append(args, "-standby")...)
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				require.NoError(t, next.WaitLog(ctx, "STANDBY_WAIT"))
			}
			killed := time.Now()
			require.NoError(t, active.SignalGroup(syscall.SIGKILL))
			if !standby {
				next = startCommand(t, addr, prefix, args...)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			_, err = next.Ready(ctx)
			require.NoError(t, err, "must bypass the 3s lease and recovery grace")
			t.Logf("SIGKILL standby=%t ready_ms=%.1f", standby, float64(time.Since(killed))/float64(time.Millisecond))
			current, err := s.GetRelay(context.Background(), "default")
			require.NoError(t, err)
			require.Equal(t, next.PID(), current.Holder.PID)
			require.Greater(t, current.Epoch, old.Epoch)
		})
	}
}
func TestCommandStoppedHolderCannotClaimImmediately(t *testing.T) {
	s, addr, prefix := commandStore(t)
	active := startCommand(t, addr, prefix, "-relay-lease-ttl", "3s")
	ready := readyCommand(t, active)
	old, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.NoError(t, active.SignalGroup(syscall.SIGSTOP))
	// Kill the owned stopped child before generic cleanup, which otherwise
	// waits for SIGTERM on a process that cannot run its signal handler.
	t.Cleanup(func() { _ = active.SignalGroup(syscall.SIGKILL) })
	next := startCommand(t, addr, prefix, "-standby", "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err = next.Ready(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	current, err := s.GetRelay(context.Background(), "default")
	require.NoError(t, err)
	require.Equal(t, old.Holder, current.Holder)
	require.NoError(t, active.SignalGroup(0), "stopped holder must not be killed before expiry")
}

func commandIdentity(t *testing.T, owner string, pid int, start string) sessionstore.RelayProcess {
	t.Helper()
	id, err := processidentity.Current()
	require.NoError(t, err)
	return sessionstore.RelayProcess{Owner: owner, PID: pid, Start: start, Host: id.Host, Namespace: id.Namespace, Executable: id.Executable}
}

func TestBufferBoundsIncludeDerivedHolds(t *testing.T) {
	for _, tc := range []struct {
		name           string
		session, total int
		valid          bool
	}{
		{"defaults", relay.DefaultMaxBufferedBytes, relay.DefaultMaxTotalBufferedBytes, true},
		{"session exceeds total", 65 << 20, 64 << 20, false},
		{"held budget exceeds total", 3 << 20, 64 << 20, false},
		{"base hold exceeds total", 1, 8 << 20, false},
		{"upper bound", 32 << 20, 1 << 30, true},
		{"over upper bound", 1 << 20, (1 << 30) + 1, false},
		{"zero", 0, 64 << 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBufferBounds(time.Second, tc.session, tc.total, 16)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestAdvertisedAddressRefusesBeforeLeaseAcquisition(t *testing.T) {
	previousFlags, previousArgs := flag.CommandLine, os.Args
	defer func() { flag.CommandLine, os.Args = previousFlags, previousArgs }()
	for _, address := range []string{"invalid", "0.0.0.0:24780", "192.0.2.10:0", "224.0.0.1:24780"} {
		flag.CommandLine = flag.NewFlagSet("relay", flag.ContinueOnError)
		os.Args = []string{"relay", "-advertise-media", address}
		err := runWithLease(func(context.Context, bool, string, relaylease.Config) (commandGuard, error) {
			t.Fatal("invalid advertised address reached relay fencing")
			return nil, nil
		})
		require.EqualError(t, err, "relay configuration error: invalid advertised media address")
		require.Equal(t, 78, exitCode(err))
	}
}

// #669: a resolver failure other than a nonexistent name may clear once DNS
// recovers, so it must stay retryable (exit 1). A malformed or unknown address, a missing Redis
// endpoint and lease timing that a restart cannot fix exit 78.
func TestStartupFailuresRestartOnlyWhenRetryable(t *testing.T) {
	previousFlags, previousArgs, previousResolve := flag.CommandLine, os.Args, resolveUDP
	defer func() { flag.CommandLine, os.Args, resolveUDP = previousFlags, previousArgs, previousResolve }()
	t.Setenv("RELAIS_REDIS_ADDR", "")
	media, leg := "127.0.0.1:24780", "127.0.0.1:24781"
	for _, row := range []struct {
		name    string
		resolve error
		args    []string
		code    int
	}{
		{name: "resolver timeout", resolve: &net.DNSError{Err: "i/o timeout", Name: "relay.example", IsTimeout: true}, code: 1},
		{name: "temporary resolver failure", resolve: &net.DNSError{Err: "server misbehaving", Name: "relay.example", IsTemporary: true}, code: 1},
		{name: "refused resolver", resolve: &net.DNSError{Err: "server misbehaving", Name: "relay.example"}, code: 1},
		{name: "unknown host", resolve: &net.DNSError{Err: "no such host", Name: "relay.example", IsNotFound: true}, code: 78},
		{name: "missing port", args: []string{"-media", "127.0.0.1"}, code: 78},
		{name: "missing redis endpoint", code: 78},
	} {
		t.Run(row.name, func(t *testing.T) {
			resolveUDP = previousResolve
			if row.resolve != nil {
				resolveUDP = func(string, string) (*net.UDPAddr, error) { return nil, row.resolve }
			}
			flag.CommandLine = flag.NewFlagSet("relay", flag.ContinueOnError)
			os.Args = append([]string{"relay", "-media", media, "-leg", leg, "-http", "127.0.0.1:24700"}, row.args...)
			err := runWithLease(func(context.Context, bool, string, relaylease.Config) (commandGuard, error) {
				t.Fatal("startup failure reached relay fencing")
				return nil, nil
			})
			require.Error(t, err)
			require.Equal(t, row.code, exitCode(err), err.Error())
		})
	}
}

func TestCommandInvalidLeaseTimingStopsRestarts(t *testing.T) {
	s, addr, prefix := commandStore(t)
	relay := startCommand(t, addr, prefix, "-relay-lease-ttl", "100ms", "-relay-lease-renew", "200ms")
	err := failedCommand(t, relay)
	require.ErrorContains(t, err, "relay lease needs a store, key and 0 < renewal < TTL")
	require.ErrorContains(t, relay.Err(), "status 78", "invalid lease timing must not restart")
	_, err = s.GetRelay(context.Background(), "default")
	require.ErrorIs(t, err, sessionstore.ErrNotFound)
}

// #669: after a standby takeover, a supervisor restart of the fenced relay must
// wait behind the healthy successor, never signal or bind, and survive a
// second fault. A plain restart (the primary unit) and a standby restart (the
// standby unit) use the same lease observation.
func TestCommandRestartedRelayWaitsThenSurvivesSecondFault(t *testing.T) {
	for _, standby := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart-standby=%t", standby), func(t *testing.T) {
			s, addr, prefix := commandStore(t)
			first := startCommand(t, addr, prefix, "-host-id", "replenish-host")
			ready := readyCommand(t, first)
			fixed := []string{"-host-id", "replenish-host", "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://")}
			second := startCommand(t, addr, prefix, append(fixed, "-standby")...)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, second.WaitLog(ctx, "STANDBY_WAIT"))

			require.NoError(t, first.SignalGroup(syscall.SIGKILL))
			readyCommand(t, second)
			takeover, err := s.GetRelay(context.Background(), "default")
			require.NoError(t, err)
			require.Equal(t, second.PID(), takeover.Holder.PID)

			args := fixed
			if standby {
				args = append(args, "-standby")
			}
			restarted := startCommand(t, addr, prefix, args...)
			waiting, stopWaiting := context.WithTimeout(context.Background(), 2*time.Second)
			defer stopWaiting()
			require.NoError(t, restarted.WaitLog(waiting, fmt.Sprintf("RELAY_LEASE_WAIT pid=%d lease=default holder_pid=%d", restarted.PID(), second.PID())))
			// Several TTLs of a healthy holder: no claim, no bind, no signal.
			observe, stop := context.WithTimeout(context.Background(), 5*relaylease.DefaultTTL)
			defer stop()
			_, err = restarted.Ready(observe)
			require.ErrorIs(t, err, context.DeadlineExceeded, "restarted relay must wait behind a live holder")
			require.NoError(t, second.SignalGroup(0), "restarted relay must not fence a healthy holder")
			select {
			case <-restarted.Done():
				t.Fatalf("restarted relay exited instead of waiting: %v", restarted.Err())
			default:
			}
			current, err := s.GetRelay(context.Background(), "default")
			require.NoError(t, err)
			require.Equal(t, takeover.Holder, current.Holder)
			require.Equal(t, takeover.Epoch, current.Epoch)

			killed := time.Now()
			require.NoError(t, second.SignalGroup(syscall.SIGKILL))
			survive, done := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer done()
			again, err := restarted.Ready(survive)
			require.NoError(t, err, "replenished relay must take over the second fault")
			t.Logf("second fault restart-standby=%t ready_ms=%.1f", standby, float64(time.Since(killed))/float64(time.Millisecond))
			require.Equal(t, ready.Media, again.Media)
			final, err := s.GetRelay(context.Background(), "default")
			require.NoError(t, err)
			require.Equal(t, restarted.PID(), final.Holder.PID)
			require.Greater(t, final.Epoch, takeover.Epoch)
		})
	}
}

func TestExitCodeStopsRestartsOnlyForConfiguration(t *testing.T) {
	require.Equal(t, 0, exitCode(nil))
	require.Equal(t, 1, exitCode(errors.New("store unavailable")))
	require.Equal(t, 1, exitCode(sessionstore.ErrLeaseLost))
	require.Equal(t, 78, exitCode(configuration(errors.New("invalid address"))))
	require.Equal(t, 78, exitCode(fmt.Errorf("acquire: %w", fmt.Errorf("%w: %w", relaylease.ErrConfiguration, processidentity.ErrForeignScope))))
}
