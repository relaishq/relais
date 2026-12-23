package sessionstore

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/rediswiretest"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// movedCluster is two fake RESP nodes. The old primary owns every slot until
// promote; after that it answers MOVED and never runs a command. Discovery
// reports the old map until publish, so a test controls when a reload helps.
type movedCluster struct {
	old, next           string
	promoted, published atomic.Bool
	discoveries         atomic.Int32
	moved, ran          atomic.Int32
	loseReply           atomic.Bool // the new primary runs a command, then hangs up
	stallDiscovery      atomic.Bool
}

func startMovedCluster(t *testing.T) *movedCluster {
	t.Helper()
	c := &movedCluster{}
	c.old, c.next = c.serve(t, true), c.serve(t, false)
	return c
}

func (c *movedCluster) serve(t *testing.T, old bool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					raw, err := rediswiretest.Read(reader)
					if err != nil {
						return
					}
					args, err := rediswiretest.Command(raw)
					if err != nil {
						return
					}
					reply, hangUp := c.reply(old, args)
					if hangUp {
						return
					}
					if _, err := io.WriteString(conn, reply); err != nil {
						return
					}
				}
			}()
		}
	}()
	return listener.Addr().String()
}

func (c *movedCluster) reply(old bool, args []string) (reply string, hangUp bool) {
	switch strings.ToLower(args[0]) {
	case "hello": // answer like a RESP2-only server
		return "-ERR unknown command 'HELLO'\r\n", false
	case "ping":
		return "+PONG\r\n", false
	case "cluster":
		if c.stallDiscovery.Load() {
			time.Sleep(time.Second)
		}
		addr := c.old
		if c.published.Load() {
			addr = c.next
		}
		c.discoveries.Add(1) // the reply is fixed; publish cannot change it
		host, port, _ := net.SplitHostPort(addr)
		return fmt.Sprintf("*1\r\n*3\r\n:0\r\n:16383\r\n*3\r\n%s:%s\r\n$2\r\nid\r\n", bulk(host), port), false
	}
	if old && c.promoted.Load() {
		c.moved.Add(1)
		return fmt.Sprintf("-MOVED 42 %s\r\n", c.next), false
	}
	if !old {
		c.ran.Add(1)
		if c.loseReply.Load() {
			return "", true
		}
	}
	return movedStoreReply(args), false
}

func bulk(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }

// movedStoreReply is the success reply of each store command on a planned move.
func movedStoreReply(args []string) string {
	switch strings.ToLower(args[0]) {
	case "incr":
		return ":7\r\n"
	case "zrem":
		return ":1\r\n"
	}
	keys, _ := strconv.Atoi(args[2])
	expires := strconv.FormatInt(time.Now().Add(time.Minute).UnixMilli(), 10)
	if strings.Contains(args[3], "control-intent:") {
		return ":1\r\n"
	}
	switch argv := args[3+keys:]; argv[0] {
	case "renew":
		return "*4\r\n:1\r\n" + bulk(argv[1]) + bulk(argv[2]) + bulk(expires)
	case "transfer":
		return "*4\r\n:1\r\n" + bulk(argv[5]) + bulk(argv[6]) + bulk(expires)
	case "get":
		return "*5\r\n:1\r\n" + bulk(fixtureOwner("w1").String()) + bulk("1") + bulk(expires) + bulk("")
	case "sequence":
		return "*2\r\n:1\r\n" + bulk("1")
	case "put":
		return "*1\r\n:1\r\n"
	case "": // component commit without an expected tuple
		return "*3\r\n:1\r\n" + bulk(expires) + bulk(expires)
	default: // worker index
		return ":1\r\n"
	}
}

func movedStore(t *testing.T, c *movedCluster) *Redis {
	t.Helper()
	store, err := NewRedis(t.Context(), storage.RedisConfig{Addrs: []string{c.old}, Cluster: true, Prefix: "moved:"}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// Issue #679: a slot changes owner right after a slot-map reload. go-redis
// spaces its background reloads by 200 ms, so without a reload of its own each
// operation repeats against the old primary, or gives up, and the move rolls
// back. The production client must reach the new primary in one repeat.
func TestPlannedMoveStoreCommandsFollowMoved(t *testing.T) {
	from := Lease{SessionID: "call", Worker: fixtureOwner("w1"), Epoch: 1}
	for _, tc := range []struct {
		name string
		run  func(context.Context, *Redis) error
	}{
		{"owner lookup", func(ctx context.Context, r *Redis) error { _, err := r.Get(ctx, from.SessionID); return err }},
		{"intent write", func(ctx context.Context, r *Redis) error {
			return r.PutControlIntent(ctx, ControlIntent{ID: from.SessionID, Token: "token", Kind: "move", Started: time.Now(), Lease: from})
		}},
		{"checkpoint write", func(ctx context.Context, r *Redis) error { return r.PutState(ctx, from, []byte("state")) }},
		{"component commit", func(ctx context.Context, r *Redis) error {
			_, err := r.CommitComponents(ctx, from, ComponentCommit{Components: componentFixture(from.SessionID), StateVersion: 3})
			return err
		}},
		{"transfer", func(ctx context.Context, r *Redis) error {
			lease, err := r.Transfer(WithTransitionIntent(ctx, from.SessionID, "token"), from, fixtureOwner("w2"), time.Minute)
			if err == nil && lease.Epoch != 7 {
				return fmt.Errorf("transfer returned epoch %d", lease.Epoch)
			}
			return err
		}},
		{"renew", func(ctx context.Context, r *Redis) error { _, err := r.Renew(ctx, from, time.Minute); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startMovedCluster(t)
			store := movedStore(t, c)
			// A finished reload of the old map starts the driver's 200 ms pause.
			before := c.discoveries.Load()
			store.client.(*redis.ClusterClient).ReloadState(t.Context())
			require.Eventually(t, func() bool { return c.discoveries.Load() > before }, time.Second, time.Millisecond)
			time.Sleep(20 * time.Millisecond) // the driver stores the map after the reply
			c.promoted.Store(true)
			c.published.Store(true)
			require.NoError(t, tc.run(t.Context(), store))
			require.EqualValues(t, 1, c.moved.Load(), "one refused attempt, then the new primary")
			require.Positive(t, c.ran.Load())
		})
	}
}

// Only the MOVED refusal is repeated. A repeat whose reply is lost may have
// run, so nothing sends it again.
func TestMovedRepeatIsNotRepeatedAfterLostReply(t *testing.T) {
	c := startMovedCluster(t)
	store := movedStore(t, c)
	c.promoted.Store(true)
	c.published.Store(true)
	c.loseReply.Store(true)
	_, err := store.Renew(t.Context(), Lease{SessionID: "call", Worker: fixtureOwner("w1"), Epoch: 1}, time.Minute)
	require.ErrorIs(t, err, ErrTransient)
	require.Equal(t, "eof", redisKind(err))
	require.EqualValues(t, 1, c.moved.Load())
	require.EqualValues(t, 1, c.ran.Load())
}

// The reload spends the operation's own deadline. When it runs out, nothing is
// sent and the definite refusal is what the caller sees.
func TestMovedReloadStaysInsideDeadline(t *testing.T) {
	c := startMovedCluster(t)
	store := movedStore(t, c)
	c.promoted.Store(true)
	c.published.Store(true)
	c.stallDiscovery.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := store.DeleteControlIntent(ctx, "call", "token")
	require.ErrorContains(t, err, "MOVED")
	require.Less(t, time.Since(start), 900*time.Millisecond)
	require.Zero(t, c.ran.Load())
}
