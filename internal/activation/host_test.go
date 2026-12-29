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

// fakeSystemd has a systemctl that records every start and runs script after it.
// It answers a question for a unit's state with the file "state", and fails
// without that file.
type fakeSystemd struct {
	t   *testing.T
	dir string
	n   int
}

func newFakeSystemd(t *testing.T, script string) *fakeSystemd {
	t.Helper()
	d := &fakeSystemd{t: t, dir: t.TempDir()}
	t.Setenv("PATH", d.dir)
	d.setState("inactive")
	require.NoError(t, os.WriteFile(filepath.Join(d.dir, "systemctl"), []byte(`#!/bin/sh
cd "`+d.dir+`" || exit 9
if [ "$*" = "show --property=ActiveState --value -- relais-poweroff.service" ]; then
  read -r state < state || exit 1
  echo "$state"
  exit 0
fi
printf '%s\n' "$*" >> calls
`+script+"\n"), 0700))
	return d
}

func (d *fakeSystemd) setState(state string) {
	require.NoError(d.t, os.WriteFile(filepath.Join(d.dir, "state"), []byte(state+"\n"), 0600))
}

// started returns the units of the starts since the last read. Only the start of
// the poweroff unit waits for its result.
func (d *fakeSystemd) started() []string {
	data, err := os.ReadFile(filepath.Join(d.dir, "calls"))
	if !errors.Is(err, os.ErrNotExist) {
		require.NoError(d.t, err)
	}
	var units []string
	for line := range strings.Lines(string(data[d.n:])) {
		line = strings.TrimSpace(line)
		if line != "start --no-ask-password -- "+poweroffUnit {
			var ok bool
			line, ok = strings.CutPrefix(line, "start --no-block --no-ask-password -- ")
			require.True(d.t, ok)
			require.NotEqual(d.t, poweroffUnit, line)
			units = append(units, line)
			continue
		}
		units = append(units, poweroffUnit)
	}
	d.n = len(data)
	return units
}

// captureLogs returns a function that ends the capture and returns its text.
func captureLogs() func() string {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	return func() string { log.SetOutput(prev); return logs.String() }
}

func TestSuperviseHost(t *testing.T) {
	driver, err := NewLocalDriver([]string{"w"}, []string{"a", "b"}, []string{"slot"}, nil)
	require.NoError(t, err)
	none := sessionstore.IdleObservation{}
	generation := sessionstore.IdleObservation{Generation: "g", Sequence: 1}
	proposed := sessionstore.IdleObservation{Generation: "g", Sequence: 1, Proposed: true}
	// The poweroff unit gets the state in the file "next" and fails with "failed".
	systemd := newFakeSystemd(t, `case "$*" in *poweroff*) read -r state < next; echo "$state" > state; [ "$state" != failed ];; esac`)
	poweroffResult := func(state string) {
		require.NoError(t, os.WriteFile(filepath.Join(systemd.dir, "next"), []byte(state+"\n"), 0600))
	}
	synctest.Test(t, func(t *testing.T) {
		type reply struct {
			gate sessionstore.IdleObservation
			err  error
		}
		var store atomic.Pointer[reply]
		var reads atomic.Int32
		store.Store(&reply{})
		// Reads happen at whole seconds. Each step sets the replies between two.
		supervise := func() context.CancelFunc {
			ctx, stop := context.WithCancel(t.Context())
			go SuperviseHost(ctx, gateFunc(func() (sessionstore.IdleObservation, error) { reads.Add(1); r := store.Load(); return r.gate, r.err }), driver, 3*time.Second)
			return stop
		}
		stop := supervise()
		time.Sleep(500 * time.Millisecond)
		step := func(next sessionstore.IdleObservation, err error, wait time.Duration) []string {
			store.Store(&reply{next, err})
			time.Sleep(wait)
			synctest.Wait()
			return systemd.started()
		}
		members := []string{"relais-relay-stop@slot.service relais-relay@a.service relais-relay@b.service relais-worker@w.service"}
		require.Empty(t, step(none, nil, 2*time.Second), "a first boot without a call waits")
		require.Equal(t, members, step(generation, nil, time.Second))
		require.Equal(t, []string{"relais-relay-stop@slot.service"}, step(proposed, nil, time.Second), "only the stop program works under a proposal")
		require.Empty(t, step(none, nil, 3*time.Second), "the generation started the wait again")
		// The wait ends while the store cannot be read. The partial reply of a
		// failed read is no evidence.
		require.Empty(t, step(none, errors.New("store unavailable"), 10*time.Second))

		// A refused poweroff leaves a host that serves the next call at once, and
		// only another whole linger time leads to another request.
		poweroffResult("failed")
		require.Equal(t, []string{poweroffUnit}, step(none, nil, time.Second), "the next successful read ends the wait")
		require.Equal(t, members, step(generation, nil, time.Second))
		require.Empty(t, step(none, nil, 3*time.Second))
		require.Equal(t, []string{poweroffUnit}, step(none, nil, time.Second))
		require.Empty(t, step(none, nil, 3*time.Second))

		// After a request without an answer the unit is activating, and after a
		// successful one it is active. Members would admit a call that the
		// shutdown ends, however long the shutdown takes. A new supervisor on the
		// same boot learns the same from systemd, and so it is with any other
		// state and without an answer from systemd.
		poweroffResult("activating")
		require.Equal(t, []string{poweroffUnit}, step(none, nil, time.Second))
		before := reads.Load()
		logs := captureLogs()
		require.Empty(t, step(generation, nil, 20*time.Second))
		systemd.setState("active")
		require.Empty(t, step(generation, nil, 100*time.Second))
		require.Equal(t, 1, strings.Count(logs(), "starts nothing"))
		stop()
		stop = supervise()
		for _, state := range []string{"active", "deactivating", ""} {
			systemd.setState(state)
			require.Empty(t, step(generation, nil, 10*time.Second), state)
		}
		logs = captureLogs()
		require.NoError(t, os.Remove(filepath.Join(systemd.dir, "state")))
		require.Empty(t, step(generation, nil, 10*time.Second))
		require.Equal(t, 1, strings.Count(logs(), "poweroff state driver failed"))
		require.Equal(t, before, reads.Load(), "a host that shuts down uses the store")
		systemd.setState("failed")
		require.Equal(t, members, step(generation, nil, time.Second), "the request without an answer failed in the end")
		stop()
	})
}

// The last read must begin after the linger time. A reply that took long can
// describe the store before its end.
func TestSuperviseHostReadsAfterLinger(t *testing.T) {
	driver, err := NewLocalDriver([]string{"w"}, []string{"a"}, []string{"slot"}, nil)
	require.NoError(t, err)
	systemd := newFakeSystemd(t, "")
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
		require.Empty(t, systemd.started(), "the second read began inside the linger time")
		time.Sleep(1100 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, []string{poweroffUnit}, systemd.started())
	})
}

func TestHostStartNeverReachesLaunch(t *testing.T) {
	logs := captureLogs()
	defer logs()
	systemd := newFakeSystemd(t, "exit 5")
	launch := error(nil)
	driver, err := WithHost(driverFunc(func(context.Context, string) error { return launch }), "m1")
	require.NoError(t, err)
	ask := func() (units []string) {
		ctx, cancel := context.WithCancel(t.Context())
		require.Equal(t, launch, driver.EnsureRunning(ctx, "g"))
		cancel() // The caller has its answer. The start continues.
		require.Eventually(t, func() bool { return !driver.(*hostDriver).busy.Load() }, 5*time.Second, time.Millisecond)
		return systemd.started()
	}
	for range 2 {
		require.Equal(t, []string{"relais-host@m1.service"}, ask())
	}
	require.Equal(t, 1, strings.Count(logs(), "media host start driver failed: exit_status=5"))
	launch = errors.New("control start refused")
	require.Empty(t, ask(), "a host without control would run for nothing")

	_, err = WithHost(LocalDriver{}, "../unit")
	require.Error(t, err)
}
