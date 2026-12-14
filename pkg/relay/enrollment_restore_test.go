package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type timedRestoreStore struct {
	*sessionstore.Memory
	scans   atomic.Int64
	started chan struct{}
}

func (s *timedRestoreStore) LoadRoutes(ctx context.Context, limit int) ([]sessionstore.Route, error) {
	if s.scans.Add(1) == 2 {
		close(s.started)
	}
	return s.Memory.LoadRoutes(ctx, limit)
}

func (s *timedRestoreStore) Get(ctx context.Context, id string) (sessionstore.Lease, error) {
	if s.scans.Load() > 1 {
		time.Sleep(time.Millisecond) // one store round trip per pending session
	}
	return s.Memory.Get(ctx, id)
}

func TestWorkerEnrollmentDoesNotWaitForRouteReads(t *testing.T) {
	const calls = 1024
	store := &timedRestoreStore{Memory: sessionstore.NewMemory(), started: make(chan struct{})}
	addr := netip.MustParseAddrPort("127.0.0.1:6300")
	owner := relayFixtureOwner(addr)
	now := time.Now()
	for i := range calls {
		lease, err := store.Claim(t.Context(), fmt.Sprintf("call-%d", i), owner, time.Minute)
		require.NoError(t, err)
		route := sessionstore.Route{Caller: netip.AddrPortFrom(addr.Addr(), uint16(8000+i)), SessionID: lease.SessionID, Generation: lease.Epoch, ConfirmedAt: now, LastAuthenticated: now, ExpiresAt: now.Add(time.Minute)}
		require.NoError(t, store.PutRoute(t.Context(), route, false))
	}
	r := startTestRelay(t, Config{Owners: store, Routes: store}).relay
	handler := r.PrivateHandler()
	body, err := json.Marshal(WorkerRequest{Owner: owner, Address: addr})
	require.NoError(t, err)
	var elapsed time.Duration
	for i := range 4 {
		start := time.Now()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/workers", bytes.NewReader(body)))
		elapsed += time.Since(start)
		require.Equal(t, http.StatusNoContent, response.Code)
		if i == 0 {
			select {
			case <-store.started:
			case <-time.After(time.Second):
				t.Fatal("enrollment did not schedule restoration")
			}
		}
	}
	t.Logf("%d live sessions, four enrollment acknowledgements in %s", calls, elapsed)
	require.Less(t, elapsed, time.Second)
	require.Eventually(t, func() bool { return r.Stats().RoutesRestored == calls }, 6*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 2, store.scans.Load(), "startup and one background scan")
}

type failingRestoreStore struct {
	*sessionstore.Memory
	scans    atomic.Int64
	failures int64
}

func (s *failingRestoreStore) LoadRoutes(ctx context.Context, limit int) ([]sessionstore.Route, error) {
	scan := s.scans.Add(1)
	if scan > 1 && scan <= 1+s.failures {
		return nil, fmt.Errorf("restore scan %d unavailable", scan)
	}
	return s.Memory.LoadRoutes(ctx, limit)
}

func TestEnrolledRouteRetriesAndPendingConsentExpires(t *testing.T) {
	for _, failures := range []int64{1, 3} {
		t.Run(fmt.Sprint(failures), func(t *testing.T) {
			store := &failingRestoreStore{Memory: sessionstore.NewMemory(), failures: failures}
			addr := netip.MustParseAddrPort("127.0.0.1:6300")
			owner := relayFixtureOwner(addr)
			absent := relayFixtureOwner(netip.MustParseAddrPort("127.0.0.1:6301"))
			now := time.Now()
			for i, id := range []sessionstore.OwnerID{owner, absent} {
				lease, err := store.Claim(t.Context(), fmt.Sprint(i), id, time.Minute)
				require.NoError(t, err)
				deadline := now.Add(time.Minute)
				if id == absent {
					deadline = now.Add(200 * time.Millisecond)
				}
				record := sessionstore.Route{SessionID: lease.SessionID, Caller: netip.AddrPortFrom(addr.Addr(), uint16(6310+i)), Generation: lease.Epoch, ConfirmedAt: now, LastAuthenticated: now, ExpiresAt: deadline}
				require.NoError(t, store.PutRoute(t.Context(), record, false))
			}
			r := startTestRelay(t, Config{Owners: store, Routes: store, PendingFlowTimeout: 20 * time.Millisecond}).relay
			// The never-enrolled tenure must expire even with no registration
			// notifications or further store reads.
			require.Eventually(t, func() bool {
				r.routeMu.Lock()
				defer r.routeMu.Unlock()
				return r.restoreTenures["1"] == nil && r.restoreTenures["0"] != nil
			}, 2*time.Second, time.Millisecond)
			require.EqualValues(t, 1, store.scans.Load())
			require.NoError(t, r.RegisterOwner(owner, addr))
			require.Eventually(t, func() bool {
				r.routeMu.Lock()
				defer r.routeMu.Unlock()
				return len(r.restoreTenures) == 0
			}, 3*time.Second, time.Millisecond)
			require.EqualValues(t, failures, r.Stats().RoutesRestoreFailed)
			if failures == 1 {
				require.EqualValues(t, 1, r.Stats().RoutesRestored)
			} else {
				require.Zero(t, r.Stats().RoutesRestored)
			}
		})
	}
}
