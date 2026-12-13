package relayruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

type testStore interface {
	sessionstore.RelayIdleStore
	sessionstore.RelayIdleMember
	sessionstore.RelayLeases
	sessionstore.CleanupJournal
	sessionstore.IdleStore
	sessionstore.WakeStore
}

func runtimeTestStore(t *testing.T, backend string) testStore {
	t.Helper()
	if backend == "memory" {
		return sessionstore.NewMemory()
	}
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	db, err := sessionstore.NewRedis(t.Context(), storage.RedisConfig{Addr: addr, Prefix: "relay-stop:" + rand.Text() + ":"}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func TestStopRequiresEveryMatchingReceiptAndCurrentProposal(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) { testStopEvidence(t, backend) })
	}
}

func proposedSlot(t *testing.T, s testStore) (Slot, sessionstore.RelayLease) {
	t.Helper()
	ctx := t.Context()
	guard, err := s.ClaimControl(ctx, "control", 30*time.Second)
	require.NoError(t, err)
	obs, err := s.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	proposed, err := s.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(time.Second))
	require.NoError(t, err)
	require.True(t, proposed)
	p := sessionstore.RelayProcess{Owner: "a", PID: 42, Start: "start", Host: "host", Namespace: "ns", Executable: "relay"}
	l, err := s.ClaimRelay(ctx, "one", p, time.Minute)
	require.NoError(t, err)
	l, err = s.ActivateRelay(ctx, l)
	require.NoError(t, err)
	plan := Slot{Slot: "one", Generation: obs.Generation, Sequence: obs.Sequence, Control: guard, Forwarder: "a", Epoch: l.Epoch, Members: []Member{{"a", "/active"}, {"b", "/observer1"}, {"c", "/observer2"}}}
	return plan, l
}

func testStopEvidence(t *testing.T, backend string) {
	for _, fault := range []string{"paused", "lost receipt", "active answers for observer", "wrong generation", "wrong sequence", "admission", "unresponsive active", "lost release reply"} {
		t.Run(fault, func(t *testing.T) {
			s := runtimeTestStore(t, backend)
			ctx := t.Context()
			plan, l := proposedSlot(t, s)
			var stopped []string
			exchange := func(ctx context.Context, socket string, cmd Stop) (Stop, error) {
				if cmd.Instance == "c" {
					switch fault {
					case "paused":
						return Stop{}, context.DeadlineExceeded
					case "lost receipt":
						stopped = append(stopped, "c")
						return Stop{}, errors.New("reply lost")
					case "active answers for observer":
						cmd.Instance = "a"
						return cmd, nil
					case "wrong generation":
						cmd.Generation = "older"
						return cmd, nil
					case "wrong sequence":
						cmd.Sequence++
						return cmd, nil
					case "admission":
						_, err := s.ReserveWake(ctx, sessionstore.WakeRequest{ID: "wake"}, time.Second)
						require.NoError(t, err)
					}
				}
				if cmd.Instance == "a" && fault == "unresponsive active" {
					return Stop{}, context.DeadlineExceeded
				}
				stopped = append(stopped, cmd.Instance)
				if err := s.RecordRelayIdleReceipt(ctx, cmd.StoreReceipt()); err != nil {
					return Stop{}, err
				}
				return cmd, nil
			}
			store := &lostRelease{testStore: s, lose: fault == "lost release reply"}
			_, err := stopSlot(ctx, store, plan, exchange)
			require.Error(t, err)
			after, err := s.GetRelay(ctx, l.Key)
			require.NoError(t, err)
			if store.lose {
				require.Empty(t, after.Holder)
			} else {
				require.Equal(t, l.Holder, after.Holder)
				require.NotContains(t, stopped, "a")
			}
			if fault == "admission" {
				return
			}
			stopped = nil
			receipts, err := stopSlot(ctx, store, plan, func(_ context.Context, _ string, cmd Stop) (Stop, error) {
				stopped = append(stopped, cmd.Instance)
				if err := s.RecordRelayIdleReceipt(ctx, cmd.StoreReceipt()); err != nil {
					return Stop{}, err
				}
				return cmd, nil
			})
			require.NoError(t, err)
			require.Equal(t, []string{"b", "c", "a"}, stopped)
			require.Len(t, receipts, 3)
			after, err = s.GetRelay(ctx, l.Key)
			require.NoError(t, err)
			require.Equal(t, l.Epoch, after.Epoch)
			require.Empty(t, after.Holder)
		})
	}
}

type lostRelease struct {
	testStore
	lose bool
}

func (s *lostRelease) ReleaseRelay(ctx context.Context, l sessionstore.RelayLease) error {
	err := s.testStore.ReleaseRelay(ctx, l)
	if err == nil && s.lose {
		return errors.New("release reply lost")
	}
	return err
}

// A failed write leaves the joined forwarder recorded as the holder.
type failedRelease struct{ testStore }

var errReleaseUnavailable = errors.New("release unavailable")

func (failedRelease) ReleaseRelay(context.Context, sessionstore.RelayLease) error {
	return errReleaseUnavailable
}

func TestRetryReleasesExpiredJoinedForwarder(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			for _, fault := range []string{"lost forwarder receipt", "release failed before write"} {
				t.Run(fault, func(t *testing.T) {
					ctx := t.Context()
					s := runtimeTestStore(t, backend)
					plan, lease := proposedSlot(t, s)
					var first store = s
					wantErr := io.EOF
					if fault == "release failed before write" {
						first = failedRelease{s}
						wantErr = errReleaseUnavailable
					}
					// Each member retains its joined receipt at its own socket.
					joined := map[string]Stop{}
					receipts, err := stopSlot(ctx, first, plan, func(ctx context.Context, path string, cmd Stop) (Stop, error) {
						joined[path] = cmd
						require.NoError(t, s.RecordRelayIdleReceipt(ctx, cmd.StoreReceipt()))
						if cmd.Instance == plan.Forwarder {
							_, err := s.RenewRelay(ctx, lease, 300*time.Millisecond)
							require.NoError(t, err)
							if fault == "lost forwarder receipt" {
								return Stop{}, io.EOF
							}
						}
						return cmd, nil
					})
					require.ErrorIs(t, err, wantErr)
					require.Empty(t, receipts)
					want := []Stop{
						{Identity: Identity{plan.Slot, "b", plan.Generation}, Sequence: plan.Sequence},
						{Identity: Identity{plan.Slot, "c", plan.Generation}, Sequence: plan.Sequence},
						{Identity: Identity{plan.Slot, "a", plan.Generation}, Sequence: plan.Sequence, Epoch: lease.Epoch},
					}
					require.Equal(t, want, []Stop{joined["/observer1"], joined["/observer2"], joined["/active"]})
					time.Sleep(400 * time.Millisecond)
					expired, err := s.GetRelay(ctx, plan.Slot)
					require.NoError(t, err)
					require.True(t, expired.Expired)
					require.Equal(t, lease.Holder, expired.Holder)
					require.Equal(t, lease.Epoch, expired.Epoch)

					receipts, err = stopSlot(ctx, s, plan, func(_ context.Context, path string, _ Stop) (Stop, error) {
						return joined[path], nil
					})
					require.NoError(t, err)
					require.Equal(t, want, receipts)
					released, err := s.GetRelay(ctx, plan.Slot)
					require.NoError(t, err)
					require.Equal(t, lease.Epoch, released.Epoch)
					require.Empty(t, released.Holder)
					require.Empty(t, released.Forwarder)
				})
			}
		})
	}
}

func TestUnsettledHolderCannotRetirePossibleForwarder(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) { testUnsettledHolder(t, runtimeTestStore(t, backend)) })
	}
}
func testUnsettledHolder(t *testing.T, s testStore) {
	ctx := t.Context()
	control, err := s.ClaimControl(ctx, "controller", 30*time.Second)
	require.NoError(t, err)
	obs, err := s.ObserveIdle(ctx, control)
	require.NoError(t, err)
	ok, err := s.ProposeIdle(ctx, control, obs, obs.StoreTime.Add(time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	a := sessionstore.RelayProcess{Owner: "forwarder", PID: 41, Start: "one", Host: "host", Namespace: "ns", Executable: "relay"}
	l, err := s.ClaimRelay(ctx, "slot", a, time.Minute)
	require.NoError(t, err)
	l, err = s.ActivateRelay(ctx, l)
	require.NoError(t, err)
	b := a
	b.Owner = "pending"
	b.PID++
	pending, err := s.TransferRelay(ctx, l, b, time.Minute)
	require.NoError(t, err)
	plan := Slot{Slot: l.Key, Epoch: pending.Epoch, Forwarder: b.Owner, Generation: obs.Generation, Sequence: obs.Sequence, Control: control, Members: []Member{{a.Owner, "/a"}, {b.Owner, "/b"}}}
	_, err = stopSlot(ctx, s, plan, func(context.Context, string, Stop) (Stop, error) {
		t.Fatal("uncertain tenure must veto all stop commands")
		return Stop{}, nil
	})
	require.ErrorIs(t, err, sessionstore.ErrLeaseLost)
	current, err := s.GetRelay(ctx, l.Key)
	require.NoError(t, err)
	require.Equal(t, a, current.Forwarder)
	require.Equal(t, b, current.Holder)
}

func TestReservationDuringForwarderStopVetoesRelease(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := runtimeTestStore(t, backend)
			plan, lease := proposedSlot(t, s)
			var joined []string
			receipts, err := stopSlot(ctx, s, plan, func(ctx context.Context, _ string, cmd Stop) (Stop, error) {
				// Deliver the reservation after publication but before the last socket reply.
				require.NoError(t, s.RecordRelayIdleReceipt(ctx, cmd.StoreReceipt()))
				if cmd.Instance == plan.Forwarder {
					_, err := s.ReserveWake(ctx, sessionstore.WakeRequest{ID: "during-forwarder-stop"}, time.Second)
					require.NoError(t, err)
				}
				joined = append(joined, cmd.Instance)
				return cmd, nil
			})
			require.Equal(t, []string{"b", "c", "a"}, joined)
			require.Error(t, err)
			require.Empty(t, receipts)
			current, err := s.GetRelay(ctx, plan.Slot)
			require.NoError(t, err)
			require.Equal(t, lease, current)
		})
	}
}

func TestStopSlotDistinguishesRefusalFromDisconnect(t *testing.T) {
	// A short directory keeps the path within Unix socket limits.
	dir, err := os.MkdirTemp("/tmp", "stop-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.Remove(dir)) })
	for _, reply := range []string{"refusal", "disconnect"} {
		t.Run(reply, func(t *testing.T) {
			s := runtimeTestStore(t, "memory")
			plan, lease := proposedSlot(t, s)
			path := filepath.Join(dir, "member")
			plan.Members = []Member{{Instance: plan.Forwarder, Socket: path}}
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			require.NoError(t, err)
			defer listener.Close()
			require.NoError(t, listener.SetDeadline(time.Now().Add(5*time.Second)))
			done := make(chan error, 1)
			go func() {
				_, err := StopSlot(t.Context(), s, plan)
				done <- err
			}()
			conn, err := listener.Accept()
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
			id := Identity{Slot: plan.Slot, Generation: plan.Generation, Instance: plan.Forwarder}
			require.NoError(t, json.NewEncoder(conn).Encode(id))
			var cmd Stop
			require.NoError(t, json.NewDecoder(conn).Decode(&cmd))
			if reply == "refusal" {
				// Even an exact echo of the command cannot turn a refusal into a receipt.
				require.NoError(t, json.NewEncoder(conn).Encode(Receipt{Stopped: cmd, Refused: Superseded}))
				require.ErrorIs(t, <-done, Superseded)
			} else {
				require.NoError(t, conn.Close())
				require.ErrorIs(t, <-done, io.EOF)
			}
			current, err := s.GetRelay(t.Context(), plan.Slot)
			require.NoError(t, err)
			require.Equal(t, lease, current)
		})
	}
}

func TestStopRejectsInvalidInitialEvidence(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			for _, state := range []string{"current sequence without proposal", "busy proposal", "empty newer epoch"} {
				t.Run(state, func(t *testing.T) {
					ctx := t.Context()
					s := runtimeTestStore(t, backend)
					plan, lease := proposedSlot(t, s)
					switch state {
					case "current sequence without proposal":
						obs, err := s.ObserveIdle(ctx, plan.Control)
						require.NoError(t, err)
						require.NoError(t, s.WithdrawIdle(ctx, plan.Control, obs))
						obs, err = s.ObserveIdle(ctx, plan.Control)
						require.NoError(t, err)
						require.False(t, obs.Proposed)
						plan.Sequence = obs.Sequence
					case "busy proposal":
						require.NoError(t, s.PutCleanupRecord(ctx, plan.Control, "cleanup:observed:7:retired", []byte(`{"epoch":7}`)))
						obs, err := s.ObserveIdle(ctx, plan.Control)
						require.NoError(t, err)
						require.True(t, obs.Proposed)
						require.True(t, obs.Busy)
						require.Equal(t, plan.Sequence, obs.Sequence)
					case "empty newer epoch":
						require.NoError(t, s.ReleaseRelay(ctx, lease))
						next, err := s.ClaimRelay(ctx, plan.Slot, lease.Holder, time.Minute)
						require.NoError(t, err)
						require.Greater(t, next.Epoch, plan.Epoch)
						require.NoError(t, s.ReleaseRelay(ctx, next))
					}
					before, err := s.GetRelay(ctx, plan.Slot)
					require.NoError(t, err)
					receipts, err := stopSlot(ctx, s, plan, func(context.Context, string, Stop) (Stop, error) {
						t.Fatal("sent a stop with invalid initial evidence")
						return Stop{}, nil
					})
					require.Error(t, err)
					require.Empty(t, receipts)
					after, err := s.GetRelay(ctx, plan.Slot)
					require.NoError(t, err)
					require.Equal(t, before, after)
				})
			}
		})
	}
}

func TestReleaseRequiresEveryStoredReceipt(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := runtimeTestStore(t, backend)
			plan, tenure := proposedSlot(t, s)
			_, err := stopSlot(ctx, s, plan, func(ctx context.Context, _ string, cmd Stop) (Stop, error) {
				if cmd.Instance != "b" {
					require.NoError(t, s.RecordRelayIdleReceipt(ctx, cmd.StoreReceipt()))
				}
				return cmd, nil
			})
			require.ErrorIs(t, err, sessionstore.ErrWakeConflict)
			current, err := s.GetRelay(ctx, plan.Slot)
			require.NoError(t, err)
			require.Equal(t, tenure, current)
		})
	}
}

// Lose the first command before any member produces a receipt. A caller can
// supersede retirement inside the exchange but cannot acquire dispatch.
func TestUnansweredFirstRelayStopFencesDispatch(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := runtimeTestStore(t, backend)
			plan, lease := proposedSlot(t, s)
			_, err := stopSlot(ctx, s, plan, func(ctx context.Context, _ string, cmd Stop) (Stop, error) {
				require.Equal(t, "b", cmd.Instance)
				wakes := s.(sessionstore.WakeStore)
				res, err := wakes.ReserveWake(ctx, sessionstore.WakeRequest{ID: "create:waiting"}, 10*time.Second)
				require.NoError(t, err)
				_, err = wakes.MarkWakeDispatched(ctx, plan.Control, res)
				require.ErrorIs(t, err, sessionstore.ErrDispatchFenced)
				return Stop{}, io.ErrUnexpectedEOF
			})
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			current, err := s.GetRelay(ctx, plan.Slot)
			require.NoError(t, err)
			require.Equal(t, lease, current)
		})
	}
}
