package controlplane

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/pkg/sessionstore"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestTakeoverReportsFailureClasses: control reports a completed takeover with
// its timing, and a failed one with the loss cause, and nothing identifying.
func TestTakeoverReportsFailureClasses(t *testing.T) {
	for _, tc := range []struct {
		failure string
		replay  bool // the relay gates replay, which marks the transfer held
		want    []failurereport.Class
	}{
		{"none", false, []failurereport.Class{failurereport.TakeoverCompleted}},
		{"no-snapshot", false, []failurereport.Class{failurereport.CallLostCheckpointMissing, failurereport.TakeoverFailed}},
		{"none-replay", true, []failurereport.Class{failurereport.TakeoverCompleted}},
		{"no-snapshot-replay", true, []failurereport.Class{failurereport.CallLostCheckpointMissing, failurereport.TakeoverFailed}},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			p, _, baseB, baseR := setup(t)
			if tc.replay {
				p.relay = &checkpointReplayRelay{fakeRelay: baseR}
			}
			out := &syncBuffer{}
			p.config.Failures = failurereport.New(failurereport.Config{Log: log.New(out, "", 0)})
			go p.config.Failures.Run(t.Context())
			b := &takeoverWorker{fakeWorker: baseB}
			p.workers["b"].worker = b
			ctx := context.Background()
			id, _, err := p.Create(ctx, "offer", "a")
			require.NoError(t, err)
			lease, err := p.store.Get(ctx, id)
			require.NoError(t, err)
			if !strings.HasPrefix(tc.failure, "no-snapshot") {
				require.NoError(t, p.store.PutState(ctx, lease, takeoverSnapshot(t, id, 0)))
			}
			expireObservedWorker(t, p.workers["a"])
			p.recovery.recover(ctx, p.workers["a"], lease, time.Now())
			require.Eventually(t, func() bool { return strings.Count(out.String(), "\n") == len(tc.want) }, 5*time.Second, 10*time.Millisecond)
			for _, class := range tc.want {
				require.Contains(t, out.String(), `"class":"`+string(class)+`"`)
			}
			require.NotContains(t, out.String(), string(failurereport.MoveFailed), "a crash takeover is not a planned move")
			require.Zero(t, p.metrics.moveErrors.Load())
			require.Contains(t, out.String(), `"duration_ms":`, "a takeover carries its timing")
			for _, private := range []string{id, "127.0.0.1", `"a"`, `"b"`} {
				require.NotContains(t, out.String(), private)
			}
		})
	}
}

// TestStoreOutageReportsOnceAndRecoveryWithTiming: one outage gives one
// unavailable report however many renewals fail, then one timed recovery.
func TestStoreOutageReportsOnceAndRecoveryWithTiming(t *testing.T) {
	out := &syncBuffer{}
	reporter := failurereport.New(failurereport.Config{Log: log.New(out, "", 0)})
	go reporter.Run(t.Context())
	store := &interruptedControlRenewal{Memory: sessionstore.NewMemory(), failures: make(chan struct{}, 1)}
	p, _, _ := managedLeasePlaneConfig(t, store, Config{Failures: reporter})
	store.fail.Store(true)
	for range 3 {
		select {
		case <-store.failures:
		case <-time.After(2 * time.Second):
			t.Fatal("renewal was not attempted")
		}
	}
	store.fail.Store(false)
	require.Eventually(t, p.mutationReady, 2*time.Second, 10*time.Millisecond)
	recovered := `"class":"` + string(failurereport.ControlStoreRecovered) + `"`
	require.Eventually(t, func() bool { return strings.Contains(out.String(), recovered) }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, strings.Count(out.String(), string(failurereport.ControlStoreUnavailable)), out.String())
	require.Equal(t, 1, strings.Count(out.String(), recovered), out.String())
	require.Contains(t, out.String(), `"duration_ms":`)
}

// TestStoreOutageOrdersRepliesByRequestStart: a reply that arrives late
// cannot reopen or close an outage that later requests already decided.
func TestStoreOutageOrdersRepliesByRequestStart(t *testing.T) {
	now := time.Now()
	t.Run("late failure after recovery", func(t *testing.T) {
		var o storeOutage
		require.True(t, o.failed(2, now)) // B
		_, closed := o.succeeded(3)       // C
		require.True(t, closed)
		require.False(t, o.failed(1, now)) // A, started before C
		require.False(t, o.failed(1, now))
		_, closed = o.succeeded(4)
		require.False(t, closed, "no second outage to close")
	})
	t.Run("late success during outage", func(t *testing.T) {
		var o storeOutage
		require.True(t, o.failed(2, now)) // B
		_, closed := o.succeeded(1)       // A, started before B
		require.False(t, closed, "an older success does not end the outage")
		require.False(t, o.failed(3, now), "C is the same outage")
		_, closed = o.succeeded(4) // D
		require.True(t, closed)
	})
}

// heldRenewal holds the first renewal (A) until the test releases it, after
// control has published C's success; A then fails. Later renewals fail
// while failing is set.
type heldRenewal struct {
	*sessionstore.Memory
	calls     atomic.Int32
	release   chan struct{}
	aReturned chan struct{}
	failing   atomic.Bool
	successes atomic.Int32
}

func (s *heldRenewal) RenewControl(ctx context.Context, lease sessionstore.ControlLease, ttl time.Duration) (sessionstore.ControlLease, error) {
	if s.calls.Add(1) == 1 {
		defer close(s.aReturned)
		<-s.release // ignores ctx: the reply arrives only when released
		return sessionstore.ControlLease{}, sessionstore.ErrTransient
	}
	if s.failing.Load() {
		return sessionstore.ControlLease{}, sessionstore.ErrTransient
	}
	next, err := s.Memory.RenewControl(ctx, lease, ttl)
	if err == nil {
		s.successes.Add(1)
	}
	return next, err
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for !done() {
		select {
		case <-deadline:
			t.Fatal(what)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestLateRenewalFailureDoesNotReopenStoreOutage(t *testing.T) {
	out := &syncBuffer{}
	reporter := failurereport.New(failurereport.Config{Log: log.New(out, "", 0)})
	go reporter.Run(t.Context())
	store := &heldRenewal{Memory: sessionstore.NewMemory(), release: make(chan struct{}), aReturned: make(chan struct{})}
	store.failing.Store(true)
	p := NewWithConfig(&fakeRelay{}, store, Config{Failures: reporter})
	require.NoError(t, p.EnableRestart())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.maintainControl(ctx, make(chan error, 1)) }()
	released := false
	defer func() {
		if !released {
			close(store.release)
		}
		cancel()
		<-done
	}()
	unavailable := `"class":"` + string(failurereport.ControlStoreUnavailable) + `"`
	recovered := `"class":"` + string(failurereport.ControlStoreRecovered) + `"`
	waitFor(t, "B's failure was not reported", func() bool { return strings.Contains(out.String(), unavailable) })
	store.failing.Store(false)
	// C's success is published (reported) before A's late failure arrives.
	waitFor(t, "C's success was not reported", func() bool { return strings.Contains(out.String(), recovered) })
	close(store.release)
	released = true
	waitFor(t, "renewal A did not return", func() bool {
		select {
		case <-store.aReturned:
			return true
		default:
			return false
		}
	})
	after := store.successes.Load()
	waitFor(t, "renewals did not continue", func() bool { return store.successes.Load() >= after+2 })
	time.Sleep(100 * time.Millisecond) // let the sender log anything still queued
	require.Equal(t, 1, strings.Count(out.String(), unavailable), out.String())
	require.Equal(t, 1, strings.Count(out.String(), recovered), out.String())
}
