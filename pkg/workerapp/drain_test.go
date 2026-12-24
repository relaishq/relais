package workerapp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/stretchr/testify/require"
)

func TestDrainBeforeWorkerClose(t *testing.T) {
	var count atomic.Int32
	count.Store(1)
	requested := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/workers/worker-0/drain", r.URL.Path)
		require.Equal(t, http.MethodPost, r.Method)
		close(requested)
		privateapi.Write(w, controlplane.DrainResult{})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- drainWorker(ctx, server.URL, "worker-0", server.Client(), func() {}, func() int { return int(count.Load()) })
	}()
	<-requested
	select {
	case <-done:
		t.Fatal("drain returned before the worker was empty")
	case <-time.After(40 * time.Millisecond):
	}
	count.Store(0)
	require.NoError(t, <-done)
}
func TestDrainBoundedWhenSessionsRemain(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { privateapi.Write(w, controlplane.DrainResult{}) }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, drainWorker(ctx, server.URL, "0", server.Client(), func() {}, func() int { return 1 }), context.DeadlineExceeded)
}
func TestDrainUnreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.Error(t, drainWorker(ctx, "http://127.0.0.1:1", "0", http.DefaultClient, func() {}, func() int { return 1 }))
}

func TestPartialDrainWaitsForRemainingSessions(t *testing.T) {
	var count atomic.Int32
	count.Store(1)
	requested := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requested)
		privateapi.Write(w, controlplane.DrainResult{Error: "one move is still pending"})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- drainWorker(ctx, server.URL, "0", server.Client(), func() {}, func() int { return int(count.Load()) })
	}()
	<-requested
	select {
	case <-done:
		t.Fatal("partial drain closed a still-running session before the deadline")
	case <-time.After(40 * time.Millisecond):
	}
	count.Store(0)
	require.ErrorContains(t, <-done, "one move is still pending")
}

// The signed drain differs from the unsigned one only by headers that a control
// of v0.5.0 does not read, and it fences creates even when the mark failed.
func TestDrainIsSignedAndFencesCreates(t *testing.T) {
	credential := workerauth.New()
	var requests []string
	fenced := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var verifier workerauth.Verifier
		signed := verifier.Accepts(credential, r, "0")
		for _, name := range []string{"Authorization", "X-Relais-Time", "X-Relais-Nonce", "X-Relais-Content-Sha256"} {
			require.Equal(t, signed, r.Header.Get(name) != "", name)
			r.Header.Del(name)
		}
		request, err := httputil.DumpRequest(r, true)
		require.NoError(t, err)
		requests = append(requests, fmt.Sprintf("signed=%t", signed), string(request))
		require.True(t, fenced, "control heard of the stop before the worker's status said it")
		privateapi.Write(w, controlplane.DrainResult{})
	}))
	defer server.Close()
	remaining := func() int {
		require.True(t, fenced, "the worker still admits calls while it waits")
		return 0
	}
	require.NoError(t, drainWorker(t.Context(), server.URL, "0", &http.Client{}, func() { fenced = true }, remaining))
	require.NoError(t, drainWorker(t.Context(), server.URL, "0", credential.WorkerClient(&http.Client{}, "0"), func() {}, remaining))
	require.Equal(t, []string{"signed=false", requests[1], "signed=true", requests[1]}, requests)
}
