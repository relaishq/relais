package packettrace

import "math"

// Finding names the adjacent observations that bound a settled loss. Zero
// boundaries mean unlocalized. The analyzer has no input for injected rules.
type Finding struct {
	Ordinal     uint32 `json:"ordinal,omitempty"`
	SentAt      int64  `json:"sentAtNs"`
	Result      string `json:"result"`
	LastPresent string `json:"lastPresent,omitempty"`
	FirstAbsent string `json:"firstAbsent,omitempty"`
	LastSource  Source `json:"lastSource,omitempty"`
	FirstSource Source `json:"firstSource,omitempty"`
	Incomplete  bool   `json:"incompleteCoverage,omitempty"`
}
type CallSummary struct {
	LateApplicationEvents uint64    `json:"lateApplicationEvents,omitempty"`
	Call                  uint8     `json:"call"`
	Settled               int       `json:"settled"`
	Losses                int       `json:"losses"`
	Localized             int       `json:"localized"`
	Incomplete            bool      `json:"incompleteCoverage"`
	UncoveredTails        []Tail    `json:"uncoveredTails,omitempty"`
	Findings              []Finding `json:"findings,omitempty"`
}

var hopName = [...]string{"", "packetized", "socket-write", "caller-egress", "relay-public-ingress", "relay-private-egress", "worker-ingress", "worker-egress", "relay-private-ingress", "relay-public-egress", "caller-ingress", "socket-read", "track-read", "payload-match"}

type point struct {
	Source
	Event
}
type path [Matched + 1]Source
type traceIndex struct {
	late      lateReceipts
	coverage  coverage
	written   [6]int
	witness   [6]bool
	byHeader  map[wireKey][]point
	byOrdinal map[unitKey][]Event
	byTime    map[sendKey][]uint32
}
type wireKey struct {
	flow uint16
	Header
}
type unitKey struct {
	call    uint8
	ordinal uint32
}
type sendKey struct {
	call uint8
	sent int64
}

func Analyze(a *Archive) []CallSummary {
	if a.Validate() != nil {
		return nil
	}
	complete := a.complete()
	idx := indexTrace(a)
	var out []CallSummary
	for _, d := range a.Calls {
		// A quiet socket can have perfect drop counters even if its filter
		// selected the wrong flow. Require a known matched packet across the
		// whole path and enough successful write receipts for this call.
		covered := idx.witness[d.Call] && idx.written[d.Call] >= d.Settled
		r := CallSummary{LateApplicationEvents: idx.late.count(d.Call), Call: d.Call, Settled: d.Settled, Losses: d.Lost, Incomplete: !covered || d.Lost != len(d.LostAt) || idx.coverage.missing || (d.Lost == 0 && !complete), UncoveredTails: idx.coverage.tails}
		for _, at := range d.LostAt {
			f := Finding{Result: "unlocalized"}
			ords := idx.byTime[sendKey{d.Call, at}]
			if len(ords) == 1 {
				// A damaged earlier application chunk can lower this call's
				// write count. The target and both anchors carry their own
				// write receipts; only their path can establish this finding.
				f = idx.locate(d.Call, ords[0], d.Through)
			}
			f.SentAt = at
			if f.LastPresent != "" {
				r.Localized++
			} else if !complete || f.Incomplete {
				r.Incomplete = true
			}
			r.Findings = append(r.Findings, f)
		}
		out = append(out, r)
	}
	return out
}
func indexTrace(a *Archive) traceIndex {
	i := traceIndex{late: newLateReceipts(a), coverage: coverageFor(a), byHeader: map[wireKey][]point{}, byOrdinal: map[unitKey][]Event{}, byTime: map[sendKey][]uint32{}}
	for _, s := range a.Streams {
		for _, chunk := range s.Chunks {
			for _, e := range chunk.Events {
				if i.late.observe(e) {
					continue
				}
				if e.Ordinal != 0 {
					k := unitKey{e.Call, e.Ordinal}
					i.byOrdinal[k] = append(i.byOrdinal[k], e)
				}
				if e.Hop == SampleWritten {
					i.written[e.Call]++
					k := sendKey{e.Call, e.SentAt}
					i.byTime[k] = append(i.byTime[k], e.Ordinal)
				} else {
					k := wireKey{e.Flow, e.Header}
					i.byHeader[k] = append(i.byHeader[k], point{s.Source, e})
				}
			}
		}
	}
	for k := range i.byOrdinal {
		if !i.witness[k.call] {
			_, _, i.witness[k.call] = i.anchor(k.call, k.ordinal)
		}
	}
	return i
}

type pair struct{ input, echo Event }

func (i traceIndex) pair(call uint8, ord uint32) (p pair, ok bool) {
	written := false
	for _, e := range i.byOrdinal[unitKey{call, ord}] {
		switch e.Hop {
		case Packetized:
			if p.input.Hop != 0 {
				return p, false
			}
			p.input = e
		case Matched:
			if p.echo.Hop != 0 {
				return p, false
			}
			p.echo = e
		case SampleWritten:
			if written {
				return p, false
			}
			written = true
		}
	}
	return p, written && p.input.Hop != 0
}

// receipts rejects replay, SSRC/flow collisions and contradictory paths. The
// same header may legitimately occur in both directions (no RTP rewrite).
func (i traceIndex) receipts(p pair) (path, bool) {
	var hops path
	for _, leg := range []struct {
		e      Event
		lo, hi Hop
	}{{p.input, Packetized, WorkerIn}, {p.echo, WorkerOut, Matched}} {
		var seen [Matched + 1]bool
		for _, point := range i.byHeader[wireKey{leg.e.Flow, leg.e.Header}] {
			h := point.Hop
			if h < leg.lo || h > leg.hi {
				continue
			}
			if seen[h] || point.Call != 0 && point.Call != p.input.Call {
				return hops, false
			}
			seen[h] = true
			// A short or failed attempt records its header but does not
			// establish a successful UDP write at this boundary.
			if h == SocketWrite && (point.ErrorCode != 0 || point.Bytes != point.Length) {
				continue
			}
			hops[h] = point.Source
		}
	}
	return hops, true
}

type anchor struct {
	flow                     uint16
	inSSRC, outSSRC, tsDelta uint32
	seqDelta                 uint16
	hops                     path
}

func (i traceIndex) anchor(call uint8, ord uint32) (anchor, int64, bool) {
	p, ok := i.pair(call, ord)
	if !ok || p.echo.Hop != Matched || p.input.Flow != p.echo.Flow || i.late.affects(call, ord, p) {
		return anchor{}, 0, false
	}
	hops, ok := i.receipts(p)
	for _, s := range hops[1:] {
		if s == 0 {
			return anchor{}, 0, false
		}
	}
	if !ok || hops[WorkerIn] != hops[WorkerOut] || hops[RelayPublicIn] != hops[RelayPrivateOut] || hops[RelayPublicIn] != hops[RelayPrivateIn] || hops[RelayPublicIn] != hops[RelayPublicOut] {
		return anchor{}, 0, false
	}
	return anchor{p.input.Flow, p.input.SSRC, p.echo.SSRC, p.echo.TS - p.input.TS, p.echo.Seq - p.input.Seq, hops}, p.input.At, true
}
func (i traceIndex) locate(call uint8, ord uint32, through int64) Finding {
	f := Finding{Ordinal: ord, Result: "unlocalized"}
	if i.late.count(call) > 0 {
		// Conflicting evidence for either neighbor also invalidates the
		// predicted echo header, even when the target itself has no ordinal receipt.
		for _, n := range [...]uint32{ord - 1, ord, ord + 1} {
			p, _ := i.pair(call, n)
			if i.late.affects(call, n, p) {
				f.Incomplete = true
				return f
			}
		}
	}
	left, leftAt, ok := i.anchor(call, ord-1)
	if !ok {
		return f
	}
	right, rightAt, ok := i.anchor(call, ord+1)
	if !ok || left != right {
		return f
	}
	p, ok := i.pair(call, ord)
	if !ok || p.echo.Hop != 0 || p.input.Flow != left.flow || p.input.SSRC != left.inSSRC {
		return f
	}
	p.echo = Event{Flow: left.flow, Header: Header{left.outSSRC, p.input.Seq + left.seqDelta, p.input.TS + left.tsDelta}}
	if i.late.affects(call, ord, p) {
		f.Incomplete = true
		return f
	}
	hops, ok := i.receipts(p)
	if !ok {
		return f
	}
	var missing Hop
	for h := Packetized; h <= Matched; h++ {
		if hops[h] == 0 {
			if missing == 0 {
				missing = h
			}
		} else if missing != 0 || hops[h] != left.hops[h] {
			return f
		}
	}
	// The inferred echo header also depends on the two neighboring writes.
	// A missing replay during either anchor can invalidate that mapping.
	if i.coverage.version == 1 {
		// Shared-clock archives have only whole-source final receipts.
		through = max(leftAt, rightAt, p.input.At)
	}
	if !i.coverage.covers(left.hops, missing, interval{min(leftAt, rightAt, p.input.At), through}) {
		f.Incomplete = true
		return f
	}
	if missing == WorkerOut && !i.clearWorkerGap(call, ord, left.hops[WorkerIn], p) {
		return f
	}
	if missing > Packetized {
		f.Result = "localized"
		f.LastSource = left.hops[missing-1]
		f.FirstSource = left.hops[missing]
		f.LastPresent = hopName[missing-1]
		f.FirstAbsent = hopName[missing]
	}
	return f
}

// clearWorkerGap is called only after proving both neighboring paths and
// the target ingress. A different timestamp on the predicted sequence can
// be a rewrite even outside the interval. Within it, every worker output
// needs a known returned payload, including reordered or overlapping calls.
func (i traceIndex) clearWorkerGap(call uint8, ord uint32, worker Source, target pair) bool {
	left, _ := i.pair(call, ord-1)
	right, _ := i.pair(call, ord+1)
	workerAt := func(e Event, hop Hop) int64 {
		for _, p := range i.byHeader[wireKey{e.Flow, e.Header}] {
			if p.Source == worker && p.Hop == hop {
				return p.At
			}
		}
		return 0
	}
	before, after, ingress := workerAt(left.echo, WorkerOut), workerAt(right.echo, WorkerOut), workerAt(target.input, WorkerIn)
	stream := i.coverage.streams[worker]
	start, end := min(before, after, ingress), max(before, after)
	if ingress >= end {
		// Both returned neighbors preceded the reordered input. There is
		// no later adjacent anchor to rule out a subsequent rewritten echo.
		end = math.MaxInt64 // inspect every later recorded output
	}
	for _, chunk := range stream.Chunks {
		for _, e := range chunk.Events {
			if e.Hop != WorkerOut {
				continue
			}
			if e.SSRC == target.echo.SSRC && e.Seq == target.echo.Seq && e.TS != target.echo.TS {
				return false
			}
			if e.At >= start && e.At <= end && !i.explainedEgress(worker, e) {
				return false
			}
		}
	}
	return true
}
func (i traceIndex) explainedEgress(worker Source, e Event) bool {
	for _, p := range i.byHeader[wireKey{e.Flow, e.Header}] {
		if p.Hop == Matched {
			a, _, ok := i.anchor(p.Call, p.Ordinal)
			return ok && a.hops[WorkerOut] == worker
		}
	}
	return false
}
