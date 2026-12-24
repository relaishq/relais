package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/testowner"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// firstTransferStore reports when control starts to move the call.
type firstTransferStore struct {
	*sessionstore.Memory
	started chan time.Time
}

func (s *firstTransferStore) Transfer(ctx context.Context, from sessionstore.Lease, to sessionstore.OwnerID, ttl time.Duration) (sessionstore.Lease, error) {
	select {
	case s.started <- time.Now():
	default:
	}
	return s.Memory.Transfer(ctx, from, to, ttl)
}

// A control and a worker stop together. The waits that the next control owns
// (control lease, status timeout of the silent worker, heartbeat detection) must
// leave 400 ms of the snapshot age limit for snapshot age, process start and
// takeover work.
//
// The clock is virtual, so only waits count and a busy host changes nothing. It
// stands still while a socket is open. Replies therefore close their connection,
// and the silent worker is a host whose name lookup gets no answer.
func TestControlRestartWaitsLeaveTakeoverHeadroom(t *testing.T) {
	resolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	defer func() { net.DefaultResolver = resolver }()
	// The process keeps the resolver configuration of the first lookup, with a
	// channel. Load it outside the bubble.
	_, err := net.DefaultResolver.LookupHost(t.Context(), "localhost")
	require.NoError(t, err)
	live, dead := netip.MustParseAddrPort("127.0.0.1:23601"), netip.MustParseAddrPort("127.0.0.1:23602")
	reply := func(status any) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Connection", "close")
			if r.URL.Path == "/status" {
				privateapi.Write(w, status)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
	worker := fixtureServer("0", reply(mediaworker.WorkerStatus{Address: live, Instance: testowner.ID("0").Instance, InventoryKnown: true}))
	relayServer := httptest.NewServer(reply(relay.RelayStatus{Instance: "relay"}))
	fixed := []controlplane.FixedWorker{{Name: "0", URL: worker.URL}, {Name: "1", URL: "http://silent.invalid.:1"}}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store := &firstTransferStore{Memory: sessionstore.NewMemory(), started: make(chan time.Time, 1)}
		// Both processes stop right after a lease renewal, so the whole lease is left.
		crashed := time.Now()
		predecessor, err := store.ClaimControl(ctx, "predecessor", controlplane.ControlLeaseTTL)
		require.NoError(t, err)
		for i, address := range []netip.AddrPort{live, dead} {
			saved := fixed[i]
			saved.Address, saved.Instance = address, testowner.ID(saved.Name).Instance
			record, err := json.Marshal(saved)
			require.NoError(t, err)
			require.NoError(t, store.PutControlRecord(ctx, predecessor, "worker:"+saved.Name, record))
		}
		_, err = store.Claim(ctx, "call", testowner.ID("1"), time.Minute)
		require.NoError(t, err)

		remote := &controlplane.RemoteRelay{URL: relayServer.URL}
		plane := controlplane.New(remote, store)
		plane.ConfigureWorkerRegistration(fixtureCredential, false)
		plane.BeginBootstrap([]string{"0", "1"})
		require.NoError(t, plane.EnableRestart())
		var jobs sync.WaitGroup
		defer func() {
			cancel()
			jobs.Wait()
			// Abandoned dials outlive their requests: close the connections that
			// they made, and let the others time out.
			worker.Close()
			relayServer.Close()
			time.Sleep(time.Minute)
		}()
		jobs.Go(func() { assert.NoError(t, plane.RunManaged(ctx, fixed)) })
		jobs.Go(func() { registerRestartedRelay(ctx, plane, "", remote, nil) })
		jobs.Go(func() {
			for restartProcessWait(ctx, 100*time.Millisecond) {
				_ = plane.Heartbeat(live)
			}
		})
		select {
		case started := <-store.started:
			wait, limit := started.Sub(crashed), defaultFreshSnapshotAgeBound-400*time.Millisecond
			t.Logf("CONTROL_WAIT wait=%s limit=%s", wait, limit)
			require.Less(t, wait, limit, "lease wait, unknown-worker grace and detection must leave takeover headroom")
		case <-time.After(10 * time.Second):
			t.Fatal("the takeover did not start")
		}
	})
}
