package realtime

import (
	"cmp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Text history rules (ADR 0021 "Text history"). The values are for review.
const (
	// CommitSilenceMS commits a speaker's open utterance after this much
	// silence: on the vendor clock, a later fragment that starts this far
	// past the utterance's end; on the worker clock, no fragment from its
	// speaker for CommitSilence.
	CommitSilenceMS = 1500
	CommitSilence   = CommitSilenceMS * time.Millisecond
	// CommitBytes commits an open utterance once its text reaches this size.
	CommitBytes = 1024
	// PartialPrefixBytes caps each speaker's open prefix in a checkpoint.
	PartialPrefixBytes = 512
)

// Transcript assembles a call's normalized transcript fragments into text
// history. Each speaker has at most one open utterance. Appended fragments
// (GPT-Live) extend it in arrival order and keep the first fragment's
// StartMS; a cumulative fragment (Grok) replaces its text. An open utterance
// commits on its speaker's silence, at CommitBytes, when the other speaker's
// utterance commits, or when the model session closes.
//
// Vendor times are relative to one model session, so items carry their
// model generation and sort by (Generation, StartMS), user before assistant.
//
// Committed items are bounded: each costs its text length plus a per-item
// overhead, and the oldest are evicted while the total exceeds the budget.
// With a budget no larger than the host's encoded history limit, and an
// overhead no larger than any item's encoded overhead, eviction removes only
// items that no later trim could keep. History keeps a suffix: once an item
// is evicted, no item at or before it in history order is kept, even one
// that commits later. Transcript is not safe for concurrent use; the host
// guards it.
type Transcript struct {
	budget, overhead int
	cost             int // of the committed items
	generation       uint64
	committed        []HistoryItem // in history order
	open             [2]utterance  // by speakerIndex
	// base is the part of a speaker's current cumulative vendor item that
	// already committed, so a later cumulative fragment of that item adds
	// only its tail.
	base [2]string
	// last is each speaker's last fragment arrival on the worker clock.
	last [2]time.Time
	// evicted is the order key of the newest evicted item, if evictedAny:
	// the boundary of the kept suffix.
	evicted    HistoryItem
	evictedAny bool
}

type utterance struct {
	open           bool
	cumulative     bool
	text           string
	startMS, endMS int64
}

// NewTranscript bounds the committed items to budget bytes, counting
// overhead bytes per item.
func NewTranscript(budget, overhead int) *Transcript {
	return &Transcript{budget: budget, overhead: overhead}
}

func speakerIndex(s Speaker) int {
	if s == SpeakerAssistant {
		return 1
	}
	return 0
}

var speakers = [2]Speaker{SpeakerUser, SpeakerAssistant}

// Fragment adds one fragment of model generation g that arrived at now on
// the worker clock. A fragment of a newer generation first closes the older
// one, whose clock it does not share.
func (t *Transcript) Fragment(now time.Time, g uint64, f TranscriptFragment) {
	// Silence on the worker clock expired before this fragment arrived,
	// whenever the host last checked.
	t.Idle(now)
	if g != t.generation {
		t.Close()
		t.generation = g
	}
	// Silence on the vendor clock. The speaker's own fragment shows its
	// silence by where it starts. The other speaker's silence deadline (its
	// last end plus CommitSilenceMS) is reached at or before this fragment's
	// start: the other speaker commits before this fragment opens anything.
	// The deadline falls inside this fragment: the other speaker commits
	// after this utterance started, so the fragment joins first and commits
	// with it.
	i := speakerIndex(f.Speaker)
	u, other := &t.open[i], &t.open[1-i]
	if u.open && f.StartMS-u.endMS >= CommitSilenceMS {
		t.commit(i, false)
	}
	crossed := false
	if other.open {
		deadline := other.endMS + CommitSilenceMS
		if deadline <= f.StartMS {
			t.commit(1-i, false)
		} else {
			crossed = deadline <= f.EndMS
		}
	}
	text := f.Text
	if f.Cumulative {
		if strings.HasPrefix(text, t.base[i]) {
			text = text[len(t.base[i]):]
		} else {
			// The vendor started a new item: what is open belongs to the
			// old one.
			if u.open {
				t.commit(i, false)
			}
			t.base[i] = ""
		}
	}
	if !u.open {
		*u = utterance{open: true, cumulative: f.Cumulative, startMS: f.StartMS, endMS: f.EndMS}
	}
	if f.Cumulative {
		u.text = text
	} else {
		u.text += text
	}
	u.endMS = max(u.endMS, f.EndMS)
	t.last[i] = now
	switch {
	case crossed && other.open:
		t.commit(1-i, false) // and this utterance with it
	case len(u.text) >= CommitBytes:
		t.commit(i, true)
	}
}

// Idle ends the turn of every speaker that sent no fragment for
// CommitSilence before now, on the worker clock: its open utterance
// commits, and its cumulative baseline expires. It reports whether any
// utterance committed.
func (t *Transcript) Idle(now time.Time) bool {
	committed := false
	for i := range t.open {
		if now.Sub(t.last[i]) < CommitSilence {
			continue
		}
		if t.open[i].open {
			t.commit(i, false)
			committed = true
		}
		t.base[i] = ""
	}
	return committed
}

// Close commits both open utterances: the model session ended, and with it
// every vendor item.
func (t *Transcript) Close() {
	for i := range t.open {
		t.commitOne(i, false)
	}
	t.base = [2]string{}
}

// commit commits speaker i's open utterance, and with it the other
// speaker's, which started before this commit. A size commit (sameItem)
// keeps speaker i's cumulative baseline, because the vendor item goes on;
// a silence starts a new turn, so the next cumulative fragment is a new
// item. The other speaker was not silent: its vendor item goes on.
func (t *Transcript) commit(i int, sameItem bool) {
	t.commitOne(i, sameItem)
	t.commitOne(1-i, true)
}

func (t *Transcript) commitOne(i int, sameItem bool) {
	u := t.open[i]
	if !u.open {
		return
	}
	t.open[i] = utterance{}
	switch {
	case !u.cumulative:
	case sameItem:
		t.base[i] += u.text
	default:
		t.base[i] = ""
	}
	if u.text == "" {
		return
	}
	t.add(HistoryItem{Speaker: speakers[i], Text: u.text, Generation: t.generation, StartMS: u.startMS})
}

// Restore commits the history a predecessor checkpointed, before this
// host's first model session. Its partial prefixes become ordinary items:
// the session that spoke them has ended. The budget still holds, so the
// oldest go first.
func (t *Transcript) Restore(items []HistoryItem) {
	for _, it := range items {
		if it.Text != "" {
			it.Partial = false
			t.add(it)
		}
	}
}

// add commits one item in history order, then evicts the oldest while the
// committed items exceed the budget. An item at or before the kept
// suffix's boundary is not kept.
func (t *Transcript) add(it HistoryItem) {
	if t.beforeBoundary(it) {
		return
	}
	at := sort.Search(len(t.committed), func(k int) bool { return compareHistory(it, t.committed[k]) < 0 })
	t.committed = slices.Insert(t.committed, at, it)
	t.cost += len(it.Text) + t.overhead
	evict := 0
	for t.cost > t.budget {
		t.cost -= len(t.committed[evict].Text) + t.overhead
		e := t.committed[evict]
		t.evicted, t.evictedAny = HistoryItem{Speaker: e.Speaker, Generation: e.Generation, StartMS: e.StartMS}, true // the order key only
		evict++
	}
	t.committed = slices.Delete(t.committed, 0, evict)
}

// beforeBoundary reports whether it sorts at or before the newest evicted
// item: keeping it would break the suffix.
func (t *Transcript) beforeBoundary(it HistoryItem) bool {
	return t.evictedAny && compareHistory(it, t.evicted) <= 0
}

// Snapshot copies the committed items and each speaker's open prefix,
// capped at PartialPrefixBytes and flagged Partial. It is not yet in
// history order (SortHistory), so a host can copy under its lock and sort
// outside it.
func (t *Transcript) Snapshot() []HistoryItem {
	out := make([]HistoryItem, 0, len(t.committed)+2)
	out = append(out, t.committed...)
	for i, u := range t.open {
		it := HistoryItem{Speaker: speakers[i], Text: prefix(u.text, PartialPrefixBytes), Generation: t.generation, StartMS: u.startMS, Partial: true}
		if u.open && u.text != "" && !t.beforeBoundary(it) {
			out = append(out, it)
		}
	}
	return out
}

// SortHistory orders items by (Generation, StartMS), user before assistant;
// equal keys keep their order.
func SortHistory(items []HistoryItem) { slices.SortStableFunc(items, compareHistory) }

func compareHistory(a, b HistoryItem) int {
	return cmp.Or(cmp.Compare(a.Generation, b.Generation), cmp.Compare(a.StartMS, b.StartMS), speakerIndex(a.Speaker)-speakerIndex(b.Speaker))
}

// OpenHistory is the history a new model session receives: the newest
// items, in order, that fit limits (oldest dropped first), with partial
// prefixes as ordinary items. Zero limits mean the adapter takes no history.
func OpenHistory(items []HistoryItem, limits HistoryLimits) []HistoryItem {
	start, size := len(items), 0
	for start > 0 && len(items)-start < limits.MaxItems && size+len(items[start-1].Text) <= limits.MaxBytes {
		start--
		size += len(items[start].Text)
	}
	out := slices.Clone(items[start:])
	for i := range out {
		out[i].Partial = false
	}
	return out
}

// prefix cuts s to at most n bytes on a UTF-8 boundary.
func prefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
