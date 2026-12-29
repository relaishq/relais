package activation

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type gateFunc func() (sessionstore.IdleObservation, error)

func (f gateFunc) IdleGate(context.Context) (sessionstore.IdleObservation, error) { return f() }

// fakeSystemctl records every invocation and runs script after it. started
// returns the units of the invocations since the last read.
func fakeSystemctl(t *testing.T, script string) (started func() []string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$0.calls\"\n"+script+"\n"), 0700))
	read := 0
	return func() []string {
		data, err := os.ReadFile(filepath.Join(dir, "systemctl.calls"))
		if !errors.Is(err, os.ErrNotExist) {
			require.NoError(t, err)
		}
		var units []string
		for line := range strings.Lines(string(data[read:])) {
			line, ok := strings.CutPrefix(strings.TrimSpace(line), "start --no-block --no-ask-password -- ")
			require.True(t, ok)
			units = append(units, line)
		}
		read = len(data)
		return units
	}
}

func TestSuperviseHost(t *testing.T) {
	const poweroff = "relais-poweroff.service"
	driver, err := NewLocalDriver([]string{"w"}, []string{"a", "b"}, []string{"slot"}, nil)
	require.NoError(t, err)
	none := sessionstore.IdleObservation{}
	generation := sessionstore.IdleObservation{Generation: "g", Sequence: 1}
	proposed := sessionstore.IdleObservation{Generation: "g", Sequence: 1, Proposed: true}
	started := fakeSystemctl(t, "")
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		type reply struct {
			gate sessionstore.IdleObservation
			err  error
		}
		var store atomic.Pointer[reply]
		store.Store(&reply{})
		// Reads happen at whole seconds. Each step sets the replies between two.
		go SuperviseHost(ctx, gateFunc(func() (sessionstore.IdleObservation, error) { r := store.Load(); return r.gate, r.err }), driver, 3*time.Second)
		time.Sleep(500 * time.Millisecond)
		step := func(next sessionstore.IdleObservation, err error, wait time.Duration) []string {
			store.Store(&reply{next, err})
			time.Sleep(wait)
			synctest.Wait()
			return started()
		}
		require.Empty(t, step(none, nil, 2*time.Second), "a first boot without a call waits")
		require.Equal(t, []string{"relais-relay-stop@slot.service relais-relay@a.service relais-relay@b.service relais-worker@w.service"}, step(generation, nil, time.Second))
		require.Equal(t, []string{"relais-relay-stop@slot.service"}, step(proposed, nil, time.Second), "only the stop program works under a proposal")
		require.Empty(t, step(none, nil, 3*time.Second), "the generation started the wait again")
		// The wait ends while the store cannot be read. The partial reply of a
		// failed read is no evidence.
		require.Empty(t, step(none, errors.New("store unavailable"), 10*time.Second))
		require.Equal(t, []string{poweroff}, step(none, nil, time.Second), "the next successful read ends the wait")
		// The poweroff is queued. Members would admit a call that it ends.
		require.Empty(t, step(generation, nil, poweroffTime-time.Second))
		require.Len(t, step(generation, nil, time.Second), 1, "the poweroff failed, so the host serves again")
		require.Empty(t, step(none, nil, 3*time.Second))
		require.Equal(t, []string{poweroff}, step(none, nil, time.Second))
		require.Empty(t, step(none, nil, poweroffTime+2*time.Second), "a failed poweroff starts the linger time again")
		require.Equal(t, []string{poweroff}, step(none, nil, time.Second))
	})
}

// The last read must begin after the linger time. A reply that took long can
// describe the store before its end.
func TestSuperviseHostReadsAfterLinger(t *testing.T) {
	driver, err := NewLocalDriver([]string{"w"}, []string{"a"}, []string{"slot"}, nil)
	require.NoError(t, err)
	started := fakeSystemctl(t, "")
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		reads := make(chan struct{}, 10)
		go SuperviseHost(ctx, gateFunc(func() (sessionstore.IdleObservation, error) {
			reads <- struct{}{}
			time.Sleep(900 * time.Millisecond)
			return sessionstore.IdleObservation{}, nil
		}), driver, 1500*time.Millisecond)
		// Reads begin at 0, 1.9 and 3.8 s. The wait runs from 0.9 to 2.4 s.
		time.Sleep(3700 * time.Millisecond)
		synctest.Wait()
		require.Len(t, reads, 2)
		require.Empty(t, started(), "the second read began inside the linger time")
		time.Sleep(1100 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, []string{"relais-poweroff.service"}, started())
	})
}

func TestHostStartNeverReachesLaunch(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	started := fakeSystemctl(t, "exit 5")
	launch := error(nil)
	driver, err := WithHost(driverFunc(func(context.Context, string) error { return launch }), "m1")
	require.NoError(t, err)
	ask := func() (units []string) {
		ctx, cancel := context.WithCancel(t.Context())
		require.Equal(t, launch, driver.EnsureRunning(ctx, "g"))
		cancel() // The caller has its answer. The start continues.
		require.Eventually(t, func() bool { return !driver.(*hostDriver).busy.Load() }, 5*time.Second, time.Millisecond)
		return started()
	}
	for range 2 {
		require.Equal(t, []string{"relais-host@m1.service"}, ask())
	}
	require.Equal(t, 1, strings.Count(logs.String(), "media host start driver failed: exit_status=5"), logs.String())
	launch = errors.New("control start refused")
	require.Empty(t, ask(), "a host without control would run for nothing")

	_, err = WithHost(LocalDriver{}, "../unit")
	require.Error(t, err)
}
