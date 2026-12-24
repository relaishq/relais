//go:build modellive

package callharness

// The realtime model bridge's live check (ADR 0021, #798): one small paid
// run against the OpenAI GPT-Live API, and its rehearsal on the loopback
// fake. Built only with the modellive tag, so CI never builds it; run it
// with scripts/dev/model-live-check.sh. Five scenarios: the create contract,
// one tenure through Relais, a planned move, a crash takeover and the
// adapter opened directly. Spend guards live here, in code: a create cap, a
// per-session cap and a whole-run cap, teardown included; any hit, SIGINT or
// SIGTERM closes every model session and fails the run, and so does a session
// that may still be open at the vendor. The run also fails for a model that
// never answers or does not recall the fact, once everything is measured.
// The --video mode has its own scenarios, in model_live_video_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/workerprobe"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/agent/opusio"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

const (
	liveModeEnv   = "RELAIS_LIVE_CHECK_MODE"   // fake or live
	liveReportEnv = "RELAIS_LIVE_CHECK_REPORT" // the report directory
	liveKeyEnv    = "RELAIS_MODEL_API_KEY"     // live mode only; unset once read
	liveFaultEnv  = "RELAIS_LIVE_CHECK_FAULT"  // fake mode only: a negative control, see liveFaults
	liveVideoEnv  = "RELAIS_LIVE_CHECK_VIDEO"  // set: the video scenarios instead of the audio ones
	liveOrigin    = "https://api.openai.com"
	// liveSecretsFD, when liveSecretsEnv is set, is a pipe to the script. It
	// gets every secret the run saw, one per line, for the leak scan.
	liveSecretsEnv = "RELAIS_LIVE_CHECK_SECRETS"
	liveSecretsFD  = 3

	liveFact = "My favorite color is teal. Please remember it."
	liveAsk  = "What is my favorite color?"
	liveWord = "teal"
	// liveInstructions makes the model repeat the fact, so the assistant
	// transcript carries it into history even without input transcripts.
	liveInstructions = "You are a voice assistant in an automated test call. Answer in one short sentence. " +
		"When the caller tells you a fact, confirm it by repeating it. When the caller asks about an earlier fact, answer with it."

	liveFrame = 20 * time.Millisecond
	// liveSilentBytes: an Opus packet this small carries silence or comfort
	// noise, not speech (an assumption about the vendor's encoder).
	liveSilentBytes = 12
	// liveQuiet ends a model turn: no speech packet for this long.
	liveQuiet = 1500 * time.Millisecond

	liveOpenTimeout  = 10 * time.Second
	liveCloseTimeout = 15 * time.Second
	// liveAdmitWait is the most an open may wait for the previous session's
	// close. The bridge's open deadline, liveOpenTimeout, runs meanwhile: a
	// create sent near its end would be canceled in flight.
	liveAdmitWait = liveOpenTimeout / 2
	// Teardown starts this long before a cap, so the cap holds with it: a
	// session needs its close timeout, and the run may first have to wait
	// for an open in flight. Each has 5 s to spare.
	liveSessionTeardown = liveCloseTimeout + 5*time.Second
	liveRunTeardown     = liveOpenTimeout + liveCloseTimeout + 5*time.Second
)

// liveLimits are the spend guards. Both durations include teardown.
type liveLimits struct {
	creates      int
	session, run time.Duration
}

var paidLimits = liveLimits{creates: 8, session: 90 * time.Second, run: 10 * time.Minute}

// liveBudget is the bridge's own spend budget per call: two generations and
// one retry.
var liveBudget = mediaworker.ModelBridgeConfig{CreatesPerCall: 3, CreatesPerWindow: 3, Window: time.Minute, Backoff: []time.Duration{2 * time.Second}}

var (
	errCreateCap  = errors.New("live check guard: create cap reached")
	errSessionCap = errors.New("live check guard: model session cap reached")
	errRunCap     = errors.New("live check guard: run wall-time cap reached")
	errMaybeOpen  = errors.New("live check guard: a model session may still be open and billed at the vendor")
	errStopped    = errors.New("live check guard: stopped by a signal")
	errSecrets    = errors.New("live check guard: more secrets seen than the leak scan can take")
	errGuardOpen  = realtime.NewFailure(realtime.ReasonRejected, "live_check_guard")
	errGuardWait  = realtime.NewFailure(realtime.ReasonNetwork, "live_check_previous_session_open")
)

// TestModelLiveCheck runs the audio or the video scenarios in the mode the
// wrapper script chose and writes the report. It skips unless the script set
// the mode.
func TestModelLiveCheck(t *testing.T) {
	mode := os.Getenv(liveModeEnv)
	if mode == "" {
		t.Skip("run with scripts/dev/model-live-check.sh")
	}
	dir := os.Getenv(liveReportEnv)
	require.NotEmpty(t, dir, liveReportEnv)
	video, limits := os.Getenv(liveVideoEnv) != "", paidLimits
	if video {
		limits = paidVideoLimits
	}
	var r *liveRun
	switch mode {
	case "live":
		key := os.Getenv(liveKeyEnv)
		require.NoError(t, os.Unsetenv(liveKeyEnv))
		require.NotZero(t, len(key), liveKeyEnv+" is required in live mode") // the length: a failure must not print the key
		endpoint, err := realtime.ParseEndpoint(liveOrigin)
		require.NoError(t, err)
		r = newLiveRun(t, video, endpoint, key, limits, nil)
	case "fake":
		require.Zero(t, len(os.Getenv(liveKeyEnv)), "fake mode never holds a vendor key")
		r = newFakeLiveRun(t, video, limits, os.Getenv(liveFaultEnv))
	default:
		t.Fatalf("%s=%q: want fake or live", liveModeEnv, mode)
	}
	err := r.run()
	require.NoError(t, r.write(dir, err))
	if r.fake != nil {
		r.checkClosed(t)
	}
	for _, s := range r.rep.Steps {
		if s.Result != stepOK {
			t.Errorf("LIVE_STEP %s: %s: %s", s.Name, s.Result, s.Detail)
		}
	}
	require.NoError(t, err)
	if r.fake != nil && !t.Failed() {
		if video {
			r.checkFakeVideo(t)
		} else {
			r.checkFake(t)
		}
	}
}

// TestModelLiveGuards shows each spend guard failing a fake-mode run with
// every model session closed inside its cap. It never uses a vendor key.
func TestModelLiveGuards(t *testing.T) {
	t.Run("recall verdicts", func(t *testing.T) {
		ms := int64(1)
		for _, tc := range []struct {
			before, answer string // before was said while the caller still spoke
			overlaps, sent bool
			want           string
		}{
			{"", "Your favorite color is teal.", false, true, stepOK},
			{"Got it, teal.", "", false, true, stepUnconfirmed},
			{"Got it.", "I am unsure.", false, true, stepNoRecall},
			{"It isn't ", "teal.", true, true, stepUnconfirmed},
			{"", "It is red, not teal.", false, true, stepNoRecall},
			{"", "It isn't really teal.", false, true, stepNoRecall},
			{"", "It is teal, not red.", false, true, stepUnconfirmed},
			{"", "Your favorite color is teal.", false, false, stepUnconfirmed},
		} {
			ask := &liveTurn{ToFirstModelAudioMS: &ms, ToFirstModelSpeechMS: &ms, ToFirstAudioAtCallerMS: &ms,
				AssistantTranscript: tc.before + tc.answer, AnswerTranscript: tc.answer, AnswerOverlaps: tc.overlaps}
			got, detail := judgeRecall(&liveTurn{}, true, tc.sent, ask)
			require.Equal(t, tc.want, got, "%+v: %s", tc, detail)
		}
	})
	t.Run("answer after the caller", answerSplits)
	t.Run("card verdicts", cardVerdicts)
	// The session and run caps trip 3 s and 5 s after their start.
	shortSession, shortRun := liveSessionTeardown+3*time.Second, liveRunTeardown+5*time.Second
	// The cap allows 8 creates; the assertion below holds these runs to one.
	oneCreate := paidLimits
	for _, tc := range []struct {
		name   string
		limits liveLimits
		fault  string
		want   error
		video  bool
	}{
		{"session cap", liveLimits{creates: 8, session: shortSession, run: 2 * time.Minute}, "silent", errSessionCap, false},
		{"session cap, video", liveLimits{creates: 6, session: shortSession, run: 2 * time.Minute}, "silent", errSessionCap, true},
		{"session cap, close unanswered", liveLimits{creates: 8, session: shortSession, run: 2 * time.Minute}, "no-closed", errSessionCap, false},
		{"create cap", liveLimits{creates: 1, session: 90 * time.Second, run: 2 * time.Minute}, "", errCreateCap, false},
		{"run cap", liveLimits{creates: 8, session: 90 * time.Second, run: shortRun}, "silent", errRunCap, false},
		{"close never confirmed", oneCreate, "no-closed", errMaybeOpen, false},
		{"create reply lost", oneCreate, "reply-lost", errMaybeOpen, false},
		{"session never starts", oneCreate, "no-start", errMaybeOpen, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFakeLiveRun(t, tc.video, tc.limits, tc.fault)
			runErr := r.run()
			require.ErrorIs(t, runErr, tc.want)
			dir := t.TempDir()
			require.NoError(t, r.write(dir, runErr))
			raw, err := os.ReadFile(filepath.Join(dir, "report.json"))
			require.NoError(t, err)
			var rep liveReport
			require.NoError(t, json.Unmarshal(raw, &rep))
			require.Contains(t, rep.GuardTripped, tc.want.Error())
			require.LessOrEqual(t, rep.WallSeconds, tc.limits.run.Seconds())
			creates := r.guard.snapshot()
			require.NotEmpty(t, creates)
			require.LessOrEqual(t, len(creates), tc.limits.creates)
			require.Equal(t, len(creates), r.fake.Requests(), "the guard counts every create it let through")
			if tc.want == errMaybeOpen {
				require.Len(t, creates, 1, "no create after a session that may still be open")
				require.Equal(t, 1, rep.Cost.MaybeOpenAtVendor)
			}
			longest := r.checkClosed(t)
			t.Logf("LIVE_GUARD %s: run failed with %q; report guard_tripped=%q; creates=%d longest session %.1f s of %.0f s; maybe open at vendor=%d",
				tc.name, runErr, rep.GuardTripped, len(creates), longest.Seconds(), tc.limits.session.Seconds(), rep.Cost.MaybeOpenAtVendor)
		})
	}
	t.Run("signal with several sessions open", func(t *testing.T) {
		r := newFakeLiveRun(t, false, paidLimits, "silent")
		ctx := r.guard.start()
		defer r.guard.stop()
		for i := range uint64(3) {
			_, err := r.adapter.Open(ctx, realtime.OpenRequest{Scope: realtime.Scope{Call: fmt.Sprint("live-check-signal-", i), Epoch: 1, Generation: 1}}, nopSink{})
			require.NoError(t, err)
		}
		require.Zero(t, r.fake.CloseRequests())
		r.guard.trip(errStopped)
		require.ErrorIs(t, context.Cause(ctx), errStopped)
		require.Equal(t, 3, r.fake.CloseRequests())
		r.checkClosed(t)
	})
	// The model session drops, and the bridge's retry is in flight, its
	// session already started at the vendor, when the scenario ends.
	for _, kill := range []bool{false, true} {
		t.Run(fmt.Sprintf("teardown with a retry in flight, kill=%v", kill), func(t *testing.T) {
			r := newFakeLiveRun(t, false, paidLimits, "slow-retry")
			ctx := r.guard.start()
			defer r.guard.stop()
			r.guard.setScenario("tenure")
			h, _, err := r.harness(nil, nil)
			require.NoError(t, err)
			_, _, mic, err := r.dial(ctx, h)
			require.NoError(t, err)
			first, err := r.guard.waitReady(ctx, "tenure")
			require.NoError(t, err)
			r.guard.get(first).session.(*liveSession).Session.Close() // under the bridge: it sees a drop
			require.NoError(t, liveWait(ctx, 10*time.Second, func() bool { return len(r.fake.Creates()) == 2 }))
			require.True(t, r.guard.snapshot()[1].readyAt.IsZero(), "the retry is in flight")
			mic.stop()
			if kill {
				r.guard.hold(false)
				require.Equal(t, 2, r.fake.CloseRequests(), "the retry's session is closed before the kill")
				require.Nil(t, r.guard.current("tenure"), "so the scenario does not kill")
			}
			r.closeHarness(h)
			require.NoError(t, r.guard.err())
			require.Len(t, r.guard.snapshot(), 2)
			require.False(t, r.guard.snapshot()[1].maybeOpenAtVendor())
			r.checkClosed(t)
		})
	}
}

// checkClosed holds a fake-mode run, however it ended, to the spend
// contract: every session that started got session.close and ended inside
// the session cap. It returns the longest session.
func (r *liveRun) checkClosed(t *testing.T) time.Duration {
	t.Helper()
	started, longest := 0, time.Duration(0)
	for _, c := range r.guard.snapshot() {
		require.False(t, c.doneAt.IsZero(), "every model session ended")
		longest = max(longest, c.doneAt.Sub(c.openAt))
		if !c.readyAt.IsZero() {
			started++
		}
	}
	require.LessOrEqual(t, longest, r.guard.limits.session, "teardown is inside the session cap")
	require.Equal(t, started, r.fake.CloseRequests(), "every started model session got session.close")
	t.Logf("LIVE_CLOSED sessions started=%d, open when a guard tripped=%d, session.close seen by the fake=%d", started, r.guard.openAtTrip(), r.fake.CloseRequests())
	return longest
}

// liveRun is one run of the check.
type liveRun struct {
	t       *testing.T
	guard   *liveGuard
	adapter liveAdapter
	fact    [][]byte
	ask     [][]byte
	silence [][]byte
	// fake mode: the fake, and the turns it speaks, one per caller turn.
	fake  *gptlivefake.Server
	turns chan fakeTurn
	early chan []gptlivefake.Transcript // what a fault's session says before its turn
	fault string
	rep   liveReport
	heard []*liveTurn // every measured turn
	// video mode: the cards, and the one in front of the caller's camera.
	video bool
	cards []liveCard
	shown atomic.Pointer[liveCard]
	// callerRequests is the keyframe requests the call's caller had after
	// the last step.
	callerRequests int
}

type fakeTurn struct {
	// early goes out earlyAt after the caller starts to speak.
	early       []gptlivefake.Transcript
	earlyAt     time.Duration
	speech      [][]byte
	transcripts []gptlivefake.Transcript
}

func newLiveRun(t *testing.T, video bool, endpoint realtime.Endpoint, key string, limits liveLimits, fake *gptlivefake.Server) *liveRun {
	t.Helper()
	a, err := gptlive.New(gptlive.Config{Endpoint: endpoint, Key: realtime.NewKey(key), OpenTimeout: liveOpenTimeout, CloseTimeout: liveCloseTimeout})
	require.NoError(t, err)
	r := &liveRun{t: t, fake: fake, video: video}
	r.guard = newLiveGuard(limits)
	r.guard.secrets.Add(key)
	a.CaptureCreateReplies(r.guard.secrets, r.guard.reply)
	r.adapter = liveAdapter{Adapter: a, guard: r.guard}
	ask := liveAsk
	if video {
		ask = liveCardAsk
		r.setCards(t)
	}
	r.fact, r.ask, r.silence = liveClips(t, ask)
	mode := "live"
	if fake != nil {
		mode = "fake"
	}
	r.rep = liveReport{Mode: mode, Model: gptlive.DefaultModel, Adapter: gptlive.Name, Endpoint: endpoint.URL(""),
		Limits: liveLimitsReport{MaxCreates: limits.creates, SessionCapS: limits.session.Seconds(), RunCapS: limits.run.Seconds()}}
	return r
}

// Fake-mode faults, the negative controls:
//
//	silent      the model never speaks
//	forget      the model answers, but never recalls the fact
//	wrong       the model answers "red, not teal"
//	guess       the model names the color, but was never told it
//	reject      the second create gets a 400 with a canary in every field
//	no-closed   the model never confirms session.close
//	reply-lost  the create starts a session, but its 201 is cut short
//	no-start    the create succeeds, but the session never starts
//	slow-retry  the second create's reply takes 3 s (guards test only)
//	secret      the model speaks secrets; the run passes with them masked
//	leak-key    the run writes its key to the log
//	leak-token  the run writes an ephemeral token of a create reply to the log
//	slow-close  each session.closed comes 10 s after session.close; the run passes
//
// The video scenarios have their own list, liveVideoFaults.
var liveFaults = []string{"", "silent", "forget", "wrong", "guess", "reject", "no-closed", "reply-lost", "no-start", "slow-retry", "secret", "leak-key", "leak-token", "slow-close"}

const (
	liveTokenCanary  = "ephemeral-canary-0123456789"
	liveRejectCanary = "sk-canary_reflected_0123456789"
)

// newFakeLiveRun starts the loopback fake. A speaking fake answers each
// caller turn with voiced Opus and transcripts; the recall answer names the
// fact, so the check's recall path runs.
func newFakeLiveRun(t *testing.T, video bool, limits liveLimits, fault string) *liveRun {
	t.Helper()
	faults := liveFaults
	if video {
		faults = liveVideoFaults
	}
	require.Contains(t, faults, fault, liveFaultEnv)
	speaks := fault != "silent"
	turns := make(chan fakeTurn, 1)
	stop := make(chan struct{})
	var mu sync.Mutex
	pending := map[int][]gptlivefake.Transcript{}
	opts := gptlivefake.Options{Key: modelTestKey, OutputInterval: liveFrame, UsageSeconds: 15}
	switch fault {
	case "no-closed":
		opts.Fault = gptlivefake.FaultNoClosed
	case "no-start":
		opts.Fault = gptlivefake.FaultStartupError
	case "reply-lost":
		opts.Fault = gptlivefake.FaultLostReplyMidBody
	case "slow-close":
		opts.ClosedDelay = 10 * time.Second
	case "contract-400":
		opts.Fault, opts.Status, opts.ErrorCode = gptlivefake.FaultStatus, http.StatusBadRequest, "invalid_delegation"
	case "video-refused":
		opts.EditAnswer = rejectVideo
	case "video-400": // no create with constrained baseline is accepted
		opts.VideoProfiles = []string{"6400"}
	}
	if speaks {
		opts.OutputFor = func(create int) [][]byte {
			select {
			case turn := <-turns:
				mu.Lock()
				pending[create] = turn.transcripts
				mu.Unlock()
				return turn.speech
			case <-stop:
				return nil
			}
		}
		opts.TranscriptsAfterOutput = func(create int) []gptlivefake.Transcript {
			mu.Lock()
			defer mu.Unlock()
			return pending[create]
		}
	}
	early := make(chan []gptlivefake.Transcript, 1)
	if fault == "overlap" || fault == "greeting" {
		opts.TranscriptsFor = func(int) []gptlivefake.Transcript {
			select {
			case transcripts := <-early:
				return transcripts
			case <-stop:
				return nil
			}
		}
	}
	fake, err := gptlivefake.New(opts)
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	t.Cleanup(func() { close(stop) })
	origin := fake.URL
	if fault == "reject" || fault == "slow-retry" || fault == "leak-token" {
		origin = liveFaultProxy(t, fake.URL, fault)
	}
	endpoint, err := realtime.LoopbackTestEndpoint(origin)
	require.NoError(t, err)
	r := newLiveRun(t, video, endpoint, modelTestKey, limits, fake)
	r.fault, r.early = fault, early
	if speaks {
		r.turns = turns
	}
	return r
}

// liveFaultProxy stands in front of the fake and changes one reply.
func liveFaultProxy(t *testing.T, origin, fault string) string {
	t.Helper()
	target, err := url.Parse(origin)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var creates atomic.Int32
	proxy.ModifyResponse = func(resp *http.Response) error {
		if fault == "slow-retry" && creates.Load() == 2 {
			time.Sleep(3 * time.Second)
		}
		if fault != "leak-token" {
			return nil
		}
		var reply map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
			return err
		}
		reply["client_secret"] = map[string]any{"value": liveTokenCanary, "expires_at": 1}
		b, err := json.Marshal(reply)
		if err != nil {
			return err
		}
		resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
		resp.Header.Set("Content-Length", fmt.Sprint(len(b)))
		return nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if creates.Add(1) != 2 || fault != "reject" {
			proxy.ServeHTTP(w, req)
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
			"type": "invalid_request_error " + modelTestKey, "code": "invalid_value_" + liveRejectCanary,
			"param":   "session.input[0].content " + liveRejectCanary,
			"message": "Invalid value 'output_text' for session.input[0].content; key " + liveRejectCanary + ". " + strings.Repeat("long ", 200),
		}})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// run runs every scenario in order and stops at the first error. Every
// model session is closed before it returns.
func (r *liveRun) run() (err error) {
	r.rep.StartedAt = time.Now().UTC()
	ctx := r.guard.start()
	defer func() {
		r.guard.closeAll()
		r.guard.stop()
		if tripped := r.guard.err(); tripped != nil && !errors.Is(err, tripped) {
			if err == nil {
				err = tripped
			} else {
				err = fmt.Errorf("%w; %w", tripped, err)
			}
		}
		r.rep.FinishedAt = time.Now().UTC()
		r.rep.WallSeconds = r.rep.FinishedAt.Sub(r.rep.StartedAt).Seconds()
	}()
	scenarios := []func(context.Context) error{r.moveScenarios, r.takeoverScenario, r.directScenario}
	if r.video {
		scenarios = []func(context.Context) error{r.videoScenarios, r.videoOffScenario}
	}
	for _, scenario := range scenarios {
		if err := scenario(ctx); err != nil {
			return err
		}
		if err := r.guard.err(); err != nil { // its last close was not confirmed
			return err
		}
	}
	return nil
}

// harness starts two relayed workers whose registration is the guarded
// model bridge.
func (r *liveRun) harness(notices chan agent.ResumeNotice, buffer *relay.BufferConfig) (*Harness, sessionstore.ComponentStore, error) {
	store := sessionstore.NewMemory()
	actor := agenthost.ModelBridgeFactory
	if notices != nil {
		actor = func(args agent.FactoryArgs) agent.Agent {
			return &resumeRecorder{Agent: agenthost.ModelBridgeFactory(args), notices: notices}
		}
	}
	instructions := liveInstructions
	if r.video {
		instructions = liveVideoInstructions
	}
	factory := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: actor,
		Model: &agenthost.ModelBridge{Adapter: r.adapter, Instructions: instructions}})
	h, err := Start(Options{Relay: true, SplitCheckpoints: true, Workers: 2, SessionStore: store, LeaseRenewInterval: 200 * time.Millisecond, RelayBuffer: buffer,
		Agent: func(string) mediaworker.AgentConfig {
			if r.video { // the default agent: offers can answer H.264
				return mediaworker.AgentConfig{Default: "model/v1", Registrations: map[string]legacy.Factory{"model/v1": factory}, ModelBridge: liveVideoBudget}
			}
			return mediaworker.AgentConfig{Factory: factory, Registrations: map[string]legacy.Factory{"model/v1": factory}, ModelBridge: liveBudget}
		}})
	return h, store, err
}

// closeHarness ends a scenario. It first closes the model sessions, those of
// opens in flight included: closing the workers would cancel such an open,
// and a create whose reply is lost can leave a session at the vendor.
func (r *liveRun) closeHarness(h *Harness) {
	r.guard.closeAll()
	_ = h.Close()
	r.guard.release()
}

// dial places a call on worker 0 and starts its microphone: silence until
// a turn, as a browser would send.
func (r *liveRun) dial(ctx context.Context, h *Harness) (*Call, string, *liveMic, error) {
	call, err := h.Dial(ctx, CallOptions{Worker: 0, RecordAudioHashes: true, H264Video: r.video})
	if err != nil {
		return nil, "", nil, err
	}
	id, err := call.sessionID()
	if err != nil {
		return nil, "", nil, err
	}
	mic := startMic(ctx, func(p []byte) {
		if call.audio.WriteSample(media.Sample{Data: slices.Clone(p), Duration: liveFrame}) == nil {
			call.rec.sent(kindAudio, false)
		}
	}, r.silence)
	return call, id, mic, nil
}

// moveScenarios: the create contract and one tenure, then a planned move.
func (r *liveRun) moveScenarios(ctx context.Context) error {
	r.guard.setScenario("tenure")
	h, store, err := r.harness(nil, nil)
	if err != nil {
		return err
	}
	defer r.closeHarness(h)
	call, id, mic, err := r.dial(ctx, h)
	if err != nil {
		return err
	}
	defer mic.stop()
	old, err := r.guard.waitReady(ctx, "tenure")
	r.rep.CreateContract = r.contract()
	if err != nil {
		return fmt.Errorf("create contract: %w", err)
	}
	if err := sleepCtx(ctx, time.Second); err != nil {
		return err
	}
	tenure, err := r.turn(ctx, mic, "tenure", r.fact, false, call, r.factTurn())
	r.rep.Tenure = tenure
	if err != nil {
		return err
	}
	move := &liveMoveReport{}
	r.rep.PlannedMove = move
	move.FactDurable, err = durableFact(ctx, store, id)
	if err != nil {
		return err
	}

	created, err := r.moveCall(ctx, call, old, &move.liveMoveTiming)
	if err != nil {
		return err
	}
	move.HistoryItemsSent, move.HistoryHasFact = historyFact(created.history)
	if err := sleepCtx(ctx, time.Second); err != nil {
		return err
	}
	move.Turn, err = r.turn(ctx, mic, "move", r.ask, true, call, r.recallTurn())
	if err != nil {
		return err
	}
	return nil
}

// moveCall moves the call off old's worker, worker 0, to worker 1 and waits
// for the new model session.
func (r *liveRun) moveCall(ctx context.Context, call *Call, old *liveCreate, rep *liveMoveTiming) (*liveCreate, error) {
	// A live session means no create in flight, and the bridge's first retry
	// waits 2 s: the move cannot cancel a create.
	if r.guard.current(old.scenario) != old {
		return nil, errors.New("live check: the model session ended before the move")
	}
	r.guard.setScenario("move")
	moveStart := time.Now()
	if err := call.Handover(HandoverOptions{To: 1}); err != nil {
		return nil, fmt.Errorf("planned move: %w", err)
	}
	created, err := r.guard.waitReady(ctx, "move")
	if err != nil {
		return nil, fmt.Errorf("planned move: %w", err)
	}
	c := r.guard.get(created)
	rep.MoveToCreateMS = liveMS(c.openAt.Sub(moveStart))
	rep.CreateToReadyMS = liveMS(c.readyAt.Sub(c.openAt))
	return created, nil
}

// takeoverScenario: a tenure that makes the fact durable, then the owning
// worker dies (the crash gate's in-process kill) and another takes over.
func (r *liveRun) takeoverScenario(ctx context.Context) error {
	r.guard.setScenario("takeover_tenure")
	defer workerprobe.Enable()()
	notices := make(chan agent.ResumeNotice, 4)
	h, store, err := r.harness(notices, &relay.BufferConfig{Window: 20 * time.Second})
	if err != nil {
		return err
	}
	defer r.closeHarness(h)
	rep := &liveTakeoverReport{}
	r.rep.CrashTakeover = rep
	call, id, mic, err := r.dial(ctx, h)
	if err != nil {
		return err
	}
	defer mic.stop()
	old, err := r.guard.waitReady(ctx, "takeover_tenure")
	if err != nil {
		return err
	}
	if err := sleepCtx(ctx, time.Second); err != nil {
		return err
	}
	if rep.Tenure, err = r.turn(ctx, mic, "takeover_tenure", r.fact, false, call, r.factTurn()); err != nil {
		return err
	}
	if rep.FactDurable, err = durableFact(ctx, store, id); err != nil {
		return err
	}

	created, killed, err := r.killOwner(ctx, h, 0, old, notices, &rep.liveTakeoverTiming)
	if err != nil {
		return err
	}
	rep.HistoryItemsSent, rep.HistoryHasFact = historyFact(created.history)
	if err := sleepCtx(ctx, time.Second); err != nil {
		return err
	}
	if rep.Turn, err = r.turn(ctx, mic, "takeover", r.ask, true, call, r.recallTurn()); err != nil {
		return err
	}
	rep.OldLeg = r.oldLeg(old, created, killed)
	return nil
}

// killOwner kills worker, which holds old's model session, and waits for the
// takeover and its model session.
func (r *liveRun) killOwner(ctx context.Context, h *Harness, worker int, old *liveCreate, notices <-chan agent.ResumeNotice, rep *liveTakeoverTiming) (created *liveCreate, killed time.Time, err error) {
	// The kill must not cancel a create in flight either.
	r.guard.hold(false)
	if r.guard.current(old.scenario) != old {
		return nil, time.Time{}, errors.New("live check: the model session ended before the kill")
	}
	r.guard.setScenario("takeover")
	killed = time.Now()
	killing := make(chan error, 1)
	go func() { killing <- h.Kill(worker) }()
	defer func() {
		if killErr := <-killing; killErr != nil {
			err = errors.Join(err, fmt.Errorf("kill: %w", killErr))
		}
	}()
	var notice agent.ResumeNotice
	select {
	case notice = <-notices:
	case <-time.After(30 * time.Second):
		return nil, killed, errors.New("live check: no takeover within 30 s")
	case <-ctx.Done():
		return nil, killed, context.Cause(ctx)
	}
	// The dead worker opens nothing after its takeover. Kill itself may still
	// wait for the old model session's close, and a create refused by the hold
	// until then would end the new owner's bridge.
	r.guard.release()
	resumed := time.Now()
	rep.ResumeKind = fmt.Sprint(notice.Kind)
	rep.KillToResumedMS = liveMS(resumed.Sub(killed))
	created, err = r.guard.waitReady(ctx, "takeover")
	if err != nil {
		return nil, killed, fmt.Errorf("takeover: %w", err)
	}
	c := r.guard.get(created)
	rep.ResumedToCreateMS = liveMS(c.openAt.Sub(resumed))
	rep.CreateToReadyMS = liveMS(c.readyAt.Sub(c.openAt))
	return created, killed, nil
}

// oldLeg is the killed owner's model session, against the one after it.
func (r *liveRun) oldLeg(old, next *liveCreate, killed time.Time) liveOldLeg {
	o := r.guard.get(old)
	return liveOldLeg{
		LastCallerAudioAfterKillMS: relMS(o.lastIn, killed),
		LastModelAudioAfterKillMS:  relMS(o.lastOut(), killed),
		CloseCalledAfterKillMS:     relMS(o.closeAt, killed),
		EndedAfterKillMS:           relMS(o.doneAt, killed),
		LocalOverlapMS:             liveMS(o.doneAt.Sub(next.openAt)),
		CloseConfirmed:             o.usage.Confirmed,
		CloseResult:                o.result(),
	}
}

// directScenario opens the same adapter with no worker and plays the same
// fact, for a latency baseline.
func (r *liveRun) directScenario(ctx context.Context) error {
	r.guard.setScenario("direct")
	// Not canceled with the run: see closeHarness. The adapter bounds the open.
	s, err := r.adapter.Open(context.WithoutCancel(ctx), realtime.OpenRequest{Scope: realtime.Scope{Call: "live-check-direct", Epoch: 1, Generation: 1},
		Instructions: liveInstructions}, nopSink{})
	if err != nil {
		return fmt.Errorf("direct open: %w", err)
	}
	defer s.Close()
	var seq uint64
	mic := startMic(ctx, func(p []byte) {
		seq++
		s.WriteAudio(realtime.Packet{Payload: p, Seq: seq, RTPTime: uint32(seq * 960), Timing: true}) //nolint:gosec // RTP time wraps on purpose
	}, r.silence)
	defer mic.stop()
	created := r.guard.current("direct")
	if err := sleepCtx(ctx, time.Second); err != nil {
		return err
	}
	turn, err := r.turn(ctx, mic, "direct", r.fact, false, nil, r.factTurn())
	r.rep.DirectBaseline = &liveDirectReport{Turn: turn}
	if created != nil {
		c := r.guard.get(created)
		r.rep.DirectBaseline.CreateToReadyMS = liveMS(c.readyAt.Sub(c.openAt))
	}
	return err
}

func (r *liveRun) factTurn() fakeTurn {
	transcripts := []gptlivefake.Transcript{
		{Delta: liveFact, StartMS: 0, EndMS: 2800},
		{Output: true, Delta: "Got it, your favorite color is teal.", StartMS: 3000, EndMS: 4500},
	}
	switch r.fault {
	case "guess":
		transcripts[0].Delta, transcripts[1].Delta = "Please remember it.", "Got it."
	case "secret": // the key is split, so no single delta holds it
		transcripts = append(transcripts, gptlivefake.Transcript{Output: true, Delta: " " + liveRejectCanary + " " + modelTestKey[:6], StartMS: 4500, EndMS: 4600},
			gptlivefake.Transcript{Output: true, Delta: modelTestKey[6:], StartMS: 4600, EndMS: 4700})
	}
	return fakeTurn{speech: r.fact[:min(50, len(r.fact))], transcripts: transcripts}
}

func (r *liveRun) recallTurn() fakeTurn {
	answer := "Your favorite color is teal."
	switch r.fault {
	case "forget":
		answer = "I do not know your favorite color."
	case "wrong":
		answer = "It is red, not teal."
	}
	return fakeTurn{speech: r.ask[:min(50, len(r.ask))], transcripts: []gptlivefake.Transcript{
		{Delta: liveAsk, StartMS: 0, EndMS: 1500},
		{Output: true, Delta: answer, StartMS: 1700, EndMS: 3000},
	}}
}

// turn plays one caller utterance and measures the model's answer on the
// scenario's live model session: from the end of caller speech to the
// first model packet at the worker (and, through Relais, at the caller). A
// question also waits, inside the same limits, for speech that decides it: the
// model may greet and pause first.
func (r *liveRun) turn(ctx context.Context, mic *liveMic, scenario string, speech [][]byte, question bool, caller *Call, fake fakeTurn) (*liveTurn, error) {
	if fake.early != nil {
		time.AfterFunc(fake.earlyAt, func() { r.early <- fake.early })
	}
	start, end, err := mic.say(ctx, speech)
	if err != nil {
		return nil, err
	}
	if r.turns != nil {
		select {
		case r.turns <- fake:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	callerBase := -1
	if caller != nil {
		callerBase = len(caller.ReceivedAudio())
	}
	var callerAt time.Time
	c := r.guard.current(scenario)
	if c == nil {
		return nil, fmt.Errorf("live check: no live model session in %s", scenario)
	}
	pollCaller := func() {
		if caller != nil && callerAt.IsZero() && len(caller.ReceivedAudio()) > callerBase {
			callerAt = time.Now()
		}
	}
	// The first model packet after the caller stopped speaking.
	answered := liveWait(ctx, 20*time.Second, func() bool {
		pollCaller()
		return !r.guard.get(c).firstOut(end, 0).IsZero()
	})
	if answered != nil && !errors.Is(answered, errLiveTimeout) {
		return nil, answered
	}
	if answered == nil {
		// The answer ends after liveQuiet without speech packets.
		if err := liveWait(ctx, 20*time.Second, func() bool {
			pollCaller()
			s := r.guard.get(c)
			last := s.lastSpeech()
			return last.After(end) && time.Since(last) > liveQuiet && (!question || decisive(s.text(realtime.SpeakerAssistant, start)))
		}); err != nil && !errors.Is(err, errLiveTimeout) {
			return nil, err
		}
		// Transcripts trail the audio.
		if err := liveWait(ctx, 5*time.Second, func() bool {
			pollCaller()
			last := r.guard.get(c).lastAssistant(end)
			return !last.IsZero() && time.Since(last) > time.Second
		}); err != nil && !errors.Is(err, errLiveTimeout) {
			return nil, err
		}
	}
	s := r.guard.get(c)
	turn := &liveTurn{create: c, start: start, end: end, Generation: s.generation, ProviderSessionID: s.providerID, SpeechMS: liveMS(end.Sub(start)),
		ToFirstModelAudioMS:      relMS(s.firstOut(end, 0), end),
		ToFirstModelSpeechMS:     relMS(s.firstOut(end, liveSilentBytes), end),
		ToFirstTranscriptMS:      relMS(s.firstAssistant(end), end),
		ModelPacketsDuringSpeech: s.outBetween(start, end)}
	if caller != nil {
		turn.ToFirstAudioAtCallerMS = relMS(callerAt, end)
	}
	r.hear(turn)
	r.heard = append(r.heard, turn)
	return turn, nil
}

// hear reads the turn's transcripts from its model session, which has no
// other turn. write calls it again: fragments can arrive until the session
// ends, and a late one can change the verdict.
func (r *liveRun) hear(turn *liveTurn) {
	s := r.guard.get(turn.create)
	answer := s.answer(turn.start, turn.end)
	// Masked once joined: a secret can span two deltas.
	turn.UserTranscript = r.guard.secrets.MaskText(s.text(realtime.SpeakerUser, turn.start))
	turn.AssistantTranscript = r.guard.secrets.MaskText(s.text(realtime.SpeakerAssistant, turn.start))
	turn.AnswerTranscript = r.guard.secrets.MaskText(answer.text)
	turn.AnswerOverlaps, turn.CallerEndMS, turn.AnswerStartMS = answer.overlaps, answer.callerEndMS, answer.startMS
}

// contract reads the create contract from the run's first create.
func (r *liveRun) contract() liveContract {
	creates := r.guard.snapshot()
	k := liveContract{DelegationSent: "responses"} // the adapter sends it on every create
	if len(creates) == 0 {
		return k
	}
	c := creates[0]
	k.SessionStarted = !c.readyAt.IsZero()
	k.ProviderSessionID = c.providerID
	if c.reply != nil {
		k.HTTPStatus = c.reply.Status
		k.CreateMS = liveMS(c.reply.Elapsed)
		k.AnswerPaths = c.reply.Paths
	}
	k.VendorError = c.vendorError()
	if c.failure != nil {
		k.FailureReason, k.FailureCode = c.failure.Reason, c.failure.Code
	}
	if r.fake != nil && len(r.fake.Creates()) > 0 {
		k.FakeSawDelegation = r.fake.Creates()[0].Delegation
	}
	return k
}

// Step results. "bridge failed" is this side, or a create the vendor
// refused; the model results mean the bridge did its part.
const (
	stepOK          = "ok"
	stepBridge      = "bridge failed"
	stepNoAnswer    = "model did not answer"
	stepUnconfirmed = "model answer unconfirmed"
	stepNoRecall    = "model did not recall"
	stepStopped     = "stopped by a guard"
	stepNotRun      = "not run"
)

// steps judges the measured run, one result per scenario. runErr ended the
// run in the guard's current scenario.
func (r *liveRun) steps(runErr error) []liveStep {
	plan := r.audioPlan()
	if r.video {
		plan = r.videoPlan()
	}
	steps := make([]liveStep, len(plan))
	ended := len(steps)
	if runErr != nil {
		ended = slices.IndexFunc(plan, func(p livePlan) bool { return slices.Contains(p.scenarios, r.guard.currentScenario()) })
		if ended == 1 && !r.rep.CreateContract.SessionStarted {
			ended = 0
		}
	}
	for i := range steps {
		s := &steps[i]
		s.Name = plan[i].name
		switch {
		case i > ended:
			s.Result = stepNotRun
		case i == ended:
			s.Result, s.Detail = stepBridge, runErr.Error()
			if errors.Is(runErr, errVideoRefused) {
				s.Result = stepRefused
			}
			if r.guard.err() != nil {
				s.Result = stepStopped
			}
		case i == 0:
			s.Result = stepOK // the run goes on only from a started session
		default:
			s.Result, s.Detail = plan[i].judge()
		}
	}
	return steps
}

// livePlan is one step: the guard scenarios it covers and its verdict once
// they are measured. The first step is the create contract.
type livePlan struct {
	name      string
	scenarios []string
	judge     func() (result, detail string)
}

func (r *liveRun) audioPlan() []livePlan {
	return []livePlan{
		{name: "create contract"},
		{"tenure", []string{"tenure"}, func() (string, string) { return judgeTurn(r.rep.Tenure, true) }},
		{"planned move", []string{"move"}, func() (string, string) {
			m := r.rep.PlannedMove
			result, detail := judgeRecall(r.rep.Tenure, m.FactDurable, m.HistoryHasFact, m.Turn)
			m.RecallTeal = result == stepOK
			return result, detail
		}},
		{"crash takeover", []string{"takeover_tenure", "takeover"}, func() (string, string) {
			c := r.rep.CrashTakeover
			result, detail := judgeTurn(c.Tenure, true)
			if result == stepOK {
				result, detail = judgeRecall(c.Tenure, c.FactDurable, c.HistoryHasFact, c.Turn)
			}
			c.RecallTeal = result == stepOK
			return result, detail
		}},
		{"direct baseline", []string{"direct"}, func() (string, string) { return judgeTurn(r.rep.DirectBaseline.Turn, false) }},
	}
}

// judgeTurn: an answer is speech-sized packets and an assistant transcript.
// Packet size alone does not prove speech.
func judgeTurn(t *liveTurn, relayed bool) (result, detail string) {
	spoke, text := t.ToFirstModelSpeechMS != nil, t.AssistantTranscript != ""
	switch {
	case !spoke && !text:
		return stepNoAnswer, "no speech packet and no assistant transcript after the caller spoke"
	case relayed && t.ToFirstModelAudioMS != nil && t.ToFirstAudioAtCallerMS == nil:
		return stepBridge, "model audio reached the worker but not the caller"
	case !text:
		return stepUnconfirmed, "speech-sized packets but no assistant transcript"
	case !spoke:
		return stepUnconfirmed, "an assistant transcript but no speech-sized packet"
	}
	return stepOK, ""
}

var (
	namesFact = regexp.MustCompile(`(?i)\b` + liveWord + `\b`)
	// deniesFact: "not teal", "isn't really teal", "never said teal".
	deniesFact = regexp.MustCompile(`(?i)(\b(not|never|no|cannot)|n['’]t)(\s+\w+){0,2}\s+` + liveWord + `\b`)
	negation   = regexp.MustCompile(`(?i)\b(not|never|no|cannot)\b|n['’]t\b`)
	pleasantry = regexp.MustCompile(`(?i)\b(no (problem|worries)|not at all)\b`)
	// denies: "I see no picture", "I can't actually see one", "I'm not sure".
	// Not "No problem!", which answers nothing.
	denies = regexp.MustCompile(`(?i)\b(no|any)\s+(\w+\s+)?(picture|image|video|card|number|idea|record|memory)\b|` +
		`(\b(not|never|cannot|unable\s+to)|n['’]t)\s+(\w+\s+){0,3}(see|seeing|know|sure|certain|recall|remember|tell|view|access|have|mentioned|told)\b|\bunsure\b`)
)

// judgeRecall judges the question asked after a move or a takeover. If the
// tenure's transcripts held the fact, storing it and sending it to the new
// session was the bridge's job. Only text that arrived after the question
// ended is the answer. The rule is simple, and the detail quotes the answer
// for a person to judge.
func judgeRecall(tenure *liveTurn, durable, sent bool, ask *liveTurn) (result, detail string) {
	said := namesFact.MatchString(tenure.UserTranscript + " " + tenure.AssistantTranscript)
	switch {
	case said && !durable:
		return stepBridge, "the fact was in a transcript but not in the stored history within 15 s"
	case said && !sent:
		return stepBridge, "the fact was in a transcript but not in the history sent to the new session"
	}
	if result, detail = judgeTurn(ask, true); result != stepOK {
		return result, detail
	}
	answer := fmt.Sprintf("answer %q", ask.AnswerTranscript)
	switch {
	case ask.AnswerOverlaps:
		return stepUnconfirmed, overlapDetail(ask)
	case ask.AnswerTranscript == "":
		return stepUnconfirmed, "no assistant transcript arrived after the question ended"
	case !namesFact.MatchString(ask.AnswerTranscript):
		return stepNoRecall, answer + " does not name the color"
	case deniesFact.MatchString(ask.AnswerTranscript):
		return stepNoRecall, answer + " denies the color"
	case !sent:
		return stepUnconfirmed, answer + " names the color, but the history sent to the new session did not: a guess"
	case negates(ask.AnswerTranscript):
		return stepUnconfirmed, answer + " names the color and holds a negation; read it"
	}
	return stepOK, answer
}

func overlapDetail(ask *liveTurn) string {
	return fmt.Sprintf("the model spoke before the question ended, and that can be part of its answer; read it all: %q", ask.AssistantTranscript)
}

// negates: text holds a negation that can be about its answer.
func negates(text string) bool {
	return negation.MatchString(pleasantry.ReplaceAllString(text, ""))
}

// decisive: text names a number or the color, or says that it has no answer.
func decisive(text string) bool {
	return denies.MatchString(text) || namesFact.MatchString(text) || len(numbersIn(text)) > 0
}

// checkFake holds a fake-mode run to every field the paid run must fill.
func (r *liveRun) checkFake(t *testing.T) {
	rep := r.rep
	r.checkHeld(t)
	require.Equal(t, 201, rep.CreateContract.HTTPStatus)
	require.Equal(t, []string{"host udp port other"}, rep.CreateContract.AnswerPaths)
	require.True(t, rep.CreateContract.SessionStarted)
	require.Equal(t, "responses", rep.CreateContract.FakeSawDelegation)
	require.NotEmpty(t, rep.CreateContract.ProviderSessionID)
	turns := map[string]*liveTurn{"tenure": rep.Tenure, "move": rep.PlannedMove.Turn, "takeover_tenure": rep.CrashTakeover.Tenure,
		"takeover": rep.CrashTakeover.Turn, "direct": rep.DirectBaseline.Turn}
	for name, turn := range turns {
		require.NotNil(t, turn, name)
		require.NotNil(t, turn.ToFirstModelAudioMS, name)
		require.NotNil(t, turn.ToFirstModelSpeechMS, name)
		require.NotNil(t, turn.ToFirstTranscriptMS, name)
		require.NotEmpty(t, turn.UserTranscript, name)
		require.NotEmpty(t, turn.AssistantTranscript, name)
		if name != "direct" {
			require.NotNil(t, turn.ToFirstAudioAtCallerMS, name)
		}
	}
	require.True(t, rep.PlannedMove.FactDurable)
	require.True(t, rep.PlannedMove.HistoryHasFact)
	require.True(t, rep.PlannedMove.RecallTeal)
	require.True(t, rep.CrashTakeover.FactDurable)
	require.True(t, rep.CrashTakeover.HistoryHasFact)
	require.True(t, rep.CrashTakeover.RecallTeal)
	require.Equal(t, "takeover", rep.CrashTakeover.ResumeKind)
	require.Positive(t, rep.CrashTakeover.ResumedToCreateMS)
	require.NotNil(t, rep.CrashTakeover.OldLeg.EndedAfterKillMS)
	require.Equal(t, 5, rep.Cost.Creates)
	require.Equal(t, 5, r.fake.Requests())
	require.Equal(t, 5, r.fake.CloseRequests(), "every model session got session.close")
	require.Equal(t, 5, rep.Cost.UsageConfirmed)
	require.InDelta(t, 75, rep.Cost.VendorUsageSecondsTotal, 0.001)
	require.Positive(t, rep.Cost.SessionSecondsTotal)
}

// checkHeld: no create went out with less than half of its open deadline
// left, also after a slow close.
func (r *liveRun) checkHeld(t *testing.T) {
	for _, c := range r.rep.Creates {
		require.LessOrEqual(t, c.HeldMS, liveMS(liveAdmitWait+100*time.Millisecond), "%s", c.Scenario)
	}
}

// write records the report as JSON and short text in dir.
func (r *liveRun) write(dir string, runErr error) error {
	if err := r.guard.err(); err != nil {
		r.rep.GuardTripped = err.Error()
	}
	if r.rep.CreateContract.DelegationSent == "" {
		r.rep.CreateContract = r.contract()
	}
	for _, turn := range r.heard {
		r.hear(turn)
	}
	r.finishVideo()
	r.rep.Steps = r.steps(runErr)
	r.rep.Outcome = "ok"
	if runErr != nil {
		r.rep.Outcome = "failed: " + runErr.Error()
	} else if slices.ContainsFunc(r.rep.Steps, func(s liveStep) bool { return s.Result != stepOK }) {
		r.rep.Outcome = "failed: see the steps"
	}
	r.rep.Cost, r.rep.Creates = r.guard.cost()
	switch r.fault {
	case "leak-key":
		r.t.Log(modelTestKey)
	case "leak-token":
		r.t.Log(liveTokenCanary)
	}
	r.rep.NotObservable = []string{
		"vendor-side billing start and end of each session; vendor usage is only what session.closed reports",
		"whether the vendor kept the crashed owner's session alive after our side stopped: the in-process kill closes it with session.close, which a real SIGKILL would not send",
		"time from first model packet at the worker to audible playout in a browser; the Pion caller does not decode",
	}
	if r.video {
		r.rep.NotObservable = append(r.rep.NotObservable, "whether the vendor decoded the video it was sent: a model that did not see the card and a picture the vendor dropped look the same here")
	}
	b, err := json.MarshalIndent(r.rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "report.txt"), []byte(r.rep.text()), 0o600)
}

// liveClips speaks the fact and the question with macOS say and encodes
// them, and one second of silence, as 20 ms mono Opus with ffmpeg.
func liveClips(t *testing.T, question string) (fact, ask, silence [][]byte) {
	t.Helper()
	dir := t.TempDir()
	encode := func(name string, input ...string) [][]byte {
		out := filepath.Join(dir, name+".ogg")
		args := append([]string{"-nostdin", "-loglevel", "error", "-y"}, input...)
		args = append(args, "-ac", "1", "-ar", "48000", "-c:a", "libopus", "-b:a", "32k", "-application", "voip",
			"-frame_duration", "20", "-page_duration", "20000", out)
		cmd := exec.Command("ffmpeg", args...)
		b, err := cmd.CombinedOutput()
		require.NoError(t, err, "ffmpeg: %s", b)
		f, err := os.Open(out)
		require.NoError(t, err)
		defer f.Close()
		reader, err := opusio.NewReader(f)
		require.NoError(t, err)
		var packets [][]byte
		for {
			a, err := reader.Next(context.Background())
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			packets = append(packets, a.Packets...)
		}
		require.NotEmpty(t, packets, name)
		return packets
	}
	say := func(name, text string) [][]byte {
		aiff := filepath.Join(dir, name+".aiff")
		b, err := exec.Command("say", "-o", aiff, text).CombinedOutput()
		require.NoError(t, err, "say: %s", b)
		return encode(name, "-i", aiff)
	}
	return say("fact", liveFact), say("ask", question), encode("silence", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono", "-t", "1")
}

// durableFact waits up to 15 s for the stored history to hold the fact.
func durableFact(ctx context.Context, store sessionstore.ComponentStore, id string) (bool, error) {
	err := liveWait(ctx, 15*time.Second, func() bool {
		tuple, err := store.ReadComponents(ctx, id)
		return err == nil && bytes.Contains(bytes.ToLower(tuple.Components.History), []byte(liveWord))
	})
	if errors.Is(err, errLiveTimeout) {
		return false, nil
	}
	return err == nil, err
}

func historyFact(items []realtime.HistoryItem) (int, bool) {
	for _, item := range items {
		if strings.Contains(strings.ToLower(item.Text), liveWord) {
			return len(items), true
		}
	}
	return len(items), false
}

var errLiveTimeout = errors.New("live check: wait timed out")

// liveWait polls cond every 2 ms. It returns the guard's cause once the run
// context ends, and errLiveTimeout after timeout.
func liveWait(ctx context.Context, timeout time.Duration, cond func() bool) error {
	deadline := time.Now().Add(timeout)
	for !cond() {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if time.Now().After(deadline) {
			return errLiveTimeout
		}
		time.Sleep(2 * time.Millisecond)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// liveMic sends one 20 ms packet per tick: a queued utterance, else silence.
type liveMic struct {
	reqs   chan micUtterance
	cancel context.CancelFunc
	done   chan struct{}
}

type micUtterance struct {
	packets      [][]byte
	started, end chan time.Time
}

func startMic(ctx context.Context, write func([]byte), silence [][]byte) *liveMic {
	ctx, cancel := context.WithCancel(ctx)
	m := &liveMic{reqs: make(chan micUtterance), cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(m.done)
		tick := time.NewTicker(liveFrame)
		defer tick.Stop()
		var cur, finishing *micUtterance
		var queue [][]byte
		quiet := 0
		for {
			select {
			case <-ctx.Done():
				return
			case u := <-m.reqs:
				cur, queue = &u, u.packets
			case <-tick.C:
				if finishing != nil {
					finishing.end <- time.Now() // the last packet's 20 ms are over
					finishing = nil
				}
				if cur != nil && len(queue) > 0 {
					if len(queue) == len(cur.packets) {
						cur.started <- time.Now()
					}
					write(queue[0])
					if queue = queue[1:]; len(queue) == 0 {
						finishing, cur = cur, nil
					}
					continue
				}
				write(silence[quiet%len(silence)])
				quiet++
			}
		}
	}()
	return m
}

// say queues an utterance and returns when its last packet's duration has
// passed: the start and end of caller speech.
func (m *liveMic) say(ctx context.Context, packets [][]byte) (time.Time, time.Time, error) {
	u := micUtterance{packets: packets, started: make(chan time.Time, 1), end: make(chan time.Time, 1)}
	select {
	case m.reqs <- u:
	case <-ctx.Done():
		return time.Time{}, time.Time{}, context.Cause(ctx)
	}
	var start, end time.Time
	for _, ch := range []chan time.Time{u.started, u.end} {
		select {
		case at := <-ch:
			if start.IsZero() {
				start = at
			} else {
				end = at
			}
		case <-ctx.Done():
			return time.Time{}, time.Time{}, context.Cause(ctx)
		}
	}
	return start, end, nil
}

func (m *liveMic) stop() {
	m.cancel()
	<-m.done
}

type nopSink struct{}

func (nopSink) Audio(realtime.Scope, realtime.Packet) {}
func (nopSink) KeyframeRequest(realtime.Scope)        {}
func (nopSink) Event(realtime.Scope, realtime.Event)  {}

// liveGuard enforces the spend guards and records every create.
type liveGuard struct {
	limits  liveLimits
	secrets *gptlive.LiveSecrets
	cancel  context.CancelCauseFunc
	timer   *time.Timer
	signals chan os.Signal

	mu       sync.Mutex
	scenario string
	creates  []*liveCreate
	tripped  error
	open     int  // sessions open when a guard tripped
	closed   bool // no create is admitted, and one in flight is closed: see hold

	// Video mode, set before the run: called with the scenario before each
	// create, and the card of each of the cards' keyframe packets.
	onCreate func(scenario string)
	cardOf   map[[32]byte]string
}

// liveCreate is one model create and its session. Guarded by liveGuard.mu.
type liveCreate struct {
	scenario, call    string
	generation, epoch uint64
	history           []realtime.HistoryItem
	held              time.Duration // the wait for the call's previous session to end
	openAt, readyAt   time.Time
	closeAt, doneAt   time.Time
	reply             *gptlive.CreateReply
	failure           *realtime.Failure
	providerID        string
	session           realtime.Session
	ended             chan struct{} // closed once doneAt and the failure or result are recorded
	timer             *time.Timer
	in                int
	lastIn            time.Time
	out               []liveOut
	fragments         []liveFragment
	usage             realtime.Usage
	closeFailure      *realtime.Failure
	warnings          []string // codes the vendor or the adapter sent on a live session
	video             liveVideoSent
}

type liveOut struct {
	at   time.Time
	size int
}

type liveFragment struct {
	at             time.Time
	speaker        realtime.Speaker
	text           string
	startMS, endMS int64 // on the session's clock; both zero without vendor times
}

type liveCreateKey struct{}

func newLiveGuard(limits liveLimits) *liveGuard {
	g := &liveGuard{limits: limits, signals: make(chan os.Signal, 1)}
	var pipe *os.File
	if os.Getenv(liveSecretsEnv) != "" {
		syscall.CloseOnExec(liveSecretsFD) // say and ffmpeg must not hold it
		pipe = secretsPipe()
	}
	noted := 0
	g.secrets = gptlive.NewLiveSecrets(func(secret string) {
		if pipe == nil {
			return
		}
		// The script reads the pipe after the run, so all of it must fit in
		// the pipe's buffer. A prefix is enough to find a long token.
		secret = secret[:min(len(secret), 256)]
		if noted += len(secret) + 1; noted > 8<<10 {
			go g.trip(errSecrets)
			return
		}
		if _, err := pipe.WriteString(secret + "\n"); err != nil {
			go g.trip(fmt.Errorf("%w: %w", errSecrets, err))
		}
	})
	return g
}

// secretsPipe is one file for the whole process: a second os.File on the
// descriptor would close it under the first when collected.
var secretsPipe = sync.OnceValue(func() *os.File { return os.NewFile(liveSecretsFD, "secrets") })

// start begins the run's wall-time cap, takes over SIGINT, SIGTERM and
// SIGHUP, and returns the run context, which ends with the guard's cause
// when any guard trips.
func (g *liveGuard) start() context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	g.mu.Lock()
	g.cancel = cancel
	g.timer = time.AfterFunc(g.limits.run-liveRunTeardown, func() { g.trip(errRunCap) })
	g.mu.Unlock()
	signal.Notify(g.signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		select {
		case <-g.signals:
			g.trip(errStopped)
		case <-ctx.Done():
		}
	}()
	return ctx
}

func (g *liveGuard) stop() {
	signal.Stop(g.signals)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timer != nil {
		g.timer.Stop()
	}
	if g.cancel != nil {
		g.cancel(nil)
	}
}

func (g *liveGuard) setScenario(s string) {
	g.mu.Lock()
	g.scenario = s
	g.mu.Unlock()
}

func (g *liveGuard) currentScenario() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.scenario
}

func (g *liveGuard) openAtTrip() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.open
}

func (g *liveGuard) err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tripped
}

// trip records the first guard hit, ends the run context and closes every
// model session.
func (g *liveGuard) trip(cause error) {
	g.mu.Lock()
	tripped := g.tripLocked(cause)
	g.mu.Unlock()
	if tripped {
		g.closeAll()
	}
}

// tripLocked is trip without the closing: from here on no create is
// admitted. It reports false when a guard tripped before.
func (g *liveGuard) tripLocked(cause error) bool {
	if g.tripped != nil {
		return false
	}
	g.tripped = cause
	for _, c := range g.creates {
		if c.session != nil && c.doneAt.IsZero() {
			g.open++
		}
	}
	if g.cancel != nil {
		g.cancel(cause)
	}
	return true
}

// closeAll admits no further create, closes every model session
// (session.close) and waits until each one's end is recorded. It does not
// wait for an open in flight before it closes the others. Close is
// idempotent.
func (g *liveGuard) closeAll() { g.hold(true) }

// hold admits no further create, waits until each open in flight returned
// and the session it started is closed again, and with live set also closes
// the live sessions. The adapter's open and close timeouts bound it.
func (g *liveGuard) hold(live bool) {
	g.mu.Lock()
	g.closed = true
	var ended []chan struct{}
	for _, c := range g.creates {
		if c.session != nil && live {
			go c.session.Close()
		}
		if c.session == nil || live {
			ended = append(ended, c.ended)
		}
	}
	g.mu.Unlock()
	for _, e := range ended {
		<-e
	}
}

// release ends a hold. It does not undo a trip.
func (g *liveGuard) release() {
	g.mu.Lock()
	g.closed = false
	g.mu.Unlock()
}

// admit counts a create before it is sent; past the cap it trips. A call has
// one model session at a time, so a new create first waits until the
// previous session's close is confirmed. If it is not, there is no create;
// after liveAdmitWait the bridge may ask again, with a new deadline.
func (g *liveGuard) admit(ctx context.Context, req realtime.OpenRequest) (*liveCreate, error) {
	asked := time.Now()
	ctx, cancel := context.WithTimeout(ctx, liveAdmitWait)
	defer cancel()
	g.mu.Lock()
	for {
		if g.tripped != nil || g.closed {
			g.mu.Unlock()
			return nil, errGuardOpen
		}
		i := slices.IndexFunc(g.creates, func(c *liveCreate) bool { return c.call == req.Scope.Call && c.doneAt.IsZero() })
		if i < 0 {
			break
		}
		previous := g.creates[i].ended
		g.mu.Unlock()
		select {
		case <-previous:
		case <-ctx.Done():
			return nil, errGuardWait
		}
		g.mu.Lock()
	}
	if len(g.creates) >= g.limits.creates {
		g.mu.Unlock()
		g.trip(fmt.Errorf("%w (%d)", errCreateCap, g.limits.creates))
		return nil, errGuardOpen
	}
	if g.onCreate != nil {
		g.onCreate(g.scenario) // the call's previous session ended: it never sees this card
	}
	now := time.Now()
	c := &liveCreate{scenario: g.scenario, call: req.Scope.Call, generation: req.Scope.Generation, epoch: req.Scope.Epoch, history: slices.Clone(req.History),
		held: now.Sub(asked), openAt: now, ended: make(chan struct{}), video: liveVideoSent{requested: req.Video != nil}}
	c.timer = time.AfterFunc(g.limits.session-liveSessionTeardown, func() {
		g.trip(fmt.Errorf("%w (%s, %s generation %d)", errSessionCap, g.limits.session, c.scenario, c.generation))
	})
	g.creates = append(g.creates, c)
	g.mu.Unlock()
	return c, nil
}

func (g *liveGuard) reply(ctx context.Context, r gptlive.CreateReply) {
	c, _ := ctx.Value(liveCreateKey{}).(*liveCreate)
	if c == nil {
		return
	}
	g.mu.Lock()
	c.reply = &r
	c.providerID = or(c.providerID, r.SessionID) // names a session that never starts
	g.mu.Unlock()
}

// opened records an Open's outcome and watches the session's end.
func (g *liveGuard) opened(c *liveCreate, s realtime.Session, err error) {
	g.mu.Lock()
	if err != nil {
		if !errors.As(err, &c.failure) {
			c.failure = realtime.NewFailure(realtime.ReasonNetwork, "open")
		}
		g.endedLocked(c)
		g.mu.Unlock()
		return
	}
	c.readyAt, c.session = time.Now(), s
	closed := g.tripped != nil || g.closed
	g.mu.Unlock()
	go func() {
		<-s.Done()
		result := s.Result()
		g.mu.Lock()
		defer g.mu.Unlock()
		c.closeFailure = result.Failure // masked: s is a liveSession
		if result.Usage.Confirmed || !c.usage.Confirmed {
			c.usage = result.Usage
		}
		g.endedLocked(c)
	}()
	if closed {
		s.Close()
	}
}

// endedLocked records a create's end. One that may have left a session at
// the vendor trips the guard before anyone who waits for this end goes on.
func (g *liveGuard) endedLocked(c *liveCreate) {
	c.doneAt = time.Now()
	c.timer.Stop()
	if c.maybeOpenAtVendor() && g.tripLocked(fmt.Errorf("%w: create %d at %s (%s, session %s): %s", errMaybeOpen, slices.Index(g.creates, c)+1, c.openAt.UTC().Format(time.TimeOnly), c.scenario, or(c.providerID, "unknown"), c.result())) {
		go g.closeAll()
	}
	close(c.ended)
}

func (g *liveGuard) snapshot() []liveCreate {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]liveCreate, len(g.creates))
	for i, c := range g.creates {
		out[i] = c.copyLocked()
	}
	return out
}

func (c *liveCreate) copyLocked() liveCreate {
	cp := *c
	cp.out = slices.Clone(c.out)
	cp.fragments = slices.Clone(c.fragments)
	cp.warnings, cp.video.cards = slices.Clone(c.warnings), slices.Clone(c.video.cards)
	return cp
}

func (g *liveGuard) get(c *liveCreate) liveCreate {
	g.mu.Lock()
	defer g.mu.Unlock()
	return c.copyLocked()
}

// current is the scenario's newest live model session, or nil.
func (g *liveGuard) current(scenario string) *liveCreate {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range slices.Backward(g.creates) {
		if c.scenario == scenario && !c.readyAt.IsZero() && c.doneAt.IsZero() {
			return c
		}
	}
	return nil
}

// waitReady waits up to 30 s for the scenario's model session. A failed
// create ends the wait: its reason is the result.
func (g *liveGuard) waitReady(ctx context.Context, scenario string) (*liveCreate, error) {
	var ready *liveCreate
	var failed *realtime.Failure
	err := liveWait(ctx, 30*time.Second, func() bool {
		if ready = g.current(scenario); ready != nil {
			return true
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, c := range g.creates {
			if c.scenario == scenario && c.failure != nil {
				failed = c.failure
				return true
			}
		}
		return false
	})
	if err != nil {
		return nil, fmt.Errorf("model session in %s: %w", scenario, err)
	}
	if ready == nil {
		return nil, fmt.Errorf("model create in %s failed: %w", scenario, failed)
	}
	return ready, nil
}

func (c liveCreate) lastOut() time.Time {
	if len(c.out) == 0 {
		return time.Time{}
	}
	return c.out[len(c.out)-1].at
}

// firstOut is the first model packet after t larger than minBytes.
func (c liveCreate) firstOut(t time.Time, minBytes int) time.Time {
	for _, o := range c.out {
		if o.at.After(t) && o.size > minBytes {
			return o.at
		}
	}
	return time.Time{}
}

func (c liveCreate) lastSpeech() time.Time {
	for _, o := range slices.Backward(c.out) {
		if o.size > liveSilentBytes {
			return o.at
		}
	}
	return time.Time{}
}

func (c liveCreate) outBetween(from, to time.Time) int {
	n := 0
	for _, o := range c.out {
		if !o.at.Before(from) && !o.at.After(to) {
			n++
		}
	}
	return n
}

func (c liveCreate) firstAssistant(t time.Time) time.Time {
	for _, f := range c.fragments {
		if f.speaker == realtime.SpeakerAssistant && f.at.After(t) {
			return f.at
		}
	}
	return time.Time{}
}

func (c liveCreate) lastAssistant(t time.Time) time.Time {
	for _, f := range slices.Backward(c.fragments) {
		if f.speaker == realtime.SpeakerAssistant && f.at.After(t) {
			return f.at
		}
	}
	return time.Time{}
}

// text joins the speaker's transcript fragments that arrived after t.
func (c liveCreate) text(speaker realtime.Speaker, t time.Time) string {
	var b strings.Builder
	for _, f := range c.fragments {
		if f.speaker == speaker && f.at.After(t) {
			b.WriteString(f.text)
		}
	}
	return strings.TrimSpace(b.String())
}

// liveAnswer is what the model said after the caller's utterance ended.
type liveAnswer struct {
	text string
	// overlaps: speech from before that end is, or can be, part of the answer.
	overlaps             bool
	callerEndMS, startMS *int64 // vendor times; nil without them
}

var sentenceEnd = regexp.MustCompile(`[.!?…]["'”’)]*$`)

// answer splits the assistant's fragments at the end of the caller's
// utterance, which the caller sent from start to end: by the vendor's times,
// or by arrival for fragments without them. Speech from before the end is
// left out only if it is whole sentences that decide nothing, such as a
// greeting.
func (c liveCreate) answer(start, end time.Time) (a liveAnswer) {
	var from, to int64
	for _, f := range c.fragments {
		if f.speaker == realtime.SpeakerUser && f.at.After(start) && f.endMS > 0 {
			if to == 0 {
				from = f.startMS
			}
			from, to = min(from, f.startMS), max(to, f.endMS)
		}
	}
	if to > 0 {
		a.callerEndMS = &to
	}
	var before, after strings.Builder
	straddles := false
	for _, f := range c.fragments {
		if f.speaker != realtime.SpeakerAssistant || !f.at.After(start) {
			continue
		}
		timed := to > 0 && f.endMS > 0
		switch {
		case timed && f.startMS >= to || !timed && f.at.After(end):
			after.WriteString(f.text)
			if timed && a.startMS == nil {
				a.startMS = &f.startMS
			}
		case timed && f.endMS <= from: // it only arrived late
		default:
			before.WriteString(f.text)
			straddles = straddles || timed && f.endMS > to
		}
	}
	a.text = strings.TrimSpace(after.String())
	early := strings.TrimSpace(before.String())
	a.overlaps = early != "" && (straddles || !sentenceEnd.MatchString(early) || decisive(early))
	return a
}

// vendorError is a refused create's reply, or nil.
func (c liveCreate) vendorError() *liveVendorError {
	if c.reply == nil || c.reply.Status == http.StatusCreated {
		return nil
	}
	return &liveVendorError{Type: c.reply.Type, Code: c.reply.Code, Param: c.reply.Param, Message: c.reply.Message}
}

// maybeOpenAtVendor: the vendor may have started, or kept, a session this
// side could not close: no usable reply or no start after a 201, or a
// session that ended with neither its usage nor a vendor close reason. An
// answer to session.close without usage looks like no answer here.
func (c liveCreate) maybeOpenAtVendor() bool {
	if !c.readyAt.IsZero() {
		vendorClosed := c.closeFailure != nil && c.closeFailure.Code != "transport_closed"
		return !c.usage.Confirmed && !vendorClosed
	}
	return c.reply != nil && c.reply.Status == http.StatusCreated || c.failure != nil && c.failure.Reason == realtime.ReasonBillingUncertain
}

func (c liveCreate) result() string {
	switch {
	case c.doneAt.IsZero():
		return "open"
	case c.failure != nil:
		return "not started: " + c.failure.Reason + "/" + c.failure.Code
	case c.closeFailure != nil:
		return c.closeFailure.Reason + "/" + c.closeFailure.Code
	case !c.usage.Confirmed:
		return "close not confirmed"
	}
	return "closed"
}

// liveAdapter puts the guard in front of the real adapter.
type liveAdapter struct {
	*gptlive.Adapter
	guard *liveGuard
}

func (a liveAdapter) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	c, err := a.guard.admit(ctx, req)
	if err != nil {
		return nil, err
	}
	s, err := a.Adapter.Open(context.WithValue(ctx, liveCreateKey{}, c), req, liveSink{next: sink, guard: a.guard, c: c})
	if err != nil {
		var f *realtime.Failure
		if errors.As(err, &f) {
			err = maskFailure(a.guard.secrets, f)
		}
		a.guard.opened(c, nil, err)
		return nil, err
	}
	ls := &liveSession{Session: s, guard: a.guard, c: c}
	a.guard.opened(c, ls, nil)
	return ls, nil
}

// maskFailure returns f with its code masked. The capture copies vendor
// codes into failures, so liveAdapter, liveSession and liveSink pass each
// one through here before the bridge, a log or the report sees it.
func maskFailure(secrets *gptlive.LiveSecrets, f *realtime.Failure) *realtime.Failure {
	if f == nil {
		return nil
	}
	return &realtime.Failure{Reason: f.Reason, Retryable: f.Retryable, Code: secrets.Mask(f.Code)}
}

type liveSession struct {
	realtime.Session
	guard *liveGuard
	c     *liveCreate
}

func (s *liveSession) WriteAudio(p realtime.Packet) bool {
	ok := s.Session.WriteAudio(p)
	if ok {
		s.guard.mu.Lock()
		s.c.in++
		s.c.lastIn = time.Now()
		s.guard.mu.Unlock()
	}
	return ok
}

func (s *liveSession) WriteVideo(p realtime.Packet) bool {
	ok := s.Session.WriteVideo(p)
	s.guard.mu.Lock()
	s.c.video.wrote(p, ok, s.guard.cardOf)
	s.guard.mu.Unlock()
	return ok
}

func (s *liveSession) Result() realtime.Result {
	result := s.Session.Result()
	result.Failure = maskFailure(s.guard.secrets, result.Failure)
	return result
}

func (s *liveSession) Close() {
	s.guard.mu.Lock()
	if s.c.closeAt.IsZero() {
		s.c.closeAt = time.Now()
	}
	s.guard.mu.Unlock()
	s.Session.Close()
}

type liveSink struct {
	next  realtime.Sink
	guard *liveGuard
	c     *liveCreate
}

func (s liveSink) Audio(scope realtime.Scope, p realtime.Packet) {
	s.guard.mu.Lock()
	s.c.out = append(s.c.out, liveOut{at: time.Now(), size: len(p.Payload)})
	s.guard.mu.Unlock()
	s.next.Audio(scope, p)
}

func (s liveSink) KeyframeRequest(scope realtime.Scope) {
	s.guard.mu.Lock()
	s.c.video.keyframeRequests++
	s.guard.mu.Unlock()
	s.next.KeyframeRequest(scope)
}

func (s liveSink) Event(scope realtime.Scope, e realtime.Event) {
	e.Warning, e.Failure = s.guard.secrets.Mask(e.Warning), maskFailure(s.guard.secrets, e.Failure)
	e.ProviderSessionID = s.guard.secrets.Mask(e.ProviderSessionID)
	s.guard.mu.Lock()
	switch e.Kind {
	case realtime.EventReady:
		s.c.providerID = e.ProviderSessionID
	case realtime.EventTranscript:
		s.c.fragments = append(s.c.fragments, liveFragment{at: time.Now(), speaker: e.Transcript.Speaker, text: e.Transcript.Text,
			startMS: e.Transcript.StartMS, endMS: e.Transcript.EndMS})
	case realtime.EventUsage:
		if e.Usage != nil {
			s.c.usage = *e.Usage
		}
	case realtime.EventWarning:
		s.c.warnings = append(s.c.warnings, e.Warning)
	}
	s.guard.mu.Unlock()
	s.next.Event(scope, e)
}

// cost sums the creates per scenario.
func (g *liveGuard) cost() (liveCost, []liveCreateReport) {
	creates := g.snapshot()
	cost := liveCost{Creates: len(creates), PerScenario: map[string]*liveScenarioCost{}}
	reports := make([]liveCreateReport, 0, len(creates))
	for i := range creates {
		c := &creates[i]
		end := c.doneAt
		if end.IsZero() {
			end = time.Now()
		}
		seconds := end.Sub(c.openAt).Seconds()
		sc := cost.PerScenario[c.scenario]
		if sc == nil {
			sc = &liveScenarioCost{}
			cost.PerScenario[c.scenario] = sc
		}
		sc.Creates++
		sc.SessionSeconds += seconds
		sc.VendorUsageSeconds += c.usage.Seconds
		cost.SessionSecondsTotal += seconds
		cost.VendorUsageSecondsTotal += c.usage.Seconds
		if c.usage.Confirmed {
			cost.UsageConfirmed++
		}
		rep := liveCreateReport{Scenario: c.scenario, Generation: c.generation, Epoch: c.epoch, ProviderSessionID: c.providerID,
			At: c.openAt.UTC(), HeldMS: liveMS(c.held), SessionSeconds: seconds, VendorUsageSeconds: c.usage.Seconds, UsageConfirmed: c.usage.Confirmed,
			CallerPacketsToModel: c.in, ModelPacketsOut: len(c.out), Warnings: c.warnings, Result: c.result()}
		rep.HistoryItems, rep.HistoryHasFact = historyFact(c.history)
		if c.reply != nil {
			rep.HTTPStatus, rep.CreateMS = c.reply.Status, liveMS(c.reply.Elapsed)
		}
		if !c.readyAt.IsZero() {
			rep.OpenToReadyMS = liveMS(c.readyAt.Sub(c.openAt))
		}
		if c.failure != nil {
			rep.OpenFailure = c.failure.Reason + "/" + c.failure.Code
		}
		rep.VendorError = c.vendorError()
		if rep.MaybeOpenAtVendor = c.maybeOpenAtVendor(); rep.MaybeOpenAtVendor {
			cost.MaybeOpenAtVendor++
		}
		reports = append(reports, rep)
	}
	return cost, reports
}

// The report. Durations are milliseconds; a nil value was not observed.
type liveReport struct {
	Mode           string              `json:"mode"`
	Adapter        string              `json:"adapter"`
	Model          string              `json:"model"`
	Endpoint       string              `json:"endpoint"`
	StartedAt      time.Time           `json:"started_at"`
	FinishedAt     time.Time           `json:"finished_at"`
	WallSeconds    float64             `json:"wall_seconds"`
	Outcome        string              `json:"outcome"`
	Steps          []liveStep          `json:"steps"`
	GuardTripped   string              `json:"guard_tripped,omitempty"`
	Limits         liveLimitsReport    `json:"limits"`
	CreateContract liveContract        `json:"create_contract"`
	Tenure         *liveTurn           `json:"tenure"`
	PlannedMove    *liveMoveReport     `json:"planned_move"`
	CrashTakeover  *liveTakeoverReport `json:"crash_takeover"`
	DirectBaseline *liveDirectReport   `json:"direct_baseline"`
	Video          []*liveCardStep     `json:"video,omitempty"` // the video scenarios, which leave the four above null
	Cost           liveCost            `json:"cost"`
	Creates        []liveCreateReport  `json:"creates"`
	NotObservable  []string            `json:"not_observable"`
}

type liveStep struct {
	Name   string `json:"name"`
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
}

type liveLimitsReport struct {
	MaxCreates  int     `json:"max_creates"`
	SessionCapS float64 `json:"session_cap_s"`
	RunCapS     float64 `json:"run_cap_s"`
}

type liveContract struct {
	DelegationSent    string           `json:"delegation_sent"`
	FakeSawDelegation string           `json:"fake_saw_delegation,omitempty"`
	HTTPStatus        int              `json:"http_status"`
	CreateMS          int64            `json:"create_ms"`
	SessionStarted    bool             `json:"session_started"`
	ProviderSessionID string           `json:"provider_session_id,omitempty"`
	AnswerPaths       []string         `json:"answer_paths"` // kinds of ICE candidate, never an address
	FailureReason     string           `json:"failure_reason,omitempty"`
	FailureCode       string           `json:"failure_code,omitempty"`
	VendorError       *liveVendorError `json:"vendor_error,omitempty"`
}

type liveVendorError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Param   string `json:"param"`
	Message string `json:"message"`
}

type liveTurn struct {
	create     *liveCreate
	start, end time.Time // of the caller's speech

	Generation               uint64 `json:"generation"`
	ProviderSessionID        string `json:"provider_session_id"`
	SpeechMS                 int64  `json:"caller_speech_ms"`
	ToFirstModelAudioMS      *int64 `json:"to_first_model_packet_ms"`
	ToFirstModelSpeechMS     *int64 `json:"to_first_model_speech_packet_ms"`
	ToFirstAudioAtCallerMS   *int64 `json:"to_first_audio_at_caller_ms,omitempty"`
	ToFirstTranscriptMS      *int64 `json:"to_first_assistant_transcript_ms"`
	ModelPacketsDuringSpeech int    `json:"model_packets_during_caller_speech"`
	UserTranscript           string `json:"user_transcript"`
	AssistantTranscript      string `json:"assistant_transcript"`
	// AnswerTranscript is the part that starts after the caller stopped.
	AnswerTranscript string `json:"assistant_transcript_after_caller"`
	AnswerOverlaps   bool   `json:"answer_overlaps_caller"`
	CallerEndMS      *int64 `json:"vendor_caller_end_ms"` // on the session's clock, as AnswerStartMS
	AnswerStartMS    *int64 `json:"vendor_answer_start_ms"`
}

type liveMoveReport struct {
	FactDurable bool `json:"fact_durable_before_move"`
	liveMoveTiming
	HistoryItemsSent int       `json:"history_items_sent"`
	HistoryHasFact   bool      `json:"history_has_fact"`
	Turn             *liveTurn `json:"ask"`
	RecallTeal       bool      `json:"recall_teal"`
}

type liveMoveTiming struct {
	MoveToCreateMS  int64 `json:"move_start_to_create_ms"`
	CreateToReadyMS int64 `json:"create_to_ready_ms"`
}

type liveTakeoverReport struct {
	Tenure      *liveTurn `json:"tenure"`
	FactDurable bool      `json:"fact_durable_before_kill"`
	liveTakeoverTiming
	HistoryItemsSent int       `json:"history_items_sent"`
	HistoryHasFact   bool      `json:"history_has_fact"`
	Turn             *liveTurn `json:"ask"`
	RecallTeal       bool      `json:"recall_teal"`
}

type liveTakeoverTiming struct {
	ResumeKind        string     `json:"resume_kind"`
	KillToResumedMS   int64      `json:"kill_to_resumed_ms"`
	ResumedToCreateMS int64      `json:"takeover_wait_resumed_to_create_ms"`
	CreateToReadyMS   int64      `json:"create_to_ready_ms"`
	OldLeg            liveOldLeg `json:"old_leg"`
}

// liveOldLeg is what this side saw of the crashed owner's model session.
type liveOldLeg struct {
	LastCallerAudioAfterKillMS *int64 `json:"last_caller_packet_to_model_after_kill_ms"`
	LastModelAudioAfterKillMS  *int64 `json:"last_model_packet_after_kill_ms"`
	CloseCalledAfterKillMS     *int64 `json:"close_called_after_kill_ms"`
	EndedAfterKillMS           *int64 `json:"ended_after_kill_ms"`
	// LocalOverlapMS is the old session's end minus the new create; a
	// negative value means no overlap on this side.
	LocalOverlapMS int64  `json:"local_overlap_ms"`
	CloseConfirmed bool   `json:"close_confirmed_with_usage"`
	CloseResult    string `json:"close_result"`
}

type liveDirectReport struct {
	CreateToReadyMS int64     `json:"create_to_ready_ms"`
	Turn            *liveTurn `json:"turn"`
}

type liveCost struct {
	Creates                 int                          `json:"creates"`
	SessionSecondsTotal     float64                      `json:"session_seconds_total"`
	VendorUsageSecondsTotal float64                      `json:"vendor_usage_seconds_total"`
	UsageConfirmed          int                          `json:"sessions_with_vendor_usage"`
	MaybeOpenAtVendor       int                          `json:"sessions_maybe_open_at_vendor"`
	PerScenario             map[string]*liveScenarioCost `json:"per_scenario"`
}

type liveScenarioCost struct {
	Creates            int     `json:"creates"`
	SessionSeconds     float64 `json:"session_seconds"`
	VendorUsageSeconds float64 `json:"vendor_usage_seconds"`
}

type liveCreateReport struct {
	Scenario             string           `json:"scenario"`
	Generation           uint64           `json:"generation"`
	Epoch                uint64           `json:"epoch"`
	HTTPStatus           int              `json:"http_status"`
	CreateMS             int64            `json:"create_ms"`
	At                   time.Time        `json:"at"`
	HeldMS               int64            `json:"held_for_previous_close_ms"` // before the create; part of any "to create" time
	OpenToReadyMS        int64            `json:"open_to_ready_ms"`
	OpenFailure          string           `json:"open_failure,omitempty"`
	VendorError          *liveVendorError `json:"vendor_error,omitempty"`
	ProviderSessionID    string           `json:"provider_session_id,omitempty"`
	HistoryItems         int              `json:"history_items"`
	HistoryHasFact       bool             `json:"history_has_fact"`
	CallerPacketsToModel int              `json:"caller_packets_to_model"`
	ModelPacketsOut      int              `json:"model_packets_out"`
	SessionSeconds       float64          `json:"session_seconds"`
	VendorUsageSeconds   float64          `json:"vendor_usage_seconds"`
	UsageConfirmed       bool             `json:"vendor_usage_confirmed"`
	MaybeOpenAtVendor    bool             `json:"maybe_open_at_vendor"`
	Warnings             []string         `json:"warnings,omitempty"`
	Result               string           `json:"result"`
}

func (r liveReport) text() string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	p("Relais model live check (%s mode, %s, %s)", r.Mode, r.Adapter, r.Model)
	p("outcome: %s; wall %.1f s; guard: %s", r.Outcome, r.WallSeconds, or(r.GuardTripped, "not tripped"))
	for _, s := range r.Steps {
		p("step %s: %s%s", s.Name, s.Result, strings.TrimSuffix(": "+s.Detail, ": "))
	}
	k := r.CreateContract
	p("1 create contract: delegation=%s http=%d create=%d ms started=%v session=%s; answer offers paths %q", k.DelegationSent, k.HTTPStatus, k.CreateMS, k.SessionStarted, k.ProviderSessionID, k.AnswerPaths)
	if k.FailureReason != "" {
		p("  failure: %s/%s", k.FailureReason, k.FailureCode)
	}
	for i, c := range r.Creates {
		if e := c.VendorError; e != nil {
			p("  create %d (%s) refused: http=%d type=%q code=%q param=%q message=%q", i+1, c.Scenario, c.HTTPStatus, e.Type, e.Code, e.Param, e.Message)
		}
	}
	turn := func(name string, t *liveTurn) {
		if t == nil {
			p("%s: not reached", name)
			return
		}
		p("%s: speech %d ms; first model packet %s, speech packet %s, at caller %s, transcript %s", name, t.SpeechMS,
			msText(t.ToFirstModelAudioMS), msText(t.ToFirstModelSpeechMS), msText(t.ToFirstAudioAtCallerMS), msText(t.ToFirstTranscriptMS))
		p("  user: %q", t.UserTranscript)
		p("  assistant: %q", t.AssistantTranscript)
	}
	oldLeg := func(o liveOldLeg) {
		p("  old leg after kill: last caller packet %s, last model packet %s, close %s, ended %s, local overlap %d ms, result %s, usage confirmed %v",
			msText(o.LastCallerAudioAfterKillMS), msText(o.LastModelAudioAfterKillMS), msText(o.CloseCalledAfterKillMS), msText(o.EndedAfterKillMS), o.LocalOverlapMS, o.CloseResult, o.CloseConfirmed)
	}
	for i, s := range r.Video {
		p("%d %s", i+2, s.text())
		if s.Takeover != nil {
			oldLeg(s.Takeover.OldLeg)
		}
		turn("  question", s.Turn)
	}
	if r.Video == nil {
		turn("2 tenure", r.Tenure)
	}
	if m := r.PlannedMove; m != nil {
		p("3 planned move: fact durable=%v; move->create %d ms, create->ready %d ms; history %d items, fact=%v; recall teal=%v",
			m.FactDurable, m.MoveToCreateMS, m.CreateToReadyMS, m.HistoryItemsSent, m.HistoryHasFact, m.RecallTeal)
		turn("  ask", m.Turn)
	}
	if c := r.CrashTakeover; c != nil {
		turn("4 takeover tenure", c.Tenure)
		p("4 crash takeover: fact durable=%v; kill->resumed %d ms, resumed->create %d ms, create->ready %d ms; history %d items, fact=%v; recall teal=%v",
			c.FactDurable, c.KillToResumedMS, c.ResumedToCreateMS, c.CreateToReadyMS, c.HistoryItemsSent, c.HistoryHasFact, c.RecallTeal)
		turn("  ask", c.Turn)
		oldLeg(c.OldLeg)
	}
	if d := r.DirectBaseline; d != nil {
		p("5 direct baseline: create->ready %d ms", d.CreateToReadyMS)
		turn("  turn", d.Turn)
	}
	p("6 cost: %d creates, %.1f model-session s measured here, %.1f s vendor usage (%d sessions reported usage)",
		r.Cost.Creates, r.Cost.SessionSecondsTotal, r.Cost.VendorUsageSecondsTotal, r.Cost.UsageConfirmed)
	for _, name := range slices.Sorted(maps.Keys(r.Cost.PerScenario)) {
		s := r.Cost.PerScenario[name]
		p("  %s: %d creates, %.1f s measured, %.1f s vendor", name, s.Creates, s.SessionSeconds, s.VendorUsageSeconds)
	}
	for i, c := range r.Creates {
		if c.MaybeOpenAtVendor {
			p("  WARNING: create %d at %s UTC (%s, session %s) may still be open and billed at the vendor (%s); check its dashboard", i+1, c.At.Format(time.TimeOnly), c.Scenario, or(c.ProviderSessionID, "unknown"), c.Result)
		}
	}
	p("not observable: %s", strings.Join(r.NotObservable, "; "))
	return b.String()
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func msText(v *int64) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%d ms", *v)
}

func liveMS(d time.Duration) int64 { return d.Milliseconds() }

// relMS is at minus base in milliseconds, or nil when at was never seen.
func relMS(at, base time.Time) *int64 {
	if at.IsZero() {
		return nil
	}
	v := at.Sub(base).Milliseconds()
	return &v
}
