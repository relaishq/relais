package sessionstore

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/rediswiretest"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

// Exercise go-redis's typed redirects and slot discovery over in-memory RESP
// connections. TestPlannedMoveStoreCommandsFollowMoved covers MOVED. During ASK migration the importer owns no advertised slots.
func TestWakeIngressAfterIdleSlotChange(t *testing.T) {
	const old, next = "old.invalid:1234", "next.invalid:1234"
	for _, fault := range []string{"dial", "ASK"} {
		t.Run(fault, func(t *testing.T) {
			var discovers, oldAttempts, accepted atomic.Int32
			opts := storage.RedisClusterOptions(&redis.UniversalOptions{
				Addrs: []string{old}, MaxRetries: -1, MaxRedirects: -1, DialerRetries: 1,
				Dialer: func(_ context.Context, _, addr string) (net.Conn, error) {
					if addr == old && fault == "dial" {
						oldAttempts.Add(1)
						return nil, refusedDial()
					}
					client, server := net.Pipe()
					go serveWakeRoute(server, addr == old, fault, next, &oldAttempts, &accepted)
					return client, nil
				},
			})
			opts.ClusterSlots = func(context.Context) ([]redis.ClusterSlot, error) {
				addr := old
				if discovers.Add(1) > 1 && fault != "ASK" {
					addr = next
				}
				return []redis.ClusterSlot{{Start: 0, End: 16383, Nodes: []redis.ClusterNode{{Addr: addr}}}}, nil
			}
			client := redis.NewClusterClient(opts)
			defer client.Close()
			client.AddHook(redisMovedHook{client: client})
			routed := &countScriptsHook{}
			client.AddHook(routed)
			ingress := &RedisWakeIngress{store: &Redis{client: client, prefix: "wake:"}}
			generation, err := ingress.DesiredGeneration(t.Context())
			require.EqualValues(t, 1, oldAttempts.Load())
			if fault == "ASK" {
				require.ErrorIs(t, err, ErrTransient)
				require.Empty(t, generation)
				require.EqualValues(t, 1, routed.attempts.Load())
				require.Zero(t, accepted.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, "desired", generation)
			require.GreaterOrEqual(t, discovers.Load(), int32(2))
			require.EqualValues(t, 2, routed.attempts.Load())
			require.EqualValues(t, 1, accepted.Load())
		})
	}
}

func serveWakeRoute(server net.Conn, stale bool, fault, destination string, oldAttempts, accepted *atomic.Int32) {
	defer server.Close()
	reader := bufio.NewReader(server)
	for {
		raw, err := rediswiretest.Read(reader)
		if err != nil {
			return
		}
		args, err := rediswiretest.Command(raw)
		if err != nil {
			return
		}
		reply := "+OK\r\n"
		switch strings.ToLower(args[0]) {
		case "hello":
			reply = "-ERR unknown command 'HELLO'\r\n"
		case "eval", "evalsha":
			if stale {
				oldAttempts.Add(1)
				reply = fmt.Sprintf("-%s 42 %s\r\n", fault, destination)
			} else {
				accepted.Add(1)
				reply = "*2\r\n+ok\r\n+desired\r\n"
			}
		}
		if _, err := io.WriteString(server, reply); err != nil {
			return
		}
	}
}
