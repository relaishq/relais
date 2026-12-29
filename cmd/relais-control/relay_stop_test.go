package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/redistestcluster"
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
// program on one Redis server. It cannot write the control hash, which holds
// the control lease.
func relayStopRules(prefix, slot string) []any {
	control := prefix + "control:{control}"
	wake, relays, retirement := control+":wake", control+":idle-relays", control+":retirement"
	lease := prefix + "relay:{relay:" + base64.RawURLEncoding.EncodeToString([]byte(slot)) + "}"
	return []any{"-@all", "+ping", "+time", "+eval", "+evalsha", "+hget", "+hmget", "+hgetall", "+hlen",
		"~" + control, "~" + wake, "~" + relays, "~" + retirement, "~" + lease, "~" + control + ":live", "~" + control + ":cleanups",
		"(-@all +hdel ~" + wake + ")", "(-@all +hset +del ~" + relays + ")", "(-@all +hset ~" + retirement + " ~" + lease + ")"}
}

// relayStopClusterRules is what the same program needs in addition on Redis
// Cluster, on every node. The client needs the slot map. It works without the
// command table but logs each refusal.
var relayStopClusterRules = []any{"+cluster|slots", "+command"}

func TestIdleRelayStopWithRestrictedStoreAccess(t *testing.T) {
	addr := redistestenv.Address(t)
	if addr == "" {
		if os.Getenv("RELAIS_TEST_REDIS_REQUIRE") == "1" {
			t.Fatal("dedicated Redis required")
		}
		t.Skip("dedicated Redis not configured")
	}
	admin := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	testRestrictedIdleRelayStop(t, storage.RedisConfig{Addr: addr}, admin, []string{addr}, nil, "-redis", addr)
}

func TestClusterIdleRelayStopWithRestrictedStoreAccess(t *testing.T) {
	if testing.Short() || os.Getenv("RELAIS_TEST_REDIS_CLUSTER") != "1" {
		t.Skip("set RELAIS_TEST_REDIS_CLUSTER=1 for a disposable cluster, without -short")
	}
	addrs := redistestcluster.Start(t)
	admin := redis.NewClusterClient(&redis.ClusterOptions{Addrs: addrs})
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	testRestrictedIdleRelayStop(t, storage.RedisConfig{Cluster: true, Addrs: addrs}, admin, addrs, relayStopClusterRules, "-redis", strings.Join(addrs, ","), "-redis-cluster")
}

// The program stops the slot, outlives the commit by one poll and exits, with
// only the documented access and no snapshot key.
func testRestrictedIdleRelayStop(t *testing.T, config storage.RedisConfig, admin redis.UniversalClient, nodes []string, extraRules []any, args ...string) {
	ctx := t.Context()
	prefix := "idle-relay-stop:" + rand.Text() + ":"
	config.Prefix = prefix
	db, err := sessionstore.NewRedis(ctx, config, make([]byte, 32))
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
	args = append(args, "-redis-prefix", prefix, "-slot", "one")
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

	user, password := "relay-stop-"+rand.Text(), rand.Text()
	// The slot map of a new cluster can still miss a replica, so name each node.
	onEveryNode := func(ctx context.Context, command ...any) error {
		for _, addr := range nodes {
			node := redis.NewClient(&redis.Options{Addr: addr})
			if err := errors.Join(node.Do(ctx, command...).Err(), node.Close()); err != nil {
				return err
			}
		}
		return nil
	}
	rules := append(relayStopRules(prefix, "one"), extraRules...)
	require.NoError(t, onEveryNode(ctx, append([]any{"ACL", "SETUSER", user, "on", ">" + password}, rules...)...))
	t.Cleanup(func() { require.NoError(t, onEveryNode(context.Background(), "ACL", "DELUSER", user)) })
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
	go func() { exited <- runIdleRelayStop(args) }()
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

	// The released control lease is free, but this user can change no field of
	// the hash that holds it, so it cannot claim control.
	config.Username, config.Password = user, password
	restricted, err := sessionstore.NewRedis(ctx, config, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restricted.Close()) })
	_, err = restricted.ClaimControl(ctx, "relay-host", time.Second)
	require.Error(t, err)
	// Redis and Valkey word an ACL refusal inside a script differently.
	require.Regexp(t, "can't run this command or subcommand|ACL failure in script", err.Error())
	options, err := config.ConnectionOptions()
	require.NoError(t, err)
	raw := redis.NewUniversalClient(options)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	control := prefix + "control:{control}"
	for _, write := range [][]any{{"HSET", control, "holder", "relay-host"}, {"HINCRBY", control, "epoch", 1}, {"HDEL", control, "expires"}, {"DEL", control}} {
		require.ErrorContains(t, raw.Do(ctx, write...).Err(), "NOPERM", write[0])
	}
	_, err = db.ClaimControl(ctx, "control", time.Second)
	require.NoError(t, err)
}
