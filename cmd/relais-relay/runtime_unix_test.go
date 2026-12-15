//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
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

// Each launch reads the instance that last held the socket, then names itself.
func TestRuntimeSocketNamesPredecessor(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	var previous string
	for _, instance := range []string{"first-and-longer", "second", ""} {
		listener, predecessor, err := listenRuntimeSocket(path, instance)
		require.NoError(t, err)
		require.Equal(t, previous, predecessor)
		require.NoError(t, listener.Close())
		previous = instance
	}
}

// A managed start that finds an open proposal or no generation releases its
// socket without serving it. A gate read error is not a clean exit.
func TestManagedRuntimeMemberChecksLaunchGate(t *testing.T) {
	path := filepath.Join(shortRuntimeDir(t), "member")
	for read, want := range map[error]error{nil: errLaunchGate, sessionstore.ErrTransient: sessionstore.ErrTransient} {
		m, err := newRuntimeMember(t.Context(), path, "slot", "instance", "", func(context.Context) (string, error) { return "", read }, sessionstore.NewMemory())
		require.Nil(t, m)
		require.ErrorIs(t, err, want)
		_, err = os.Lstat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	m, err := newRuntimeMember(t.Context(), path, "slot", "instance", "", func(context.Context) (string, error) { return "current", nil }, sessionstore.NewMemory())
	require.NoError(t, err)
	require.Equal(t, "current", m.id.Generation)
	require.NoError(t, m.finish(nil))
}
