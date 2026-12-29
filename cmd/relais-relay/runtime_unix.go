//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

func privateRuntimeDir(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && info.Mode().Perm() == 0700 && stat.Uid == uint32(os.Geteuid())
}

type lockedRuntimeListener struct {
	net.Listener
	lock     *os.File
	instance string
}

func (l *lockedRuntimeListener) Close() error {
	// Closing the Unix listener unlinks its path while we still own the lock.
	return errors.Join(l.Listener.Close(), l.lock.Close())
}

// The lock file lists this holder first, then every earlier holder whose
// relaunch the store has not yet settled. A start that exits early, or fails
// before its record lands, leaves those names for the next start. The names
// must also survive a reboot: without them no process can settle a stop that
// was recorded before it, and that record closes dispatch.
const (
	maxRuntimeOwners      = 16
	maxRelayInstanceBytes = 256 // the store's identifier limit
)

// settle keeps only the predecessors that still need a record. Call it while
// holding the lock.
func (l *lockedRuntimeListener) settle(unresolved []string) error {
	return l.writeOwners(append([]string{l.instance}, unresolved...))
}

// withdraw removes this holder before an early exit. It never served, so it
// must not take a place that a stopped target needs.
func (l *lockedRuntimeListener) withdraw(prior []string) error {
	return l.writeOwners(prior)
}

func (l *lockedRuntimeListener) writeOwners(owners []string) error {
	data := []byte(strings.Join(owners, "\n"))
	// Write before truncating: a process crash in between leaves extra names,
	// which the store ignores, never fewer. A power loss can damage the list.
	if _, err := l.lock.WriteAt(data, 0); err != nil {
		return err
	}
	if err := l.lock.Truncate(int64(len(data))); err != nil {
		return err
	}
	return syncRuntimeOwners(l.lock)
}

// Tests replace it to fail.
var syncRuntimeOwners = (*os.File).Sync

// listenRuntimeSocket also returns the earlier holders of this socket that may
// still need relaunch evidence. Holding the lock proves they have all exited.
func listenRuntimeSocket(path, instance string) (net.Listener, []string, error) {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	if !privateRuntimeDir(dir) {
		return nil, nil, errors.New("relay runtime socket requires a mode-0700 directory owned by the current user")
	}
	// Leave the lock file in place across restarts so all launches lock the
	// same inode. The kernel drops the lock if its owner dies.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, nil, err
	}
	listener, err := lockAndListen(path, lock)
	if err == nil {
		l := &lockedRuntimeListener{Listener: listener, lock: lock, instance: instance}
		var prior []string
		if prior, err = readRuntimeOwners(lock, instance); err == nil {
			if err = l.settle(prior); err == nil {
				return l, prior, nil
			}
			// This start never serves. Repeated failures must not fill the
			// list and push out a stopped target.
			_ = l.withdraw(prior)
		}
		_ = listener.Close()
	}
	_ = lock.Close()
	return nil, nil, err
}

func readRuntimeOwners(lock *os.File, instance string) ([]string, error) {
	data := make([]byte, maxRuntimeOwners*(maxRelayInstanceBytes+1))
	n, err := lock.ReadAt(data, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var owners []string
	for _, owner := range strings.Fields(string(data[:n])) {
		if owner != instance && !slices.Contains(owners, owner) && len(owners) < maxRuntimeOwners-1 {
			owners = append(owners, owner)
		}
	}
	return owners, nil
}

func lockAndListen(path string, lock *os.File) (net.Listener, error) {
	info, err := lock.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("runtime lock %s is not a regular file", lock.Name())
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock runtime socket %s: %w", path, err)
	}
	info, err = os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case info.Mode()&os.ModeSocket == 0:
		return nil, fmt.Errorf("runtime path %s is not a socket", path)
	default:
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("runtime listener at %s: %w", path, syscall.EADDRINUSE)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		if err := syscall.Unlink(path); err != nil {
			return nil, err
		}
	}
	return net.Listen("unix", path)
}
