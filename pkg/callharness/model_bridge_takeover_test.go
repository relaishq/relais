package callharness

// ADR 0021 slice 2b-ii gate: the model bridge across one crash takeover,
// end to end on each store, through the relay control plane, its caller
// input buffer and the OpenAI-shaped fake.

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/relaishq/relais/internal/workerprobe"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// resumeRecorder is the model bridge's actor, recording each Resumed notice.
type resumeRecorder struct {
	agent.Agent
	notices chan<- agent.ResumeNotice
}

func (r *resumeRecorder) Handle(ctx context.Context, e agent.Event) (agent.Effects, error) {
	if e.Kind == agent.Resumed && e.Resume != nil {
		r.notices <- *e.Resume
	}
	return r.Agent.Handle(ctx, e)
}

// One crash takeover per store, with the crash just before and just after
// the checkpoint that holds a transcript. The first model session hears
// caller audio, transcribes the second batch ("remember 42") and speaks.
// The owning worker is killed without an export, and the caller sends a
// few packets more before the takeover: the relay keeps them, and the first
// model never hears them. The new owner gets the store's checkpoint and the
// relay's replay of the caller input above its cursor; it opens generation
// 2 only after the permit expiry, with the history that checkpoint holds,
// and its model hears the replayed audio once. The Resumed notice reports
// it as the duplicate window (checkpointed cursor, last index the relay may
// replay]: it starts above the cursor, holds every index handed over after
// the checkpoint, and stays within what the caller sent, which is more.
// The caller stays connected and hears both sessions, its RTP timestamps
// moving forward.
func TestModelBridgeCrashTakeoverGate(t *testing.T) {
	relayBufferStores(t, func(t *testing.T, store sessionstore.Store) {
		t.Run("before transcript checkpoint", func(t *testing.T) { crashTakeover(t, store, false) })
		t.Run("after transcript checkpoint", func(t *testing.T) { crashTakeover(t, store, true) })
	})
}

func crashTakeover(t *testing.T, store sessionstore.Store, afterCheckpoint bool) {
	t.Cleanup(workerprobe.Enable())
	components := store.(sessionstore.ComponentStore)
	var id atomic.Value
	id.Store("")
	stored := func() sessionstore.ComponentTuple {
		tuple, err := components.ReadComponents(context.Background(), id.Load().(string))
		if err != nil {
			return sessionstore.ComponentTuple{}
		}
		return tuple
	}
	durableGeneration := func() uint64 {
		host, _ := decodeHost(stored().Components.Transport)
		return host.generation()
	}
	emit := make(chan struct{})
	transcribe := sync.OnceFunc(func() { close(emit) })
	t.Cleanup(transcribe) // before the harness closes
	all := realtimetest.FixtureM(20, realtimetest.TOC20ms)
	greeting, speech := all[:10], all[10:]
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Generation: durableGeneration,
		TranscriptsAfterOutput: func(create int) []gptlivefake.Transcript {
			if create != 1 {
				return nil
			}
			<-emit // the transcript of the second caller batch
			return []gptlivefake.Transcript{{Delta: "remember 42", StartMS: 400, EndMS: 600}}
		},
		OutputFor: func(create int) [][]byte {
			if create == 1 {
				return greeting
			}
			return speech
		}})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	notices := make(chan agent.ResumeNotice, 4)
	actor := func(args agent.FactoryArgs) agent.Agent {
		return &resumeRecorder{Agent: agenthost.ModelBridgeFactory(args), notices: notices}
	}
	factory := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: actor, Model: &agenthost.ModelBridge{Adapter: gptAdapter(t, fake.URL)}})
	h, err := Start(Options{Relay: true, SplitCheckpoints: true, Workers: 2, SessionStore: store, LeaseRenewInterval: 200 * time.Millisecond,
		RelayBuffer: &relay.BufferConfig{Window: 20 * time.Second},
		Agent: func(string) mediaworker.AgentConfig {
			return mediaworker.AgentConfig{Factory: factory, Registrations: map[string]legacy.Factory{"model/v1": factory}}
		}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	r := modelRig{h: h}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const base = 1000 // the caller's first audio RTP index
	call, err := h.Dial(ctx, CallOptions{Worker: 0, RecordAudioHashes: true, InitialSequenceNumbers: &RTPSequenceNumbers{Audio: base}})
	require.NoError(t, err)
	sessionID, err := call.sessionID()
	require.NoError(t, err)
	id.Store(sessionID)
	waitFor(t, 10*time.Second, "the first model session is live", func() bool { return r.status(t, call).Live })
	// The greeting opens the caller's audio track first: its durable mark
	// would otherwise release the checkpoint gate below (#738).
	waitFor(t, 10*time.Second, "the greeting at the caller", func() bool { return len(call.ReceivedAudio()) >= len(greeting) })

	// gate holds every later checkpoint copy of the call on the owner.
	blocked := make(chan struct{}, 1)
	gate := func() {
		require.NoError(t, workerprobe.SetBeforeSnapshot(h.workers.list[0].LocalAddr(), func(lifetime context.Context, session string) {
			if session != sessionID {
				return
			}
			select {
			case blocked <- struct{}{}:
			default:
			}
			select {
			case <-lifetime.Done():
			case <-ctx.Done():
			}
		}))
		select {
		case <-blocked:
		case <-ctx.Done():
			t.Fatal("no checkpoint copy reached the gate")
		}
	}
	audio := realtimetest.FixtureC(60)
	send := func(from, to int) {
		require.NoError(t, call.SendAudioPayloads(ctx, audio[from:to], 20*time.Millisecond))
		waitFor(t, 5*time.Second, "the caller audio at the first model", func() bool { return len(fake.Received()) >= to })
	}
	send(0, 20)
	if !afterCheckpoint {
		waitFor(t, 5*time.Second, "the first batch is durable", func() bool {
			state, _, err := mediaworker.ReadRecoverySnapshot(ctx, store, sessionID)
			if err != nil {
				return false
			}
			floors, err := mediaworker.SnapshotReplayIndexes(state)
			for _, floor := range floors {
				return err == nil && floor == base+19
			}
			return false
		})
		gate() // the second batch and its transcript never become durable
	}
	send(20, 30)
	transcribe()
	last := 29 // the last caller packet handed over before the crash
	if afterCheckpoint {
		waitFor(t, 10*time.Second, "the transcript is durable history", func() bool {
			return bytes.Contains(stored().Components.History, []byte("remember 42"))
		})
		gate()
		send(30, 40)
		last = 39
	} else {
		waitFor(t, 5*time.Second, "the transcript reached the source's history", func() bool {
			status, err := drainAgentStatus(h.workers.list[0], sessionID)
			return err == nil && status != nil && status.HistoryBytes > 0
		})
		time.Sleep(time.Second) // two history transactions: both are held
	}
	require.Empty(t, realtimetest.CompareHashes(fake.Received(), realtimetest.Hashes(audio[:last+1])), "precondition: the first model heard each packet once")
	handed := uint64(base + len(fake.Received()) - 1) // the last index handed to the first model
	const unheard = 5                                 // packets the caller sends after the crash
	sent := uint64(base + last + unheard)             // the caller sends nothing after them

	durable, _, err := mediaworker.ReadRecoverySnapshot(ctx, store, sessionID)
	require.NoError(t, err)
	floors, err := mediaworker.SnapshotReplayIndexes(durable)
	require.NoError(t, err)
	inbound, err := mediaworker.SnapshotInboundIndexes(durable)
	require.NoError(t, err)
	var ssrc uint32
	for s := range inbound {
		ssrc = s
	}
	require.Len(t, inbound, 1, "one caller audio source")
	floor, ok := floors[ssrc]
	require.True(t, ok, "precondition: the checkpoint has a model-input cursor")
	require.Equal(t, afterCheckpoint, bytes.Contains(stored().Components.History, []byte("remember 42")))
	if afterCheckpoint {
		require.GreaterOrEqual(t, floor, uint64(base+29), "the cursor is never behind a packet whose transcript the checkpoint holds")
	} else {
		require.LessOrEqual(t, floor, uint64(base+19), "precondition: the second batch is above the cursor")
	}
	require.Less(t, floor, uint64(base+last), "precondition: audio was handed over after the checkpoint")

	killed := time.Now()
	require.NoError(t, h.Kill(0))
	require.NoError(t, call.SendAudioPayloads(ctx, audio[last+1:last+1+unheard], 20*time.Millisecond))
	require.Less(t, handed, sent, "precondition: the caller sent more than the first model heard")
	var notice agent.ResumeNotice
	select {
	case notice = <-notices:
	case <-ctx.Done():
		t.Fatal("no takeover")
	}
	resumed := time.Now()
	require.Equal(t, legacy.Takeover, notice.Kind)
	require.Equal(t, floor, notice.Progress.Index, "the restored cursor is the checkpoint's")
	require.True(t, notice.InputMayBeDuplicated)
	require.Len(t, notice.DuplicateWindows, 1)
	window := notice.DuplicateWindows[0]
	require.Equal(t, ssrc, window.SSRC)
	require.GreaterOrEqual(t, window.First, floor+1, "the window starts above the checkpointed cursor")
	require.GreaterOrEqual(t, window.Last, handed, "it holds every index handed over after the checkpoint")
	require.LessOrEqual(t, window.Last, sent, "and stays within what the relay may replay")

	waitFor(t, 15*time.Second, "the new owner's create", func() bool { return len(fake.Creates()) == 2 })
	activation := time.Since(resumed)
	t.Logf("MODEL_TAKEOVER store=%T after_checkpoint=%v floor=%d handed=%d window=[%d,%d] sent=%d takeover=%s activation_after_resume=%s",
		store, afterCheckpoint, floor-base, handed-base, window.First-base, window.Last-base, sent-base, resumed.Sub(killed), activation)
	require.Greater(t, activation, mediaworker.BridgePermitCap-time.Second, "no create before the predecessor's permit expired")
	create := fake.Creates()[1]
	require.Equal(t, uint64(2), create.Generation, "the store held generation 2 when the create arrived")
	var history []gptlivefake.InputItem
	if afterCheckpoint {
		history = []gptlivefake.InputItem{{Role: "user", Type: "input_text", Text: "remember 42"}}
	}
	require.Equal(t, history, create.Input, "the history the crashed owner's checkpoint holds")

	// The new model hears everything above the cursor once, the replayed
	// window and any packet the relay held past it, then live audio.
	from := last + unheard + 1
	heard := last + 1 + int(sent-floor)
	waitFor(t, 10*time.Second, "the replayed audio at the new model", func() bool { return len(fake.Received()) >= heard })
	require.NoError(t, call.SendAudioPayloads(ctx, audio[from:from+10], 20*time.Millisecond))
	want := realtimetest.Hashes(audio[:last+1])
	want = append(want, realtimetest.Hashes(audio[floor-base+1:sent-base+1])...)
	want = append(want, realtimetest.Hashes(audio[from:from+10])...)
	waitFor(t, 5*time.Second, "live audio at the new model", func() bool { return len(fake.Received()) >= len(want) })
	time.Sleep(200 * time.Millisecond) // a duplicate would arrive by now
	require.Empty(t, realtimetest.CompareHashes(fake.Received(), want), "the window replayed once, then live audio")

	wantSpeech := realtimetest.Hashes(all)
	waitFor(t, 10*time.Second, "both sessions' speech at the caller", func() bool { return len(call.ReceivedAudio()) >= len(wantSpeech) })
	require.Empty(t, realtimetest.CompareHashes(call.ReceivedAudio(), wantSpeech))
	marks := receivedAudioMarks(call)
	require.Len(t, marks, len(all))
	for i := 1; i < len(marks); i++ {
		require.Positive(t, int32(marks[i].timestamp-marks[i-1].timestamp), "caller timestamp at packet %d", i) //nolint:gosec // wraps on purpose
	}
	status, err := h.workers.list[1].ModelBridgeStatus(sessionID)
	require.NoError(t, err)
	require.True(t, status.Live)
	require.Equal(t, uint64(2), status.Generation)
	require.Equal(t, uint64(2), status.Creates, "the lifetime spend counts both sessions")
	require.Zero(t, fake.MediaBeforeStarted())
}
