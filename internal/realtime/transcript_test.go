package realtime_test

import (
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/stretchr/testify/require"
)

// The ADR 0021 values, pinned here as literals so a changed constant fails.
const (
	silenceMS   = 1500
	commitBytes = 1024
	prefixBytes = 512
)

const (
	user      = realtime.SpeakerUser
	assistant = realtime.SpeakerAssistant
)

var t0 = time.Unix(1_700_000_000, 0)

func newTranscript() *realtime.Transcript { return realtime.NewTranscript(1<<20, 32) }

func frag(s realtime.Speaker, text string, start, end int64) realtime.TranscriptFragment {
	return realtime.TranscriptFragment{Speaker: s, Text: text, StartMS: start, EndMS: end}
}

func cum(text string, at int64) realtime.TranscriptFragment {
	f := frag(user, text, at, at)
	f.Cumulative = true
	return f
}

func item(s realtime.Speaker, text string, g uint64, start int64) realtime.HistoryItem {
	return realtime.HistoryItem{Speaker: s, Text: text, Generation: g, StartMS: start}
}

func partial(s realtime.Speaker, text string, g uint64, start int64) realtime.HistoryItem {
	it := item(s, text, g, start)
	it.Partial = true
	return it
}

// items is the transcript in history order.
func items(tr *realtime.Transcript) []realtime.HistoryItem {
	out := tr.Snapshot()
	realtime.SortHistory(out)
	return out
}

// Assembly: fragments append exactly as received, in arrival order, and the
// utterance keeps the first fragment's start_ms. Before any commit, each
// speaker's open text is a partial item.
func TestTranscriptAppendsFragments(t *testing.T) {
	tr := newTranscript()
	tr.Fragment(t0, 1, frag(user, "Hel", 100, 200))
	tr.Fragment(t0, 1, frag(user, "lo, ", 200, 300))
	tr.Fragment(t0, 1, frag(assistant, "Hi", 250, 400)) // overlap: both speakers talk
	tr.Fragment(t0, 1, frag(user, "there", 150, 350))   // arrival order, not start order
	require.Equal(t, []realtime.HistoryItem{partial(user, "Hello, there", 1, 100), partial(assistant, "Hi", 1, 250)}, items(tr))
	tr.Close()
	require.Equal(t, []realtime.HistoryItem{item(user, "Hello, there", 1, 100), item(assistant, "Hi", 1, 250)}, items(tr))
}

// A cumulative vendor replaces the open utterance's text. Inside one vendor
// item, a size commit or the other speaker's commit keeps the committed
// prefix, so the next fragment adds only its tail. A silence (vendor clock
// or worker clock) ends the turn: the next fragment is a new item even when
// its text repeats. A fragment that does not extend the committed prefix is
// a new item too.
func TestTranscriptCumulative(t *testing.T) {
	t.Run("replaces", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, cum("what", 0))
		tr.Fragment(t0, 1, cum("what is", 100))
		tr.Fragment(t0, 1, cum("what is the", 200))
		require.Equal(t, []realtime.HistoryItem{partial(user, "what is the", 1, 0)}, items(tr))
	})
	t.Run("size commit keeps the prefix", func(t *testing.T) {
		tr := newTranscript()
		head := strings.Repeat("w", commitBytes)
		tr.Fragment(t0, 1, cum(head[:1000], 0))
		tr.Fragment(t0, 1, cum(head, 100)) // 1,024 B: commits
		tr.Fragment(t0, 1, cum(head+" and more", 200))
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, head, 1, 0), item(user, " and more", 1, 200)}, items(tr))
	})
	t.Run("other speaker's commit keeps the prefix", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, cum("what is the", 0))
		tr.Fragment(t0, 1, frag(assistant, strings.Repeat("a", commitBytes), 50, 60)) // commits both
		tr.Fragment(t0, 1, cum("what is the time", 100))
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, "what is the", 1, 0), item(assistant, strings.Repeat("a", commitBytes), 1, 50), item(user, " time", 1, 100)}, items(tr))
	})
	t.Run("vendor-clock silence starts a new item", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, cum("yes", 0))
		tr.Fragment(t0, 1, cum("yes", 2000))
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, "yes", 1, 0), item(user, "yes", 1, 2000)}, items(tr))
	})
	t.Run("idle silence starts a new item", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, cum("yes", 0))
		require.True(t, tr.Idle(t0.Add(silenceMS*time.Millisecond)))
		tr.Fragment(t0.Add(2*time.Second), 1, cum("yes", 500)) // a vendor clock that has not moved far
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, "yes", 1, 0), item(user, "yes", 1, 500)}, items(tr))
	})
	t.Run("close clears the baseline", func(t *testing.T) {
		// A 1,024 B cumulative fragment commits at once and keeps its
		// baseline; the session closes; generation 2 says the same text.
		tr := newTranscript()
		text := strings.Repeat("s", commitBytes)
		tr.Fragment(t0, 1, cum(text, 0))
		tr.Close()
		tr.Fragment(t0, 2, cum(text, 0))
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, text, 1, 0), item(user, text, 2, 0)}, items(tr))
	})
	t.Run("silence clears a baseline with no open text", func(t *testing.T) {
		tr := newTranscript()
		text := strings.Repeat("s", commitBytes)
		tr.Fragment(t0, 1, cum(text, 0))
		require.False(t, tr.Idle(t0.Add(silenceMS*time.Millisecond)), "nothing open to commit")
		tr.Fragment(t0.Add(2*time.Second), 1, cum(text, 500))
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, text, 1, 0), item(user, text, 1, 500)}, items(tr))
	})
	t.Run("a fragment that does not extend the prefix", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, cum("what is the", 0))
		tr.Fragment(t0, 1, frag(assistant, strings.Repeat("a", commitBytes), 50, 60))
		tr.Fragment(t0, 1, cum("and the date", 100))
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, "what is the", 1, 0), item(assistant, strings.Repeat("a", commitBytes), 1, 50), item(user, "and the date", 1, 100)}, items(tr))
	})
}

// Commit rules on the vendor clock: silence, 1,024 B, the other speaker's
// commit, a new generation.
func TestTranscriptCommitRules(t *testing.T) {
	t.Run("own silence", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, frag(user, "one", 0, 500))
		tr.Fragment(t0, 1, frag(user, " two", 1999, 2200)) // 1,499 ms of silence: same utterance
		tr.Fragment(t0, 1, frag(user, "three", 3700, 3900))
		require.Equal(t, []realtime.HistoryItem{item(user, "one two", 1, 0), partial(user, "three", 1, 3700)}, items(tr))
	})
	t.Run("expired silence commits before the next utterance opens", func(t *testing.T) {
		// The user ends at 100 ms, so the user's commit is due at 1,600 ms:
		// before the assistant's reply starts at 2,000 ms. The reply stays
		// one utterance.
		tr := newTranscript()
		tr.Fragment(t0, 1, frag(user, "question", 0, 100))
		tr.Fragment(t0, 1, frag(assistant, "hel", 2000, 2100))
		require.Equal(t, []realtime.HistoryItem{item(user, "question", 1, 0), partial(assistant, "hel", 1, 2000)}, items(tr))
		tr.Fragment(t0, 1, frag(assistant, "lo", 2100, 2200))
		require.Equal(t, []realtime.HistoryItem{item(user, "question", 1, 0), partial(assistant, "hello", 1, 2000)}, items(tr))
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, "question", 1, 0), item(assistant, "hello", 1, 2000)}, items(tr))
	})
	t.Run("a fragment that spans the other speaker's deadline", func(t *testing.T) {
		// The user's commit is due at 1,600 ms, inside the assistant's
		// 1,000-1,700 ms fragment: the user commits after the reply started,
		// so the reply commits too, with the whole fragment.
		tr := newTranscript()
		reply := strings.Repeat("r", 700)
		tr.Fragment(t0, 1, frag(user, "question", 0, 100))
		tr.Fragment(t0, 1, frag(assistant, reply, 1000, 1700))
		require.Equal(t, []realtime.HistoryItem{item(user, "question", 1, 0), item(assistant, reply, 1, 1000)}, items(tr))
		tr.Fragment(t0, 1, frag(assistant, "more", 1700, 1800))
		require.Equal(t, []realtime.HistoryItem{item(user, "question", 1, 0), item(assistant, reply, 1, 1000), partial(assistant, "more", 1, 1700)}, items(tr))
	})
	t.Run("a deadline at the fragment's start", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, frag(user, "question", 0, 100))
		tr.Fragment(t0, 1, frag(assistant, "hel", 1600, 1700))
		tr.Fragment(t0, 1, frag(assistant, "lo", 1700, 1800))
		require.Equal(t, []realtime.HistoryItem{item(user, "question", 1, 0), partial(assistant, "hello", 1, 1600)}, items(tr))
	})
	t.Run("the other speaker's commit", func(t *testing.T) {
		// The user's reply started before the assistant's silence commit:
		// it commits too.
		tr := newTranscript()
		tr.Fragment(t0, 1, frag(assistant, "answer", 0, 100))
		tr.Fragment(t0, 1, frag(user, "mm", 200, 300))
		tr.Fragment(t0, 1, frag(user, "hm", 1600, 1700)) // the assistant is 1,500 ms silent
		require.Equal(t, []realtime.HistoryItem{item(assistant, "answer", 1, 0), item(user, "mm", 1, 200), partial(user, "hm", 1, 1600)}, items(tr))
	})
	t.Run("size", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, frag(assistant, strings.Repeat("x", commitBytes-1), 0, 100))
		require.True(t, items(tr)[0].Partial)
		tr.Fragment(t0, 1, frag(assistant, "y", 100, 110))
		tr.Fragment(t0, 1, frag(assistant, "z", 110, 120))
		require.Equal(t, []realtime.HistoryItem{item(assistant, strings.Repeat("x", commitBytes-1)+"y", 1, 0), partial(assistant, "z", 1, 110)}, items(tr))
	})
	t.Run("new generation closes the old one", func(t *testing.T) {
		tr := newTranscript()
		tr.Fragment(t0, 1, frag(user, "before", 900, 1000))
		tr.Fragment(t0, 2, frag(user, "after", 0, 100)) // the new session's clock restarts at zero
		require.Equal(t, []realtime.HistoryItem{item(user, "before", 1, 900), partial(user, "after", 2, 0)}, items(tr))
	})
}

// Trailing silence on the worker clock: 1.5 s with no fragment from a
// speaker commits its utterance, and with it the other speaker's.
func TestTranscriptIdle(t *testing.T) {
	tr := newTranscript()
	tr.Fragment(t0, 1, frag(user, "last words", 0, 100))
	tr.Fragment(t0.Add(time.Second), 1, frag(assistant, "ok", 200, 300))
	require.False(t, tr.Idle(t0.Add((silenceMS-1)*time.Millisecond)))
	require.Equal(t, []realtime.HistoryItem{partial(user, "last words", 1, 0), partial(assistant, "ok", 1, 200)}, items(tr))
	require.True(t, tr.Idle(t0.Add(silenceMS*time.Millisecond)))
	require.Equal(t, []realtime.HistoryItem{item(user, "last words", 1, 0), item(assistant, "ok", 1, 200)}, items(tr))
	require.False(t, tr.Idle(t0.Add(time.Hour)), "nothing left open")
}

// A fragment that arrives after 1.5 s of worker silence starts a new
// utterance even when the host has not checked Idle since, and even when
// its vendor times show a shorter gap.
func TestTranscriptIdleBeforeFragment(t *testing.T) {
	tr := newTranscript()
	tr.Fragment(t0, 1, frag(user, "one", 0, 100))
	tr.Fragment(t0.Add(silenceMS*time.Millisecond), 1, frag(user, "two", 200, 300))
	require.Equal(t, []realtime.HistoryItem{item(user, "one", 1, 0), partial(user, "two", 1, 200)}, items(tr))
	tr.Fragment(t0.Add((2*silenceMS-1)*time.Millisecond), 1, frag(user, " more", 300, 400))
	require.Equal(t, []realtime.HistoryItem{item(user, "one", 1, 0), partial(user, "two more", 1, 200)}, items(tr), "1,499 ms: the same utterance")
}

// Order: (Generation, start_ms), user before assistant on ties, whatever
// the commit order. The assistant's size commit commits first, then the
// user's: the tie still puts the user first.
func TestTranscriptOrder(t *testing.T) {
	tr := newTranscript()
	tr.Fragment(t0, 1, frag(user, "u@0", 0, 300))
	tr.Fragment(t0, 1, frag(assistant, strings.Repeat("a", commitBytes), 0, 300)) // commits the assistant, then the user
	tr.Fragment(t0, 1, frag(user, "u@2500", 2500, 2600))
	tr.Fragment(t0, 1, frag(assistant, "a@2000", 2000, 2700)) // arrives after a later start
	tr.Close()
	tr.Fragment(t0, 2, frag(assistant, "g2 a@0", 0, 100))
	tr.Fragment(t0, 2, frag(user, "g2 u@0", 0, 100))
	tr.Close()
	require.Equal(t, []realtime.HistoryItem{
		item(user, "u@0", 1, 0), item(assistant, strings.Repeat("a", commitBytes), 1, 0),
		item(assistant, "a@2000", 1, 2000), item(user, "u@2500", 1, 2500),
		item(user, "g2 u@0", 2, 0), item(assistant, "g2 a@0", 2, 0),
	}, items(tr))
}

// The checkpoint view caps each open prefix at 512 bytes on a UTF-8
// boundary; the open text itself is not cut.
func TestTranscriptPartialPrefix(t *testing.T) {
	tr := newTranscript()
	long := strings.Repeat("a", prefixBytes-1) + "é" + "tail" // é straddles the cap
	tr.Fragment(t0, 1, frag(assistant, long, 0, 10))
	require.Equal(t, []realtime.HistoryItem{partial(assistant, strings.Repeat("a", prefixBytes-1), 1, 0)}, items(tr))
	tr.Close()
	require.Equal(t, long, items(tr)[0].Text)
}

// Committed items are bounded: text plus a per-item overhead, oldest
// evicted first. Open utterances do not count.
func TestTranscriptBound(t *testing.T) {
	tr := realtime.NewTranscript(100, 10)
	for i := range 6 {
		tr.Fragment(t0, 1, frag(user, strings.Repeat(string(rune('a'+i)), 30), int64(i)*2000, int64(i)*2000+10)) // each commits the one before
	}
	tr.Fragment(t0, 1, frag(assistant, strings.Repeat("z", 200), 10005, 10010))
	require.Equal(t, []realtime.HistoryItem{
		item(user, strings.Repeat("d", 30), 1, 6000), item(user, strings.Repeat("e", 30), 1, 8000),
		partial(user, strings.Repeat("f", 30), 1, 10000), partial(assistant, strings.Repeat("z", 200), 1, 10005),
	}, items(tr), "two committed items cost 80 of 100; a third would cost 120; open utterances do not count")
	tr.Close()
	require.Empty(t, items(tr), "the newest item alone costs 210: it and everything older go")
}

// Once an item is evicted, nothing at or before it in history order is
// kept: not an item that commits later through the cascade, a late
// fragment's item, or an open prefix.
func TestTranscriptEvictionBoundary(t *testing.T) {
	t.Run("cascade", func(t *testing.T) {
		tr := realtime.NewTranscript(1024, 32)
		tr.Fragment(t0, 1, frag(user, "older", 0, 100))
		tr.Fragment(t0, 1, frag(assistant, strings.Repeat("a", commitBytes), 200, 300)) // costs 1,056: evicts itself, then the user commits
		require.Empty(t, items(tr))
	})
	t.Run("late arrival and open prefix", func(t *testing.T) {
		tr := realtime.NewTranscript(100, 10)
		tr.Fragment(t0, 1, frag(user, strings.Repeat("a", 30), 1000, 1010))
		tr.Fragment(t0, 1, frag(user, strings.Repeat("b", 95), 3000, 3010)) // commits "a…"
		tr.Fragment(t0, 1, frag(user, "c", 5000, 5010))                     // commits "b…" (105): evicts it and "a…"
		require.Equal(t, []realtime.HistoryItem{partial(user, "c", 1, 5000)}, items(tr))
		tr.Fragment(t0, 1, frag(assistant, "late", 500, 600)) // sorts before the boundary
		require.Equal(t, []realtime.HistoryItem{partial(user, "c", 1, 5000)}, items(tr), "no open prefix before the boundary")
		tr.Close()
		require.Equal(t, []realtime.HistoryItem{item(user, "c", 1, 5000)}, items(tr))
	})
}

// At open, the oldest items are dropped until the rest fits the adapter's
// limits, and partial prefixes become ordinary items. Zero limits take none.
func TestOpenHistory(t *testing.T) {
	in := []realtime.HistoryItem{item(user, "aaaa", 1, 0), item(assistant, "bbbb", 1, 5), partial(user, "cc", 2, 0)}
	gptLive := realtime.HistoryLimits{MaxItems: 128, MaxBytes: 6144}
	require.Equal(t, []realtime.HistoryItem{item(user, "aaaa", 1, 0), item(assistant, "bbbb", 1, 5), item(user, "cc", 2, 0)}, realtime.OpenHistory(in, gptLive))
	require.Equal(t, []realtime.HistoryItem{item(assistant, "bbbb", 1, 5), item(user, "cc", 2, 0)}, realtime.OpenHistory(in, realtime.HistoryLimits{MaxItems: 2, MaxBytes: 6144}))
	require.Equal(t, []realtime.HistoryItem{item(assistant, "bbbb", 1, 5), item(user, "cc", 2, 0)}, realtime.OpenHistory(in, realtime.HistoryLimits{MaxItems: 128, MaxBytes: 9}))
	require.Equal(t, []realtime.HistoryItem{item(user, "cc", 2, 0)}, realtime.OpenHistory(in, realtime.HistoryLimits{MaxItems: 128, MaxBytes: 5}))
	require.Empty(t, realtime.OpenHistory(in, realtime.HistoryLimits{}))
	require.True(t, in[2].Partial, "the input is not changed")
	// 129 one-byte items: the 128-item limit drops only the first.
	many := make([]realtime.HistoryItem, 129)
	for i := range many {
		many[i] = item(user, "x", 1, int64(i))
	}
	require.Equal(t, many[1:], realtime.OpenHistory(many, gptLive))
	// 6,145 B in two items: the 6,144 B limit drops the first.
	two := []realtime.HistoryItem{item(user, "x", 1, 0), item(user, strings.Repeat("y", 6144), 1, 1)}
	require.Equal(t, two[1:], realtime.OpenHistory(two, gptLive))
}

// A restored history commits as ordinary items in history order; the next
// generation's fragments follow it, and the budget evicts the oldest.
func TestTranscriptRestore(t *testing.T) {
	tr := realtime.NewTranscript(3*(5+32), 32) // three 5-byte items
	partial := item(assistant, "three", 1, 900)
	partial.Partial = true
	tr.Restore([]realtime.HistoryItem{item(user, "two..", 1, 500), item(user, "one..", 1, 0), partial, item(user, "", 1, 950)})
	require.Equal(t, []realtime.HistoryItem{item(user, "one..", 1, 0), item(user, "two..", 1, 500), item(assistant, "three", 1, 900)}, tr.Snapshot())
	tr.Fragment(t0, 2, frag(user, "four.", 0, 100))
	tr.Close()
	require.Equal(t, []realtime.HistoryItem{item(user, "two..", 1, 500), item(assistant, "three", 1, 900), item(user, "four.", 2, 0)}, tr.Snapshot())
}
