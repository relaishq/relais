//go:build !windows

package main

import (
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// Control dies after a dial-out worker applied a command and before its reply
// returns over the link. TestControlRestartInterruptedOperationsProcesses and
// TestControlRestartWithCreateOnDeadWorkerProcesses hold the inbound cases.
func TestDialOutProcessControlDeathDuringCreateAndEnd(t *testing.T) {
	for _, tc := range []struct {
		name       string
		end        bool
		workerDies bool
	}{{"create", false, false}, {"end", true, false}, {"create, worker dies too", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newConfiguredProcessRig(t, false, false, func(r *dialProcessRig) {
				r.gate.holds = func(method, path string) bool {
					if tc.end {
						return method == http.MethodDelete && strings.HasPrefix(path, "/sessions/")
					}
					return method == http.MethodPost && strings.HasSuffix(path, "/sessions")
				}
			})
			c := r.caller(t, 60*time.Second)
			before := r.ready(t)
			require.Len(t, before.Calls, 1)
			r.gate.armed.Store(true)
			interrupted := make(chan error, 1)
			go func() {
				if tc.end {
					interrupted <- privateapi.Do(r.ctx, http.DefaultClient, "http://"+r.topology.controlAddr, http.MethodDelete, "/calls/"+c.SessionID(), nil, nil, controlplane.RemoteErrors)
					return
				}
				_, err := r.harness.Dial(r.ctx, callharness.CallOptions{Worker: 0})
				interrupted <- err
			}()
			select {
			case <-r.gate.entered:
			case <-time.After(8 * time.Second):
				t.Fatal("the worker did not apply the command")
			}
			victims := []*pairProc{r.topology.control}
			if tc.workerDies {
				victims = append(victims, r.topology.workers[0])
			}
			for _, p := range victims {
				require.NoError(t, p.Child.SignalGroup(syscall.SIGKILL))
			}
			for _, p := range victims {
				select {
				case <-p.Child.Done():
				case <-time.After(5 * time.Second):
					t.Fatalf("%s did not exit", p.Name)
				}
			}
			r.gate.unblock()
			select {
			case err := <-interrupted:
				require.Error(t, err, "control died before it could answer")
			case <-time.After(10 * time.Second):
				t.Fatal("the interrupted command did not return")
			}
			r.startControl(t)
			s, err := r.topology.waitControl(r.ctx, 15*time.Second, "settled successor", func(s controlplane.Status) bool {
				if !s.Ready || s.Pool.Reservations != 0 || s.Rebuild.PendingReservations != 0 {
					return false
				}
				// Control can be ready before the target worker's link is back.
				if target := pairWorker(s, "1"); target == nil || target.Link == nil || !target.Link.Connected {
					return false
				}
				if tc.end {
					return len(s.Calls) == 0
				}
				// The interrupted create is a second call or a counted loss.
				if len(s.Calls)+int(s.LostCount) != 2 {
					return false
				}
				for _, call := range s.Calls {
					// The owner changes before the takeover finishes.
					if tc.workerDies && (call.Owner != "1" || call.TakeoverCount == 0) {
						return false
					}
				}
				return slices.ContainsFunc(s.Calls, func(call controlplane.CallStatus) bool { return call.ID == c.SessionID() })
			})
			require.NoError(t, err, "%+v", s)
			t.Logf("DIAL_OUT_CONTROL_DEATH case=%q calls=%+v lost=%d takeovers=%+v outcomes=%+v", tc.name, s.Calls, s.LostCount, s.Takeovers, s.Rebuild.Outcomes)
			require.Eventually(t, func() bool {
				intents, err := r.store.ControlIntents(r.ctx)
				return err == nil && len(intents) == 0
			}, 5*time.Second, 20*time.Millisecond, "the successor settled every end and takeover")
			if tc.end {
				require.Zero(t, s.LostCount)
				require.Empty(t, s.Takeovers)
				_, err := r.store.Get(r.ctx, c.SessionID())
				require.ErrorIs(t, err, sessionstore.ErrEnded)
				return
			}
			for _, call := range s.Calls {
				lease, err := r.store.Get(r.ctx, call.ID)
				require.NoError(t, err)
				require.Equal(t, lease.Epoch, call.Epoch, "one owner for %s", call.ID)
				if call.ID != c.SessionID() {
					continue
				}
				if tc.workerDies {
					require.EqualValues(t, 1, call.TakeoverCount)
				} else {
					require.Equal(t, before.Calls[0].Epoch, call.Epoch, "a live worker keeps its tenure")
				}
			}
			if tc.workerDies {
				time.Sleep(700 * time.Millisecond)
			} else {
				require.Len(t, s.Calls, 2, "the applied create stays managed")
				require.Zero(t, s.LostCount)
				require.Empty(t, s.Takeovers)
				require.NoError(t, c.MoveExternal(r.ctx, 1))
				time.Sleep(700 * time.Millisecond)
			}
			r.cleanCall(t, c)
		})
	}
}
