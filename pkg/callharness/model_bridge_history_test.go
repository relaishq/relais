package callharness

// ADR 0021 slice 2a gates, one tenure per call: text history across
// same-tenure reconnects, and caller barge-in.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/opusws/opuswsfake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/stretchr/testify/require"
)

// historyRecorder records the history each open hands the adapter.
type historyRecorder struct {
	realtime.Adapter
	mu      sync.Mutex
	history [][]realtime.HistoryItem
}

func (a *historyRecorder) Open(ctx context.Context, req realtime.OpenRequest, sink realtime.Sink) (realtime.Session, error) {
	a.mu.Lock()
	a.history = append(a.history, slices.Clone(req.History))
	a.mu.Unlock()
	return a.Adapter.Open(ctx, req, sink)
}

func (a *historyRecorder) recorded() [][]realtime.HistoryItem {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.history)
}

// spoken is one utterance a session's fake speaks as a single fragment.
type spoken struct {
	assistant  bool
	start, end int64
	tag        string
}

// The ADR 0021 slice 2 text gate. Three model sessions in one tenure; the
// fake drops each one after it speaks, and each session's vendor clock
// starts again at zero. Sessions 1 and 2 speak four utterances each, with a
// start_ms tie (user first) and an utterance that arrives after a
// later-starting one. The second session's input is the first session's
// history; the third session's input lists every kept item in (generation,
// start_ms) order, and trimming removed only the oldest. One run per trim:
// the adapter's 6,144 B, then the registration's MaxHistoryBytes before
// admission.
func TestModelBridgeSlice2TextGate(t *testing.T) {
	// Eight 1,000 B texts: 8,000 B, over GPT-Live's 6,144 B, drops two at
	// open. The default 8,192 B encoded history keeps seven, so the
	// adapter's trim decides. A 5,000 B MaxHistoryBytes keeps four before
	// admission, and those fit the adapter.
	t.Run("adapter limit", func(t *testing.T) { textGate(t, 0, 2) })
	t.Run("MaxHistoryBytes", func(t *testing.T) { textGate(t, 5000, 4) })
}

func textGate(t *testing.T, maxHistory, trimmed int) {
	script := []spoken{
		{false, 0, 500, "u-early"},
		{true, 0, 800, "a-early"},      // ties the user's start_ms
		{false, 3000, 3500, "u-late"},  // 1.5 s of user silence: both commit
		{true, 2500, 4000, "a-middle"}, // arrives last, starts before u-late
	}
	// Each text stays under the 1,024 B commit size.
	text := func(g int, tag string) string {
		head := fmt.Sprintf("g%d-%s:", g, tag)
		return head + strings.Repeat(".", 1000-len(head))
	}
	transcripts := func(create int) []gptlivefake.Transcript {
		if create > 2 {
			return nil
		}
		var out []gptlivefake.Transcript
		for _, s := range script {
			out = append(out, gptlivefake.Transcript{Output: s.assistant, Delta: text(create, s.tag), StartMS: s.start, EndMS: s.end})
		}
		return out
	}
	// History order: (generation, start_ms), user before assistant.
	var full []realtime.HistoryItem
	for g := 1; g <= 2; g++ {
		for _, i := range []int{0, 1, 3, 2} {
			s := script[i]
			speaker := realtime.SpeakerUser
			if s.assistant {
				speaker = realtime.SpeakerAssistant
			}
			full = append(full, realtime.HistoryItem{Speaker: speaker, Text: text(g, s.tag), Generation: uint64(g), StartMS: s.start})
		}
	}
	fake, err := gptlivefake.New(gptlivefake.Options{Key: modelTestKey, Fault: gptlivefake.FaultDropAfterOutput, TranscriptsFor: transcripts,
		Output: realtimetest.FixtureM(3, realtimetest.TOC20ms)})
	require.NoError(t, err)
	t.Cleanup(fake.Close)
	adapter := &historyRecorder{Adapter: gptAdapter(t, fake.URL)}
	r := startModelRig(t, adapter, modelRigConfig{renew: 100 * time.Millisecond, bounds: agenthost.Bounds{MaxHistoryBytes: maxHistory},
		budget: mediaworker.ModelBridgeConfig{CreatesPerWindow: 3, Backoff: []time.Duration{200 * time.Millisecond}}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	waitFor(t, 20*time.Second, "three creates", func() bool { return len(fake.Creates()) == 3 })

	creates := fake.Creates()
	inputs := func(items []realtime.HistoryItem) []gptlivefake.InputItem {
		var out []gptlivefake.InputItem
		for _, it := range items {
			typ := "input_text"
			if it.Speaker == realtime.SpeakerAssistant {
				typ = "output_text"
			}
			out = append(out, gptlivefake.InputItem{Role: string(it.Speaker), Type: typ, Text: it.Text})
		}
		return out
	}
	require.Zero(t, creates[0].InputItems, "the first session has no history")
	require.Equal(t, inputs(full[:4]), creates[1].Input, "the second session recovers the first one's history")
	require.Equal(t, inputs(full[trimmed:]), creates[2].Input, "every kept item, in order; only the oldest were trimmed")

	opens := adapter.recorded()
	require.Len(t, opens, 3)
	require.Equal(t, full[trimmed:], opens[2], "items carry (generation, start_ms)")
	require.Equal(t, uint64(3), r.status(t, call).Generation)
}

// Caller barge-in, end to end: the raw-Opus fake bursts a 3 s reply, 200 ms
// later reports that the caller started speaking, then speaks the next reply.
// The caller hears a prefix of the first reply and then the whole second
// one; the flushed rest never plays.
func TestModelBridgeBargeInFlushesRawPlayout(t *testing.T) {
	all := realtimetest.FixtureM(160, realtimetest.TOC20ms)
	first, second := all[:150], all[150:]
	fake := opuswsfake.New(opuswsfake.Options{Key: modelTestKey, Output: first, BargeIn: true, BargeInDelay: 200 * time.Millisecond, Reply: second, ReplyDelay: 300 * time.Millisecond})
	t.Cleanup(fake.Close)
	r := startModelRig(t, opusAdapter(t, fake.URL), modelRigConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := r.dial(t, ctx, 0)
	secondHashes := realtimetest.Hashes(second)
	waitFor(t, 15*time.Second, "the second reply reached the caller", func() bool {
		return slices.Contains(call.ReceivedAudio(), secondHashes[len(secondHashes)-1])
	})
	time.Sleep(300 * time.Millisecond) // a late flushed packet would arrive by now
	got := call.ReceivedAudio()
	played := len(got) - len(second)
	t.Logf("%d of %d packets played before the barge-in", played, len(first))
	require.Positive(t, played, "the reply started before the barge-in")
	require.Less(t, played, 40, "the first reply stopped at the barge-in, about 10 packets in")
	want := append(realtimetest.Hashes(first[:played]), secondHashes...)
	require.Empty(t, realtimetest.CompareHashes(got, want))
	status := r.status(t, call)
	require.Equal(t, uint64(len(first)-played), status.Playout.Flushed, "every unplayed packet of the first reply was flushed")
}
