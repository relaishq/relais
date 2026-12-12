package sessionstore

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkerIdleReceiptFencedByProposalAndReservation(t *testing.T) {
	forComponentStores(t, func(t *testing.T, s Store) {
		ctx := t.Context()
		guard, err := s.(ControlStore).ClaimControl(ctx, "holder", 20*time.Second)
		require.NoError(t, err)
		gate := s.(IdleStore)
		obs, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		_, err = gate.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(20*time.Second))
		require.NoError(t, err)
		obs, err = gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		pending := json.RawMessage(`{"instance":"old"}`)
		receipt := json.RawMessage(`{"instance":"old","confirmed":true}`)
		swap := s.(WorkerIdleStore).SwapWorkerIdle
		stale := obs
		stale.Generation += "-other"
		require.ErrorIs(t, swap(ctx, guard, stale, "w", nil, pending), ErrWakeConflict)
		require.NoError(t, swap(ctx, guard, obs, "w", nil, pending))
		require.ErrorIs(t, swap(ctx, guard, obs, "w", nil, receipt), ErrWakeConflict)
		require.NoError(t, swap(ctx, guard, obs, "w", pending, receipt))
		open := obs
		open.Proposed = false
		require.ErrorIs(t, swap(ctx, guard, open, "w", receipt, nil), ErrWakeConflict)
		_, err = s.(WakeStore).ReserveWake(ctx, WakeRequest{ID: "next"}, 10*time.Second)
		require.NoError(t, err)
		require.ErrorIs(t, swap(ctx, guard, obs, "w", receipt, receipt), ErrWakeConflict)
		active, err := gate.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		_, err = s.(WakeStore).ReserveWake(ctx, WakeRequest{ID: "burst"}, 10*time.Second)
		require.NoError(t, err)
		wrongGeneration := active
		wrongGeneration.Generation += "-other"
		require.ErrorIs(t, swap(ctx, guard, wrongGeneration, "w", receipt, nil), ErrWakeConflict)
		require.ErrorIs(t, swap(ctx, guard, active, "w", pending, nil), ErrWakeConflict)
		require.NoError(t, swap(ctx, guard, active, "w", receipt, nil))
		require.ErrorIs(t, swap(ctx, guard, obs, "w", nil, pending), ErrWakeConflict)
	})
}
