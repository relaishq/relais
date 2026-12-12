package sessionstore

import (
	"context"
	"errors"
	"time"
)

const (
	usageDeliveryAge    = 7 * 24 * time.Hour
	usageBatchSize      = 64
	UsageBatchesPerPass = 4
	usageReceiptField   = "delivery_receipt"
)

type UsageDeliveryStore interface {
	PendingUsage(context.Context, bool) ([]UsageBatch, error)
	AcknowledgeUsage(context.Context, UsageBatch) error
}

// UsageRange is inclusive. Receivers acknowledge a gap explicitly, like a fact.
type UsageRange struct {
	First int64 `json:"first"`
	Last  int64 `json:"last"`
}

type deliveryReceipt struct {
	Acknowledged        int64      `json:"acknowledged"`
	LastAcknowledgedGap UsageRange `json:"last_acknowledged_gap,omitzero"`
}

type UsageDeliveryStatus struct {
	deliveryReceipt
	OldestRetained int64       `json:"oldest_retained"`
	PendingGap     *UsageRange `json:"pending_gap,omitempty"`
}

// UsageBatch covers every sequence in (After, Through] with an optional
// leading gap followed by ordered facts. One acknowledgement covers it all.
type UsageBatch struct {
	Origin     time.Time   `json:"origin"`
	Durability string      `json:"durability"`
	After      int64       `json:"after"`
	Through    int64       `json:"through"`
	Gap        *UsageRange `json:"gap,omitempty"`
	Events     []UsageFact `json:"events,omitempty"`
	receipt    deliveryReceipt
}

func durabilityClaim(durable bool) string {
	if durable {
		return "operator_asserted"
	}
	return "unverified"
}

func (u usageEvidence) gapAfter(cursor, now int64) *UsageRange {
	end := max(cursor, u.head-usageCapacity)
	for end < u.head && u.facts[end+1].Time <= now-usageDeliveryAge.Milliseconds() {
		end++
	}
	if end == cursor {
		return nil
	}
	return &UsageRange{cursor + 1, end}
}

func (u usageEvidence) deliveryStatus(now int64) (*UsageDeliveryStatus, error) {
	if u.unknownDeliveryBoundary || u.origin <= 0 || u.width <= 0 || u.head < 0 || u.head >= 1<<53 || u.Acknowledged > u.head {
		return nil, errors.New("sessionstore: unknown usage delivery boundary")
	}
	status := &UsageDeliveryStatus{deliveryReceipt: u.deliveryReceipt}
	for seq := max(int64(1), u.head-usageCapacity+1); seq <= u.head; seq++ {
		f := u.facts[seq]
		if seq > u.Acknowledged && !f.valid(seq, u.width) {
			return nil, errors.New("sessionstore: invalid retained usage fact")
		}
		if status.OldestRetained == 0 && f.Time > now-usageDeliveryAge.Milliseconds() {
			status.OldestRetained = seq
		}
	}
	status.PendingGap = u.gapAfter(u.Acknowledged, now)
	return status, nil
}

func (u usageEvidence) batches(now int64, durable bool) ([]UsageBatch, error) {
	if _, err := u.deliveryStatus(now); err != nil {
		return nil, err
	}
	var batches []UsageBatch
	receipt := u.deliveryReceipt
	for len(batches) < UsageBatchesPerPass && receipt.Acknowledged < u.head {
		cursor := receipt.Acknowledged
		b := UsageBatch{Origin: utcMillis(u.origin), Durability: durabilityClaim(durable), After: cursor, Gap: u.gapAfter(cursor, now)}
		if b.Gap != nil {
			cursor = b.Gap.Last
			receipt.LastAcknowledgedGap = *b.Gap
		}
		for cursor < u.head && len(b.Events) < usageBatchSize {
			f := u.facts[cursor+1]
			if f.Time <= now-usageDeliveryAge.Milliseconds() {
				break
			}
			b.Events = append(b.Events, f)
			cursor++
		}
		b.Through, receipt.Acknowledged = cursor, cursor
		b.receipt = receipt
		batches = append(batches, b)
	}
	return batches, nil
}

func (m *Memory) PendingUsage(ctx context.Context, durable bool) ([]UsageBatch, error) {
	m.mu.RLock()
	caughtUp := m.usage.width > 0 && m.usage.Acknowledged == m.usage.head
	m.mu.RUnlock()
	if caughtUp {
		return nil, ctx.Err()
	}
	u, now, err := m.usageSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return u.batches(now, durable)
}

var errUsageCursor = errors.New("sessionstore: usage acknowledgement does not match pending prefix")

func (m *Memory) AcknowledgeUsage(ctx context.Context, b UsageBatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.After != m.usage.Acknowledged || b.Origin.UnixMilli() != m.usage.origin || b.receipt.Acknowledged <= b.After || b.receipt.Acknowledged > m.usage.head {
		return errUsageCursor
	}
	m.usage.deliveryReceipt = b.receipt
	return nil
}
