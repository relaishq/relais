package callharness

// ADR 0021 slice 2b-i gate: the model bridge across one planned move, end
// to end on each store, through the relay control plane and the
// OpenAI-shaped fake.

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	legacy "github.com/relaishq/relais/pkg/agent"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// One planned move per store. The first model session hears the caller's
// greeting, speaks, then drops; with a one-hour backoff the source stays
// without a model, so the caller audio it authenticates is queued. The move
// carries that audio, the history, the caller timestamp clock and the
// source's confirmed revocation. The target opens generation 2 before the
// permit cap could have expired, with the history and a durable
// generation, and its model hears the queued audio exactly once, before the
// caller's next audio; the caller hears both sessions' speech, its RTP
// sequence numbers and timestamps moving forward across the move.
func TestModelBridgePlannedMoveGate(t *testing.T) {
	relayBufferStores(t, plannedModelMove)
}

func plannedModelMove(t *testing.T, store sessionstore.Store) {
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
	hold, dropped := make(chan struct{}), make(chan struct{})
	var caller atomic.Pointer[Call]
	all := realtimetest.FixtureM(30, realtimetest.TOC20ms)
	greeting, speech := all[:10], all[10:]
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Fault: gptlivefake.FaultDropAfterOutput, Generation: durableGeneration,
		TranscriptsFor: func(create int) []gptlivefake.Transcript {
			if create != 1 {
				return nil
			}
			return []gptlivefake.Transcript{{Delta: "hello", StartMS: 0, EndMS: 400}, {Output: true, Delta: "hi there", StartMS: 450, EndMS: 900}}
		},
		OutputFor: func(create int) [][]byte {
			if create == 1 {
				return greeting
			}
			return speech
		},
		BeforeDrop: func(create int) {
			if create > 1 {
				<-hold // the target's session stays live
				return
			}
			// The first session drops once the caller heard its greeting.
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if c := caller.Load(); c != nil && len(c.ReceivedAudio()) >= len(greeting) {
					return
				}
			}
		},
		AfterDrop: func(create int) {
			if create == 1 {
				close(dropped)
			}
		}})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	factory := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: gptAdapter(t, fake.URL)}})
	h, err := Start(Options{Relay: true, SplitCheckpoints: true, Workers: 2, SessionStore: store, LeaseRenewInterval: 200 * time.Millisecond, Agent: func(string) mediaworker.AgentConfig {
		return mediaworker.AgentConfig{Factory: factory, Registrations: map[string]legacy.Factory{"model/v1": factory}, ModelBridge: mediaworker.ModelBridgeConfig{Backoff: []time.Duration{time.Hour}}}
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	t.Cleanup(sync.OnceFunc(func() { close(hold) })) // before the harness closes
	r := modelRig{h: h}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	caller.Store(call)
	sessionID, err := call.sessionID()
	require.NoError(t, err)
	id.Store(sessionID)

	select {
	case <-dropped:
	case <-ctx.Done():
		t.Fatal("the first model session never dropped")
	}
	waitFor(t, 10*time.Second, "the source saw the drop", func() bool {
		s := r.status(t, call)
		return len(fake.Creates()) == 1 && s.Generation == 1 && !s.Live
	})
	waitFor(t, 5*time.Second, "the greeting is durable history", func() bool { return len(stored().Components.History) > 0 })
	audio := realtimetest.FixtureC(50)
	queued, later := audio[:25], audio[25:]
	require.NoError(t, call.SendAudioPayloads(ctx, queued, 20*time.Millisecond))
	time.Sleep(300 * time.Millisecond)
	require.Empty(t, fake.Received(), "precondition: no model heard the queued audio")

	moveStart := time.Now()
	require.NoError(t, call.Handover(HandoverOptions{To: 1}))
	waitFor(t, 10*time.Second, "the target's create", func() bool { return len(fake.Creates()) == 2 })
	activation := time.Since(moveStart)
	t.Logf("MODEL_MOVE store=%T activation_after_move_start=%s", store, activation)
	require.Less(t, activation, mediaworker.BridgePermitCap, "confirmed revocation: no permit expiry wait")
	create := fake.Creates()[1]
	require.Equal(t, uint64(2), create.Generation, "the store held generation 2 when the create arrived")
	require.Equal(t, []gptlivefake.InputItem{{Role: "user", Type: "input_text", Text: "hello"}, {Role: "assistant", Type: "output_text", Text: "hi there"}}, create.Input,
		"the target's model gets the source's history")

	waitFor(t, 5*time.Second, "the queued audio at the target's model", func() bool { return len(fake.Received()) >= len(queued) })
	require.NoError(t, call.SendAudioPayloads(ctx, later, 20*time.Millisecond))
	waitFor(t, 5*time.Second, "all caller audio at the model", func() bool { return len(fake.Received()) >= len(audio) })
	time.Sleep(200 * time.Millisecond) // a duplicate would arrive by now
	require.Empty(t, realtimetest.CompareHashes(fake.Received(), realtimetest.Hashes(audio)), "each packet once, queued audio first")
	require.Zero(t, fake.MediaBeforeStarted())

	want := realtimetest.Hashes(all)
	waitFor(t, 10*time.Second, "both sessions' speech at the caller", func() bool { return len(call.ReceivedAudio()) >= len(want) })
	require.Empty(t, realtimetest.CompareHashes(call.ReceivedAudio(), want))
	marks := receivedAudioMarks(call)
	require.Len(t, marks, len(all))
	for i := 1; i < len(marks); i++ {
		require.Equal(t, uint16(1), marks[i].seq-marks[i-1].seq, "caller sequence at packet %d", i)
		require.Positive(t, int32(marks[i].timestamp-marks[i-1].timestamp), "caller timestamp at packet %d", i) //nolint:gosec // wraps on purpose
	}
	status, err := h.workers.list[1].ModelBridgeStatus(sessionID)
	require.NoError(t, err)
	require.True(t, status.Live)
	require.Equal(t, uint64(2), status.Generation)
	require.Equal(t, uint64(2), status.Creates)
	require.Equal(t, 2, fake.Requests(), "one create per generation")
}

// receivedAudioMarks is the sequence number and timestamp of each audio
// packet the caller received, in arrival order.
func receivedAudioMarks(call *Call) []rtpMark {
	call.rec.mu.Lock()
	defer call.rec.mu.Unlock()
	for _, track := range call.rec.tracks {
		if track.video == nil {
			return slices.Clone(track.headers)
		}
	}
	return nil
}
