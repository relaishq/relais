package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

func blockedUsageSink(t *testing.T, addr, prefix string, admin *redis.Client, workerURL string) (string, string, func(time.Time)) {
	t.Helper()
	journal := seedIdleUsage(t, addr, prefix, admin)
	blocked, timedOut := make(chan struct{}), make(chan time.Time, 1)
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch sessionstore.UsageBatch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error(err)
			return
		}
		// This test finishes before the one-minute interval for the next pass.
		if sends.Add(1) != 1 {
			t.Error("unexpected reporting retry")
			return
		}
		if batch.After != 0 || len(batch.Events) != 64 || batch.Durability != "operator_asserted" {
			t.Errorf("unexpected first usage batch after=%d events=%d durability=%s", batch.After, len(batch.Events), batch.Durability)
		}
		close(blocked)
		<-r.Context().Done()
		timedOut <- time.Now()
	}))
	t.Cleanup(sink.Close)

	// Release the worker create once the sink is blocked. This orders the
	// two requests without extending the authenticated call's deadline.
	upstream, err := url.Parse(workerURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/sessions" {
			select {
			case <-blocked:
			case <-r.Context().Done():
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(gate.Close)
	return gate.URL, sink.URL, func(dialComplete time.Time) {
		report, err := journal.UsagePeak(t.Context(), true)
		require.NoError(t, err)
		require.True(t, report.Current.Complete)
		require.Equal(t, 1, *report.Current.Peak)
		require.Zero(t, report.Delivery.Acknowledged)
		select {
		case end := <-timedOut:
			require.True(t, dialComplete.Before(end), "first dial waited for usage timeout")
		case <-time.After(7 * time.Second):
			t.Fatal("usage request exceeded its timeout")
		}
		require.EqualValues(t, 1, sends.Load())
	}
}

// A full previous-day ring, with no remaining live membership. Use synthetic
// store times to cross an idle window without changing the Redis clock.
func seedIdleUsage(t *testing.T, addr, prefix string, admin *redis.Client) *sessionstore.Redis {
	t.Helper()
	ctx := t.Context()
	store, err := sessionstore.NewRedis(ctx, storage.RedisConfig{Addr: addr, Prefix: prefix}, make([]byte, 32))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.ConfigureUsage(sessionstore.DefaultUsageWindow))
	g, err := store.ClaimControl(ctx, "prior", 10*time.Second)
	require.NoError(t, err)
	require.NoError(t, store.ReleaseControl(ctx, g))
	at := time.Now().Add(-24 * time.Hour).UnixMilli()
	window := at - at%sessionstore.DefaultUsageWindow.Milliseconds()
	fields := map[string]any{"origin": at, "last": at, "seq": 4096}
	for i := int64(1); i <= 4096; i++ {
		inc := fmt.Sprint((i + 1) / 2)
		kind := "admit/"
		if i%2 == 0 {
			kind = "terminal/"
		}
		raw, err := json.Marshal(sessionstore.UsageFact{Sequence: i, Time: at, Previous: at, Window: window, Event: kind + inc, Incarnation: inc})
		require.NoError(t, err)
		fields[fmt.Sprintf("f:%d", i%4096)] = string(raw)
	}
	require.NoError(t, admin.HSet(ctx, prefix+"control:{control}:usage", fields).Err())
	return store
}

// unansweredSink accepts usage deliveries for a full queue and never answers.
type unansweredSink struct {
	url        string
	journal    *sessionstore.Redis
	deliveries chan chan struct{}
}

func newUnansweredSink(t *testing.T, addr, prefix string, admin *redis.Client) *unansweredSink {
	t.Helper()
	s := &unansweredSink{journal: seedIdleUsage(t, addr, prefix, admin), deliveries: make(chan chan struct{}, 4)}
	sink := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var batch sessionstore.UsageBatch
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			t.Error(err)
			return
		}
		if batch.After != 0 || len(batch.Events) != 64 {
			t.Errorf("usage batch after=%d events=%d", batch.After, len(batch.Events))
		}
		ended := make(chan struct{})
		defer close(ended)
		select {
		case s.deliveries <- ended:
		default:
			t.Error("unexpected usage delivery")
			return
		}
		<-r.Context().Done()
	}))
	t.Cleanup(sink.Close)
	s.url = sink.URL
	return s
}

// delivery waits for the next delivery and returns a channel that closes when
// the sender gives up.
func (s *unansweredSink) delivery(t *testing.T) <-chan struct{} {
	t.Helper()
	select {
	case ended := <-s.deliveries:
		return ended
	case <-time.After(10 * time.Second):
		t.Fatal("control did not try to deliver usage")
		panic("unreachable")
	}
}

// requireRetained checks the full queue after two calls. Each call added an
// admission and an end, so the four oldest facts gave way and show as a gap.
func (s *unansweredSink) requireRetained(t *testing.T) {
	t.Helper()
	report, err := s.journal.UsagePeak(t.Context(), true)
	require.NoError(t, err)
	require.True(t, report.Current.Complete)
	require.Equal(t, 1, *report.Current.Peak)
	require.Zero(t, report.Delivery.Acknowledged)
	require.EqualValues(t, 5, report.Delivery.OldestRetained)
	require.Equal(t, &sessionstore.UsageRange{First: 1, Last: 4}, report.Delivery.PendingGap)
	require.Empty(t, s.deliveries, "one delivery per control process")
}
