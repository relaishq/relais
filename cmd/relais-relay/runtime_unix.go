//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func privateRuntimeDir(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && info.Mode().Perm() == 0700 && stat.Uid == uint32(os.Geteuid())
}

type lockedRuntimeListener struct {
	net.Listener
	lock *os.File
}

func (l *lockedRuntimeListener) Close() error {
	// Closing the Unix listener unlinks its path while we still own the lock.
	return errors.Join(l.Listener.Close(), l.lock.Close())
}

func listenRuntimeSocket(path string) (net.Listener, error) {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if !privateRuntimeDir(dir) {
		return nil, errors.New("relay runtime socket requires a mode-0700 directory owned by the current user")
	}
	// Leave the lock file in place across restarts so all launches lock the
	// same inode. The kernel drops the lock if its owner dies.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	listener, err := lockAndListen(path, lock)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return &lockedRuntimeListener{listener, lock}, nil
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
