package relayruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// socketMembers answers each runtime socket as a joined relay does and
// records the instances that got a stop.
type socketMembers struct {
	mu      sync.Mutex
	stopped []string
}

func (m *socketMembers) serve(t *testing.T, db sessionstore.RelayIdleMember, path string, id Identity) *net.UnixListener {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	var done sync.WaitGroup
	done.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var cmd Stop
			if json.NewEncoder(conn).Encode(id) == nil && json.NewDecoder(conn).Decode(&cmd) == nil &&
				db.RecordRelayIdleReceipt(context.Background(), cmd.StoreReceipt()) == nil {
				m.mu.Lock()
				m.stopped = append(m.stopped, cmd.Instance)
				m.mu.Unlock()
				_ = json.NewEncoder(conn).Encode(Receipt{Stopped: cmd})
			}
			_ = conn.Close()
		}
	})
	t.Cleanup(func() { _ = listener.Close(); done.Wait() })
	return listener
}

func (m *socketMembers) take() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.stopped
	m.stopped = nil
	return out
}

// interruptedCompletion ends an attempt after the tenure's release, before
// the slot is marked released.
type interruptedCompletion struct{ *sessionstore.RedisOwners }

func (interruptedCompletion) CompleteRelayIdle(context.Context, sessionstore.ControlLease, sessionstore.RelayIdleRoster) error {
	return errReleaseUnavailable
}

func TestRetireSlotUsesStoredEvidence(t *testing.T) {
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	ctx := t.Context()
	config := storage.RedisConfig{Addr: addr, Prefix: "retire-slot:" + rand.Text() + ":"}
	db, err := sessionstore.NewRedis(ctx, config, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	owners, err := sessionstore.NewRedisOwners(ctx, config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owners.Close()) })
	raw := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	control := config.Prefix + "control:{control}"

	none, err := owners.IdleGate(ctx)
	require.NoError(t, err)
	require.Zero(t, none, "no generation, no proposal")
	Retire(ctx, owners, "one", nil) // returns at once
	require.Zero(t, raw.Exists(ctx, control+":wake").Val())

	// An interrupted commit is not a stop. The program keeps running, and it
	// exits after the read that shows a closed proposal.
	wake := control + ":wake"
	require.NoError(t, raw.HSet(ctx, wake, "sequence", "3", "proposed", "1").Err())
	returned := make(chan struct{})
	go func() { Retire(ctx, owners, "one", nil); close(returned) }()
	select {
	case <-returned:
		t.Fatal("exited under an interrupted commit")
	case <-time.After(1500 * time.Millisecond):
	}
	require.NoError(t, raw.HSet(ctx, wake, "proposed", "0").Err())
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("still running after the committed stop")
	}
	require.NoError(t, raw.Del(ctx, wake).Err())

	guard, err := db.ClaimControl(ctx, "first", time.Second)
	require.NoError(t, err)
	p := sessionstore.RelayProcess{Owner: "a", PID: 42, Start: "start", Host: "host", Namespace: "ns", Executable: "relay"}
	lease, err := db.ClaimRelay(ctx, "one", p, time.Minute)
	require.NoError(t, err)
	_, err = db.ActivateRelay(ctx, lease)
	require.NoError(t, err)
	obs, err := db.ObserveIdle(ctx, guard)
	require.NoError(t, err)
	proposed, err := db.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(time.Second))
	require.NoError(t, err)
	require.True(t, proposed)
	gate, err := owners.IdleGate(ctx)
	require.NoError(t, err)
	require.Equal(t, sessionstore.IdleObservation{Generation: obs.Generation, Sequence: obs.Sequence, Proposed: true}, gate)

	dir, err := os.MkdirTemp("/tmp", "retire-") // Unix socket paths are length-limited.
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	sockets := []string{filepath.Join(dir, "a"), filepath.Join(dir, "b")}
	var members socketMembers
	members.serve(t, db, sockets[0], Identity{Slot: "one", Instance: "a", Generation: gate.Generation})
	untouched := func(why string) {
		t.Helper()
		require.Empty(t, members.take(), why)
		require.Zero(t, raw.Exists(ctx, control+":idle-relays", control+":retirement").Val(), why)
	}

	record := func(name string, sequence uint64, confirmed bool) {
		t.Helper()
		row := fmt.Sprintf(`{"target":{"generation":%q,"sequence":%d},"confirmed":%t}`, gate.Generation, sequence, confirmed)
		require.NoError(t, raw.HSet(ctx, control, "record:idle-worker:"+name, row).Err())
	}
	require.NoError(t, raw.HSet(ctx, control, "record:worker:x", "{}", "record:worker:y", "{}").Err())
	record("x", gate.Sequence, true)
	for _, pending := range []struct {
		why   string
		write func()
	}{
		{"worker y has no stop", func() {}},
		{"worker y has not confirmed", func() { record("y", gate.Sequence, false) }},
		{"worker y confirmed another proposal", func() { record("y", gate.Sequence+1, true) }},
	} {
		pending.write()
		require.NoError(t, retireSlot(ctx, owners, gate, "one", sockets))
		untouched(pending.why)
	}
	record("y", gate.Sequence, true)

	// The commit also requires every stop target, whose registration can be gone.
	require.NoError(t, raw.HSet(ctx, control+":retirement", "worker:z", "row").Err())
	_, retired, err := owners.WorkersRetired(ctx, gate)
	require.NoError(t, err)
	require.False(t, retired, "the unregistered target z has no confirmed stop")
	record("z", gate.Sequence, true)
	_, retired, err = owners.WorkersRetired(ctx, gate)
	require.NoError(t, err)
	require.True(t, retired)
	require.NoError(t, raw.HDel(ctx, control+":retirement", "worker:z").Err())

	require.ErrorContains(t, retireSlot(ctx, owners, gate, "one", sockets), sockets[1])
	untouched("a member does not answer")
	other := members.serve(t, db, sockets[1], Identity{Slot: "two", Instance: "b", Generation: gate.Generation})
	require.ErrorIs(t, retireSlot(ctx, owners, gate, "one", sockets), WrongIdentity)
	untouched("a member belongs to another slot")
	require.NoError(t, other.Close())
	members.serve(t, db, sockets[1], Identity{Slot: "one", Instance: "b", Generation: gate.Generation})

	// The controller dies with the proposal open. Its lease still names it.
	time.Sleep(1100 * time.Millisecond)
	require.ErrorIs(t, retireSlot(ctx, owners, gate, "one", sockets), sessionstore.ErrLeaseLost)
	untouched("the control tenure expired")
	successor, err := db.ClaimControl(ctx, "second", 30*time.Second)
	require.NoError(t, err)
	require.Greater(t, successor.Epoch, guard.Epoch)

	require.ErrorIs(t, retireSlot(ctx, interruptedCompletion{owners}, gate, "one", sockets), errReleaseUnavailable)
	require.Equal(t, []string{"b", "a"}, members.take())
	released, err := db.GetRelay(ctx, "one")
	require.NoError(t, err)
	require.Empty(t, released.Forwarder, "the released tenure no longer names its forwarder")
	require.NoError(t, retireSlot(ctx, owners, gate, "one", sockets))
	require.Equal(t, []string{"b", "a"}, members.take(), "the retry confirms the same receipts")
	state, err := owners.RelayIdleState(ctx)
	require.NoError(t, err)
	require.True(t, state.Slots["one"].Released)
	require.Equal(t, map[string]uint64{"a": lease.Epoch, "b": 0}, state.Slots["one"].Members)

	require.NoError(t, retireSlot(ctx, owners, gate, "one", sockets))
	require.Empty(t, members.take(), "a released slot gets no second stop")
}
