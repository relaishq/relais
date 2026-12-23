package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/httpidle"
)

func TestIdleConnectionsCloseClientFirst(t *testing.T) {
	worker := testWorkerClient().Transport.(*http.Transport)
	require.Positive(t, worker.IdleConnTimeout)
	require.GreaterOrEqual(t, httpidle.ServerTimeout, 2*worker.IdleConnTimeout)

	// Unix socket paths are short, so t.TempDir can exceed the limit.
	dir, err := os.MkdirTemp("", "idle")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, os.Chmod(dir, 0700))
	socket := filepath.Join(dir, "s")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	servers := make(chan *http.Server, 1)
	go func() {
		done <- serveActivationSocket(ctx, socket, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			servers <- r.Context().Value(http.ServerContextKey).(*http.Server)
		}))
	}()
	t.Cleanup(func() { cancel(); require.ErrorIs(t, <-done, http.ErrServerClosed) })
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	require.Eventually(t, func() bool {
		resp, err := client.Get("http://activation/")
		return err == nil && resp.Body.Close() == nil
	}, 5*time.Second, 10*time.Millisecond)
	require.GreaterOrEqual(t, (<-servers).IdleTimeout, httpidle.ServerTimeout)
}
