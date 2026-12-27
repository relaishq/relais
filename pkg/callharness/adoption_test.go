package callharness_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// adoptionStore holds each renewal of a move until the checkpoint is read.
type adoptionStore struct {
	*sessionstore.Memory
	read atomic.Pointer[chan struct{}]
	late atomic.Bool
}

func (s *adoptionStore) Renew(ctx context.Context, lease sessionstore.Lease, ttl time.Duration) (sessionstore.Lease, error) {
	if read := s.read.Load(); read != nil {
		select {
		case <-*read:
		case <-time.After(time.Second):
			s.late.Store(true)
		}
	}
	return s.Memory.Renew(ctx, lease, ttl)
}

func (s *adoptionStore) ReadComponents(ctx context.Context, id string) (sessionstore.ComponentTuple, error) {
	if read := s.read.Swap(nil); read != nil {
		close(*read)
	}
	return s.Memory.ReadComponents(ctx, id)
}

// The caller is held while the target adopts the call, so the target must not
// wait for the renewal before it reads the stored checkpoint.
func TestMoveReadsCheckpointBesideRenewal(t *testing.T) {
	store := &adoptionStore{Memory: sessionstore.NewMemory()}
	h, err := callharness.Start(callharness.Options{Relay: true, SplitCheckpoints: true, Workers: 2, SessionStore: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	call, err := h.Dial(ctx, callharness.CallOptions{})
	require.NoError(t, err)
	require.NoError(t, call.SendMedia(ctx, 500*time.Millisecond))

	read := make(chan struct{})
	store.read.Store(&read)
	require.NoError(t, call.Handover(callharness.HandoverOptions{To: 1}))
	require.False(t, store.late.Load(), "the read waited for the renewal")
	require.Nil(t, store.read.Load(), "the move read the checkpoint")
	require.NoError(t, call.SendMedia(ctx, 500*time.Millisecond))
}
