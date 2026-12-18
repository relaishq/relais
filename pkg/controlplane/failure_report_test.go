package controlplane

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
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
		want    []failurereport.Class
	}{
		{"none", []failurereport.Class{failurereport.TakeoverCompleted}},
		{"no-snapshot", []failurereport.Class{failurereport.CallLostCheckpointMissing, failurereport.TakeoverFailed}},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			p, _, baseB, _ := setup(t)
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
			if tc.failure != "no-snapshot" {
				require.NoError(t, p.store.PutState(ctx, lease, takeoverSnapshot(t, id, 0)))
			}
			expireObservedWorker(t, p.workers["a"])
			p.recovery.recover(ctx, p.workers["a"], lease, time.Now())
			require.Eventually(t, func() bool { return strings.Count(out.String(), "\n") == len(tc.want) }, 5*time.Second, 10*time.Millisecond)
			for _, class := range tc.want {
				require.Contains(t, out.String(), `"class":"`+string(class)+`"`)
			}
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
