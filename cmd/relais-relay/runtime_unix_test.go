//go:build linux || darwin

package main

import (
	"os"
	"syscall"
	"testing"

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
