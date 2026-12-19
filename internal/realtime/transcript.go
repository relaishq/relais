package realtime

import (
	"cmp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Text history rules (ADR 0021 "Text history"). The values are for review.
const (
	// CommitSilenceMS commits a speaker's open utterance once the vendor
	// clock has moved this far past its last fragment's end with no new
	// fragment from that speaker.
	CommitSilenceMS = 1500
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
// Transcript is not safe for concurrent use; the host guards it.
type Transcript struct {
	generation uint64
	committed  []HistoryItem // in commit order; Items sorts
	open       [2]utterance  // by speakerIndex
	// base is the part of a speaker's current cumulative vendor text that
	// already committed, so a later cumulative fragment adds only its tail.
	base [2]string
}

type utterance struct {
	open           bool
	cumulative     bool
	text           string
	startMS, endMS int64
}

func speakerIndex(s Speaker) int {
	if s == SpeakerAssistant {
		return 1
	}
	return 0
}

var speakers = [2]Speaker{SpeakerUser, SpeakerAssistant}

// Fragment adds one fragment of model generation g. A fragment of a newer
// generation first closes the older one, whose clock it does not share.
func (t *Transcript) Fragment(g uint64, f TranscriptFragment) {
	if g != t.generation {
		t.Close()
		t.generation = g
	}
	// Silence: the vendor clock passed an open utterance's end by
	// CommitSilenceMS without a fragment from its speaker. The speaker's own
	// next fragment shows it by its start, before it joins; the other
	// speaker's fragment shows it by its end, after it joins.
	i := speakerIndex(f.Speaker)
	u, other := &t.open[i], &t.open[1-i]
	if u.open && f.StartMS-u.endMS >= CommitSilenceMS {
		t.commit(i)
	}
	text := f.Text
	if f.Cumulative {
		if strings.HasPrefix(text, t.base[i]) {
			text = text[len(t.base[i]):]
		} else {
			// The vendor started a new item: what is open belongs to the
			// old one.
			if u.open {
				t.commit(i)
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
	if other.open && f.EndMS-other.endMS >= CommitSilenceMS || len(u.text) >= CommitBytes {
		t.commit(i)
	}
}

// Close commits both open utterances: the model session ended.
func (t *Transcript) Close() {
	for i := range t.open {
		t.commitOne(i)
	}
	t.base = [2]string{}
}

// commit commits speaker i's open utterance, and with it the other
// speaker's, which started before this commit.
func (t *Transcript) commit(i int) {
	t.commitOne(i)
	t.commitOne(1 - i)
}

func (t *Transcript) commitOne(i int) {
	u := t.open[i]
	if !u.open {
		return
	}
	t.open[i] = utterance{}
	if u.cumulative {
		t.base[i] += u.text
	}
	if u.text != "" {
		t.committed = append(t.committed, HistoryItem{Speaker: speakers[i], Text: u.text, Generation: t.generation, StartMS: u.startMS})
	}
}

// Items returns the committed items and each speaker's open prefix, capped
// at PartialPrefixBytes and flagged Partial, in history order.
func (t *Transcript) Items() []HistoryItem {
	out := slices.Clone(t.committed)
	for i, u := range t.open {
		if u.open && u.text != "" {
			out = append(out, HistoryItem{Speaker: speakers[i], Text: prefix(u.text, PartialPrefixBytes), Generation: t.generation, StartMS: u.startMS, Partial: true})
		}
	}
	SortHistory(out)
	return out
}

// Forget drops the n oldest committed items, in history order: trimming
// removed them.
func (t *Transcript) Forget(n int) {
	SortHistory(t.committed)
	t.committed = slices.Delete(t.committed, 0, min(n, len(t.committed)))
}

// SortHistory orders items by (Generation, StartMS), user before assistant;
// equal keys keep their order.
func SortHistory(items []HistoryItem) {
	slices.SortStableFunc(items, func(a, b HistoryItem) int {
		return cmp.Or(cmp.Compare(a.Generation, b.Generation), cmp.Compare(a.StartMS, b.StartMS), speakerIndex(a.Speaker)-speakerIndex(b.Speaker))
	})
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
