package sessionstore

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"
	"time"
)

// UsageJournal records lifecycle edges in a managed store profile. Configure
// its window before the first control claim in a fresh namespace.
type UsageJournal interface {
	ConfigureUsage(time.Duration) error
	UsagePeak(ctx context.Context, durable bool) (UsageReport, error)
}

type usageConfig struct{ windowMS atomic.Int64 }

const DefaultUsageWindow = 24 * time.Hour
const usageCapacity = 4096

func (c *usageConfig) ConfigureUsage(window time.Duration) error {
	if window == 0 {
		window = DefaultUsageWindow
	}
	if window < time.Millisecond || window%time.Millisecond != 0 {
		return errors.New("sessionstore: usage window must be a positive whole number of milliseconds")
	}
	width := window.Milliseconds()
	if !c.windowMS.CompareAndSwap(0, width) && c.windowMS.Load() != width {
		return errors.New("sessionstore: usage window already configured")
	}
	return nil
}

// UsageWindow describes half-open UTC windows. A nil peak means that the
// store could not establish the peak over the requested observation boundary.
type UsageWindow struct {
	Start     time.Time `json:"start,omitzero"`
	End       time.Time `json:"end,omitzero"`
	Peak      *int      `json:"peak"`
	Watermark int64     `json:"watermark"`
	Complete  bool      `json:"complete"`
}

type UsageReport struct {
	ObservedAt time.Time            `json:"observed_at"`
	Origin     time.Time            `json:"origin,omitzero"`
	Durability string               `json:"durability"`
	Current    UsageWindow          `json:"current"`
	Previous   UsageWindow          `json:"previous"`
	Delivery   *UsageDeliveryStatus `json:"delivery,omitempty"`
}

// Admission and terminal are the two edges of an incarnation. Transfers
// carry the admission identity forward. Only the deployment can interpret it.
type UsageFact struct {
	Sequence    int64  `json:"seq"`
	Time        int64  `json:"at"`
	Previous    int64  `json:"prev"`
	Window      int64  `json:"window"`
	Event       string `json:"event"`
	Incarnation string `json:"inc"`
}

func (f UsageFact) delta() int {
	switch f.Event {
	case "admit/" + f.Incarnation:
		return 1
	case "terminal/" + f.Incarnation:
		return -1
	default:
		return 0
	}
}

// The sequence head and previous decision times bound gaps in the retained ring.
type usageEvidence struct {
	deliveryReceipt
	invalidReceipt            bool
	width, origin, head, last int64
	reversedUntil             int64
	active                    int
	uncertain                 bool
	activeUnverified          bool
	facts                     map[int64]UsageFact
}

func utcMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func (u usageEvidence) report(now int64, durable bool) UsageReport {
	report := UsageReport{ObservedAt: utcMillis(now), Durability: durabilityClaim(durable)}
	report.Delivery, _ = u.deliveryStatus(now)
	if u.origin > 0 {
		report.Origin = utcMillis(u.origin)
	}
	if u.width <= 0 {
		return report
	}
	if u.origin > now || u.head == 0 && u.last != u.origin {
		u.uncertain = true
	}
	if tail, ok := u.facts[u.head]; ok && u.last != tail.Time {
		u.uncertain = true
	}
	for seq, f := range u.facts {
		if f.Time < f.Previous {
			u.reversedUntil = max(u.reversedUntil, f.Previous)
		}
		if seq <= 0 || seq > u.head {
			u.uncertain = true
		}
	}
	start := now - now%u.width
	report.Current = u.window(start, now, true, durable)
	report.Previous = u.window(start-u.width, start, false, durable)
	return report
}

func (u usageEvidence) window(start, through int64, current, durable bool) UsageWindow {
	result := UsageWindow{Start: utcMillis(start), End: utcMillis(start + u.width)}
	if !durable || u.uncertain || u.origin <= 0 || u.head < 0 || u.head >= 1<<53 || start < u.origin-u.origin%u.width {
		return result
	}
	// The exclusive observation end includes every decision in the sampled
	// millisecond of the current window. Previous windows exclude their end.
	end := through
	if current {
		if u.last > through {
			return result
		}
		end++
	}
	if u.overlapsReversal(start, end) {
		return result
	}
	// Replay forward from the empty deployment. A later gap cannot erase
	// proof for an earlier window. Stop at the first unverified sequence.
	active, peak, last := 0, 0, u.origin
	for seq := int64(1); seq <= u.head; seq++ {
		f, ok := u.facts[seq]
		if !ok || !f.valid(seq, u.width) || f.Previous != last {
			// Even a missing fact's timestamp is known from its successor or head.
			next := u.facts[seq+1]
			if seq == u.head && u.last >= end || seq < u.head && next.valid(seq+1, u.width) && next.Previous >= end {
				return result.complete(peak)
			}
			break
		}
		if f.Time >= end {
			return result.complete(peak)
		}
		active += f.delta()
		if active < 0 || active > MaxLiveRecords {
			return result
		}
		if f.Time < start {
			peak = active
		} else {
			peak = max(peak, active)
		}
		last = f.Time
		result.Watermark = seq
	}
	if result.Watermark == u.head {
		return result.complete(peak)
	}

	// When the prefix is gone, rewind the exact active membership through
	// the contiguous suffix. A gap before this window is harmless.
	if u.activeUnverified || u.active < 0 || u.active > MaxLiveRecords {
		return result
	}
	active, peak, last = u.active, 0, u.last
	watermark := int64(0)
	for seq := u.head; seq > 0; seq-- {
		if last < end {
			watermark = max(watermark, seq)
			peak = max(peak, active)
		}
		if last < start {
			result.Watermark = watermark
			return result.complete(peak)
		}
		f, ok := u.facts[seq]
		if !ok || !f.valid(seq, u.width) || f.Time != last {
			return result
		}
		active -= f.delta()
		if active < 0 || active > MaxLiveRecords {
			return result
		}
		last = f.Previous
	}
	return result
}

// Check the window before either replay can stop at an apparently earlier fact.
// If part of the journal is gone, the stored high bounds any missing reversal.
func (u usageEvidence) overlapsReversal(start, end int64) bool {
	if u.reversedUntil == 0 || start > u.reversedUntil {
		return false
	}
	if int64(len(u.facts)) != u.head {
		return true
	}
	var high int64
	for _, f := range u.facts {
		if f.Time < f.Previous {
			if f.Time < end && start <= f.Previous {
				return true
			}
			high = max(high, f.Previous)
		}
	}
	return high != u.reversedUntil
}

func (f UsageFact) valid(seq, width int64) bool {
	return f.Sequence == seq && f.Incarnation != "" && f.delta() != 0 && f.Window == f.Time-f.Time%width
}

func (w UsageWindow) complete(peak int) UsageWindow {
	w.Peak = &peak
	w.Complete = true
	return w
}

type memoryUsage struct {
	usageEvidence
	members map[string]string
}

func (m *Memory) usageSnapshot(ctx context.Context) (usageEvidence, int64, error) {
	if err := ctx.Err(); err != nil {
		return usageEvidence{}, 0, err
	}
	m.mu.RLock()
	evidence := m.usage.usageEvidence
	evidence.activeUnverified = evidence.active != len(m.usage.members)
	evidence.facts = maps.Clone(evidence.facts)
	now := time.Now().UnixMilli()
	m.mu.RUnlock()
	return evidence, now, nil
}

func (u *memoryUsage) begin(now, width int64, fresh bool) {
	if width == 0 || u.width != 0 {
		return
	}
	u.usageEvidence = usageEvidence{width: width, origin: now, last: now, uncertain: !fresh, facts: make(map[int64]UsageFact)}
	u.members = make(map[string]string)
}

func (u *memoryUsage) change(from, to string) {
	if u.width == 0 {
		return
	}
	inc, found := u.members[from]
	if from != "" {
		delete(u.members, from)
		if !found {
			u.uncertain = true
		}
	} else {
		inc = fmt.Sprintf("%x", sha1.Sum([]byte(to)))
	}
	if to != "" {
		u.members[to] = inc
	}
	if from != "" && to != "" {
		return
	}
	now := time.Now().UnixMilli()
	if now < u.last {
		u.reversedUntil = max(u.reversedUntil, u.last)
	}
	kind := "terminal/"
	if to != "" {
		kind = "admit/"
		u.active++
	} else {
		u.active--
	}
	u.head++
	delete(u.facts, u.head-usageCapacity)
	u.facts[u.head] = UsageFact{Sequence: u.head, Time: now, Previous: u.last, Window: now - now%u.width, Event: kind + inc, Incarnation: inc}
	u.last = now
}

func (m *Memory) UsagePeak(ctx context.Context, durable bool) (UsageReport, error) {
	u, now, err := m.usageSnapshot(ctx)
	if err != nil {
		return UsageReport{}, err
	}
	return u.report(now, durable), nil
}
