package callharness

// ADR 0021 slice 4 gates: caller H.264 and audio in both directions, all live
// at once, through an overloaded model video path, ten planned moves and ten
// takeovers.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

const (
	modelGateEvents = 10
	// The caller and each session can talk for a whole test: 20 ms packets.
	modelGateDeadline = 5 * time.Minute
	modelGatePackets  = int(modelGateDeadline / (20 * time.Millisecond))
	// modelPermitWait is the least time from a transfer without a confirmed
	// revocation to the next create: the permit cap, lengthened for clocks
	// that run up to 83,333 ppm fast or slow (ADR 0021 "Cross-epoch
	// replacement"), 5.909 s.
	modelPermitWait = mediaworker.BridgePermitCap * (1e6 + 83_333) / (1e6 - 83_333)
)

// modelCall is one H.264 call whose caller and models talk all the time. Every
// audio payload is unique, on both sides.
type modelCall struct {
	h     *Harness
	fake  *gptlivefake.Server
	call  *Call
	audio [][]byte
	sent  func() []time.Time // when the caller sent each audio payload so far
	stop  func()             // the caller stops sending
}

var modelGateSpeech = sync.OnceValue(func() [][]byte {
	return realtimetest.FixtureM((modelGateEvents+1)*modelGatePackets, realtimetest.TOC20ms)
})

// modelGateOutput is the create'th session's speech (1-based).
func modelGateOutput(create int) [][]byte {
	if create > modelGateEvents+1 {
		return nil // one session too many: the gate counts them
	}
	return modelGateSpeech()[(create-1)*modelGatePackets : create*modelGatePackets]
}

func startModelCall(t *testing.T, ctx context.Context, store sessionstore.Store, wrap func(realtime.Adapter) realtime.Adapter, logs logging.LoggerFactory, options ...func(*gptlive.Config)) *modelCall {
	t.Helper()
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, OutputFor: modelGateOutput, OutputInterval: 20 * time.Millisecond, ICETCP: true})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	var adapter realtime.Adapter = gptAdapter(t, fake.URL, options...)
	if wrap != nil {
		adapter = wrap(adapter)
	}
	factory := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: adapter}})
	h, err := Start(Options{Relay: true, SplitCheckpoints: true, Workers: 2, SessionStore: store, LeaseRenewInterval: 200 * time.Millisecond,
		RelayBuffer: &relay.BufferConfig{Window: 20 * time.Second}, WorkerLoggerFactory: logs,
		Agent: func(string) mediaworker.AgentConfig {
			return mediaworker.AgentConfig{Default: "model/v1", Registrations: map[string]legacy.Factory{"model/v1": factory},
				ModelBridge: mediaworker.ModelBridgeConfig{CreatesPerWindow: modelGateEvents + 1}}
		}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	call, err := h.Dial(ctx, CallOptions{RecordAudioHashes: true, H264Video: true})
	require.NoError(t, err)
	g := &modelCall{h: h, fake: fake, call: call, audio: realtimetest.FixtureC(modelGatePackets)}
	waitFor(t, 10*time.Second, "the first model session is live", func() bool { return modelRig{h: h}.status(t, call).Live })
	g.play(t, ctx)
	return g
}

// play sends the caller's audio and H.264 until stop or the test ends.
func (g *modelCall) play(t *testing.T, ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	times := make(chan []time.Time, 1)
	times <- nil
	g.sent = func() []time.Time { s := <-times; times <- s; return s }
	done := make(chan error, 2)
	go func() { done <- g.call.sendH264(ctx, time.Now().Add(time.Hour)) }()
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for _, payload := range g.audio {
			times <- append(<-times, time.Now())
			if err := g.call.audio.WriteSample(media.Sample{Data: payload, Duration: 20 * time.Millisecond}); err != nil {
				done <- err
				return
			}
			g.call.rec.sent(kindAudio, false)
			select {
			case <-ctx.Done():
				done <- ctx.Err()
				return
			case <-ticker.C:
			}
		}
		done <- errors.New("the caller ran out of audio")
	}()
	g.stop = sync.OnceFunc(func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		require.ErrorIs(t, <-done, context.Canceled)
	})
	t.Cleanup(g.stop) // before the harness closes
}

// heard is the caller's received audio and when each packet arrived.
func (g *modelCall) heard() (hashes [][32]byte, at []time.Time) {
	hashes = g.call.ReceivedAudio()
	g.call.rec.mu.Lock()
	defer g.call.rec.mu.Unlock()
	for _, offset := range g.call.rec.receivedAudioAt[:len(hashes)] {
		at = append(at, g.call.rec.start.Add(offset))
	}
	return hashes, at
}

// spoken is what each session has spoken so far. Read what the caller heard
// first: then the sessions had spoken all of it.
func (g *modelCall) spoken() (sessions [][][]byte) {
	for create := range g.fake.Creates() {
		sessions = append(sessions, modelGateOutput(create + 1)[:len(g.fake.Spoken(create+1))])
	}
	return sessions
}

// input checks the caller audio the create'th session heard against what the
// caller sent. first is its first packet's place there.
func (g *modelCall) input(create int) (first int, problems []string) {
	heard := g.fake.Audio(create)
	return gptlivefake.FixtureProblems(heard, g.audio[:len(g.sent())])
}

// lateness is how long after sent each of got arrived, by hash; got must be
// whole fixture packets.
func lateness(payloads [][]byte, sent []time.Time, got [][32]byte, at []time.Time) []time.Duration {
	times := map[[32]byte]time.Time{}
	for i, t := range sent {
		times[sha256.Sum256(payloads[i])] = t
	}
	var out []time.Duration
	for i, hash := range got {
		out = append(out, at[i].Sub(times[hash]))
	}
	return out
}

// toModel is when the caller sent each packet the create'th session heard,
// and how late it came.
func (g *modelCall) toModel(create int) (sent []time.Time, late []time.Duration) {
	var hashes [][32]byte
	var at []time.Time
	for _, p := range g.fake.Audio(create) {
		hashes, at = append(hashes, p.Hash), append(at, p.At)
	}
	late = lateness(g.audio, g.sent(), hashes, at)
	for i := range at {
		sent = append(sent, at[i].Add(-late[i]))
	}
	return sent, late
}

// toCaller is when each packet the caller heard was spoken, and how late it
// came.
func (g *modelCall) toCaller() (spoken []time.Time, late []time.Duration) {
	hashes, at := g.heard() // before what was spoken
	var payloads [][]byte
	var times []time.Time
	for create := range g.fake.Creates() {
		at := g.fake.Spoken(create + 1)
		payloads, times = append(payloads, modelGateOutput(create + 1)[:len(at)]...), append(times, at...)
	}
	late = lateness(payloads, times, hashes, at)
	for i := range at {
		spoken = append(spoken, at[i].Add(-late[i]))
	}
	return spoken, late
}

// The audio limits are the move gap limits (docs/dev/network-profiles.md),
// put on each packet's lateness: 150 ms, and p95 within 50 ms of the same
// run's baseline. ADR 0021 says only that audio never waits for video.
const (
	audioLateLimit  = 150 * time.Millisecond
	audioLateMargin = 50 * time.Millisecond
)

// lateProblems judges the packets sent in [from, to) against those sent
// before from. The audio must still run at to.
func lateProblems(sent []time.Time, late []time.Duration, from, to time.Time) (string, []string) {
	var baseline, during []time.Duration
	for i, at := range sent {
		switch {
		case at.Before(from):
			baseline = append(baseline, late[i])
		case at.Before(to):
			during = append(during, late[i])
		}
	}
	if len(baseline) == 0 || len(during) == 0 || sent[len(sent)-1].Before(to) {
		return "", []string{fmt.Sprintf("the audio stopped: %d packets before, %d during", len(baseline), len(during))}
	}
	base, p95, worst := percentile(baseline, 95), percentile(during, 95), percentile(during, 100)
	var problems []string
	if worst > audioLateLimit {
		problems = append(problems, fmt.Sprintf("a packet %s late", worst))
	}
	if p95 > base+audioLateMargin {
		problems = append(problems, fmt.Sprintf("p95 lateness %s, baseline %s", p95, base))
	}
	return fmt.Sprintf("packets=%d baseline_p95=%s p95=%s max=%s", len(during), base, p95, worst), problems
}

// blockableAdapter wraps an adapter whose video path a test can block, as a
// model leg that takes no more video does. The controls put audio behind the
// same block: audioIn is one writer for both kinds, audioOut one reader.
type blockableAdapter struct {
	realtime.Adapter
	audioIn, audioOut bool
	blocked           atomic.Pointer[chan struct{}]
	waiting           atomic.Int32 // video writers at the block
	passed            atomic.Int32 // video packets the session sent
	heldIn, heldOut   atomic.Int32 // audio packets the block stopped
}

func (a *blockableAdapter) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	s, err := a.Adapter.Open(ctx, req, &blockableSink{sink, a})
	if err != nil {
		return nil, err
	}
	return &blockableSession{s, a}, nil
}

// block blocks video until the returned func runs.
func (a *blockableAdapter) block() (release func()) {
	open := make(chan struct{})
	a.blocked.Store(&open)
	return sync.OnceFunc(func() { a.blocked.Store(nil); close(open) })
}

type blockableSession struct {
	realtime.Session
	adapter *blockableAdapter
}

func (s *blockableSession) WriteVideo(p realtime.Packet) bool {
	if open := s.adapter.blocked.Load(); open != nil {
		s.adapter.waiting.Add(1)
		select {
		case <-*open:
		case <-s.Done():
		}
		s.adapter.waiting.Add(-1)
	}
	sent := s.Session.WriteVideo(p)
	if sent {
		s.adapter.passed.Add(1)
	}
	return sent
}

func (s *blockableSession) WriteAudio(p realtime.Packet) bool {
	if s.adapter.audioIn && s.adapter.blocked.Load() != nil {
		s.adapter.heldIn.Add(1)
		return false
	}
	return s.Session.WriteAudio(p)
}

type blockableSink struct {
	realtime.Sink
	adapter *blockableAdapter
}

func (s *blockableSink) Audio(scope realtime.Scope, p realtime.Packet) {
	if open := s.adapter.blocked.Load(); s.adapter.audioOut && open != nil {
		s.adapter.heldOut.Add(1)
		<-*open
	}
	s.Sink.Audio(scope, p)
}

// overflowLog counts the workers' video queue overflows.
type overflowLog struct{ count atomic.Int32 }

func (l *overflowLog) NewLogger(scope string) logging.LeveledLogger {
	return overflowLogger{logging.NewDefaultLoggerFactory().NewLogger(scope), l}
}

type overflowLogger struct {
	logging.LeveledLogger
	log *overflowLog
}

func (l overflowLogger) Debugf(format string, _ ...any) {
	if strings.Contains(format, "model video queue overflow") {
		l.log.count.Add(1)
	}
}

// The model's video path blocks for 6 s while its 1 s queue overflows, again
// and again. Audio goes on in both directions, on time and whole; after the
// block the model's video starts again from a keyframe. The controls tie the
// audio of one direction to the blocked video: the gate must see it.
func TestModelBridgeVideoOverloadKeepsAudio(t *testing.T) {
	for name, adapter := range map[string]*blockableAdapter{
		"separate paths":                        {},
		"control: caller audio waits for video": {audioIn: true},
		"control: model audio waits for video":  {audioOut: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			logs := &overflowLog{}
			g := startModelCall(t, ctx, sessionstore.NewMemory(), func(a realtime.Adapter) realtime.Adapter { adapter.Adapter = a; return adapter }, logs)
			waitFor(t, 15*time.Second, "a baseline in every direction", func() bool {
				return len(g.fake.Audio(1)) >= 150 && len(g.fake.Video(1)) >= 60 && len(g.call.ReceivedAudio()) >= 150
			})

			requests := g.call.RelaySnapshot().SentVideo.KeyframeRequests
			from := time.Now()
			release := adapter.block()
			t.Cleanup(release)
			waitFor(t, 5*time.Second, "the video writer is blocked", func() bool { return adapter.waiting.Load() == 1 })
			waitFor(t, 5*time.Second, "the packets before it arrive", func() bool { return len(g.fake.Video(1)) == int(adapter.passed.Load()) })
			before := len(g.fake.Video(1))
			time.Sleep(6 * time.Second) // the length of the fault
			require.EqualValues(t, 1, adapter.waiting.Load(), "precondition: one writer, still blocked")
			require.Len(t, g.fake.Video(1), before, "precondition: no video passed the block")
			overflows := logs.count.Load()
			requests = g.call.RelaySnapshot().SentVideo.KeyframeRequests - requests
			to := time.Now()
			release()
			waitFor(t, 15*time.Second, "media sent after the block, in every direction", func() bool {
				in, _ := g.toModel(1)
				out, _ := g.toCaller()
				after := to.Add(time.Second)
				return in[len(in)-1].After(after) && out[len(out)-1].After(after) && len(g.fake.Video(1)) >= before+30
			})

			sent, lateIn := g.toModel(1)
			in, inProblems := lateProblems(sent, lateIn, from, to)
			first, holesIn := g.input(1)
			require.Zero(t, first, "the session hears the caller from its first packet")
			inProblems = append(inProblems, holesIn...)
			spoken, lateOut := g.toCaller()
			out, outProblems := lateProblems(spoken, lateOut, from, to)
			_, holes := gptlivefake.SpeechProblems(g.call.ReceivedAudio(), g.spoken())
			outProblems = append(outProblems, holes...)
			video := g.fake.Video(1)
			t.Logf("MODEL_VIDEO_OVERLOAD overflows=%d keyframe_requests=%d video_after_block=%d\n  caller to model: %s problems=%.300v\n  model to caller: %s problems=%.300v",
				overflows, requests, len(video)-before, in, inProblems, out, outProblems)
			require.GreaterOrEqual(t, overflows, int32(2), "precondition: the queue overflowed again after the first time")
			require.GreaterOrEqual(t, requests, 2, "the worker asks for a keyframe after an overflow")
			require.Equal(t, adapter.audioIn, adapter.heldIn.Load() > 0, "the block stopped caller audio in its control only")
			require.Equal(t, adapter.audioOut, adapter.heldOut.Load() > 0, "the block stopped model audio in its control only")
			require.Equal(t, adapter.audioIn, len(inProblems) > 0, "caller to model: %.300v", inProblems)
			require.Equal(t, adapter.audioOut, len(outProblems) > 0, "model to caller: %.300v", outProblems)
			require.EqualValues(t, 24, video[before+1].Packet.Payload[0]&0x1f, "after the blocked packet, nothing before a keyframe")
			require.Empty(t, gptlivefake.VideoProblems(video))
		})
	}
}

// settled waits until the create'th session is the only one at work and its
// media is back to normal in every direction.
func (g *modelCall) settled(t *testing.T, create int) {
	t.Helper()
	waitFor(t, 15*time.Second, fmt.Sprintf("session %d settles", create), func() bool {
		_, late := g.toModel(create)
		counts, _ := gptlivefake.SpeechProblems(g.call.ReceivedAudio(), g.spoken())
		spoken, _ := g.toCaller()
		return len(late) >= 100 && late[len(late)-1] <= audioLateLimit && len(g.fake.Video(create)) >= 60 && len(counts) == create && counts[create-1] >= 50 &&
			time.Since(spoken[len(spoken)-1]) < 200*time.Millisecond // and it still speaks
	})
	require.Empty(t, gptlivefake.VideoProblems(g.fake.Video(create)), "video of session %d", create)
	_, problems := g.input(create)
	require.Empty(t, problems, "audio of session %d", create)
	require.Empty(t, callerProblems(g.call.RelaySnapshot()))
}

// callerProblems lists what the caller had to do again to keep its call.
func callerProblems(r *Report) []string {
	var problems []string
	for what, n := range map[string]int{"renegotiations": r.Renegotiations, "ICE restarts": r.ICERestarts, "further offers": r.OfferAnswerExchanges - 1, "decryption failures": r.DecryptionFailures.Total()} {
		if n != 0 {
			problems = append(problems, fmt.Sprintf("%d %s", n, what))
		}
	}
	if !r.ConnectedThroughout() {
		problems = append(problems, "the connection was lost")
	}
	return problems
}

// Ten planned moves and ten takeovers of one call, on each store; two of each
// in short mode. After each,
// the new owner's model session starts from a whole new keyframe, both audio
// directions go on, and the caller keeps its connection.
//
// A planned move loses no caller audio: the models hear each packet once, in
// order (ADR 0021 "Queued audio at a planned move"). The model is silent for
// less than the permit cap, because the source confirms its revocation. A
// takeover waits for that cap, about 5.9 s, and the bridge then keeps only the
// caller's last 2 s, so earlier audio is lost by design; the new session
// starts with that backlog and misses nothing after it.
func TestModelBridgeVideoOwnerChangeGate(t *testing.T) {
	for _, kind := range []string{"move", "takeover"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			relayBufferStores(t, func(t *testing.T, store sessionstore.Store) {
				t.Parallel()
				events := modelGateEvents
				if testing.Short() {
					events = 2
				}
				ownerChanges(t, store, kind, events)
			})
		})
	}
}

func ownerChanges(t *testing.T, store sessionstore.Store, kind string, events int, options ...func(*gptlive.Config)) (paths []string) {
	ctx, cancel := context.WithTimeout(context.Background(), modelGateDeadline)
	defer cancel()
	g := startModelCall(t, ctx, store, nil, nil, options...)
	g.settled(t, 1)
	paths = append(paths, g.fake.Path(1))
	var creates, keyframes []time.Duration // from the event to the new session's create and first video
	for event := range events {
		owner, next := event%2, event+2
		at := time.Now()
		if kind == "move" {
			require.NoError(t, g.call.Handover(HandoverOptions{To: 1 - owner}))
		} else {
			require.NoError(t, g.h.Kill(owner))
		}
		waitFor(t, 20*time.Second, "the new owner's model session", func() bool { return len(g.fake.Creates()) == next })
		g.settled(t, next)
		paths = append(paths, g.fake.Path(next))
		creates = append(creates, g.fake.Creates()[next-1].At.Sub(at))
		keyframes = append(keyframes, g.fake.Video(next)[0].At.Sub(at))
		if kind == "takeover" {
			require.NoError(t, g.h.RestartWorker(owner))
		}
	}
	g.stop()
	sessions := events + 1
	last := sha256.Sum256(g.audio[len(g.sent())-1])
	waitFor(t, 10*time.Second, "the caller's last packet arrives", func() bool {
		audio := g.fake.Audio(sessions)
		return len(audio) > 0 && audio[len(audio)-1].Hash == last
	})
	require.Len(t, g.fake.Creates(), sessions, "one model session per owner")
	var lost []int // caller packets no model heard, per event
	next := 0      // the caller's next packet
	for create := 1; create <= sessions; create++ {
		require.Empty(t, gptlivefake.VideoProblems(g.fake.Video(create)), "video of session %d", create)
		first, problems := g.input(create)
		require.Empty(t, problems, "audio of session %d", create)
		if create > 1 {
			lost = append(lost, first-next)
			if kind == "takeover" {
				_, late := g.toModel(create)
				require.Greater(t, late[0], time.Second, "session %d starts with the caller's backlog", create)
			}
		}
		next = first + len(g.fake.Audio(create))
	}
	if kind == "move" {
		require.Empty(t, realtimetest.CompareHashes(g.fake.Received(), realtimetest.Hashes(g.audio[:len(g.sent())])), "each caller packet once, in order")
	}

	hashes, at := g.heard()
	counts, problems := gptlivefake.SpeechProblems(hashes, g.spoken())
	require.Empty(t, problems, "model audio at the caller")
	_, late := g.toCaller()
	require.LessOrEqual(t, percentile(late, 100), audioLateLimit, "model audio at the caller")
	var silences []time.Duration
	for i, heard := 0, 0; i < events; i++ {
		heard += counts[i]
		silences = append(silences, at[heard].Sub(at[heard-1]))
	}
	if kind == "move" {
		require.Less(t, percentile(silences, 100), mediaworker.BridgePermitCap, "no permit expiry wait")
	} else {
		// The kill comes before the transfer, so this bound never fails a
		// correct run; pkg/mediaworker checks the wait from the transfer.
		require.GreaterOrEqual(t, percentile(creates, 0), modelPermitWait, "no create before the dead owner's permit expired")
		require.Less(t, percentile(silences, 100), 2*modelPermitWait)
	}
	report, err := g.call.Hangup(ctx)
	require.NoError(t, err)
	require.Empty(t, callerProblems(report))
	require.Len(t, report.Moves, events)
	for _, move := range report.Moves {
		require.Equal(t, kind, move.Kind)
		require.Empty(t, move.Error)
		require.False(t, move.Lost)
	}
	t.Logf("MODEL_VIDEO_GATE kind=%s store=%T events=%d create_after_event min=%s max=%s keyframe_after_event median=%s max=%s model_silence median=%s max=%s model_audio_late p95=%s max=%s caller_packets=%d lost_per_event=%v",
		kind, store, events, percentile(creates, 0), percentile(creates, 100), percentile(keyframes, 50), percentile(keyframes, 100), percentile(silences, 50), percentile(silences, 100), percentile(late, 95), percentile(late, 100), len(g.sent()), lost)
	return paths
}

// leakyAdapter loses one video and one audio packet between the worker and
// each later session.
type leakyAdapter struct{ realtime.Adapter }

func (a leakyAdapter) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	s, err := a.Adapter.Open(ctx, req, sink)
	if err != nil || req.Scope.Generation == 1 {
		return s, err
	}
	return &leakySession{Session: s}, nil
}

type leakySession struct {
	realtime.Session
	audio, video atomic.Int32
}

func (s *leakySession) WriteVideo(p realtime.Packet) bool {
	return s.video.Add(1) == 1 || s.Session.WriteVideo(p)
}

func (s *leakySession) WriteAudio(p realtime.Packet) bool {
	return s.audio.Add(1) == 20 || s.Session.WriteAudio(p)
}

// Control: a new session that gets a keyframe without its first packet, or
// audio with a hole, fails the gate's checks.
func TestModelBridgeVideoOwnerChangeControl(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	g := startModelCall(t, ctx, sessionstore.NewMemory(), func(a realtime.Adapter) realtime.Adapter { return leakyAdapter{a} }, nil)
	g.settled(t, 1)
	require.NoError(t, g.call.Handover(HandoverOptions{To: 1}))
	waitFor(t, 20*time.Second, "media at the new session", func() bool { return len(g.fake.Video(2)) >= 60 && len(g.fake.Audio(2)) >= 60 })
	require.NotEmpty(t, gptlivefake.VideoProblems(g.fake.Video(2)))
	_, problems := g.input(2)
	require.NotEmpty(t, problems)
	require.NotEmpty(t, realtimetest.CompareHashes(g.fake.Received(), realtimetest.Hashes(g.audio[:len(g.fake.Received())])))
	report := *g.call.RelaySnapshot()
	require.Empty(t, callerProblems(&report))
	report.Renegotiations++
	require.NotEmpty(t, callerProblems(&report))
}
