//go:build !windows

package main

import (
	"bufio"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/rediswiretest"
	"github.com/stretchr/testify/require"
)

// This loopback fault injector forwards to the test's assigned Redis instance.
// Its callback sees a command only after Redis has executed it. Returning false
// drops the connection without delivering the reply to the process under test.
func observeStoreReplies(t *testing.T, upstream string, deliver func([]string, []byte) bool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	var clients sync.WaitGroup
	clients.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			clients.Go(func() {
				defer func() { _ = client.Close() }()
				server, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", upstream)
				if err != nil {
					return
				}
				defer func() { _ = server.Close() }()
				stop := context.AfterFunc(ctx, func() { _ = client.Close(); _ = server.Close() })
				defer stop()
				in, out := bufio.NewReader(client), bufio.NewReader(server)
				for {
					raw, err := rediswiretest.Read(in)
					if err != nil {
						return
					}
					args, err := rediswiretest.Command(raw)
					if err != nil {
						return
					}
					if _, err = server.Write(raw); err != nil {
						return
					}
					reply, err := rediswiretest.Read(out)
					if err != nil || !deliver(args, reply) {
						return
					}
					if _, err = client.Write(reply); err != nil {
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() { cancel(); _ = listener.Close(); clients.Wait() })
	return listener.Addr().String()
}
