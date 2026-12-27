package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/relaylease"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// pauseCommand returns only once the process has stopped: kill returns earlier,
// and on a busy host the process can still answer one more request.
func pauseCommand(t *testing.T, c *clusterprocess.Child) {
	t.Helper()
	require.NoError(t, c.SignalGroup(syscall.SIGSTOP))
	require.Eventually(t, func() bool {
		state, err := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(c.PID())).Output()
		return err == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "T")
	}, 5*time.Second, 5*time.Millisecond)
}

func TestRuntimeStopsConfiguredObserversBeforeForwarderAndWakes(t *testing.T) {
	owners, addr, prefix := commandStore(t)
	ctx := t.Context()
	s, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	guard, err := s.ClaimControl(ctx, "controller", 30*time.Second)
	require.NoError(t, err)
	obs, err := s.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	ok, err := s.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	// Keep paths below the Unix socket address limit on macOS.
	dir := shortRuntimeDir(t)
	start := func(name, generation string, args ...string) (*clusterprocess.Child, relayruntime.Member) {
		path := filepath.Join(dir, name)
		c := startCommand(t, addr, prefix, append(args, "-host-id", "runtime-host", "-runtime-generation", generation, "-runtime-socket", path)...)
		var identity relayruntime.Identity
		require.Eventually(t, func() bool {
			conn, e := net.DialTimeout("unix", path, time.Second)
			if e != nil {
				return false
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			return json.NewDecoder(conn).Decode(&identity) == nil
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, generation, identity.Generation)
		require.Equal(t, "default", identity.Slot)
		require.NotEmpty(t, identity.Instance)
		return c, relayruntime.Member{Instance: identity.Instance, Socket: path}
	}
	a, active := start("a", obs.Generation)
	ready := readyCommand(t, a)
	fixed := []string{"-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://")}
	b, first := start("b", obs.Generation, append([]string{"-standby"}, fixed...)...)
	_, second := start("c", obs.Generation, append([]string{"-standby"}, fixed...)...)
	initial, err := owners.GetRelay(ctx, "default")
	require.NoError(t, err)
	plan := relayruntime.Slot{Control: guard, Generation: obs.Generation, Sequence: obs.Sequence, Slot: "default", Epoch: initial.Epoch, Forwarder: active.Instance, Members: []relayruntime.Member{active, first, second}}
	// A real paused standby cannot acknowledge. Active must keep renewing.
	pauseCommand(t, b)
	t.Cleanup(func() { _ = b.SignalGroup(syscall.SIGCONT) })
	before, err := owners.GetRelay(ctx, "default")
	require.NoError(t, err)
	brief, cancel := context.WithTimeout(ctx, 360*time.Millisecond)
	_, err = relayruntime.StopSlot(brief, owners, plan)
	cancel()
	require.Error(t, err)
	require.Eventually(t, func() bool {
		after, err := owners.GetRelay(ctx, "default")
		return err == nil && after.Holder == before.Holder && after.ExpiresAt.After(before.ExpiresAt)
	}, 2*time.Second, 20*time.Millisecond)
	require.NoError(t, b.SignalGroup(syscall.SIGCONT))
	// Deliver a stop then discard its reply. Retry must obtain the joined receipt.
	old := relayruntime.Stop{Identity: relayruntime.Identity{Slot: plan.Slot, Instance: second.Instance, Generation: obs.Generation}, Sequence: obs.Sequence}
	wrongEpoch := old
	wrongEpoch.Epoch = plan.Epoch
	requireStopRefusal(t, second, wrongEpoch, relayruntime.WrongEpoch)
	wrongSequence := old
	wrongSequence.Sequence = 0
	requireStopRefusal(t, second, wrongSequence, relayruntime.WrongSequence)
	dropped, err := deliverStop(t, second, old)
	require.NoError(t, err)
	require.Equal(t, old, dropped.Stopped)
	// A retry may recover this receipt only for the original stop attempt.
	relabeled := old
	relabeled.Sequence++
	requireStopRefusal(t, second, relabeled, relayruntime.Superseded)
	stillActive, err := s.GetRelay(ctx, plan.Slot)
	require.NoError(t, err)
	require.Equal(t, initial.Holder, stillActive.Holder)
	// With both observers joined, an unresponsive forwarder still vetoes release,
	// even if its renewal expires while it is paused.
	firstStop := old
	firstStop.Instance = first.Instance
	acknowledged, err := deliverStop(t, first, firstStop)
	require.NoError(t, err)
	require.Equal(t, firstStop, acknowledged.Stopped)
	pauseCommand(t, a)
	t.Cleanup(func() { _ = a.SignalGroup(syscall.SIGCONT) })
	bounded, stop := context.WithTimeout(ctx, 2*relaylease.DefaultTTL)
	_, err = relayruntime.StopSlot(bounded, owners, plan)
	stop()
	require.Error(t, err)
	stalled, err := owners.GetRelay(ctx, plan.Slot)
	require.NoError(t, err)
	require.Equal(t, initial.Holder, stalled.Forwarder)
	require.Equal(t, initial.Epoch, stalled.Epoch)
	require.True(t, stalled.Expired)
	require.NoError(t, a.SignalGroup(syscall.SIGCONT))
	receipts, err := relayruntime.StopSlot(ctx, owners, plan)
	require.NoError(t, err)
	require.Len(t, receipts, 3)
	time.Sleep(2 * relaylease.DefaultTTL)
	released, err := owners.GetRelay(ctx, "default")
	require.NoError(t, err)
	require.Equal(t, initial.Epoch, released.Epoch)
	require.Empty(t, released.Forwarder)
	require.Empty(t, released.Holder)
	// Retire the runtime endpoints, then reuse a configured socket for a fresh instance.
	// A delayed request carrying the old identity must leave the new relay serving.
	a.Stop()
	wake, err := s.ReserveWake(ctx, sessionstore.WakeRequest{ID: "after-idle"}, 10*time.Second)
	require.NoError(t, err)
	// A reservation can also rescind a proposal in the same deployment generation.
	require.Equal(t, obs.Generation, wake.Generation)
	// The caller record and lease survive the stop. The new relay has never
	// observed this worker instance on its own leg.
	owner := sessionstore.OwnerID{Name: "0", Instance: sessionstore.DialOutInstancePrefix + "prior"}
	lease, err := s.Claim(ctx, "wake-route", owner, 30*time.Second)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	route := sessionstore.Route{Caller: netip.MustParseAddrPort("127.0.0.1:30102"), SessionID: lease.SessionID, Generation: lease.Epoch, ConfirmedAt: now, LastAuthenticated: now, ExpiresAt: now.Add(20 * time.Second)}
	require.NoError(t, s.PutRoute(ctx, route, true))
	fresh, member := start("a", wake.Generation, fixed...)
	next := readyCommand(t, fresh)
	b.Stop()
	_, newObserver := start("b", wake.Generation, append([]string{"-standby"}, fixed...)...)
	// Same slot, generation and observer role: only the instance distinguishes this delayed stop.
	requireStopRefusal(t, newObserver, firstStop, relayruntime.WrongIdentity)
	require.Equal(t, ready.Media, next.Media)
	require.Equal(t, ready.Leg, next.Leg)
	delayed := receipts[len(receipts)-1]
	// Bypass the client identity check to deliver the actual delayed bytes.
	requireStopRefusal(t, member, delayed, relayruntime.WrongIdentity)
	current, err := owners.GetRelay(ctx, "default")
	require.NoError(t, err)
	require.Equal(t, member.Instance, current.Forwarder.Owner)
	require.Greater(t, current.Epoch, initial.Epoch)
	saved, err := s.LoadRoutes(ctx, 8)
	require.NoError(t, err)
	require.Len(t, saved, 1)
	require.Equal(t, route.SessionID, saved[0].SessionID)
	require.Equal(t, route.Caller, saved[0].Caller)
	require.Equal(t, route.Generation, saved[0].Generation)
	require.True(t, saved[0].ExpiresAt.Equal(route.ExpiresAt))
	_, err = s.MarkWakeDispatched(ctx, guard, wake)
	require.ErrorIs(t, err, sessionstore.ErrDispatchFenced)
	require.NoError(t, s.ReleaseControl(ctx, guard))
	status, err := (&controlplane.RemoteRelay{URL: next.HTTP}).Status(ctx)
	require.NoError(t, err)
	// The persisted caller tuple has no fresh worker enrollment on this relay.
	require.Zero(t, status.Stats.RoutesRestored)
	require.EqualValues(t, 1, status.Stats.RoutesRestoreSkipped)
	require.Zero(t, status.Stats.RoutesRestoreFailed)
	harness := enrolledRuntimeCaller(t, s, next, false)
	_, err = harness.Dial(ctx, callharness.CallOptions{Worker: 0})
	require.ErrorContains(t, err, mediaworker.ErrCreatePending.Error(), "a stopped member that never relaunched keeps dispatch fenced")
}

// deliverStop writes even a stale request onto the selected socket.
func deliverStop(t *testing.T, target relayruntime.Member, cmd relayruntime.Stop) (relayruntime.Receipt, error) {
	t.Helper()
	conn, err := net.Dial("unix", target.Socket)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	reader := json.NewDecoder(conn)
	var hello relayruntime.Identity
	require.NoError(t, reader.Decode(&hello))
	require.Equal(t, target.Instance, hello.Instance)
	require.NoError(t, json.NewEncoder(conn).Encode(cmd))
	var reply relayruntime.Receipt
	err = reader.Decode(&reply)
	return reply, err
}

func requireStopRefusal(t *testing.T, target relayruntime.Member, cmd relayruntime.Stop, want relayruntime.Refusal) {
	t.Helper()
	reply, err := deliverStop(t, target, cmd)
	require.NoError(t, err)
	require.Equal(t, relayruntime.Receipt{Refused: want}, reply)
}

func TestRestartedRelayAdmitsFreshDialOutMedia(t *testing.T) {
	_, addr, prefix := commandStore(t)
	ctx := t.Context()
	store, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	first := startCommand(t, addr, prefix)
	ready := readyCommand(t, first)
	first.Stop()
	replacement := startCommand(t, addr, prefix, "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
	harness := enrolledRuntimeCaller(t, store, readyCommand(t, replacement), true)
	call, err := harness.Dial(ctx, callharness.CallOptions{Worker: 0})
	require.NoError(t, err)
	require.NoError(t, call.SendMedia(ctx, 500*time.Millisecond))
	report, err := call.Hangup(ctx)
	require.NoError(t, err)
	require.True(t, report.ConnectedThroughout())
	require.Zero(t, report.DecryptionFailures.Total())
	require.Len(t, report.Tracks, 1)
	require.Positive(t, report.Tracks[0].Packets)
}

func enrolledRuntimeCaller(t *testing.T, store sessionstore.Store, ready clusterprocess.Ready, admissionReady bool) *callharness.Harness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	t.Cleanup(cancel)
	remote := &controlplane.RemoteRelay{URL: ready.HTTP}
	pub := netip.MustParseAddrPort(ready.Media)
	worker, err := mediaworker.New(mediaworker.Config{Name: "0", ListenAddr: "127.0.0.1:0", Relay: &mediaworker.RelayConfig{Addr: netip.MustParseAddrPort(ready.Leg), PublicAddr: pub, Owners: store, DialOut: true}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	plane := controlplane.New(remote, store)
	status, err := remote.Status(ctx)
	require.NoError(t, err)
	require.Zero(t, status.Stats.Workers)
	credential := workerauth.New()
	plane.ConfigureWorkerRegistration(credential, false)
	links := plane.ConfigureDialOut([]string{"0"}, remote)
	plane.BeginBootstrap([]string{"0"})
	require.NoError(t, plane.EnableRestart())
	managed := make(chan error, 1)
	go func() {
		managed <- plane.RunManaged(ctx, []controlplane.FixedWorker{{Name: "0", URL: "dial-out"}})
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-managed)
		release, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		require.NoError(t, plane.ReleaseControl(release))
	})
	signal := httptest.NewUnstartedServer(links.Handler(plane.ProcessHandler()))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	signal.Config.Protocols = protocols
	signal.Start()
	t.Cleanup(signal.Close)
	t.Cleanup(links.Close)
	link := &controlplane.DialOut{Credential: credential, URL: signal.URL, Name: "0", Worker: worker, Ready: make(chan struct{})}
	joined := make(chan struct{})
	go func() { defer close(joined); _ = link.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-joined })
	select {
	case <-link.Ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// A command link can be ready before its leg. Admit the worker through
	// the same registry and control tenure used by a restarted controller.
	registry := controlplane.RelayWorkerRegistry{}
	require.Eventually(t, func() bool {
		return registry.Sync(ctx, plane, remote) == nil && registry.Registered() == 1 && plane.RebuildStatus().Phase == "ready" && plane.AdmissionReady() == admissionReady
	}, 5*time.Second, 20*time.Millisecond)
	status, err = remote.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Stats.Workers)
	harness, err := callharness.Start(callharness.Options{External: &callharness.ExternalTopology{SignalingURL: signal.URL + "/calls", RelayAddr: pub}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, harness.Close()) })
	return harness
}

func shortRuntimeDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "relay-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	return dir
}

func TestRuntimeSocketRestart(t *testing.T) {
	dir := shortRuntimeDir(t)
	path := filepath.Join(dir, "member")
	prior, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	prior.SetUnlinkOnClose(false)
	defer prior.Close()
	start := func(path string) error {
		m, err := newRuntimeMember(t.Context(), path, "slot", "instance", "gen", nil, sessionstore.NewMemory())
		if err == nil {
			t.Cleanup(func() { require.NoError(t, m.finish(nil)) })
		}
		return err
	}
	require.Error(t, start(path), "a live listener owns its path")
	conn, err := net.Dial("unix", path)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoError(t, prior.Close())
	symlink := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(path, symlink))
	require.Error(t, start(symlink))
	target, err := os.Readlink(symlink)
	require.NoError(t, err)
	require.Equal(t, path, target)
	plain := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(plain, []byte("keep"), 0600))
	require.Error(t, start(plain))
	data, err := os.ReadFile(plain)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
	require.NoError(t, start(path), "a socket left behind by a dead process can be rebound")
}

func TestRuntimeSocketRefusesSymlinkDirectory(t *testing.T) {
	dir := shortRuntimeDir(t)
	link := filepath.Join(dir, "other")
	require.NoError(t, os.Symlink(dir, link))
	m, err := newRuntimeMember(t.Context(), filepath.Join(link, "member"), "slot", "instance", "gen", nil, sessionstore.NewMemory())
	if m != nil {
		defer func() { require.NoError(t, m.finish(nil)) }()
	}
	require.Error(t, err)
}

func TestRuntimeSocketKeepsActiveAcquireRules(t *testing.T) {
	t.Setenv("RELAIS_W43_NO_MACHINE_ID", "1")
	t.Setenv("RELAIS_HOST_ID", "")
	s, addr, prefix := commandStore(t)
	dir := shortRuntimeDir(t)
	active := startCommand(t, addr, prefix, "-runtime-socket", filepath.Join(dir, "active"), "-runtime-generation", "gen")
	ready := readyCommand(t, active)
	current, err := s.GetRelay(t.Context(), "default")
	require.NoError(t, err)
	require.Equal(t, active.PID(), current.Forwarder.PID)
	observer := startCommand(t, addr, prefix, "-runtime-socket", filepath.Join(dir, "observer"), "-runtime-generation", "gen", "-standby", "-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://"))
	require.ErrorContains(t, failedCommand(t, observer), "standby requires a host identity")
}
