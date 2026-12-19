package mediaworker

// ADR 0021 slice 2a at the worker: text history in the checkpoint, the
// trim before admission, history at the next open, and barge-in.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// durableModelHistory decodes the history component of the call's stored
// checkpoint, as a successor would read it.
func durableModelHistory(t *testing.T, s *session) []modelHistoryItem {
	t.Helper()
	store := s.worker.cfg.Relay.Owners.(interface {
		ReadComponents(context.Context, string) (sessionstore.ComponentTuple, error)
	})
	tuple, err := store.ReadComponents(context.Background(), s.id)
	if err != nil {
		return nil
	}
	data, err := ComponentSnapshot(tuple)
	require.NoError(t, err)
	snap, err := decodeSnapshot(data)
	require.NoError(t, err)
	if snap.split == nil || len(snap.split.history) == 0 {
		return nil
	}
	var items []modelHistoryItem
	require.NoError(t, json.Unmarshal(snap.split.history, &items))
	return items
}

func liveModel(t *testing.T, adapter *scriptAdapter, s *session) scriptOpen {
	t.Helper()
	open := adapter.next(t)
	t.Cleanup(open.session.Close)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.unit.agent.v2.model.live != nil
	}, 5*time.Second, 5*time.Millisecond)
	return open
}

func say(o scriptOpen, speaker realtime.Speaker, text string, start, end int64) {
	o.sink.Event(o.req.Scope, realtime.Event{Kind: realtime.EventTranscript, Transcript: &realtime.TranscriptFragment{Speaker: speaker, Text: text, StartMS: start, EndMS: end}})
}

// The checkpoint holds the committed items and each speaker's open prefix,
// flagged partial and capped at 512 bytes, in (generation, start_ms) order.
// After a same-tenure drop, the next model session gets the history: the
// close committed the open utterances, so every item is ordinary.
func TestModelBridgeHistoryCheckpointAndReopen(t *testing.T) {
	adapter := newScriptAdapter(opusModelCaps())
	adapter.caps.History = realtime.HistoryLimits{MaxItems: 128, MaxBytes: 6144}
	_, s := startModelWorker(t, adapter, ModelBridgeConfig{Backoff: []time.Duration{10 * time.Millisecond}})
	open := liveModel(t, adapter, s)
	require.Empty(t, open.req.History, "the first session has no history")
	long := strings.Repeat("y", 700)
	say(open, realtime.SpeakerUser, "hello", 0, 400)
	say(open, realtime.SpeakerAssistant, "hi there", 450, 900)
	say(open, realtime.SpeakerUser, "again", 2000, 2300) // 1.5 s of user silence: both commit
	say(open, realtime.SpeakerAssistant, long, 2100, 2600)
	want := []modelHistoryItem{
		{Speaker: realtime.SpeakerUser, Text: "hello", Generation: 1, StartMS: 0},
		{Speaker: realtime.SpeakerAssistant, Text: "hi there", Generation: 1, StartMS: 450},
		{Speaker: realtime.SpeakerUser, Text: "again", Generation: 1, StartMS: 2000, Partial: true},
		{Speaker: realtime.SpeakerAssistant, Text: long[:realtime.PartialPrefixBytes], Generation: 1, StartMS: 2100, Partial: true},
	}
	require.Eventually(t, func() bool { return len(durableModelHistory(t, s)) == len(want) }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, want, durableModelHistory(t, s))

	open.session.drop(realtime.NewFailure(realtime.ReasonConnectionLost, "test_drop"))
	next := adapter.next(t)
	t.Cleanup(next.session.Close)
	require.Equal(t, uint64(2), next.req.Scope.Generation)
	require.Equal(t, []realtime.HistoryItem{
		{Speaker: realtime.SpeakerUser, Text: "hello", Generation: 1, StartMS: 0},
		{Speaker: realtime.SpeakerAssistant, Text: "hi there", Generation: 1, StartMS: 450},
		{Speaker: realtime.SpeakerUser, Text: "again", Generation: 1, StartMS: 2000},
		{Speaker: realtime.SpeakerAssistant, Text: long, Generation: 1, StartMS: 2100},
	}, next.req.History)
	require.Eventually(t, func() bool {
		h := durableModelHistory(t, s)
		return len(h) == 4 && !h[3].Partial && h[3].Text == long
	}, 5*time.Second, 10*time.Millisecond, "the close commit reaches the checkpoint")
}

// Before admission, the history is trimmed oldest first until its encoding
// fits the registration's MaxHistoryBytes; trimmed items are gone for good.
func TestModelBridgeHistoryTrimmedToMaxHistoryBytes(t *testing.T) {
	adapter := newScriptAdapter(opusModelCaps())
	adapter.caps.History = realtime.HistoryLimits{MaxItems: 128, MaxBytes: 6144}
	const limit = 1024
	_, s := startModelWorkerBounds(t, adapter, ModelBridgeConfig{Backoff: []time.Duration{10 * time.Millisecond}}, agenthost.Bounds{MaxHistoryBytes: limit})
	open := liveModel(t, adapter, s)
	var texts []string
	for i := range 10 {
		text := string(rune('a'+i)) + strings.Repeat(".", 199)
		texts = append(texts, text)
		say(open, realtime.SpeakerUser, text, int64(i)*2000, int64(i)*2000+100) // each commits the one before
	}
	// 200-byte texts encode to about 240 bytes: four fit 1,024.
	require.Eventually(t, func() bool {
		h := durableModelHistory(t, s)
		return len(h) > 0 && h[len(h)-1].Text == texts[9]
	}, 5*time.Second, 10*time.Millisecond)
	h := durableModelHistory(t, s)
	encoded, err := json.Marshal(h)
	require.NoError(t, err)
	require.LessOrEqual(t, len(encoded), limit)
	require.Len(t, h, 4)
	for i, it := range h {
		require.Equal(t, texts[6+i], it.Text, "only the oldest were trimmed")
	}
	open.session.drop(realtime.NewFailure(realtime.ReasonConnectionLost, "test_drop"))
	next := adapter.next(t)
	t.Cleanup(next.session.Close)
	require.Len(t, next.req.History, 4)
	require.Equal(t, texts[6], next.req.History[0].Text)
}

// encodeModelHistory keeps the longest suffix whose JSON array fits.
func TestEncodeModelHistory(t *testing.T) {
	items := []realtime.HistoryItem{
		{Speaker: realtime.SpeakerUser, Text: "one", Generation: 1},
		{Speaker: realtime.SpeakerAssistant, Text: "two", Generation: 1, StartMS: 5},
		{Speaker: realtime.SpeakerUser, Text: "three", Generation: 2, Partial: true},
	}
	_, all := encodeModelHistory(items, 1<<20)
	require.JSONEq(t, `[{"s":"user","t":"one","g":1,"m":0},{"s":"assistant","t":"two","g":1,"m":5},{"s":"user","t":"three","g":2,"m":0,"p":true}]`, string(all))
	for limit := range len(all) + 2 {
		kept, encoded := encodeModelHistory(items, limit)
		require.LessOrEqual(t, len(encoded), limit)
		require.True(t, slices.Equal(items[len(items)-len(kept):], kept), "a suffix: the oldest go first")
		if len(kept) < len(items) {
			_, bigger := encodeModelHistory(items[len(items)-len(kept)-1:], 1<<20)
			require.Greater(t, len(bigger), limit, "the longest suffix that fits")
		}
		if len(kept) == 0 {
			require.Nil(t, encoded)
		}
	}
}

// Caller barge-in: the vendor's speech-started event flushes the buffered
// rest of the model's reply. Packets of the current reply already sent stay
// sent; none of the rest is sent later, and the next reply plays.
func TestModelBridgeBargeInFlushesPlayout(t *testing.T) {
	adapter := newScriptAdapter(opusModelCaps())
	_, s := startModelWorker(t, adapter, ModelBridgeConfig{})
	open := liveModel(t, adapter, s)
	status := func() ModelBridgeStatus {
		s.mu.Lock()
		defer s.mu.Unlock()
		return *s.modelStatusLocked()
	}
	reply := realtimetest.FixtureM(150, realtimetest.TOC20ms)
	for _, p := range reply {
		open.sink.Audio(open.req.Scope, realtime.Packet{Payload: p})
	}
	s.mu.Lock()
	buffered := s.unit.agent.v2.model.playout.Buffered()
	s.mu.Unlock()
	require.Greater(t, buffered, 2*time.Second)
	open.sink.Event(open.req.Scope, realtime.Event{Kind: realtime.EventSpeechStarted})
	s.mu.Lock()
	buffered = s.unit.agent.v2.model.playout.Buffered()
	s.mu.Unlock()
	require.Zero(t, buffered, "the rest of the reply is flushed")
	flushed := status().Playout.Flushed
	require.GreaterOrEqual(t, flushed, uint64(100))
	// A stale scope's barge-in flushes nothing.
	stale := open.req.Scope
	stale.Generation++
	open.sink.Audio(open.req.Scope, realtime.Packet{Payload: realtimetest.FixtureM(151, realtimetest.TOC20ms)[150]})
	open.sink.Event(stale, realtime.Event{Kind: realtime.EventSpeechStarted})
	require.Equal(t, flushed, status().Playout.Flushed)
}
