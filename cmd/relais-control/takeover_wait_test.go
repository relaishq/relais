package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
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
// and a connection to the silent worker waits before its socket opens.
//
// The relay can register just before or just after the first rebuild round
// checks for it. The test forces the slower order: that round fails, and a
// second one waits for the silent worker again.
func TestControlRestartWaitsLeaveTakeoverHeadroom(t *testing.T) {
	live, dead := netip.MustParseAddrPort("127.0.0.1:23601"), netip.MustParseAddrPort("127.0.0.1:23602")
	const silent = "127.0.0.1:1"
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
	fixed := []controlplane.FixedWorker{{Name: "0", URL: worker.URL}, {Name: "1", URL: "http://" + silent}}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// Each status request to the silent worker opens a new connection.
		asked, finished := make(chan time.Time, 100), make(chan struct{})
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{ConnectStart: func(_, addr string) {
			if addr == silent {
				asked <- time.Now()
				<-finished
			}
		}})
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
			close(finished)
			jobs.Wait()
			worker.Close()
			relayServer.Close()
		}()
		jobs.Go(func() { assert.NoError(t, plane.RunManaged(ctx, fixed)) })
		jobs.Go(func() {
			for restartProcessWait(ctx, 100*time.Millisecond) {
				_ = plane.Heartbeat(live)
			}
		})
		next := func(events <-chan time.Time, missing string) (at time.Time) {
			select {
			case at = <-events:
			case <-time.After(10 * time.Second):
				t.Fatal(missing)
			}
			return at
		}
		first := next(asked, "no rebuild round")
		second := next(asked, "no second rebuild round")
		// rebuildStatusTimeout is 250 ms, and the next round starts 25 ms later. A
		// worker that fails at once is not silent.
		require.GreaterOrEqual(t, second.Sub(first), 275*time.Millisecond, "the first round must wait for the status timeout")
		jobs.Go(func() { registerRestartedRelay(ctx, plane, "", remote, nil) })
		// The old lease ends at the same instant as a 25 ms poll of the rebuild
		// loop. Always count the later poll.
		lease := max(first.Sub(crashed), controlplane.ControlLeaseTTL+25*time.Millisecond)
		wait := lease + next(store.started, "the takeover did not start").Sub(first)
		limit := defaultFreshSnapshotAgeBound - 400*time.Millisecond
		t.Logf("CONTROL_WAIT lease=%s rebuild_round=%s wait=%s limit=%s", lease, second.Sub(first), wait, limit)
		require.Less(t, wait, limit, "lease wait, unknown-worker grace and detection must leave takeover headroom")
	})
}
