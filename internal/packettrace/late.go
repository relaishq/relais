package packettrace

// A callback can finish after the caller collected its delivery counts.
// Keep it as evidence of a possible conflict, outside the set of timely
// receipts that can establish a path.
type lateReceipts struct {
	through            [6]int64
	reported, observed [6]uint64
	units              map[unitKey]bool
	headers            map[wireKey]uint8 // bit per call that reported this header late
}

func newLateReceipts(a *Archive) lateReceipts {
	l := lateReceipts{units: map[unitKey]bool{}, headers: map[wireKey]uint8{}}
	for _, d := range a.Calls {
		l.through[d.Call] = d.Through
	}
	for _, s := range a.Streams {
		if s.Source == Application {
			l.reported = s.Stats.Late
			break
		}
	}
	return l
}

func (l *lateReceipts) observe(e Event) bool {
	if l.through[e.Call] == 0 || e.At <= l.through[e.Call] {
		return false
	}
	l.observed[e.Call]++
	if e.Ordinal != 0 {
		l.units[unitKey{e.Call, e.Ordinal}] = true
	}
	l.headers[wireKey{e.Flow, e.Header}] |= 1 << e.Call
	return true
}

func (l *lateReceipts) count(call uint8) uint64 { return max(l.observed[call], l.reported[call]) }

func (l *lateReceipts) affects(call uint8, ordinal uint32, p pair) bool {
	if l.count(call) == 0 {
		return false
	}
	// A counter can survive a missing chunk or an event cap. Without the
	// receipt, its identity is unknown anywhere within this call.
	if l.reported[call] > l.observed[call] || l.units[unitKey{call, ordinal}] {
		return true
	}
	mask := l.headers[wireKey{p.input.Flow, p.input.Header}] | l.headers[wireKey{p.echo.Flow, p.echo.Header}]
	return mask&(1<<call) != 0
}
