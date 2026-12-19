package realtime_test

import (
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/stretchr/testify/require"
)

const (
	user      = realtime.SpeakerUser
	assistant = realtime.SpeakerAssistant
)

func frag(s realtime.Speaker, text string, start, end int64) realtime.TranscriptFragment {
	return realtime.TranscriptFragment{Speaker: s, Text: text, StartMS: start, EndMS: end}
}

func item(s realtime.Speaker, text string, g uint64, start int64) realtime.HistoryItem {
	return realtime.HistoryItem{Speaker: s, Text: text, Generation: g, StartMS: start}
}

func partial(s realtime.Speaker, text string, g uint64, start int64) realtime.HistoryItem {
	it := item(s, text, g, start)
	it.Partial = true
	return it
}

// Assembly: fragments append exactly as received, in arrival order, and the
// utterance keeps the first fragment's start_ms. Before any commit, each
// speaker's open text is a partial item.
func TestTranscriptAppendsFragments(t *testing.T) {
	var tr realtime.Transcript
	tr.Fragment(1, frag(user, "Hel", 100, 200))
	tr.Fragment(1, frag(user, "lo, ", 200, 300))
	tr.Fragment(1, frag(assistant, "Hi", 250, 400)) // overlap: both speakers talk
	tr.Fragment(1, frag(user, "there", 150, 350))   // arrival order, not start order
	require.Equal(t, []realtime.HistoryItem{partial(user, "Hello, there", 1, 100), partial(assistant, "Hi", 1, 250)}, tr.Items())
	tr.Close()
	require.Equal(t, []realtime.HistoryItem{item(user, "Hello, there", 1, 100), item(assistant, "Hi", 1, 250)}, tr.Items())
}

// A cumulative vendor replaces the open utterance's text. After a commit,
// a later cumulative fragment of the same vendor item adds only its tail; a
// fragment that does not extend the committed text starts a new item.
func TestTranscriptCumulativeReplaces(t *testing.T) {
	var tr realtime.Transcript
	cum := func(text string, at int64) realtime.TranscriptFragment {
		f := frag(user, text, at, at)
		f.Cumulative = true
		return f
	}
	tr.Fragment(1, cum("what", 0))
	tr.Fragment(1, cum("what is", 100))
	tr.Fragment(1, cum("what is the", 200))
	require.Equal(t, []realtime.HistoryItem{partial(user, "what is the", 1, 0)}, tr.Items())
	tr.Fragment(1, frag(assistant, "ok", 300, 400)) // the assistant's commit below commits the user too
	tr.Fragment(1, frag(assistant, strings.Repeat("a", realtime.CommitBytes), 400, 500))
	tr.Fragment(1, cum("what is the time", 600))
	tr.Fragment(1, cum("and the date", 700)) // a new vendor item
	tr.Close()
	require.Equal(t, []realtime.HistoryItem{
		item(user, "what is the", 1, 0),
		item(assistant, "ok"+strings.Repeat("a", realtime.CommitBytes), 1, 300),
		item(user, " time", 1, 600),
		item(user, "and the date", 1, 700),
	}, tr.Items())
}

// Commit rules: the speaker's silence on the vendor clock (shown by its own
// next fragment's start or the other speaker's fragment end), CommitBytes,
// the other speaker's commit, and session close.
func TestTranscriptCommitRules(t *testing.T) {
	t.Run("own silence", func(t *testing.T) {
		var tr realtime.Transcript
		tr.Fragment(1, frag(user, "one", 0, 500))
		tr.Fragment(1, frag(user, " two", 1999, 2200)) // 1,499 ms of silence: same utterance
		tr.Fragment(1, frag(user, "three", 3700, 3900))
		require.Equal(t, []realtime.HistoryItem{item(user, "one two", 1, 0), partial(user, "three", 1, 3700)}, tr.Items())
	})
	t.Run("other speaker's clock", func(t *testing.T) {
		var tr realtime.Transcript
		tr.Fragment(1, frag(user, "question", 0, 500))
		tr.Fragment(1, frag(assistant, "ans", 600, 1999))
		require.Equal(t, []realtime.HistoryItem{partial(user, "question", 1, 0), partial(assistant, "ans", 1, 600)}, tr.Items())
		// The vendor clock passes the user's end by 1.5 s: the user commits,
		// and the assistant's utterance, which started before, commits too.
		tr.Fragment(1, frag(assistant, "wer", 1999, 2000))
		tr.Fragment(1, frag(assistant, " more", 2000, 2100))
		require.Equal(t, []realtime.HistoryItem{item(user, "question", 1, 0), item(assistant, "answer", 1, 600), partial(assistant, " more", 1, 2000)}, tr.Items())
	})
	t.Run("size", func(t *testing.T) {
		var tr realtime.Transcript
		tr.Fragment(1, frag(assistant, strings.Repeat("x", realtime.CommitBytes-1), 0, 100))
		require.True(t, tr.Items()[0].Partial)
		tr.Fragment(1, frag(assistant, "y", 100, 110))
		tr.Fragment(1, frag(assistant, "z", 110, 120))
		require.Equal(t, []realtime.HistoryItem{item(assistant, strings.Repeat("x", realtime.CommitBytes-1)+"y", 1, 0), partial(assistant, "z", 1, 110)}, tr.Items())
	})
	t.Run("new generation closes the old one", func(t *testing.T) {
		var tr realtime.Transcript
		tr.Fragment(1, frag(user, "before", 900, 1000))
		tr.Fragment(2, frag(user, "after", 0, 100)) // the new session's clock restarts at zero
		require.Equal(t, []realtime.HistoryItem{item(user, "before", 1, 900), partial(user, "after", 2, 0)}, tr.Items())
	})
}

// Order: (Generation, start_ms), user before assistant on ties, whatever
// the commit order.
func TestTranscriptOrder(t *testing.T) {
	var tr realtime.Transcript
	tr.Fragment(1, frag(assistant, "a@0", 0, 300))
	tr.Fragment(1, frag(user, "u@0", 0, 300))
	tr.Fragment(1, frag(user, "u@2500", 2500, 2600)) // commits both
	tr.Fragment(1, frag(assistant, "a@2000", 2000, 2700))
	tr.Close()
	tr.Fragment(2, frag(user, "g2 u@0", 0, 100))
	tr.Fragment(2, frag(assistant, "g2 a@0", 0, 100))
	tr.Close()
	require.Equal(t, []realtime.HistoryItem{
		item(user, "u@0", 1, 0), item(assistant, "a@0", 1, 0),
		item(assistant, "a@2000", 1, 2000), item(user, "u@2500", 1, 2500),
		item(user, "g2 u@0", 2, 0), item(assistant, "g2 a@0", 2, 0),
	}, tr.Items())
}

// The checkpoint view caps each open prefix at 512 bytes on a UTF-8
// boundary; Forget drops the oldest committed items.
func TestTranscriptPartialPrefixAndForget(t *testing.T) {
	var tr realtime.Transcript
	tr.Fragment(1, frag(user, "old", 0, 10))
	tr.Close()
	long := strings.Repeat("a", realtime.PartialPrefixBytes-1) + "é" + "tail" // é straddles the cap
	tr.Fragment(2, frag(assistant, long, 0, 10))
	items := tr.Items()
	require.Equal(t, partial(assistant, strings.Repeat("a", realtime.PartialPrefixBytes-1), 2, 0), items[1])
	tr.Forget(1)
	require.Equal(t, []realtime.HistoryItem{items[1]}, tr.Items())
	tr.Close()
	require.Equal(t, long, tr.Items()[0].Text, "the open text itself is not cut")
}

// At open, the oldest items are dropped until the rest fits the adapter's
// limits, and partial prefixes become ordinary items. Zero limits take none.
func TestOpenHistory(t *testing.T) {
	items := []realtime.HistoryItem{item(user, "aaaa", 1, 0), item(assistant, "bbbb", 1, 5), partial(user, "cc", 2, 0)}
	require.Equal(t, []realtime.HistoryItem{item(user, "aaaa", 1, 0), item(assistant, "bbbb", 1, 5), item(user, "cc", 2, 0)}, realtime.OpenHistory(items, realtime.HistoryLimits{MaxItems: 128, MaxBytes: 6144}))
	require.Equal(t, []realtime.HistoryItem{item(assistant, "bbbb", 1, 5), item(user, "cc", 2, 0)}, realtime.OpenHistory(items, realtime.HistoryLimits{MaxItems: 2, MaxBytes: 6144}))
	require.Equal(t, []realtime.HistoryItem{item(assistant, "bbbb", 1, 5), item(user, "cc", 2, 0)}, realtime.OpenHistory(items, realtime.HistoryLimits{MaxItems: 128, MaxBytes: 9}))
	require.Equal(t, []realtime.HistoryItem{item(user, "cc", 2, 0)}, realtime.OpenHistory(items, realtime.HistoryLimits{MaxItems: 128, MaxBytes: 5}))
	require.Empty(t, realtime.OpenHistory(items, realtime.HistoryLimits{}))
	require.True(t, items[2].Partial, "the input is not changed")
}
