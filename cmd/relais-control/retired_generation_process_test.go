//go:build !windows

package main

import (
	"context"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/stretchr/testify/require"
)

// A unit restarted for a generation that an idle commit replaced exits
// before it binds its HTTP address. A create sent there meanwhile is refused,
// not accepted and then reset, so the signal frontend keeps waiting for the
// current generation's control instead of answering pending (#609).
func TestRetiredGenerationControlNeverListens(t *testing.T) {
	if testing.Short() {
		t.Skip("standalone control process")
	}
	addr := standaloneRestartRedis(t)
	bin := restartBinaries(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	prefix := "retired-listen:" + rand.Text() + ":"
	admin := redis.NewClient(&redis.Options{Addr: addr})
	defer func() { _ = admin.Close() }()
	require.NoError(t, admin.HSet(ctx, prefix+"control:{control}:wake", "generation", "current").Err())
	// Hold control's first store reply (likely the connection handshake, before
	// the generation read), so it is still starting when probed.
	first, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	proxy := observeStoreReplies(t, addr, func([]string, []byte) bool {
		once.Do(func() { close(first) })
		select {
		case <-release:
			return true
		case <-ctx.Done():
			return false
		}
	})
	httpAddr, err := clusterprocess.FreeTCP()
	require.NoError(t, err)
	env := append(os.Environ(), "RELAIS_REDIS_ADDR="+proxy, "RELAIS_REDIS_PREFIX="+prefix, "RELAIS_WORKER_CREDENTIAL="+rand.Text(), "RELAIS_SESSIONSTORE_KEY="+strings.Repeat("00", 32))
	var manager clusterprocess.Manager
	defer manager.Stop(false)
	// The relay and worker addresses are never contacted.
	control, err := manager.Start(t.TempDir(), "control", env, filepath.Join(bin, "relais-control"), "-http", httpAddr,
		"-relay", "http://127.0.0.1:1", "-worker", "0=http://127.0.0.1:1", "-scale-to-zero-store", "-idle-quiet-interval=1s", "-generation=retired")
	require.NoError(t, err)
	select {
	case <-first:
	case <-control.Done():
		t.Fatalf("control exited before reading the store: %v", control.Err())
	case <-time.After(10 * time.Second):
		t.Fatal("control did not read the store")
	}
	accepts := func() bool {
		conn, err := net.DialTimeout("tcp", httpAddr, time.Second)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	}
	require.False(t, accepts(), "control accepted a connection before it checked the generation")
	close(release)
	for {
		select {
		case <-control.Done():
			require.NoError(t, control.Err(), "a replaced generation's control exits with status 0")
			require.False(t, accepts())
			return
		case <-ctx.Done():
			t.Fatal("control kept running for a replaced generation")
		case <-time.After(5 * time.Millisecond):
			require.False(t, accepts(), "control accepted a connection for a replaced generation")
		}
	}
}
