package packettrace

import "math"

// Tail is the uncovered end of a stream in source-local nanoseconds.
// After is zero without a certified interval. Until is zero without a final receipt.
type Tail struct {
	Source Source `json:"source"`
	After  int64  `json:"afterLocalNs"`
	Until  int64  `json:"untilLocalNs,omitempty"`
}

type interval struct{ start, end int64 }

type coverage struct {
	version  int
	expected uint32
	streams  map[Source]*Stream
	windows  map[Source][]interval
	tails    []Tail
	missing  bool
}

func (s *Stream) complete() bool {
	if s.Final == 0 || !s.Stats.clean() || len(s.Chunks) != s.ChunkCount {
		return false
	}
	var records uint64
	for _, c := range s.Chunks {
		if !c.Stats.clean() {
			return false
		}
		records += uint64(len(c.Events))
	}
	return records == s.Records && (s.Source == Application || s.Stats.Reads > 0 && records == s.Stats.Packets)
}

func coverageFor(a *Archive) coverage {
	c := coverage{version: a.Version, expected: a.Expected, streams: map[Source]*Stream{}, windows: map[Source][]interval{}}
	var observed uint32
	for _, s := range a.Streams {
		observed |= 1 << s.Source
		c.streams[s.Source] = s
		var lastCertified int
		if a.Version == 2 {
			c.windows[s.Source], lastCertified = certified(s)
		} else if s.complete() {
			c.windows[s.Source] = []interval{{s.Ready, s.Final}}
		}
		spans := c.windows[s.Source]
		var after int64
		if len(spans) > 0 {
			after = spans[len(spans)-1].end
		}
		tailMissing := len(spans) == 0
		if n := len(s.Chunks); n > 0 {
			last := s.Chunks[n-1]
			tailMissing = tailMissing || last.Sequence != s.ChunkCount || last.Window != nil && (lastCertified != s.ChunkCount || last.Stats != s.Stats)
		}
		if s.Final == 0 || tailMissing {
			c.tails = append(c.tails, Tail{Source: s.Source, After: after, Until: s.Final})
		}
	}
	for source := Application; source < 32; source++ {
		if (a.Expected&^observed)&(1<<source) != 0 {
			c.tails = append(c.tails, Tail{Source: source})
		}
	}
	const initial = (1 << (WorkerTwo + 1)) - 2
	c.missing = observed != a.Expected || observed&initial != initial
	return c
}

// A receipt after a missing chunk has its own starting counters. Extend an
// interval across internal sampling boundaries only while sequence, record
// inventory and cumulative counters agree. At both outer edges the socket
// must have accounted for every selected datagram.
func certified(s *Stream) ([]interval, int) {
	var last int
	var out []interval
	var first, published *Window
	prev := 0
	for _, chunk := range s.Chunks {
		w := chunk.Window
		if w == nil {
			return nil, 0
		}
		if chunk.Sequence != prev+1 {
			first = nil
		}
		prev = chunk.Sequence
		if w.Before.KernelDrops != chunk.Stats.KernelDrops || w.Before.UserDrops != chunk.Stats.UserDrops ||
			w.Before.ParseFailures != chunk.Stats.ParseFailures || w.Before.CapHits != chunk.Stats.CapHits {
			first = nil
			continue
		}
		if first == nil && w.StartDrained {
			first = w
		}
		if first == nil || !w.EndDrained {
			continue
		}
		if s.Source != Application && (chunk.Stats.Reads <= first.Before.Reads ||
			chunk.Stats.Packets-first.Before.Packets != w.RecordsThrough-first.RecordsBefore) {
			first = nil
			continue
		}
		last = chunk.Sequence
		if published == first {
			out[len(out)-1].end = w.End
		} else {
			out = append(out, interval{first.Start, w.End})
			published = first
		}
	}
	return out, last
}

func (c coverage) covers(hops path, missing Hop, window interval) bool {
	var required uint32
	for _, s := range hops[1:] {
		required |= 1 << s
	}
	// Before the first ingress on a leg the target has no observed receiver.
	// Its neighbors alone cannot exclude a redirect to an uncovered receiver.
	switch missing {
	case WorkerIn:
		required |= c.expected &^ ((1 << WorkerOne) - 1)
	case RelayPublicIn, RelayPrivateIn:
		required |= (1 << RelayOne) | (1 << RelayTwo)
	}
	for source := Application; source < 32; source++ {
		if required&(1<<source) == 0 {
			continue
		}
		target := window
		if c.version == 2 {
			// A reordered echo may follow both matched neighbors.
			if target.end < target.start {
				return false
			}
			if source != Application {
				s := c.streams[source]
				if s == nil || s.Clock == nil {
					return false
				}
				var ok bool
				target, ok = s.Clock.local(target)
				if !ok {
					return false
				}
			}
		}
		if !contains(c.windows[source], target) {
			return false
		}
	}
	return true
}
func contains(spans []interval, target interval) bool {
	for _, span := range spans {
		if span.start <= target.start && span.end >= target.end {
			return true
		}
	}
	return false
}
func (c ClockOffset) local(t interval) (interval, bool) {
	// Caller times are positive. Reject any shift or widening that cannot
	// be represented without wrapping.
	if c.OffsetNS < 0 && t.end > math.MaxInt64+c.OffsetNS {
		return interval{}, false
	}
	t.start -= c.OffsetNS
	t.end -= c.OffsetNS
	if t.start < math.MinInt64+c.UncertaintyNS || t.end > math.MaxInt64-c.UncertaintyNS {
		return interval{}, false
	}
	return interval{t.start - c.UncertaintyNS, t.end + c.UncertaintyNS}, true
}
