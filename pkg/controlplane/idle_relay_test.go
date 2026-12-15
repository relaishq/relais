package controlplane

import (
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Control reopens dispatch for a slot only after both members relaunched and
// the relay it enrolled is the slot's active forwarder past the stopped tenure.
func TestRelayWakeClearsAfterFreshForwarder(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, s sessionstore.Store) {
		ctx := t.Context()
		p := NewWithConfig(&idleTestRelay{}, s, Config{IdleQuietInterval: time.Minute})
		authorizeLongControl(t, p)
		guard := p.restart.guard.Load().lease
		idle, leases := s.(sessionstore.IdleStore), s.(sessionstore.RelayLeases)
		process := func(owner string) sessionstore.RelayProcess {
			return sessionstore.RelayProcess{Owner: owner, PID: 1, Start: "test", Host: "test", Namespace: "test", Executable: "test"}
		}
		claimed, err := leases.ClaimRelay(ctx, "slot", process("old"), 30*time.Second)
		require.NoError(t, err)
		stopped, err := leases.ActivateRelay(ctx, claimed)
		require.NoError(t, err)
		obs, err := idle.ObserveIdle(ctx, guard)
		require.NoError(t, err)
		ok, err := idle.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
		require.NoError(t, err)
		require.True(t, ok)
		roster := sessionstore.RelayIdleRoster{RelayIdleProposal: sessionstore.RelayIdleProposal{Slot: "slot", Generation: obs.Generation, Sequence: obs.Sequence},
			Members: []string{"standby", "old"}, Forwarder: "old", Epoch: stopped.Epoch}
		relays := s.(sessionstore.RelayIdleStore)
		require.NoError(t, relays.FreezeRelayIdle(ctx, guard, roster))
		for _, r := range []sessionstore.RelayIdleReceipt{{RelayIdleProposal: roster.RelayIdleProposal, Instance: "standby"}, {RelayIdleProposal: roster.RelayIdleProposal, Instance: "old", Epoch: stopped.Epoch}} {
			require.NoError(t, relays.PrepareRelayIdleStop(ctx, guard, r))
		}
		fenced := func() bool {
			f, err := s.(sessionstore.RetirementReadiness).DispatchFenced(ctx)
			require.NoError(t, err)
			return f
		}
		rejoin := s.(sessionstore.RelayRejoin)
		// Evidence cannot be recorded while the proposal is open, and control
		// never clears under it.
		require.ErrorIs(t, rejoin.RecordRelayRejoin(ctx, "slot", obs.Generation, "standby", "fresh-standby"), sessionstore.ErrWakeConflict)
		require.NoError(t, p.finishRelayWake(ctx, "old", stopped.Epoch))
		require.True(t, fenced())

		wakes := s.(sessionstore.WakeStore)
		res, err := wakes.ReserveWake(ctx, sessionstore.WakeRequest{ID: "incoming"}, time.Second)
		require.NoError(t, err)
		require.NoError(t, wakes.SettleWake(ctx, guard, res))
		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "slot", obs.Generation, "standby", "fresh-standby"))
		require.NoError(t, leases.ReleaseRelay(ctx, stopped))
		claimed, err = leases.ClaimRelay(ctx, "slot", process("fresh-active"), 30*time.Second)
		require.NoError(t, err)
		fresh, err := leases.ActivateRelay(ctx, claimed)
		require.NoError(t, err)
		require.Greater(t, fresh.Epoch, stopped.Epoch)
		require.NoError(t, p.finishRelayWake(ctx, "fresh-active", fresh.Epoch))
		require.True(t, fenced(), "the stopped forwarder's socket has not relaunched")

		require.NoError(t, rejoin.RecordRelayRejoin(ctx, "slot", obs.Generation, "old", "fresh-active"))
		require.NoError(t, p.finishRelayWake(ctx, "other", fresh.Epoch))
		require.True(t, fenced(), "control enrolled a relay that does not forward this slot")
		require.NoError(t, p.finishRelayWake(ctx, "fresh-active", fresh.Epoch+1))
		require.True(t, fenced(), "a different tenure")
		require.NoError(t, p.finishRelayWake(ctx, "fresh-active", fresh.Epoch))
		require.False(t, fenced())
		// No local latch remains. A lost clear reply is settled by reading absence.
		require.NoError(t, p.finishRelayWake(ctx, "fresh-active", fresh.Epoch))
		require.False(t, fenced())
	})
}

// Complete evidence still needs the slot to move past the stopped tenure.
func TestRelayWakeKeepsFenceForStoppedTenure(t *testing.T) {
	ctx := t.Context()
	s := sessionstore.NewMemory()
	p := NewWithConfig(&idleTestRelay{}, s, Config{IdleQuietInterval: time.Minute})
	authorizeLongControl(t, p)
	guard := p.restart.guard.Load().lease
	claimed, err := s.ClaimRelay(ctx, "slot", sessionstore.RelayProcess{Owner: "old", PID: 1, Start: "test", Host: "test", Namespace: "test", Executable: "test"}, 30*time.Second)
	require.NoError(t, err)
	l, err := s.ActivateRelay(ctx, claimed)
	require.NoError(t, err)
	obs, err := s.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	ok, err := s.ProposeIdle(ctx, guard, obs, guard.ExpiresAt)
	require.NoError(t, err)
	require.True(t, ok)
	roster := sessionstore.RelayIdleRoster{RelayIdleProposal: sessionstore.RelayIdleProposal{Slot: "slot", Generation: obs.Generation, Sequence: obs.Sequence},
		Members: []string{"old"}, Forwarder: "old", Epoch: l.Epoch}
	require.NoError(t, s.FreezeRelayIdle(ctx, guard, roster))
	require.NoError(t, s.PrepareRelayIdleStop(ctx, guard, sessionstore.RelayIdleReceipt{RelayIdleProposal: roster.RelayIdleProposal, Instance: "old", Epoch: l.Epoch}))
	require.NoError(t, s.WithdrawIdle(ctx, guard, sessionstore.IdleObservation{Generation: obs.Generation, Sequence: obs.Sequence}))
	require.NoError(t, s.RecordRelayRejoin(ctx, "slot", obs.Generation, "old", "fresh"))
	require.NoError(t, p.finishRelayWake(ctx, "old", l.Epoch))
	fenced, err := s.DispatchFenced(ctx)
	require.NoError(t, err)
	require.True(t, fenced)
}
