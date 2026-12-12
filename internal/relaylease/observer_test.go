package relaylease

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type observedReads struct {
	sessionstore.RelayLeases
	reads, renewals atomic.Int64
}

func (s *observedReads) GetRelay(ctx context.Context, key string) (sessionstore.RelayLease, error) {
	s.reads.Add(1)
	return s.RelayLeases.GetRelay(ctx, key)
}

func (s *observedReads) RenewRelay(ctx context.Context, l sessionstore.RelayLease, ttl time.Duration) (sessionstore.RelayLease, error) {
	s.renewals.Add(1)
	return s.RelayLeases.RenewRelay(ctx, l, ttl)
}

func TestStoppedObserverJoinsBeforeReleaseAndNeverPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &observedReads{RelayLeases: sessionstore.NewMemory()}
		active := config(s)
		g, err := Acquire(t.Context(), active)
		require.NoError(t, err)
		stop := make(chan struct{})
		observer := active
		observer.Process = process("standby")
		observer.StopObserving = stop
		done := make(chan error, 1)
		go func() { _, err := Acquire(t.Context(), observer); done <- err }()
		time.Sleep(3 * observer.Poll)
		require.GreaterOrEqual(t, s.reads.Load(), int64(3))
		close(stop)
		require.ErrorIs(t, <-done, ErrObservationStopped)
		require.True(t, g.Allowed())
		g.Close()
		require.NoError(t, g.Release(t.Context()))
		reads, renewals := s.reads.Load(), s.renewals.Load()
		time.Sleep(3 * DefaultTTL)
		require.Equal(t, reads, s.reads.Load())
		require.Equal(t, renewals, s.renewals.Load())
	})
}

// The store can finish a claim after the runtime delivered an observer stop.
// This candidate must continue fencing and renewing as a possible forwarder.
type delayedClaim struct {
	sessionstore.RelayLeases
	claimed, reply chan struct{}
}

func (s *delayedClaim) ClaimRelay(ctx context.Context, key string, p sessionstore.RelayProcess, ttl time.Duration) (sessionstore.RelayLease, error) {
	lease, err := s.RelayLeases.ClaimRelay(ctx, key, p, ttl)
	close(s.claimed)
	<-s.reply
	return lease, err
}

func TestObserverStopCannotCancelInFlightWinningClaim(t *testing.T) {
	s := &delayedClaim{RelayLeases: sessionstore.NewMemory(), claimed: make(chan struct{}), reply: make(chan struct{})}
	stop := make(chan struct{})
	cfg := config(s)
	cfg.StopObserving = stop
	cfg.TTL = time.Second
	cfg.Renew = 200 * time.Millisecond
	cfg.Poll = 100 * time.Millisecond
	type result struct {
		guard *Guard
		err   error
	}
	done := make(chan result, 1)
	go func() { g, err := Acquire(t.Context(), cfg); done <- result{g, err} }()
	<-s.claimed
	close(stop)
	close(s.reply)
	won := <-done
	require.NoError(t, won.err)
	require.True(t, won.guard.Allowed())
	won.guard.Close()
	require.NoError(t, won.guard.Release(t.Context()))
}
