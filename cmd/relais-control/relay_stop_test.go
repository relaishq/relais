package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redistestenv"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

func TestStopRelaySlotCommandRequiresRuntimeInventory(t *testing.T) {
	var out bytes.Buffer
	require.ErrorContains(t, runRelayStop(nil, strings.NewReader("{}"), &out), "-inventory")
	for _, tc := range []struct{ body, want string }{
		{`{"slot":"one","members":[]}`, "unknown field"},
		{`{"slot":"one"}{}`, "single relay runtime document"},
	} {
		err := runRelayStop([]string{"-inventory", "unused"}, strings.NewReader(tc.body), &out)
		require.ErrorContains(t, err, tc.want)
		require.Empty(t, out.String())
	}
}

func TestStopRelaySlotChecksAuthorityWithoutSnapshotKey(t *testing.T) {
	addr := redistestenv.Address(t)
	if addr == "" {
		t.Skip("dedicated Redis not configured")
	}
	t.Setenv("RELAIS_SESSIONSTORE_KEY", "")
	inventory := filepath.Join(t.TempDir(), "members.json")
	require.NoError(t, os.WriteFile(inventory, []byte(`[{"instance":"r","socket":"/relay"}]`), 0600))
	plan := `{"slot":"one","generation":"gen","sequence":1,"control":{"holder":"old","epoch":2},"forwarder":"r","epoch":1}`
	var out bytes.Buffer
	err := runRelayStop([]string{"-redis", addr, "-redis-prefix", "stop-cli:" + rand.Text() + ":", "-inventory", inventory}, strings.NewReader(plan), &out)
	require.ErrorIs(t, err, sessionstore.ErrLeaseLost)
	require.Empty(t, out.String())
}

func TestIdleRelayStopRequiresMembers(t *testing.T) {
	require.ErrorContains(t, runIdleRelayStop([]string{"-slot", "one"}), "-member")
	require.ErrorContains(t, runIdleRelayStop([]string{"-member", "/relay", "extra"}), "-member")
}

// relayStopRules is the documented store access of the relay host's stop
// program. It cannot write the control hash, which holds the control lease.
func relayStopRules(prefix, slot string) []any {
	control := prefix + "control:{control}"
	wake, relays, retirement := control+":wake", control+":idle-relays", control+":retirement"
	lease := prefix + "relay:{relay:" + base64.RawURLEncoding.EncodeToString([]byte(slot)) + "}"
	return []any{"-@all", "+ping", "+time", "+eval", "+evalsha", "+hget", "+hmget", "+hgetall", "+hlen",
		"~" + control, "~" + wake, "~" + relays, "~" + retirement, "~" + lease, "~" + control + ":live", "~" + control + ":cleanups",
		"(-@all +hdel ~" + wake + ")", "(-@all +hset +del ~" + relays + ")", "(-@all +hset ~" + retirement + " ~" + lease + ")"}
}

// The program stops the slot, outlives the commit by one poll and exits, with
// only the documented access and no snapshot key.
func TestIdleRelayStopWithRestrictedStoreAccess(t *testing.T) {
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	ctx := t.Context()
	prefix := "idle-relay-stop:" + rand.Text() + ":"
	db, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	guard, err := db.ClaimControl(ctx, "control", 30*time.Second)
	require.NoError(t, err)
	lease, err := db.ClaimRelay(ctx, "one", sessionstore.RelayProcess{Owner: "a", PID: 42, Start: "start", Host: "host", Namespace: "ns", Executable: "relay"}, time.Minute)
	require.NoError(t, err)
	_, err = db.ActivateRelay(ctx, lease)
	require.NoError(t, err)
	obs, err := db.ObserveIdle(ctx, guard)
	require.NoError(t, err)

	dir, err := os.MkdirTemp("/tmp", "rs-") // Unix socket paths are length-limited.
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	args := []string{"-slot", "one"}
	for _, instance := range []string{"a", "b"} {
		path := filepath.Join(dir, instance)
		args = append(args, "-member", path)
		listener, err := net.Listen("unix", path)
		require.NoError(t, err)
		served := make(chan struct{})
		go func() {
			defer close(served)
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				var cmd relayruntime.Stop
				id := relayruntime.Identity{Slot: "one", Instance: instance, Generation: obs.Generation}
				if json.NewEncoder(conn).Encode(id) == nil && json.NewDecoder(conn).Decode(&cmd) == nil &&
					db.RecordRelayIdleReceipt(context.Background(), cmd.StoreReceipt()) == nil {
					_ = json.NewEncoder(conn).Encode(relayruntime.Receipt{Stopped: cmd})
				}
				_ = conn.Close()
			}
		}()
		t.Cleanup(func() { _ = listener.Close(); <-served })
	}

	admin := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	user, password := "relay-stop-"+rand.Text(), rand.Text()
	require.NoError(t, admin.Do(ctx, append([]any{"ACL", "SETUSER", user, "on", ">" + password}, relayStopRules(prefix, "one")...)...).Err())
	t.Cleanup(func() { require.NoError(t, admin.Do(context.Background(), "ACL", "DELUSER", user).Err()) })
	t.Setenv("RELAIS_SESSIONSTORE_KEY", "")
	t.Setenv("RELAIS_REDIS_USERNAME", user)
	t.Setenv("RELAIS_REDIS_PASSWORD", password)
	ok, err := db.ProposeIdle(ctx, guard, obs, obs.StoreTime.Add(30*time.Second))
	require.NoError(t, err)
	require.True(t, ok)
	// An expired request row is removed by whichever reader sees it first.
	expired := "request:expired"
	require.NoError(t, admin.HSet(ctx, prefix+"control:{control}:wake", expired, `{"expires":1}`).Err())
	exited := make(chan error, 1)
	go func() { exited <- runIdleRelayStop(append([]string{"-redis", addr, "-redis-prefix", prefix}, args...)) }()
	require.Eventually(t, func() bool {
		state, err := db.RelayIdleState(ctx)
		return err == nil && state.Slots["one"].Released
	}, 10*time.Second, 20*time.Millisecond)
	require.False(t, admin.HExists(ctx, prefix+"control:{control}:wake", expired).Val())
	select {
	case err := <-exited:
		t.Fatalf("the program exited before the commit: %v", err)
	default:
	}
	committed, err := db.CommitIdle(ctx, guard, sessionstore.IdleCommit{Generation: obs.Generation, Sequence: obs.Sequence, Cutoff: obs.StoreTime.Add(30 * time.Second), Forwarders: []string{"a"}})
	require.NoError(t, err)
	require.True(t, committed)
	select {
	case err := <-exited:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the program kept running after the commit")
	}

	// The released control lease is free, but this user cannot take it.
	restricted, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix, Username: user, Password: password}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restricted.Close()) })
	_, err = restricted.ClaimControl(ctx, "relay-host", time.Second)
	require.ErrorContains(t, err, "can't run this command or subcommand")
	_, err = db.ClaimControl(ctx, "control", time.Second)
	require.NoError(t, err)
}
