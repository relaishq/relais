package relayruntime

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

type testStore interface {
	sessionstore.RelayLeases
	sessionstore.ControlStore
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

func testStopEvidence(t *testing.T, backend string) {
	for _, fault := range []string{"paused", "lost receipt", "active answers for observer", "wrong generation", "wrong sequence", "admission", "unresponsive active", "lost release reply"} {
		t.Run(fault, func(t *testing.T) {
			s := runtimeTestStore(t, backend)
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
				return cmd, nil
			}
			store := &lostRelease{testStore: s, lose: fault == "lost release reply"}
			_, err = stopSlot(ctx, store, plan, exchange)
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
