package mediaworker

// ADR 0021 slice 2a at the worker: text history in the checkpoint, the
// trim before admission, history at the next open, and barge-in.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	clock := &fakeClock{} // no idle commit; a transaction runs only when the clock moves 500 ms
	clock.set(time.Unix(1_700_000_000, 0))
	useClock(s, clock)
	long := strings.Repeat("y", 700)
	say(open, realtime.SpeakerUser, "hello", 0, 400)
	say(open, realtime.SpeakerAssistant, "hi there", 450, 900)
	say(open, realtime.SpeakerUser, "again", 2000, 2300) // 1.5 s of user silence: both commit
	say(open, realtime.SpeakerAssistant, long, 2100, 2600)
	clock.add(500 * time.Millisecond)
	want := []modelHistoryItem{
		{Speaker: realtime.SpeakerUser, Text: "hello", Generation: 1, StartMS: 0},
		{Speaker: realtime.SpeakerAssistant, Text: "hi there", Generation: 1, StartMS: 450},
		{Speaker: realtime.SpeakerUser, Text: "again", Generation: 1, StartMS: 2000, Partial: true},
		{Speaker: realtime.SpeakerAssistant, Text: long[:512], Generation: 1, StartMS: 2100, Partial: true},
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
	clock.add(500 * time.Millisecond)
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

// fakeClock is the worker clock of the history tests; the host reads it
// under session.mu, the test sets it from its own goroutine.
type fakeClock struct{ ns atomic.Int64 }

func (c *fakeClock) now() time.Time      { return time.Unix(0, c.ns.Load()) }
func (c *fakeClock) set(at time.Time)    { c.ns.Store(at.UnixNano()) }
func (c *fakeClock) add(d time.Duration) { c.ns.Add(int64(d)) }
func useClock(s *session, c *fakeClock) {
	s.mu.Lock()
	s.unit.agent.v2.model.now = c.now
	s.mu.Unlock()
}
func readModel(s *session, read func(*modelHost)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	read(s.unit.agent.v2.model)
}

// Trailing silence: with no fragment for 1.5 s on the worker clock, the open
// utterances commit and reach the checkpoint while the model session is
// still live, though the transcript took no new fragment.
func TestModelBridgeHistoryIdleCommit(t *testing.T) {
	adapter := newScriptAdapter(opusModelCaps())
	_, s := startModelWorker(t, adapter, ModelBridgeConfig{})
	open := liveModel(t, adapter, s)
	clock := &fakeClock{}
	clock.set(time.Unix(1_700_000_000, 0))
	useClock(s, clock)
	say(open, realtime.SpeakerUser, "goodbye", 0, 400)
	partial := []modelHistoryItem{{Speaker: realtime.SpeakerUser, Text: "goodbye", Generation: 1, Partial: true}}
	require.Eventually(t, func() bool { return slices.Equal(partial, durableModelHistory(t, s)) }, 5*time.Second, 10*time.Millisecond)
	clock.add(1499 * time.Millisecond)
	require.Never(t, func() bool { return !slices.Equal(partial, durableModelHistory(t, s)) }, 200*time.Millisecond, 10*time.Millisecond, "1,499 ms of silence commits nothing")
	clock.add(time.Millisecond)
	committed := []modelHistoryItem{{Speaker: realtime.SpeakerUser, Text: "goodbye", Generation: 1}}
	require.Eventually(t, func() bool { return slices.Equal(committed, durableModelHistory(t, s)) }, 5*time.Second, 10*time.Millisecond)
	var live bool
	readModel(s, func(m *modelHost) { live = m.live != nil })
	require.True(t, live, "committed before any close")
}

// The transcript keeps no more committed text than MaxHistoryBytes could
// admit: 500 one-byte items under a 1,024 B limit leave at most 31
// committed items (33 B each) and the open one.
func TestModelBridgeHistoryTranscriptBounded(t *testing.T) {
	adapter := newScriptAdapter(opusModelCaps())
	_, s := startModelWorkerBounds(t, adapter, ModelBridgeConfig{}, agenthost.Bounds{MaxHistoryBytes: 1024})
	open := liveModel(t, adapter, s)
	for i := range 500 {
		say(open, realtime.SpeakerUser, "x", int64(i)*2000, int64(i)*2000+10) // each commits the one before
	}
	var n int
	readModel(s, func(m *modelHost) { n = len(m.transcript.Snapshot()) })
	require.Equal(t, 32, n)
}

// A history transaction refused for the snapshot byte budget changes
// nothing, though its encoding was trimmed: the store keeps the old history,
// and the retry once the budget refills stores every item that fits by then.
// Under a 1,024 B limit, a committed 500 B item and an open 455 B one encode
// to 1,032 B, so the refused transaction holds only the open one. After the
// close, both encode to 1,023 B: the retry and the next session keep both.
func TestModelBridgeHistoryRefusedThenRetried(t *testing.T) {
	adapter := newScriptAdapter(opusModelCaps())
	adapter.caps.History = realtime.HistoryLimits{MaxItems: 128, MaxBytes: 6144}
	_, s := startModelWorkerBounds(t, adapter, ModelBridgeConfig{Backoff: []time.Duration{10 * time.Millisecond}}, agenthost.Bounds{MaxHistoryBytes: 1024})
	open := liveModel(t, adapter, s)
	clock := &fakeClock{} // a transaction runs only when the clock moves 500 ms
	clock.set(time.Unix(1_700_000_000, 0))
	useClock(s, clock)
	a, b := strings.Repeat("a", 500), strings.Repeat("b", 455)
	itemA := realtime.HistoryItem{Speaker: realtime.SpeakerUser, Text: a, Generation: 1}
	itemB := realtime.HistoryItem{Speaker: realtime.SpeakerUser, Text: b, Generation: 1, StartMS: 2000}
	partialB := itemB
	partialB.Partial = true
	_, full := encodeModelHistory([]realtime.HistoryItem{itemA, partialB}, 1<<20)
	require.Len(t, full, 1032)
	_, closed := encodeModelHistory([]realtime.HistoryItem{itemA, itemB}, 1<<20)
	require.Len(t, closed, 1023)

	say(open, realtime.SpeakerUser, a, 0, 100)
	old := []modelHistoryItem{{Speaker: realtime.SpeakerUser, Text: a, Generation: 1, Partial: true}}
	require.Eventually(t, func() bool { return slices.Equal(old, durableModelHistory(t, s)) }, 5*time.Second, 10*time.Millisecond)
	// Clamp the byte budget to 1.5 hot checkpoints: hot writes go on, but a
	// history transaction, which reserves two hot checkpoints and more, is
	// refused. The clock is read before the budget lock: a checkpoint
	// writer takes session.mu, then the budget lock.
	c := &s.unit.checkpoint
	clamp := float64(s.snapshotLimits().MaxBytes) * 3 / 2
	stop, stopped, clamped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		first := true
		for {
			now := s.taskNow()
			c.snapshotBudgetMu.Lock()
			c.snapshotBytesBudget = snapshotBucket{tokens: clamp, at: now}
			c.snapshotBudgetMu.Unlock()
			if first {
				close(clamped)
				first = false
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	release := sync.OnceFunc(func() { close(stop); <-stopped })
	t.Cleanup(release)
	<-clamped
	say(open, realtime.SpeakerUser, b, 2000, 2100) // commits a
	clock.add(500 * time.Millisecond)
	require.Eventually(t, func() bool {
		var retry uint64
		readModel(s, func(m *modelHost) { retry = m.historyRetry })
		return retry > 0
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, old, durableModelHistory(t, s), "the refused history is not stored")

	open.session.drop(realtime.NewFailure(realtime.ReasonConnectionLost, "test_drop")) // closes b
	next := adapter.next(t)
	t.Cleanup(next.session.Close)
	require.Equal(t, []realtime.HistoryItem{itemA, itemB}, next.req.History)
	release()
	c.snapshotBudgetMu.Lock()
	c.snapshotBytesBudget = snapshotBucket{} // full
	c.snapshotBudgetMu.Unlock()
	clock.add(500 * time.Millisecond) // the retry
	want := []modelHistoryItem{
		{Speaker: realtime.SpeakerUser, Text: a, Generation: 1},
		{Speaker: realtime.SpeakerUser, Text: b, Generation: 1, StartMS: 2000},
	}
	require.Eventually(t, func() bool { return slices.Equal(want, durableModelHistory(t, s)) }, 5*time.Second, 10*time.Millisecond)
}

// encodeModelHistory sorts, then keeps the longest suffix whose JSON array
// fits.
func TestEncodeModelHistory(t *testing.T) {
	items := []realtime.HistoryItem{
		{Speaker: realtime.SpeakerUser, Text: "one", Generation: 1},
		{Speaker: realtime.SpeakerAssistant, Text: "two", Generation: 1, StartMS: 5},
		{Speaker: realtime.SpeakerUser, Text: "three", Generation: 2, Partial: true},
	}
	_, all := encodeModelHistory(slices.Clone([]realtime.HistoryItem{items[2], items[0], items[1]}), 1<<20)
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
	// The smallest item, with its separator, is the transcript's per-item
	// overhead: no encoding is smaller than the cost the transcript counts.
	_, smallest := encodeModelHistory([]realtime.HistoryItem{{Speaker: realtime.SpeakerUser, Generation: 1}}, 1<<20)
	require.Len(t, smallest, 32+1)
	require.Equal(t, 32, modelHistoryItemOverhead)
}

// Caller barge-in: the vendor's speech-started event flushes the buffered
// rest of the model's reply. Packets of the current reply already sent stay
// sent; none of the rest is sent later, and the next reply plays.
func TestModelBridgeBargeInFlushesPlayout(t *testing.T) {
	adapter := newScriptAdapter(opusModelCaps())
	w, s := startModelWorker(t, adapter, ModelBridgeConfig{})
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
	// A stale scope's barge-in flushes nothing. The pacer holds, so only a
	// flush could change the buffer.
	w.paused.Store(true)
	t.Cleanup(func() { w.paused.Store(false) })
	for _, p := range realtimetest.FixtureM(10, realtimetest.TOC20ms) {
		open.sink.Audio(open.req.Scope, realtime.Packet{Payload: p})
	}
	s.mu.Lock()
	buffered = s.unit.agent.v2.model.playout.Buffered()
	s.mu.Unlock()
	require.Equal(t, 200*time.Millisecond, buffered)
	stale := open.req.Scope
	stale.Generation++
	open.sink.Event(stale, realtime.Event{Kind: realtime.EventSpeechStarted})
	s.mu.Lock()
	after := s.unit.agent.v2.model.playout.Buffered()
	s.mu.Unlock()
	require.Equal(t, buffered, after)
	require.Equal(t, flushed, status().Playout.Flushed)
}
