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
		require.Equal(t, []string{poweroff}, step(none, nil, time.Second), "a host that is still on is asked again")
		require.Len(t, step(generation, nil, time.Second), 1, "a call that arrives before the end of the shutdown")
		require.Empty(t, step(none, nil, 3*time.Second))
		require.Equal(t, []string{poweroff}, step(none, nil, time.Second))
	})
}

func TestHostStartNeverReachesLaunch(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	started := fakeSystemctl(t, "exit 5")
	launch := error(nil)
	driver, err := WithHosts(driverFunc(func(context.Context, string) error { return launch }), []string{"m1", "m2"})
	require.NoError(t, err)
	ask := func() (units []string) {
		ctx, cancel := context.WithCancel(t.Context())
		require.Equal(t, launch, driver.EnsureRunning(ctx, "g"))
		cancel() // The caller has its answer. The start continues.
		require.Eventually(t, func() bool { return !driver.(*hostDriver).busy.Load() }, 5*time.Second, time.Millisecond)
		return started()
	}
	for range 2 {
		require.Equal(t, []string{"relais-host@m1.service relais-host@m2.service"}, ask())
	}
	require.Equal(t, 1, strings.Count(logs.String(), "media host start driver failed: exit_status=5"), logs.String())
	launch = errors.New("control start refused")
	require.Empty(t, ask(), "a host without control would run for nothing")

	plain, err := WithHosts(LocalDriver{}, nil)
	require.NoError(t, err)
	require.IsType(t, LocalDriver{}, plain)
	_, err = WithHosts(LocalDriver{}, []string{"../unit"})
	require.Error(t, err)
}
