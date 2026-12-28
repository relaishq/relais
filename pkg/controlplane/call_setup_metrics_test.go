package controlplane

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/supportbundle"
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
	p, _, _ := fixedCarrierAdmission(t, sessionstore.NewMemory(), time.Minute, func(next http.Handler) http.Handler {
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
	logged := captureLog(t)
	p, a, _, _ := relayFailurePlane(t, sessionstore.NewMemory())
	p.workers["a"].worker = &oldRelayWorker{fakeWorker: a.fakeWorker, inner: a}
	server := httptest.NewServer(p.Handler())
	defer server.Close()
	calls, errs := p.metrics.calls.Load(), p.metrics.callErrors.Load()
	require.Equal(t, http.StatusConflict, postOffer(t, server.URL+"/calls?worker=a", true))
	require.Equal(t, calls+1, p.metrics.calls.Load(), "the internal counter still credits a success")
	require.Equal(t, errs, p.metrics.callErrors.Load())
	require.Equal(t, uint64(1), p.metrics.setupFailed.Load())
	require.Equal(t, `warning: call setup failed reason=relay_unsupported worker="a"`, setupLines(logged))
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

// lostReplyWorker is a worker whose create replies never arrive. Its receipts
// still tell control the result later. A command for which unsent returns an
// error does not even reach it.
type lostReplyWorker struct {
	*droppedCreateReply
	unsent func() error
}

func (w lostReplyWorker) CreateKeyed(ctx context.Context, req mediaworker.CreateRequest) (mediaworker.CreateReply, error) {
	if w.unsent != nil {
		return mediaworker.CreateReply{}, w.unsent()
	}
	_, _ = w.Worker.CreateKeyed(ctx, req)
	return mediaworker.CreateReply{}, context.DeadlineExceeded
}

// A caller that gives up on a pending answer never comes back. Control learns
// the worker's result by itself and counts the failure, once: also when the
// caller does retry, and when a restarted control answers that retry.
func TestSetupCountersCountFailureWithoutRetry(t *testing.T) {
	forBudgetRetryStores(t, func(t *testing.T, store sessionstore.Store) {
		w, in := newWakeCreateWorker(t, store)
		in.Offer = "unsupported"
		start := func() *Plane {
			p := controlForWakeTest(t, store, w)
			p.workers["a"].worker = lostReplyWorker{droppedCreateReply: w}
			return p
		}
		first := start()
		settled, pending := mediaworker.NewCreateKey(), mediaworker.NewCreateKey()
		_, err := first.publicCreate(t.Context(), settled, in)
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)
		require.Zero(t, first.metrics.setupFailed.Load(), "the result is not known yet")
		for range 2 {
			require.NoError(t, first.reconcileCreates(t.Context()))
			require.Equal(t, uint64(1), first.metrics.setupFailed.Load())
		}
		_, err = first.publicCreate(t.Context(), settled, in)
		require.ErrorIs(t, err, mediaworker.ErrUnsupportedOffer)
		require.Equal(t, uint64(1), first.metrics.setupFailed.Load(), "a late retry is the same setup")
		_, err = first.publicCreate(t.Context(), pending, in)
		require.ErrorIs(t, err, mediaworker.ErrCreatePending)

		first.BeginShutdown()
		require.NoError(t, first.restart.store.ReleaseControl(t.Context(), first.restart.guard.Load().lease))
		second := start()
		_, err = second.publicCreate(t.Context(), settled, in)
		require.ErrorIs(t, err, mediaworker.ErrUnsupportedOffer)
		require.Zero(t, second.metrics.setupFailed.Load(), "the first control counted this setup")
		require.NoError(t, second.reconcileCreates(t.Context()))
		require.Equal(t, uint64(1), second.metrics.setupFailed.Load(), "the first control never knew this result")
	})
}

// An answer that control finds by itself reached no caller, so it is neither
// answered nor failed until the caller comes back for it.
func TestSetupCountersSkipUndeliveredAnswer(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, store)
	p := controlForWakeTest(t, store, w)
	key := mediaworker.NewCreateKey()
	_, err := p.publicCreate(t.Context(), key, in)
	require.ErrorIs(t, err, mediaworker.ErrCreatePending)
	require.NoError(t, p.reconcileCreates(t.Context()))
	intent, err := p.loadCreateIntent(t.Context(), p.restart.guard.Load().lease, key)
	require.NoError(t, err)
	require.Equal(t, "answered", intent.Disposition)
	require.Zero(t, p.metrics.setupAnswered.Load()+p.metrics.setupFailed.Load())
	_, err = p.publicCreate(t.Context(), key, in)
	require.NoError(t, err)
	require.Equal(t, uint64(1), p.metrics.setupAnswered.Load())
	require.Zero(t, p.metrics.setupFailed.Load())
}

// A create that no worker ever got settles long after its key expired. It is a
// failed setup, unless the caller itself hung up before the worker got it.
func TestSetupCountersCountCreateThatReachedNoWorker(t *testing.T) {
	for _, hungUp := range []bool{false, true} {
		t.Run(map[bool]string{false: "caller waited", true: "caller hung up"}[hungUp], func(t *testing.T) {
			store := sessionstore.NewMemory()
			w, in := newWakeCreateWorker(t, store)
			p := controlForWakeTest(t, store, w)
			ctx, hangUp := context.WithCancel(t.Context())
			defer hangUp()
			p.workers["a"].worker = lostReplyWorker{w, func() error {
				if hungUp {
					hangUp()
					return privateapi.Uncertain(ctx.Err())
				}
				return privateapi.Uncertain(context.DeadlineExceeded)
			}}
			key := mediaworker.NewCreateKey()
			_, err := p.publicCreate(ctx, key, in)
			require.ErrorIs(t, err, mediaworker.ErrCreatePending)
			intent := p.restart.creates[key].intent
			// The key's real expiry plus the grace is minutes away.
			longAgo := time.Now().Add(-time.Hour)
			require.NoError(t, p.settleUnmatchedCreate(t.Context(), key, intent, p.workers["a"], longAgo, true, false, make(createAbsenceScan)))
			require.NotContains(t, p.restart.creates, key)
			require.Equal(t, map[bool]uint64{false: 1, true: 0}[hungUp], p.metrics.setupFailed.Load())
		})
	}
}

// The worker client reports a create that it did not send. That is a failed
// setup, unless it did not send it because the caller had just hung up.
func TestSetupCountersSkipHangupBeforeTheSend(t *testing.T) {
	for _, hungUp := range []bool{false, true} {
		t.Run(map[bool]string{false: "caller waited", true: "caller hung up"}[hungUp], func(t *testing.T) {
			store := sessionstore.NewMemory()
			w, in := newWakeCreateWorker(t, store)
			p := controlForWakeTest(t, store, w)
			ctx, hangUp := context.WithCancel(t.Context())
			defer hangUp()
			p.workers["a"].worker = lostReplyWorker{w, func() error {
				if hungUp {
					hangUp()
				}
				return errors.Join(ErrCreateNotSent, ctx.Err())
			}}
			key := mediaworker.NewCreateKey()
			_, err := p.publicCreate(ctx, key, in)
			require.Error(t, err)
			require.NoError(t, p.reconcileCreates(t.Context()))
			intent, err := p.loadCreateIntent(t.Context(), p.restart.guard.Load().lease, key)
			require.NoError(t, err)
			require.Equal(t, "not_sent", intent.Disposition)
			require.Equal(t, map[bool]uint64{false: 1, true: 0}[hungUp], p.metrics.setupFailed.Load())
		})
	}
}

func captureLog(t *testing.T) *syncBuffer {
	out, saved, flags := &syncBuffer{}, log.Writer(), log.Flags()
	log.SetOutput(out)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(saved); log.SetFlags(flags) })
	return out
}

// setupLines returns the logged lines about failed setups and session creates.
func setupLines(out *syncBuffer) string {
	var lines []string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, "call setup failed") || strings.Contains(line, "session create failed") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// claimRefusedStore is a worker's view of a store that refuses its writes.
type claimRefusedStore struct{ sessionstore.Store }

func (claimRefusedStore) Claim(_ context.Context, id string, _ sessionstore.OwnerID, _ time.Duration) (sessionstore.Lease, error) {
	return sessionstore.Lease{}, errors.New("store at 10.0.0.9 refused session " + id)
}

// Each counted failure leaves one line with a fixed reason and the worker's
// name. A replay leaves none, also at a control that starts later.
func TestCountedSetupFailureNamesItsCause(t *testing.T) {
	for name, tc := range map[string]struct {
		offer       string
		workerStore func(sessionstore.Store) sessionstore.Store
		oversized   bool
		first       string
	}{
		"refused offer": {offer: "unsupported",
			first: `warning: call setup failed reason=unsupported worker="a"`},
		"worker cannot use the store": {workerStore: func(s sessionstore.Store) sessionstore.Store { return claimRefusedStore{s} },
			first: "warning: session create failed reason=store\n" + `warning: call setup failed reason=create_failed worker="a"`},
		"answer cannot be published": {oversized: true,
			first: `warning: call setup failed reason=answer_size worker="a"`},
	} {
		t.Run(name, func(t *testing.T) {
			store := sessionstore.NewMemory()
			var workerStore sessionstore.Store = store
			if tc.workerStore != nil {
				workerStore = tc.workerStore(store)
			}
			w, in := newWakeCreateWorker(t, workerStore)
			p := controlForWakeTest(t, store, w)
			if tc.oversized {
				p.workers["a"].worker = oversizedAnswerWorker{w}
			}
			if tc.offer != "" {
				in.Offer = tc.offer
			}
			key := mediaworker.NewCreateKey()
			logged := captureLog(t)
			for range 3 {
				_, err := p.publicCreate(t.Context(), key, in)
				require.Error(t, err)
			}
			require.Equal(t, uint64(1), p.metrics.setupFailed.Load())
			require.Equal(t, tc.first, setupLines(logged))
			require.NoError(t, store.ReleaseControl(t.Context(), p.restart.guard.Load().lease))
			successor := controlForWakeTest(t, store, w)
			logged = captureLog(t)
			_, err := successor.publicCreate(t.Context(), key, in)
			require.Error(t, err)
			require.Empty(t, setupLines(logged))
			require.Zero(t, successor.metrics.setupFailed.Load())
		})
	}
}

// The reader of a support bundle finds why calls do not start.
func TestSupportBundleNamesTheSetupFailure(t *testing.T) {
	store := sessionstore.NewMemory()
	w, in := newWakeCreateWorker(t, claimRefusedStore{store})
	p := controlForWakeTest(t, store, w)
	logged := captureLog(t)
	_, err := p.publicCreate(t.Context(), mediaworker.NewCreateKey(), in)
	require.ErrorIs(t, err, mediaworker.ErrCreateFailed)

	state := t.TempDir()
	for path, content := range map[string]string{
		"config": "bin=" + state + "\n", "logs/control.log": logged.String(),
		"secrets/sessionstore.key": "key-value", "secrets/worker.credential": "credential-value", "secrets/signal.token": "token-value",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(state, path)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(state, path), []byte(content), 0o600))
	}
	out := filepath.Join(state, "bundle.txt")
	_, err = supportbundle.Write(t.Context(), supportbundle.Config{Role: "control", State: state, Control: "http://127.0.0.1:1", Since: time.Hour, Output: out})
	require.NoError(t, err)
	bundle, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Contains(t, string(bundle), "\nwarning: session create failed reason=store\n")
	require.Contains(t, string(bundle), "\n"+`warning: call setup failed reason=create_failed worker="a"`+"\n")
	require.NotContains(t, string(bundle), "10.0.0.9", "the line holds a fixed word, not the error text")
	require.NotContains(t, string(bundle), "v=0", "no offer")
}

func TestCreateEndReason(t *testing.T) {
	require.Equal(t, "call_ended", createEndReason(mediaworker.ErrCreateFailed))
	require.Equal(t, "relay_confirmation", createEndReason(errors.New("store write refused")))
	require.Equal(t, "relay_unsupported", storedEndReason(createIntent{Public: &publicCreateState{Failure: "relay_unsupported"}}))
}
