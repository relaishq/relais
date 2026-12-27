package sessionstore

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/rediswiretest"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// movedCluster is two fake RESP nodes. The old primary owns every slot until
// the target command arrives there. It refuses that command and all later ones,
// and discovery reports the new primary after publishAt refusals.
type movedCluster struct {
	old, next string
	target    string
	refusal   string // MOVED or ASK
	publishAt int
	discovery string // after the change: "", "stall", "error" or "empty"
	loseReply bool   // the new primary runs the command, then hangs up

	mu          sync.Mutex
	changed     bool
	discoveries int
	refused     [][]string
	ran         [][]string // on the new primary
	ranOnOld    []string
}

func startMovedCluster(t *testing.T, target string) *movedCluster {
	t.Helper()
	c := &movedCluster{target: target, refusal: "MOVED", publishAt: 1}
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
					reply := c.reply(old, args)
					if reply == "" {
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

// reply returns "" to close the connection without a reply.
func (c *movedCluster) reply(old bool, args []string) string {
	switch strings.ToLower(args[0]) {
	case "hello": // answer like a RESP2-only server
		return "-ERR unknown command 'HELLO'\r\n"
	case "ping":
		return "+PONG\r\n"
	case "cluster":
		return c.slots()
	}
	name := movedCommandName(args)
	c.mu.Lock()
	defer c.mu.Unlock()
	if old {
		if name == c.target {
			c.changed = true
		}
		if c.changed {
			c.refused = append(c.refused, args)
			return fmt.Sprintf("-%s 42 %s\r\n", c.refusal, c.next)
		}
		c.ranOnOld = append(c.ranOnOld, name)
	} else {
		c.ran = append(c.ran, args)
		if c.loseReply {
			return ""
		}
	}
	return movedStoreReply(name, args)
}

func (c *movedCluster) slots() string {
	c.mu.Lock()
	addr, fault := c.old, ""
	if c.changed {
		fault = c.discovery
		if len(c.refused) >= c.publishAt {
			addr = c.next
		}
	}
	c.discoveries++
	c.mu.Unlock()
	switch fault {
	case "stall":
		time.Sleep(2 * time.Second)
	case "error":
		return "-ERR discovery unavailable\r\n"
	case "empty":
		return "*0\r\n"
	}
	host, port, _ := net.SplitHostPort(addr)
	return fmt.Sprintf("*1\r\n*3\r\n:0\r\n:16383\r\n*3\r\n%s:%s\r\n$2\r\nid\r\n", bulk(host), port)
}

func (c *movedCluster) discovered() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.discoveries
}

func bulk(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }

func scriptArgs(args []string) []string {
	keys, _ := strconv.Atoi(args[2])
	return args[3+keys:]
}

func movedCommandName(args []string) string {
	command := strings.ToLower(args[0])
	if command != "evalsha" && command != "eval" {
		return command
	}
	switch argv := scriptArgs(args); {
	case strings.Contains(args[3], "control-intent:"):
		return "intent " + argv[0]
	case strings.Contains(args[3], "owner:"):
		return "index"
	case args[2] == "11":
		return "component commit"
	default:
		return argv[0]
	}
}

func movedStoreReply(name string, args []string) string {
	expires := strconv.FormatInt(time.Now().Add(time.Minute).UnixMilli(), 10)
	switch name {
	case "incr":
		return ":7\r\n"
	case "renew":
		argv := scriptArgs(args)
		return "*4\r\n:1\r\n" + bulk(argv[1]) + bulk(argv[2]) + bulk(expires)
	case "transfer":
		argv := scriptArgs(args)
		return "*4\r\n:1\r\n" + bulk(argv[5]) + bulk(argv[6]) + bulk(expires)
	case "get":
		return "*5\r\n:1\r\n" + bulk(fixtureOwner("w1").String()) + bulk("1") + bulk(expires) + bulk("")
	case "sequence":
		return "*3\r\n:1\r\n" + bulk("1") + bulk(expires)
	case "put":
		return "*1\r\n:1\r\n"
	case "component commit":
		return "*3\r\n:1\r\n" + bulk(expires) + bulk(expires)
	case "supervise":
		return "*2\r\n" + bulk("ok") + bulk("desired")
	default:
		return ":1\r\n"
	}
}

// movedStore is the production client with a slot-map reload that has just
// finished, which starts the driver's 200 ms pause between its own reloads.
func movedStore(t *testing.T, c *movedCluster) *Redis {
	t.Helper()
	store, err := NewRedis(t.Context(), storage.RedisConfig{Addrs: []string{c.old}, Cluster: true, Prefix: "moved:"}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	// Occupy the maintenance slots: background index repairs are best effort.
	for range cap(store.maintenanceSlots) {
		store.maintenanceSlots <- struct{}{}
	}
	before := c.discovered()
	store.client.(*redis.ClusterClient).ReloadState(t.Context())
	require.Eventually(t, func() bool { return c.discovered() > before }, time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond) // the driver stores the map after the reply
	return store
}

var movedLease = Lease{SessionID: "call", Worker: fixtureOwner("w1"), Epoch: 1}

// Issue #679: a slot changes owner right after a slot-map reload, so the
// driver's next reload comes too late and the planned move rolls back. Each
// command on that path is refused itself, then runs once on the new primary.
func TestPlannedMoveStoreCommandsFollowMoved(t *testing.T) {
	transfer := func(ctx context.Context, r *Redis) error {
		lease, err := r.Transfer(WithTransitionIntent(ctx, movedLease.SessionID, "token"), movedLease, fixtureOwner("w2"), time.Minute)
		if err == nil && lease.Epoch != 7 {
			return fmt.Errorf("transfer returned epoch %d", lease.Epoch)
		}
		return err
	}
	putState := func(ctx context.Context, r *Redis) error { return r.PutState(ctx, movedLease, []byte("state")) }
	for _, tc := range []struct {
		target string
		before []string // commands that the old primary ran first
		run    func(context.Context, *Redis) error
	}{
		{"get", nil, func(ctx context.Context, r *Redis) error { _, err := r.Get(ctx, movedLease.SessionID); return err }},
		{"intent put", nil, func(ctx context.Context, r *Redis) error {
			return r.PutControlIntent(ctx, ControlIntent{ID: movedLease.SessionID, Token: "token", Kind: "move", Started: time.Now(), Lease: movedLease})
		}},
		{"sequence", nil, putState},
		{"put", []string{"sequence"}, putState},
		{"component commit", []string{"sequence"}, func(ctx context.Context, r *Redis) error {
			_, err := r.CommitComponents(ctx, movedLease, ComponentCommit{Components: componentFixture(movedLease.SessionID), StateVersion: 3})
			return err
		}},
		{"incr", nil, transfer},
		{"intent candidate", []string{"incr"}, transfer},
		{"index", []string{"incr", "intent candidate"}, transfer},
		{"transfer", []string{"incr", "intent candidate", "index"}, transfer},
		{"renew", nil, func(ctx context.Context, r *Redis) error { _, err := r.Renew(ctx, movedLease, time.Minute); return err }},
		{"supervise", nil, func(ctx context.Context, r *Redis) error {
			generation, err := (&RedisWakeIngress{store: r}).DesiredGeneration(ctx)
			if err == nil && generation != "desired" {
				return fmt.Errorf("desired generation %q", generation)
			}
			return err
		}},
	} {
		t.Run(tc.target, func(t *testing.T) {
			c := startMovedCluster(t, tc.target)
			store := movedStore(t, c)
			require.NoError(t, tc.run(t.Context(), store))
			c.mu.Lock()
			defer c.mu.Unlock()
			require.Equal(t, tc.before, c.ranOnOld)
			require.Len(t, c.refused, 1)
			var ran [][]string
			for _, args := range c.ran {
				if movedCommandName(args) == tc.target {
					ran = append(ran, args)
				}
			}
			require.Equal(t, c.refused, ran, "the same command runs exactly once")
		})
	}
}

// A discovery source can report the old map after the old primary already
// refuses. The hook's repeat is then refused too, and the loop's next attempt
// finds the published map.
func TestMovedLoopOutlastsLaggingDiscovery(t *testing.T) {
	for target, run := range map[string]func(*Redis) error{
		"renew": func(r *Redis) error { _, err := r.Renew(t.Context(), movedLease, time.Minute); return err },
		"get":   func(r *Redis) error { _, err := r.Get(t.Context(), movedLease.SessionID); return err },
	} {
		t.Run(target, func(t *testing.T) {
			c := startMovedCluster(t, target)
			c.publishAt = 3
			store := movedStore(t, c)
			require.NoError(t, run(store))
			c.mu.Lock()
			defer c.mu.Unlock()
			require.Len(t, c.refused, 3)
			require.Len(t, c.ran, 1)
		})
	}
}

// Only a MOVED refusal is repeated. A repeat whose reply is lost may have run,
// and ASK does not change the slot owner.
func TestMovedHookRepeatsOnlyMoved(t *testing.T) {
	t.Run("lost reply", func(t *testing.T) {
		c := startMovedCluster(t, "renew")
		c.loseReply = true
		store := movedStore(t, c)
		_, err := store.Renew(t.Context(), movedLease, time.Minute)
		require.ErrorIs(t, err, ErrTransient)
		require.Equal(t, "eof", redisKind(err))
		c.mu.Lock()
		defer c.mu.Unlock()
		require.Len(t, c.refused, 1)
		require.Len(t, c.ran, 1)
	})
	t.Run("ASK", func(t *testing.T) {
		c := startMovedCluster(t, "incr")
		c.refusal = "ASK"
		store := movedStore(t, c)
		_, err := store.allocate(t.Context())
		require.ErrorContains(t, err, "ASK")
		c.mu.Lock()
		defer c.mu.Unlock()
		require.Len(t, c.refused, 1)
		require.Empty(t, c.ran)
	})
}

// The driver reports a failed discovery as success with the cached map. Without
// a fresh map nothing is sent again, and the reload keeps its own limit even
// when the caller has no deadline.
func TestMovedReloadFailureKeepsRefusal(t *testing.T) {
	for _, fault := range []string{"stall", "error", "empty"} {
		t.Run(fault, func(t *testing.T) {
			c := startMovedCluster(t, "incr")
			c.discovery = fault
			store := movedStore(t, c)
			start := time.Now()
			_, err := store.allocate(context.Background())
			elapsed := time.Since(start)
			require.ErrorIs(t, err, ErrTransient)
			require.ErrorContains(t, err, "MOVED")
			require.Less(t, elapsed, movedReloadLimit+500*time.Millisecond)
			if fault == "stall" {
				require.GreaterOrEqual(t, elapsed, movedReloadLimit)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			require.Len(t, c.refused, 1, "nothing is sent again")
			require.Empty(t, c.ran)
		})
	}
}
