package main

import (
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Members recorded as stop targets never receive their stop before the
// proposal is withdrawn. Each exits with status 0 and only then can dispatch
// reopen, also when the standby has taken over the slot in between.
func TestWithdrawnStopTargetRelaunches(t *testing.T) {
	for _, takeover := range []bool{false, true} {
		t.Run(map[bool]string{false: "both-members", true: "standby-took-over"}[takeover], func(t *testing.T) {
			ctx := t.Context()
			owners, addr, prefix := commandStore(t)
			db, guard, obs := proposeRelayIdle(t, addr, prefix)
			dir := shortRuntimeDir(t)
			start := func(name string, flags ...string) (*clusterprocess.Child, string) {
				socket := filepath.Join(dir, name)
				child := startCommand(t, addr, prefix, append(flags, "-host-id", "withdrawn-host", "-runtime-generation", obs.Generation, "-runtime-socket", socket)...)
				return child, runtimeIdentity(t, socket).Instance
			}
			active, forwarder := start("active")
			ready := readyCommand(t, active)
			fixed := []string{"-media", ready.Media, "-leg", ready.Leg, "-http", strings.TrimPrefix(ready.HTTP, "http://")}
			standby, observer := start("standby", append([]string{"-standby"}, fixed...)...)
			lease, err := owners.GetRelay(ctx, "default")
			require.NoError(t, err)
			proposal := sessionstore.RelayIdleProposal{Slot: lease.Key, Generation: obs.Generation, Sequence: obs.Sequence}
			require.NoError(t, db.FreezeRelayIdle(ctx, guard, sessionstore.RelayIdleRoster{RelayIdleProposal: proposal, Members: []string{forwarder, observer}, Forwarder: forwarder, Epoch: lease.Epoch}))
			require.NoError(t, db.PrepareRelayIdleStop(ctx, guard, sessionstore.RelayIdleReceipt{RelayIdleProposal: proposal, Instance: observer}))
			targets := map[string]*clusterprocess.Child{"standby": standby}
			if takeover {
				active.Stop()
				readyCommand(t, standby)
				current, err := owners.GetRelay(ctx, lease.Key)
				require.NoError(t, err)
				require.Equal(t, observer, current.Forwarder.Owner)
				require.Greater(t, current.Epoch, lease.Epoch)
			} else {
				require.NoError(t, db.PrepareRelayIdleStop(ctx, guard, sessionstore.RelayIdleReceipt{RelayIdleProposal: proposal, Instance: forwarder, Epoch: lease.Epoch}))
				targets["active"] = active
			}
			// The stop can still arrive while the proposal is open.
			time.Sleep(2 * withdrawnPoll)
			for name, child := range targets {
				select {
				case <-child.Done():
					t.Fatalf("%s left an open proposal", name)
				default:
				}
			}
			fenced := func() {
				t.Helper()
				id := mediaworker.NewCreateKey()
				digest := sessionstore.WakeRequest{}.Digest
				require.ErrorIs(t, db.BeginWakeCreate(ctx, guard, sessionstore.WakeReservation{RequestID: id}, hex.EncodeToString(digest[:]), json.RawMessage(`{"worker":"w"}`)), sessionstore.ErrDispatchFenced)
			}
			fenced()
			require.NoError(t, db.WithdrawIdle(ctx, guard, obs))
			for name, child := range targets {
				select {
				case <-child.Done():
					require.NoError(t, child.Err(), name)
				case <-time.After(10 * time.Second):
					t.Fatalf("%s did not exit for its relaunch", name)
				}
			}
			fenced()
			for name := range targets {
				start(name, append([]string{"-standby"}, fixed...)...)
			}
			require.Eventually(t, func() bool {
				fences, err := db.RelayRetirements(ctx)
				return err == nil && len(fences) == 1 && len(fences[0].Targets) == len(targets) && fences[0].Relaunched()
			}, 10*time.Second, 20*time.Millisecond, "the successors prove that the targets exited")
		})
	}
}
