package packettrace

import (
	"slices"
	"time"
)

// ClockOffset maps local journal nanoseconds to the application journal clock:
// application = local + OffsetNS, within UncertaintyNS throughout the stream.
type ClockOffset struct {
	OffsetNS      int64
	UncertaintyNS int64
}

// Window describes one sealed chunk on its source clock. Start is sampled
// after the preceding counter read and End before this one. A clean run of
// consecutive chunks also covers the counter reads between those chunks.
type Window struct {
	Start, End                    int64
	Before                        Stats
	RecordsBefore, RecordsThrough uint64
	StartDrained, EndDrained      bool
}

type boundary struct {
	after   int64
	stats   Stats
	records uint64
	drained bool
}

const (
	maxCheckpoints      = 8192
	maxCheckpointEvents = (MaxBytes - (8 << 20)) / 160
)

// NewCheckpointJournal records bounded checkpoints for hosts that can
// disappear before finalization. Independent journals need a measured Clock
// on each stream when assembled; the application journal is the reference.
func NewCheckpointJournal() *Journal {
	j := NewJournal()
	j.archive.Version = 2
	j.writers = make(map[Source]*Writer)
	j.limit = maxCheckpointEvents
	return j
}

// Now reads the same local monotonic clock used by events and checkpoints.
// A host can bracket this read to establish its offset and uncertainty.
func (j *Journal) Now() int64 { return time.Since(j.origin).Nanoseconds() + 1 }

func (w *Writer) active() bool {
	c := w.s.Chunks
	return len(c) > 0 && c[len(c)-1].Window == nil
}
func (w *Writer) newChunk() bool {
	if w.j.chunks >= maxCheckpoints {
		return false
	}
	w.j.chunks++
	w.s.ChunkCount++
	w.s.Chunks = append(w.s.Chunks, Chunk{Sequence: w.s.ChunkCount})
	return true
}

// seal runs under the journal lock. Packet statistics include frames still
// in the socket queue (or between recvfrom and Add). Such an edge cannot
// independently certify coverage. A later drained edge can close the window.
func (w *Writer) seal() {
	end := w.j.Now()
	if w.sample != nil {
		// getsockopt resets the kernel counters. Keep that read and the
		// comparison with w.received atomic with respect to Add and other seals.
		w.account(w.sample())
	}
	s := w.s
	c := &s.Chunks[len(s.Chunks)-1]
	drained := s.Source == Application || w.sample != nil && s.Stats.Reads > w.begin.stats.Reads &&
		s.Stats.Packets >= s.Stats.KernelDrops && s.Stats.Packets-s.Stats.KernelDrops == w.received
	c.Stats = s.Stats
	c.Window = &Window{Start: w.begin.after, End: end, Before: w.begin.stats,
		RecordsBefore: w.begin.records, RecordsThrough: s.Records, StartDrained: w.begin.drained, EndDrained: drained}
	w.begin = boundary{w.j.Now(), s.Stats, s.Records, drained}
}

// Checkpoint returns one detached chunk, addressed by its one-based sequence.
// Requesting the current chunk seals it, including a quiet interval. Retrying
// a sequence returns the same chunk. Final appears with the last chunk after
// Close. False means no such source/sequence or the bounded journal is full.
func (j *Journal) Checkpoint(source Source, sequence int) (Stream, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	w := j.writers[source]
	if w == nil || sequence < 1 || sequence > w.s.ChunkCount+1 {
		return Stream{}, false
	}
	s := w.s
	if sequence > s.ChunkCount {
		if s.Final != 0 || w.active() {
			return Stream{}, false
		}
		if !w.newChunk() {
			s.Stats.CapHits++
			return Stream{}, false
		}
	}
	if sequence == s.ChunkCount && w.active() {
		w.seal()
	}
	chunk := s.Chunks[sequence-1]
	window := *chunk.Window
	chunk.Window = &window
	chunk.Events = slices.Clone(chunk.Events)
	out := Stream{Source: source, Ready: s.Ready, ReceiveBufferBytes: s.ReceiveBufferBytes,
		ChunkCount: sequence, Records: window.RecordsThrough, Stats: chunk.Stats, Chunks: []Chunk{chunk}}
	if sequence == s.ChunkCount && s.Final != 0 {
		out.Final, out.Stats = s.Final, s.Stats
	}
	return out, true
}

func (s Stats) precedes(t Stats) bool {
	for call, count := range s.Late {
		if count > t.Late[call] {
			return false
		}
	}
	return s.Reads <= t.Reads && s.Packets <= t.Packets && s.KernelDrops <= t.KernelDrops &&
		s.UserDrops <= t.UserDrops && s.ParseFailures <= t.ParseFailures && s.CapHits <= t.CapHits
}

func (s *Stream) validCheckpoints(version int) bool {
	if s.Clock != nil && (version == 1 || s.Clock.UncertaintyNS < 0 || (s.Source == Application && *s.Clock != (ClockOffset{}))) {
		return false
	}
	var previous *Chunk
	for n := range s.Chunks {
		c := &s.Chunks[n]
		w := c.Window
		if version == 1 {
			if w != nil {
				return false
			}
			continue
		}
		if w == nil || w.Start < s.Ready || w.End < w.Start || s.Final != 0 && w.End > s.Final ||
			!w.Before.precedes(c.Stats) || !c.Stats.precedes(s.Stats) ||
			w.RecordsBefore > w.RecordsThrough || w.RecordsThrough > s.Records ||
			w.RecordsThrough-w.RecordsBefore != uint64(len(c.Events)) {
			return false
		}
		if c.Sequence == 1 && (w.RecordsBefore != 0 || w.Before != (Stats{}) || w.Start != s.Ready) {
			return false
		}
		if len(c.Events) > 0 && (c.Events[0].At < w.Start || c.Events[len(c.Events)-1].At > w.End) {
			return false
		}
		if previous != nil {
			p := previous.Window
			if w.Start < p.End || w.RecordsBefore < p.RecordsThrough || !previous.Stats.precedes(w.Before) {
				return false
			}
			if c.Sequence == previous.Sequence+1 && (w.Before != previous.Stats ||
				w.RecordsBefore != p.RecordsThrough || w.StartDrained != p.EndDrained) {
				return false
			}
		}
		previous = c
	}
	return true
}
