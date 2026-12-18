package controlplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// oversizedAnswerWorker creates the session but returns an answer larger
// than the public path can publish: the public create must end the call with
// create_failed.
type oversizedAnswerWorker struct{ *droppedCreateReply }

func (w oversizedAnswerWorker) CreateKeyed(ctx context.Context, req mediaworker.CreateRequest) (mediaworker.CreateReply, error) {
	w.calls++
	reply, err := w.Worker.CreateKeyed(ctx, req)
	reply.Answer = strings.Repeat("a", sessionstore.MaxPublicAnswerBytes+1)
	return reply, err
}

// The internal create counters credit a success before the public path
// decides (characterized before the fix: this public create ended in
// create_failed but counted only as a created call). The setup counters
// count the final result once, across replays of the same key.
func TestSetupCountersCountPublicFailureOnce(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	p.workers["a"].worker = oversizedAnswerWorker{w}
	key := mediaworker.NewCreateKey()
	for range 3 { // the caller retries with the same key; each replay is the same result
		_, err := p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, mediaworker.ErrCreateFailed)
	}
	require.Equal(t, uint64(1), p.metrics.calls.Load(), "the internal counter still credits a success")
	require.Zero(t, p.metrics.callErrors.Load())
	require.Equal(t, uint64(1), p.metrics.setupFailed.Load())
	require.Zero(t, p.metrics.setupAnswered.Load())
}

func TestSetupCountersCountPublicAnswerOnce(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	key := mediaworker.NewCreateKey()
	_, err := p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending, "a pending result is not counted")
	require.Zero(t, p.metrics.setupAnswered.Load()+p.metrics.setupFailed.Load())
	for range 2 {
		_, err = p.publicCreate(t.Context(), key, in)
		require.NoError(t, err)
	}
	require.Equal(t, uint64(1), p.metrics.setupAnswered.Load())
	require.Zero(t, p.metrics.setupFailed.Load())
}

func TestSetupCountersCountRetainedWorkerRefusal(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	in.Offer = "unsupported"
	key := mediaworker.NewCreateKey()
	for range 2 {
		_, err := p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, mediaworker.ErrUnsupportedOffer)
	}
	require.Equal(t, uint64(1), p.metrics.setupFailed.Load())
}

// Retryable refusals are not setup outcomes: the API tells callers to retry
// them with the same ID, and other alarms cover the missing worker.
func TestSetupCountersSkipRetryableRefusals(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	in.Worker = "no-such-worker"
	key := mediaworker.NewCreateKey()
	for range 3 {
		_, err := p.publicCreate(t.Context(), key, in)
		require.ErrorIs(t, err, ErrNoTarget)
	}
	require.Zero(t, p.metrics.setupFailed.Load()+p.metrics.setupAnswered.Load())
}

// A carrier answer counts only once its handoff commits: not while pending,
// then once on the replay that completes it.
func TestSetupCountersWaitForCarrierHandoff(t *testing.T) {
	var refuse atomic.Bool
	refuse.Store(true)
	p, _, _ := fixedCarrierAdmission(t, time.Minute, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/carrier-answer") && refuse.Load() {
				http.Error(w, "handoff not delivered", http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	in := eligibleColdInput(t)
	key := mediaworker.NewCreateKey()
	res, err := p.store.(sessionstore.WakeStore).ReserveWake(t.Context(), in.WakeRequest(key), 10*time.Second)
	require.NoError(t, err)
	in.Wake = &res
	_, err = p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	require.Zero(t, p.metrics.setupAnswered.Load()+p.metrics.setupFailed.Load())
	refuse.Store(false)
	for range 2 {
		_, err = p.publicCreate(t.Context(), key, in)
		require.NoError(t, err)
	}
	require.Equal(t, uint64(1), p.metrics.setupAnswered.Load())
	require.Zero(t, p.metrics.setupFailed.Load())
}

// Characterized before the fix: on the warm HTTP path, a call that the worker
// created but whose requested relay capability is refused was counted as
// created. The setup counters count that ended call as failed, the answer as
// answered, and a retryable refusal not at all.
func TestSetupCountersCountWarmResults(t *testing.T) {
	p, a, _, _ := relayFailurePlane(t, sessionstore.NewMemory())
	p.workers["a"].worker = &oldRelayWorker{fakeWorker: a.fakeWorker, inner: a}
	server := httptest.NewServer(p.Handler())
	defer server.Close()
	calls, errs := p.metrics.calls.Load(), p.metrics.callErrors.Load()
	require.Equal(t, http.StatusConflict, postOffer(t, server.URL+"/calls?worker=a", true))
	require.Equal(t, calls+1, p.metrics.calls.Load(), "the internal counter still credits a success")
	require.Equal(t, errs, p.metrics.callErrors.Load())
	require.Equal(t, uint64(1), p.metrics.setupFailed.Load())
	require.Equal(t, http.StatusCreated, postOffer(t, server.URL+"/calls?worker=a", false))
	require.Equal(t, uint64(1), p.metrics.setupAnswered.Load())
	require.Equal(t, http.StatusConflict, postOffer(t, server.URL+"/calls?worker=missing", false), "an unknown worker is refused before create")
	require.Equal(t, uint64(1), p.metrics.setupFailed.Load())
}

func postOffer(t *testing.T, url string, relayChange bool) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader("offer"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/sdp")
	if relayChange {
		req.Header.Set("Relais-Relay-Change", "true")
		req.Header.Set("Relais-Media-Progress", "true")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func TestSetupCountersAndStartTimeAreScraped(t *testing.T) {
	p, _, _, _ := setup(t)
	p.countSetup("", true)
	p.countSetup("", false)
	p.countSetup("", false)
	body := planeMetricsBody(p)
	require.Contains(t, body, "relais_control_call_setups_total{outcome=\"answered\"} 1\n")
	require.Contains(t, body, "relais_control_call_setups_total{outcome=\"failed\"} 2\n")
	start := func(body string) string {
		_, rest, ok := strings.Cut(body, "\nrelais_control_start_time_seconds ")
		require.True(t, ok)
		value, _, _ := strings.Cut(rest, "\n")
		return value
	}
	require.Equal(t, start(body), start(planeMetricsBody(p)), "the start time is fixed for the process")
}
