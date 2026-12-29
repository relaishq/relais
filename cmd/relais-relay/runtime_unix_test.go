//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func TestRuntimeSocketRequiresPrivateOwnedDirectory(t *testing.T) {
	dir := shortRuntimeDir(t)
	info, err := os.Lstat(dir)
	require.NoError(t, err)
	require.True(t, privateRuntimeDir(info))
	// Change the stat result only. Exercising foreign ownership needs no privileges.
	info.Sys().(*syscall.Stat_t).Uid++
	require.False(t, privateRuntimeDir(info))
	require.NoError(t, os.Chmod(dir, 0750))
	info, err = os.Lstat(dir)
	require.NoError(t, err)
	require.False(t, privateRuntimeDir(info))
}

func TestRuntimeSocketCompetingLaunchLeavesOwnerReachable(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	first, err := newRuntimeMember(t.Context(), path, "slot", "first", "gen", nil, sessionstore.NewMemory())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.finish(nil)) })

	done := make(chan error, 1)
	go func() {
		second, err := newRuntimeMember(t.Context(), path, "slot", "second", "gen", nil, sessionstore.NewMemory())
		if err == nil {
			_ = second.finish(nil)
		}
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, syscall.EWOULDBLOCK)
	case <-time.After(2 * time.Second):
		t.Fatal("second launch waited for the owner's lock")
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	var id relayruntime.Identity
	require.NoError(t, json.NewDecoder(conn).Decode(&id))
	require.Equal(t, first.id, id)
}

func TestRuntimeSocketChecksLockBeforeReclaim(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	prior, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	prior.SetUnlinkOnClose(false)
	require.NoError(t, prior.Close())
	stale, err := os.Lstat(path)
	require.NoError(t, err)

	// Another launch owns the lock but has not yet rebound the stale socket.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	require.NoError(t, err)
	defer lock.Close()
	require.NoError(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	listener, _, err := listenRuntimeSocket(path, "instance")
	if listener != nil {
		defer listener.Close()
	}
	require.ErrorIs(t, err, syscall.EWOULDBLOCK)
	remaining, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(stale, remaining))
}

func TestRuntimeSocketRefusesSymlinkLock(t *testing.T) {
	dir := shortRuntimeDir(t)
	path := filepath.Join(dir, "member")
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, nil, 0600))
	require.NoError(t, os.Symlink(target, path+".lock"))
	listener, _, err := listenRuntimeSocket(path, "instance")
	if listener != nil {
		defer listener.Close()
	}
	require.ErrorIs(t, err, syscall.ELOOP)
}

// Each launch reads every holder whose relaunch is not yet attested, then
// names itself first. Only a settled record drops a predecessor.
func TestRuntimeSocketNamesPredecessor(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	listen := func(instance string) (net.Listener, []string) {
		listener, predecessors, err := listenRuntimeSocket(path, instance)
		require.NoError(t, err)
		return listener, predecessors
	}
	l, got := listen("first-and-longer")
	require.Empty(t, got)
	require.NoError(t, l.Close())
	l, got = listen("second")
	require.Equal(t, []string{"first-and-longer"}, got)
	require.NoError(t, l.Close())
	l, got = listen("third")
	require.Equal(t, []string{"second", "first-and-longer"}, got)
	require.NoError(t, l.(*lockedRuntimeListener).settle(nil))
	require.NoError(t, l.Close())
	l, got = listen("fourth")
	require.Equal(t, []string{"third"}, got)
	require.NoError(t, l.Close())
}

// Starts that cannot save their record never serve. However many fail, they
// must not push out the stopped target that a later start must attest.
func TestFailedRuntimeOwnerSyncKeepsPredecessors(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	seedRuntimeOwner(t, path, "target")
	sync := syncRuntimeOwners
	defer func() { syncRuntimeOwners = sync }()
	failed := errors.New("sync failed")
	syncRuntimeOwners = func(*os.File) error { return failed }
	for i := range 2 * maxRuntimeOwners {
		_, _, err := listenRuntimeSocket(path, fmt.Sprintf("failed-%d", i))
		require.ErrorIs(t, err, failed)
	}
	require.Equal(t, []string{"target"}, runtimeOwners(t, path))
	syncRuntimeOwners = sync
	l, predecessors, err := listenRuntimeSocket(path, "next")
	require.NoError(t, err)
	require.Equal(t, []string{"target"}, predecessors)
	require.NoError(t, l.Close())
}

// A managed start that finds an open proposal or no generation releases its
// socket without serving it. A gate read error is not a clean exit. Neither
// exit may drop the stopped target that the next start must attest.
func TestManagedRuntimeMemberChecksLaunchGate(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	seedRuntimeOwner(t, path, "target")
	for read, want := range map[error]error{nil: errLaunchGate, sessionstore.ErrTransient: sessionstore.ErrTransient} {
		m, err := newRuntimeMember(t.Context(), path, "slot", "gated", "", func(context.Context) (string, error) { return "", read }, sessionstore.NewMemory())
		require.Nil(t, m)
		require.ErrorIs(t, err, want)
		_, err = os.Lstat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
		require.Contains(t, runtimeOwners(t, path), "target")
	}
	m, err := newRuntimeMember(t.Context(), path, "slot", "instance", "", func(context.Context) (string, error) { return "current", nil }, sessionstore.NewMemory())
	require.NoError(t, err)
	require.Equal(t, "current", m.id.Generation)
	require.NoError(t, m.finish(nil))
}

type rejoinStore struct {
	*sessionstore.Memory
	result   error
	attempts chan string
}

func (s rejoinStore) RecordRelayRejoin(_ context.Context, _, _, predecessor, _ string) error {
	select {
	case s.attempts <- predecessor:
	default:
	}
	return s.result
}

// A start that fails after the gate keeps an unattested predecessor. Once the
// store settles the record, the next start no longer names it.
func TestRuntimeMemberKeepsUnrecordedPredecessor(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	seedRuntimeOwner(t, path, "target")
	for _, tc := range []struct {
		result error
		kept   bool
	}{{sessionstore.ErrTransient, true}, {sessionstore.ErrWakeConflict, true}, {nil, false}} {
		store := rejoinStore{Memory: sessionstore.NewMemory(), result: tc.result, attempts: make(chan string, 1)}
		m, err := newRuntimeMember(t.Context(), path, "slot", "next", "gen", nil, store)
		require.NoError(t, err)
		require.Equal(t, "target", <-store.attempts)
		startup := errors.New("startup failed after the gate")
		require.ErrorIs(t, m.finish(startup), startup)
		owners := runtimeOwners(t, path)
		if tc.kept {
			require.Contains(t, owners, "target", tc.result)
		} else {
			require.NotContains(t, owners, "target")
		}
	}
}

func seedRuntimeOwner(t *testing.T, path, instance string) {
	t.Helper()
	l, _, err := listenRuntimeSocket(path, instance)
	require.NoError(t, err)
	require.NoError(t, l.(*lockedRuntimeListener).settle(nil))
	require.NoError(t, l.Close())
}

// runtimeOwners reads the names a fresh start would attest, without changing them.
func runtimeOwners(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path + ".lock")
	require.NoError(t, err)
	return strings.Fields(string(data))
}

// Gated-out starts do not take a place in the owner list, so a long run of
// them cannot push the stopped target out.
func TestManagedRuntimeGatedStartsKeepTarget(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	seedRuntimeOwner(t, path, "target")
	for i := range 20 {
		read := error(nil)
		if i%2 == 1 {
			read = sessionstore.ErrTransient
		}
		m, err := newRuntimeMember(t.Context(), path, "slot", fmt.Sprintf("gated-%d", i), "", func(context.Context) (string, error) { return "", read }, sessionstore.NewMemory())
		require.Nil(t, m)
		require.Error(t, err)
	}
	require.Equal(t, []string{"target"}, runtimeOwners(t, path))
}
