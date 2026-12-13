//go:build turnspike && (darwin || linux)

package nettopology

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The Linux carrier parent is a child subreaper and launches only the browser
// driver. cmd.Wait has reaped the driver. Reap its group first, then any
// adopted descendants (including helpers that created a new session).
func removeBrowserProfile(ctx context.Context, group int, profile string, logf func(string, ...any)) error {
nextSelector:
	for _, selector := range []int{-group, -1} {
		for {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("waiting for Chrome group %d or its descendants (profile retained at %s): %w", group, profile, err)
			}
			pid, err := unix.Wait4(selector, nil, unix.WNOHANG, nil)
			switch {
			case errors.Is(err, unix.ECHILD):
				continue nextSelector
			case errors.Is(err, unix.EINTR):
				continue
			case err != nil:
				return fmt.Errorf("wait for Chrome group %d (profile retained at %s): %w", group, profile, err)
			case pid == 0:
				select {
				case <-ctx.Done():
				case <-time.After(25 * time.Millisecond):
				}
			}
		}
	}
	logf("Chrome group %d and all descendants exited", group)
	if err := os.RemoveAll(profile); err != nil {
		logf("Chrome profile cleanup after verified process exit: %v", err)
	}
	return nil
}

func TestTurnSpikeProfileWaitsForExit(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "profile")
	require.NoError(t, os.Mkdir(profile, 0700))
	// Stand in for a surviving profile writer. EOF lets it exit normally.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer w.Close()
	defer r.Close()
	child, err := os.StartProcess("/bin/sh", []string{"sh", "-c", `read -r line; echo finished > "$1/last-write"`, "writer", profile}, &os.ProcAttr{
		Files: []*os.File{r, os.Stdout, os.Stderr}, Sys: &unix.SysProcAttr{Setpgid: true},
	})
	require.NoError(t, err)
	defer child.Release()

	// Check both a writer in the driver's group and a writer outside it.
	for _, group := range []int{child.Pid, unix.Getpgrp()} {
		short, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
		err := removeBrowserProfile(short, group, profile, t.Logf)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.DirExists(t, profile)
	}
	require.NoError(t, w.Close())
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	require.NoError(t, removeBrowserProfile(ctx, child.Pid, profile, t.Logf))
	require.NoDirExists(t, profile)

	// Force ENAMETOOLONG inside this test's directory, even on a root runner.
	badPath := filepath.Join(filepath.Dir(profile), strings.Repeat("x", 300))
	var messages []string
	record := func(format string, args ...any) { messages = append(messages, fmt.Sprintf(format, args...)) }
	require.NoError(t, removeBrowserProfile(ctx, child.Pid, badPath, record))
	require.Len(t, messages, 2)
	require.Contains(t, messages[1], "profile cleanup after verified process exit")
}
