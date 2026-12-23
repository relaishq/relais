//go:build modellive

package callharness

// The realtime model bridge's live check (ADR 0021, #798): one small paid
// run against the OpenAI GPT-Live API, and its rehearsal on the loopback
// fake. Built only with the modellive tag, so CI never builds it; run it
// with scripts/dev/model-live-check.sh. Five scenarios: the create contract,
// one tenure through Relais, a planned move, a crash takeover and the
// adapter opened directly. Spend guards live here, in code: a create cap, a
// per-session cap and a whole-run cap; any hit closes every model session
// and fails the run.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	liveOrigin    = "https://api.openai.com"

	liveFact = "My favorite color is teal. Please remember it."
	liveAsk  = "What is my favorite color?"
	liveWord = "teal"
	// liveInstructions makes the model repeat the fact, so the assistant
	// transcript carries it into history even without input transcripts.
	liveInstructions = "You are a voice assistant in an automated test call. Answer in one short sentence. " +
		"When the caller tells you a fact, confirm it by repeating it. When the caller asks about an earlier fact, answer with it."
	// liveVendor bounds a session the vendor keeps after a lost close.
	liveVendor = `{"idle_timeout_s":60}`

	liveFrame = 20 * time.Millisecond
	// liveSilentBytes: an Opus packet this small carries silence or comfort
	// noise, not speech (an assumption about the vendor's encoder).
	liveSilentBytes = 12
	// liveQuiet ends a model turn: no speech packet for this long.
	liveQuiet = 1500 * time.Millisecond
)

// liveLimits are the spend guards.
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
	errGuardOpen  = realtime.NewFailure(realtime.ReasonRejected, "live_check_guard")
)

// TestModelLiveCheck runs the five scenarios in the mode the wrapper script
// chose and writes the report. It skips unless the script set the mode.
func TestModelLiveCheck(t *testing.T) {
	mode := os.Getenv(liveModeEnv)
	if mode == "" {
		t.Skip("run with scripts/dev/model-live-check.sh")
	}
	dir := os.Getenv(liveReportEnv)
	require.NotEmpty(t, dir, liveReportEnv)
	var r *liveRun
	switch mode {
	case "live":
		key := realtime.NewKey(os.Getenv(liveKeyEnv))
		require.NoError(t, os.Unsetenv(liveKeyEnv))
		require.False(t, key.Empty(), liveKeyEnv+" is required in live mode")
		endpoint, err := realtime.ParseEndpoint(liveOrigin)
		require.NoError(t, err)
		r = newLiveRun(t, endpoint, key, paidLimits, nil)
	case "fake":
		require.Empty(t, os.Getenv(liveKeyEnv), "fake mode never holds a vendor key")
		r = newFakeLiveRun(t, paidLimits, true)
	default:
		t.Fatalf("%s=%q: want fake or live", liveModeEnv, mode)
	}
	err := r.run()
	require.NoError(t, r.write(dir, err))
	require.NoError(t, err)
	if r.fake != nil {
		r.checkFake(t)
	}
}

// TestModelLiveGuards shows each spend guard failing a fake-mode run with
// every model session closed. It never uses a vendor key.
func TestModelLiveGuards(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits liveLimits
		speaks bool
		want   error
	}{
		{"session cap", liveLimits{creates: 8, session: 3 * time.Second, run: 2 * time.Minute}, false, errSessionCap},
		{"create cap", liveLimits{creates: 1, session: 90 * time.Second, run: 2 * time.Minute}, true, errCreateCap},
		{"run cap", liveLimits{creates: 8, session: 90 * time.Second, run: 5 * time.Second}, false, errRunCap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFakeLiveRun(t, tc.limits, tc.speaks)
			runErr := r.run()
			require.ErrorIs(t, runErr, tc.want)
			dir := t.TempDir()
			require.NoError(t, r.write(dir, runErr))
			raw, err := os.ReadFile(filepath.Join(dir, "report.json"))
			require.NoError(t, err)
			var rep liveReport
			require.NoError(t, json.Unmarshal(raw, &rep))
			require.Contains(t, rep.GuardTripped, tc.want.Error())
			creates := r.guard.snapshot()
			require.NotEmpty(t, creates)
			require.LessOrEqual(t, len(creates), tc.limits.creates)
			require.Equal(t, len(creates), r.fake.Requests(), "the guard counts every create it let through")
			started := 0
			for _, c := range creates {
				require.False(t, c.doneAt.IsZero(), "every model session ended")
				if !c.readyAt.IsZero() {
					started++
				}
			}
			require.Equal(t, started, r.fake.CloseRequests(), "every started model session got session.close")
			t.Logf("LIVE_GUARD %s: run failed with %q; report guard_tripped=%q; creates=%d session.close=%d", tc.name, runErr, rep.GuardTripped, len(creates), r.fake.CloseRequests())
		})
	}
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
	rep   liveReport
}

type fakeTurn struct {
	speech      [][]byte
	transcripts []gptlivefake.Transcript
}

func newLiveRun(t *testing.T, endpoint realtime.Endpoint, key realtime.Key, limits liveLimits, fake *gptlivefake.Server) *liveRun {
	t.Helper()
	a, err := gptlive.New(gptlive.Config{Endpoint: endpoint, Key: key})
	require.NoError(t, err)
	r := &liveRun{t: t, fake: fake}
	r.guard = newLiveGuard(limits)
	a.CaptureCreateReplies(r.guard.reply)
	r.adapter = liveAdapter{Adapter: a, guard: r.guard}
	r.fact, r.ask, r.silence = liveClips(t)
	mode := "live"
	if fake != nil {
		mode = "fake"
	}
	r.rep = liveReport{Mode: mode, Model: gptlive.DefaultModel, Adapter: gptlive.Name, Endpoint: endpoint.URL(""),
		Limits: liveLimitsReport{MaxCreates: limits.creates, SessionCapS: limits.session.Seconds(), RunCapS: limits.run.Seconds()}}
	return r
}

// newFakeLiveRun starts the loopback fake. A speaking fake answers each
// caller turn with voiced Opus and transcripts; the recall answer names the
// fact, so the check's recall path runs. A silent fake never speaks.
func newFakeLiveRun(t *testing.T, limits liveLimits, speaks bool) *liveRun {
	t.Helper()
	turns := make(chan fakeTurn, 1)
	stop := make(chan struct{})
	var mu sync.Mutex
	pending := map[int][]gptlivefake.Transcript{}
	opts := gptlivefake.Options{Key: modelTestKey, OutputInterval: liveFrame, UsageSeconds: 15}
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
	fake, err := gptlivefake.New(opts)
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	t.Cleanup(func() { close(stop) })
	endpoint, err := realtime.LoopbackTestEndpoint(fake.URL)
	require.NoError(t, err)
	r := newLiveRun(t, endpoint, realtime.NewKey(modelTestKey), limits, fake)
	if speaks {
		r.turns = turns
	}
	return r
}

// run runs every scenario in order and stops at the first error. Every
// model session is closed before it returns.
func (r *liveRun) run() (err error) {
	r.rep.StartedAt = time.Now().UTC()
	ctx := r.guard.start()
	defer func() {
		r.guard.closeAll()
		r.guard.stop()
		r.rep.FinishedAt = time.Now().UTC()
		r.rep.WallSeconds = r.rep.FinishedAt.Sub(r.rep.StartedAt).Seconds()
	}()
	if err := r.moveScenarios(ctx); err != nil {
		return err
	}
	if err := r.takeoverScenario(ctx); err != nil {
		return err
	}
	return r.directScenario(ctx)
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
	factory := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: actor,
		Model: &agenthost.ModelBridge{Adapter: r.adapter, Instructions: liveInstructions, Vendor: json.RawMessage(liveVendor)}})
	h, err := Start(Options{Relay: true, SplitCheckpoints: true, Workers: 2, SessionStore: store, LeaseRenewInterval: 200 * time.Millisecond, RelayBuffer: buffer,
		Agent: func(string) mediaworker.AgentConfig {
			return mediaworker.AgentConfig{Factory: factory, Registrations: map[string]legacy.Factory{"model/v1": factory}, ModelBridge: liveBudget}
		}})
	return h, store, err
}

// dial places a call on worker 0 and starts its microphone: silence until
// a turn, as a browser would send.
func (r *liveRun) dial(ctx context.Context, h *Harness) (*Call, string, *liveMic, error) {
	call, err := h.Dial(ctx, CallOptions{Worker: 0, RecordAudioHashes: true})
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
	h, store, err := r.harness(nil, nil)
	if err != nil {
		return err
	}
	defer func() { _ = h.Close() }()
	r.guard.setScenario("tenure")
	call, id, mic, err := r.dial(ctx, h)
	if err != nil {
		return err
	}
	defer mic.stop()
	_, err = r.guard.waitReady(ctx, "tenure")
	r.rep.CreateContract = r.contract()
	if err != nil {
		return fmt.Errorf("create contract: %w", err)
	}
	if err := sleepCtx(ctx, time.Second); err != nil {
		return err
	}
	tenure, err := r.turn(ctx, mic, "tenure", r.fact, call, r.factTurn())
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

	r.guard.setScenario("move")
	moveStart := time.Now()
	if err := call.Handover(HandoverOptions{To: 1}); err != nil {
		return fmt.Errorf("planned move: %w", err)
	}
	created, err := r.guard.waitReady(ctx, "move")
	if err != nil {
		return fmt.Errorf("planned move: %w", err)
	}
	c := r.guard.get(created)
	move.MoveToCreateMS = liveMS(c.openAt.Sub(moveStart))
	move.CreateToReadyMS = liveMS(c.readyAt.Sub(c.openAt))
	move.HistoryItemsSent, move.HistoryHasFact = historyFact(c.history)
	if err := sleepCtx(ctx, time.Second); err != nil {
		return err
	}
	move.Turn, err = r.turn(ctx, mic, "move", r.ask, call, r.recallTurn())
	if err != nil {
		return err
	}
	move.RecallTeal = strings.Contains(strings.ToLower(move.Turn.AssistantTranscript), liveWord)
	return nil
}

// takeoverScenario: a tenure that makes the fact durable, then the owning
// worker dies (the crash gate's in-process kill) and another takes over.
func (r *liveRun) takeoverScenario(ctx context.Context) error {
	defer workerprobe.Enable()()
	notices := make(chan agent.ResumeNotice, 4)
	h, store, err := r.harness(notices, &relay.BufferConfig{Window: 20 * time.Second})
	if err != nil {
		return err
	}
	defer func() { _ = h.Close() }()
	rep := &liveTakeoverReport{}
	r.rep.CrashTakeover = rep
	r.guard.setScenario("takeover_tenure")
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
	if rep.Tenure, err = r.turn(ctx, mic, "takeover_tenure", r.fact, call, r.factTurn()); err != nil {
		return err
	}
	if rep.FactDurable, err = durableFact(ctx, store, id); err != nil {
		return err
	}

	r.guard.setScenario("takeover")
	killed := time.Now()
	if err := h.Kill(0); err != nil {
		return fmt.Errorf("kill: %w", err)
	}
	var notice agent.ResumeNotice
	select {
	case notice = <-notices:
	case <-time.After(30 * time.Second):
		return errors.New("live check: no takeover within 30 s")
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	resumed := time.Now()
	rep.ResumeKind = fmt.Sprint(notice.Kind)
	rep.KillToResumedMS = liveMS(resumed.Sub(killed))
	created, err := r.guard.waitReady(ctx, "takeover")
	if err != nil {
		return fmt.Errorf("takeover: %w", err)
	}
	c := r.guard.get(created)
	rep.ResumedToCreateMS = liveMS(c.openAt.Sub(resumed))
	rep.CreateToReadyMS = liveMS(c.readyAt.Sub(c.openAt))
	rep.HistoryItemsSent, rep.HistoryHasFact = historyFact(c.history)
	if err := sleepCtx(ctx, time.Second); err != nil {
		return err
	}
	if rep.Turn, err = r.turn(ctx, mic, "takeover", r.ask, call, r.recallTurn()); err != nil {
		return err
	}
	rep.RecallTeal = strings.Contains(strings.ToLower(rep.Turn.AssistantTranscript), liveWord)
	o := r.guard.get(old)
	rep.OldLeg = liveOldLeg{
		LastCallerAudioAfterKillMS: relMS(o.lastIn, killed),
		LastModelAudioAfterKillMS:  relMS(o.lastOut(), killed),
		CloseCalledAfterKillMS:     relMS(o.closeAt, killed),
		EndedAfterKillMS:           relMS(o.doneAt, killed),
		LocalOverlapMS:             liveMS(o.doneAt.Sub(c.openAt)),
		CloseConfirmed:             o.usage.Confirmed,
		CloseResult:                o.result(),
	}
	return nil
}

// directScenario opens the same adapter with no worker and plays the same
// fact, for a latency baseline.
func (r *liveRun) directScenario(ctx context.Context) error {
	r.guard.setScenario("direct")
	s, err := r.adapter.Open(ctx, realtime.OpenRequest{Scope: realtime.Scope{Call: "live-check-direct", Epoch: 1, Generation: 1},
		Instructions: liveInstructions, Vendor: json.RawMessage(liveVendor)}, nopSink{})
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
	turn, err := r.turn(ctx, mic, "direct", r.fact, nil, r.factTurn())
	r.rep.DirectBaseline = &liveDirectReport{Turn: turn}
	if created != nil {
		c := r.guard.get(created)
		r.rep.DirectBaseline.CreateToReadyMS = liveMS(c.readyAt.Sub(c.openAt))
	}
	return err
}

func (r *liveRun) factTurn() fakeTurn {
	return fakeTurn{speech: r.fact[:min(50, len(r.fact))], transcripts: []gptlivefake.Transcript{
		{Delta: liveFact, StartMS: 0, EndMS: 2800},
		{Output: true, Delta: "Got it, your favorite color is teal.", StartMS: 3000, EndMS: 4500},
	}}
}

func (r *liveRun) recallTurn() fakeTurn {
	return fakeTurn{speech: r.ask[:min(50, len(r.ask))], transcripts: []gptlivefake.Transcript{
		{Delta: liveAsk, StartMS: 0, EndMS: 1500},
		{Output: true, Delta: "Your favorite color is teal.", StartMS: 1700, EndMS: 3000},
	}}
}

// turn plays one caller utterance and measures the model's answer on the
// scenario's live model session: from the end of caller speech to the
// first model packet at the worker (and, through Relais, at the caller).
func (r *liveRun) turn(ctx context.Context, mic *liveMic, scenario string, speech [][]byte, caller *Call, fake fakeTurn) (*liveTurn, error) {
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
			last := r.guard.get(c).lastSpeech()
			return last.After(end) && time.Since(last) > liveQuiet
		}); err != nil && !errors.Is(err, errLiveTimeout) {
			return nil, err
		}
		// Transcripts trail the audio.
		if err := liveWait(ctx, 5*time.Second, func() bool {
			pollCaller()
			last := r.guard.get(c).lastAssistant(start)
			return !last.IsZero() && time.Since(last) > time.Second
		}); err != nil && !errors.Is(err, errLiveTimeout) {
			return nil, err
		}
	}
	s := r.guard.get(c)
	turn := &liveTurn{Generation: s.generation, ProviderSessionID: s.providerID, SpeechMS: liveMS(end.Sub(start)),
		ToFirstModelAudioMS:      relMS(s.firstOut(end, 0), end),
		ToFirstModelSpeechMS:     relMS(s.firstOut(end, liveSilentBytes), end),
		ToFirstTranscriptMS:      relMS(s.firstAssistant(end), end),
		ModelPacketsDuringSpeech: s.outBetween(start, end),
		UserTranscript:           s.text(realtime.SpeakerUser, start),
		AssistantTranscript:      s.text(realtime.SpeakerAssistant, start)}
	if caller != nil {
		turn.ToFirstAudioAtCallerMS = relMS(callerAt, end)
	}
	return turn, nil
}

// contract reads the create contract from the run's first create.
func (r *liveRun) contract() liveContract {
	creates := r.guard.snapshot()
	k := liveContract{DelegationSent: "hosted"} // the adapter sends it on every create
	if len(creates) == 0 {
		return k
	}
	c := creates[0]
	k.SessionStarted = !c.readyAt.IsZero()
	k.ProviderSessionID = c.providerID
	if c.reply != nil {
		k.HTTPStatus = c.reply.Status
		k.CreateMS = liveMS(c.reply.Elapsed)
		if c.reply.Status != 201 {
			k.VendorError = &liveVendorError{Type: c.reply.Type, Code: c.reply.Code, Param: c.reply.Param, Message: c.reply.Message}
		}
	}
	if c.failure != nil {
		k.FailureReason, k.FailureCode = c.failure.Reason, c.failure.Code
	}
	if r.fake != nil && len(r.fake.Creates()) > 0 {
		k.FakeSawDelegation = r.fake.Creates()[0].Delegation
	}
	return k
}

// checkFake holds a fake-mode run to every field the paid run must fill.
func (r *liveRun) checkFake(t *testing.T) {
	rep := r.rep
	require.Equal(t, 201, rep.CreateContract.HTTPStatus)
	require.True(t, rep.CreateContract.SessionStarted)
	require.Equal(t, "hosted", rep.CreateContract.FakeSawDelegation)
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

// write records the report as JSON and short text in dir.
func (r *liveRun) write(dir string, runErr error) error {
	r.rep.Outcome = "ok"
	if runErr != nil {
		r.rep.Outcome = runErr.Error()
	}
	if err := r.guard.err(); err != nil {
		r.rep.GuardTripped = err.Error()
	}
	if r.rep.CreateContract.DelegationSent == "" {
		r.rep.CreateContract = r.contract()
	}
	r.rep.Cost, r.rep.Creates = r.guard.cost()
	r.rep.NotObservable = []string{
		"vendor-side billing start and end of each session; vendor usage is only what session.closed reports",
		"whether the vendor kept the crashed owner's session alive after our side stopped: the in-process kill closes it with session.close, which a real SIGKILL would not send",
		"time from first model packet at the worker to audible playout in a browser; the Pion caller does not decode",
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
func liveClips(t *testing.T) (fact, ask, silence [][]byte) {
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
	return say("fact", liveFact), say("ask", liveAsk), encode("silence", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono", "-t", "1")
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
	limits liveLimits
	cancel context.CancelCauseFunc
	timer  *time.Timer

	// inflight counts Opens between admit and opened; closeAll waits for
	// them, so a session that starts during a trip is closed too.
	inflight sync.WaitGroup

	mu       sync.Mutex
	scenario string
	creates  []*liveCreate
	tripped  error
	closed   bool // closeAll ran: no further create is admitted
}

// liveCreate is one model create and its session. Guarded by liveGuard.mu.
type liveCreate struct {
	scenario          string
	generation, epoch uint64
	history           []realtime.HistoryItem
	openAt, readyAt   time.Time
	closeAt, doneAt   time.Time
	reply             *gptlive.CreateReply
	failure           *realtime.Failure
	providerID        string
	session           realtime.Session
	ended             chan struct{} // closed once doneAt and the result are recorded
	timer             *time.Timer
	in                int
	lastIn            time.Time
	out               []liveOut
	fragments         []liveFragment
	usage             realtime.Usage
	closeFailure      *realtime.Failure
}

type liveOut struct {
	at   time.Time
	size int
}

type liveFragment struct {
	at      time.Time
	speaker realtime.Speaker
	text    string
}

type liveCreateKey struct{}

func newLiveGuard(limits liveLimits) *liveGuard { return &liveGuard{limits: limits} }

// start begins the run's wall-time cap and returns the run context, which
// ends with the guard's cause when any guard trips.
func (g *liveGuard) start() context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	g.mu.Lock()
	g.cancel = cancel
	g.timer = time.AfterFunc(g.limits.run, func() { g.trip(errRunCap) })
	g.mu.Unlock()
	return ctx
}

func (g *liveGuard) stop() {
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

func (g *liveGuard) err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tripped
}

// trip records the first guard hit, ends the run context and closes every
// model session.
func (g *liveGuard) trip(cause error) {
	g.mu.Lock()
	if g.tripped != nil {
		g.mu.Unlock()
		return
	}
	g.tripped = cause
	cancel := g.cancel
	g.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
	g.closeAll()
}

// closeAll admits no further create, closes every model session
// (session.close) and waits until each one's end is recorded. Close is
// idempotent.
func (g *liveGuard) closeAll() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.inflight.Wait()
	g.mu.Lock()
	var sessions []realtime.Session
	var ended []chan struct{}
	for _, c := range g.creates {
		if c.session != nil {
			sessions = append(sessions, c.session)
			ended = append(ended, c.ended)
		}
	}
	g.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Go(s.Close)
	}
	wg.Wait()
	for _, e := range ended {
		<-e
	}
}

// admit counts a create before it is sent; past the cap it trips.
func (g *liveGuard) admit(req realtime.OpenRequest) (*liveCreate, error) {
	g.mu.Lock()
	if g.tripped != nil || g.closed {
		g.mu.Unlock()
		return nil, errGuardOpen
	}
	if len(g.creates) >= g.limits.creates {
		g.mu.Unlock()
		g.trip(fmt.Errorf("%w (%d)", errCreateCap, g.limits.creates))
		return nil, errGuardOpen
	}
	c := &liveCreate{scenario: g.scenario, generation: req.Scope.Generation, epoch: req.Scope.Epoch, history: slices.Clone(req.History), openAt: time.Now()}
	c.timer = time.AfterFunc(g.limits.session, func() {
		g.trip(fmt.Errorf("%w (%s, %s generation %d)", errSessionCap, g.limits.session, c.scenario, c.generation))
	})
	g.creates = append(g.creates, c)
	g.inflight.Add(1) // under mu: a trip's closeAll waits for this Open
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
	g.mu.Unlock()
}

// opened records an Open's outcome and watches the session's end.
func (g *liveGuard) opened(c *liveCreate, s realtime.Session, err error) {
	defer g.inflight.Done()
	g.mu.Lock()
	now := time.Now()
	if err != nil {
		c.doneAt = now
		c.timer.Stop()
		if !errors.As(err, &c.failure) {
			c.failure = realtime.NewFailure(realtime.ReasonNetwork, "open")
		}
		g.mu.Unlock()
		return
	}
	c.readyAt, c.session, c.ended = now, s, make(chan struct{})
	tripped := g.tripped != nil || g.closed
	g.mu.Unlock()
	go func() {
		defer close(c.ended)
		<-s.Done()
		result := s.Result()
		g.mu.Lock()
		c.doneAt = time.Now()
		c.timer.Stop()
		c.closeFailure = result.Failure
		if result.Usage.Confirmed || !c.usage.Confirmed {
			c.usage = result.Usage
		}
		g.mu.Unlock()
	}()
	if tripped {
		s.Close()
	}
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

func (c liveCreate) result() string {
	if c.doneAt.IsZero() {
		return "open"
	}
	if c.closeFailure != nil {
		return c.closeFailure.Reason + "/" + c.closeFailure.Code
	}
	return "closed"
}

// liveAdapter puts the guard in front of the real adapter.
type liveAdapter struct {
	*gptlive.Adapter
	guard *liveGuard
}

func (a liveAdapter) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	c, err := a.guard.admit(req)
	if err != nil {
		return nil, err
	}
	s, err := a.Adapter.Open(context.WithValue(ctx, liveCreateKey{}, c), req, liveSink{next: sink, guard: a.guard, c: c})
	if err != nil {
		a.guard.opened(c, nil, err)
		return nil, err
	}
	ls := &liveSession{Session: s, guard: a.guard, c: c}
	a.guard.opened(c, ls, nil)
	return ls, nil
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

func (s liveSink) KeyframeRequest(scope realtime.Scope) { s.next.KeyframeRequest(scope) }

func (s liveSink) Event(scope realtime.Scope, e realtime.Event) {
	s.guard.mu.Lock()
	switch e.Kind {
	case realtime.EventReady:
		s.c.providerID = e.ProviderSessionID
	case realtime.EventTranscript:
		s.c.fragments = append(s.c.fragments, liveFragment{at: time.Now(), speaker: e.Transcript.Speaker, text: e.Transcript.Text})
	case realtime.EventUsage:
		if e.Usage != nil {
			s.c.usage = *e.Usage
		}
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
			SessionSeconds: seconds, VendorUsageSeconds: c.usage.Seconds, UsageConfirmed: c.usage.Confirmed,
			CallerPacketsToModel: c.in, ModelPacketsOut: len(c.out), Result: c.result()}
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
	GuardTripped   string              `json:"guard_tripped,omitempty"`
	Limits         liveLimitsReport    `json:"limits"`
	CreateContract liveContract        `json:"create_contract"`
	Tenure         *liveTurn           `json:"tenure"`
	PlannedMove    *liveMoveReport     `json:"planned_move"`
	CrashTakeover  *liveTakeoverReport `json:"crash_takeover"`
	DirectBaseline *liveDirectReport   `json:"direct_baseline"`
	Cost           liveCost            `json:"cost"`
	Creates        []liveCreateReport  `json:"creates"`
	NotObservable  []string            `json:"not_observable"`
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
}

type liveMoveReport struct {
	FactDurable      bool      `json:"fact_durable_before_move"`
	MoveToCreateMS   int64     `json:"move_start_to_create_ms"`
	CreateToReadyMS  int64     `json:"create_to_ready_ms"`
	HistoryItemsSent int       `json:"history_items_sent"`
	HistoryHasFact   bool      `json:"history_has_fact"`
	Turn             *liveTurn `json:"ask"`
	RecallTeal       bool      `json:"recall_teal"`
}

type liveTakeoverReport struct {
	Tenure            *liveTurn  `json:"tenure"`
	FactDurable       bool       `json:"fact_durable_before_kill"`
	ResumeKind        string     `json:"resume_kind"`
	KillToResumedMS   int64      `json:"kill_to_resumed_ms"`
	ResumedToCreateMS int64      `json:"takeover_wait_resumed_to_create_ms"`
	CreateToReadyMS   int64      `json:"create_to_ready_ms"`
	HistoryItemsSent  int        `json:"history_items_sent"`
	HistoryHasFact    bool       `json:"history_has_fact"`
	Turn              *liveTurn  `json:"ask"`
	RecallTeal        bool       `json:"recall_teal"`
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
	PerScenario             map[string]*liveScenarioCost `json:"per_scenario"`
}

type liveScenarioCost struct {
	Creates            int     `json:"creates"`
	SessionSeconds     float64 `json:"session_seconds"`
	VendorUsageSeconds float64 `json:"vendor_usage_seconds"`
}

type liveCreateReport struct {
	Scenario             string  `json:"scenario"`
	Generation           uint64  `json:"generation"`
	Epoch                uint64  `json:"epoch"`
	HTTPStatus           int     `json:"http_status"`
	CreateMS             int64   `json:"create_ms"`
	OpenToReadyMS        int64   `json:"open_to_ready_ms"`
	OpenFailure          string  `json:"open_failure,omitempty"`
	ProviderSessionID    string  `json:"provider_session_id,omitempty"`
	HistoryItems         int     `json:"history_items"`
	HistoryHasFact       bool    `json:"history_has_fact"`
	CallerPacketsToModel int     `json:"caller_packets_to_model"`
	ModelPacketsOut      int     `json:"model_packets_out"`
	SessionSeconds       float64 `json:"session_seconds"`
	VendorUsageSeconds   float64 `json:"vendor_usage_seconds"`
	UsageConfirmed       bool    `json:"vendor_usage_confirmed"`
	Result               string  `json:"result"`
}

func (r liveReport) text() string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	p("Relais model live check (%s mode, %s, %s)", r.Mode, r.Adapter, r.Model)
	p("outcome: %s; wall %.1f s; guard: %s", r.Outcome, r.WallSeconds, or(r.GuardTripped, "not tripped"))
	k := r.CreateContract
	p("1 create contract: delegation=%s http=%d create=%d ms started=%v session=%s", k.DelegationSent, k.HTTPStatus, k.CreateMS, k.SessionStarted, k.ProviderSessionID)
	if k.FailureReason != "" {
		p("  failure: %s/%s", k.FailureReason, k.FailureCode)
	}
	if e := k.VendorError; e != nil {
		p("  vendor error: type=%s code=%s param=%s message=%q", e.Type, e.Code, e.Param, e.Message)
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
	turn("2 tenure", r.Tenure)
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
		o := c.OldLeg
		p("  old leg after kill: last caller packet %s, last model packet %s, close %s, ended %s, local overlap %d ms, result %s, usage confirmed %v",
			msText(o.LastCallerAudioAfterKillMS), msText(o.LastModelAudioAfterKillMS), msText(o.CloseCalledAfterKillMS), msText(o.EndedAfterKillMS), o.LocalOverlapMS, o.CloseResult, o.CloseConfirmed)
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
