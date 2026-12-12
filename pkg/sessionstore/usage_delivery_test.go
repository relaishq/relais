package sessionstore

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// The reporting budget is independent of reservations, live membership, and
// leases. Seed through the production ring writer, including a range of overwritten facts.
func TestUsageDeliveryOverflowPreservesAuthority(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t)
		f := newUsageFixture(t, s, DefaultUsageWindow)
		d := s.(UsageDeliveryStore)
		ctx := t.Context()
		member := Lease{Worker: netip.MustParseAddrPort("127.0.0.1:9001"), SessionID: "used"}
		for i := 0; i < usageCapacity/2+2; i++ {
			if i%128 == 0 {
				var err error
				f.guard, err = f.RenewControl(ctx, f.guard, 30*time.Second)
				require.NoError(t, err)
			}
			member.Epoch++
			f.admit(t, "create:fill", member)
			require.NoError(t, f.PutCleanupRecord(WithRetiredMembership(ctx, member, nil), f.guard, "cleanup:fill", json.RawMessage("{}")))
			require.NoError(t, f.PutCleanupRecord(ctx, f.guard, "cleanup:fill", nil))
		}
		_, err := s.(WakeStore).ReserveWake(ctx, WakeRequest{ID: "first"}, time.Second)
		require.NoError(t, err)
		lease, err := s.Claim(ctx, "first", member.Worker, time.Minute)
		require.NoError(t, err)
		f.admit(t, "create:first", lease)
		_, err = s.Renew(ctx, lease, time.Minute)
		require.NoError(t, err)
		switch store := s.(type) {
		case *Memory:
			require.Len(t, store.usage.facts, usageCapacity)
		case *Redis:
			keys, err := store.client.HKeys(ctx, store.usageKey()).Result()
			require.NoError(t, err)
			var slots int
			for _, key := range keys {
				if strings.HasPrefix(key, "f:") {
					slots++
				}
			}
			require.Equal(t, usageCapacity, slots)
		}
		report := f.report(t)
		require.EqualValues(t, 6, report.Delivery.OldestRetained)
		require.Equal(t, &UsageRange{1, 5}, report.Delivery.PendingGap)
		pages, err := d.PendingUsage(ctx, true)
		require.NoError(t, err)
		require.Len(t, pages, 4)
		first := pages[0]
		require.Equal(t, report.Delivery.PendingGap, first.Gap)
		require.Len(t, first.Events, 64)
		require.Equal(t, "operator_asserted", first.Durability)
		require.Error(t, d.AcknowledgeUsage(ctx, pages[1]), "out-of-order acknowledgement")
		require.Zero(t, f.report(t).Delivery.Acknowledged)
		replay, err := d.PendingUsage(ctx, true)
		require.NoError(t, err)
		require.Len(t, replay, len(pages))
		require.Equal(t, first, replay[0], "unacknowledged event IDs and gap replay on the next wake")
		require.NoError(t, d.AcknowledgeUsage(ctx, first))
		report = f.report(t)
		require.EqualValues(t, 69, report.Delivery.Acknowledged)
		require.Nil(t, report.Delivery.PendingGap)
		require.Equal(t, *first.Gap, report.Delivery.LastAcknowledgedGap)
		pages, err = d.PendingUsage(ctx, false)
		require.NoError(t, err)
		require.EqualValues(t, 70, pages[0].Events[0].Sequence)
		require.Equal(t, "unverified", pages[0].Durability)
	})
}

func TestUsageDeliveryExpiresAcrossIdle(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t)
		f := newUsageFixture(t, s, DefaultUsageWindow)
		ctx := t.Context()
		member := Lease{SessionID: "aged", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:9001")}
		f.admit(t, "create:aged", member)
		at := time.Now().Add(-8 * 24 * time.Hour).UnixMilli()
		aged := func(fact UsageFact) UsageFact {
			fact.Time, fact.Previous, fact.Window = at, at, at-at%DefaultUsageWindow.Milliseconds()
			return fact
		}
		switch s := s.(type) {
		case *Memory:
			s.usage.facts[1] = aged(s.usage.facts[1])
		case *Redis:
			var fact UsageFact
			require.NoError(t, json.Unmarshal([]byte(s.client.HGet(ctx, s.usageKey(), "f:1").Val()), &fact))
			raw, err := json.Marshal(aged(fact))
			require.NoError(t, err)
			require.NoError(t, s.client.HSet(ctx, s.usageKey(), "f:1", raw).Err())
		}
		require.NoError(t, f.ReleaseControl(ctx, f.guard))
		d := s.(UsageDeliveryStore)
		report := f.report(t)
		require.Zero(t, report.Delivery.OldestRetained)
		require.Equal(t, &UsageRange{1, 1}, report.Delivery.PendingGap)
		pages, err := d.PendingUsage(ctx, false)
		require.NoError(t, err)
		require.Len(t, pages, 1)
		require.Empty(t, pages[0].Events)
		require.Equal(t, report.Delivery.PendingGap, pages[0].Gap)
		require.NoError(t, d.AcknowledgeUsage(ctx, pages[0]))
		pages, err = d.PendingUsage(ctx, false)
		require.NoError(t, err)
		require.Empty(t, pages)
	})
}

func TestUsageDeliveryCorruptAcknowledgedFact(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t)
		f := newUsageFixture(t, s, DefaultUsageWindow)
		ctx := t.Context()
		d := s.(UsageDeliveryStore)
		member := Lease{SessionID: "first", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:9001")}
		f.admit(t, "create:first", member)
		pages, err := d.PendingUsage(ctx, false)
		require.NoError(t, err)
		require.Len(t, pages, 1)
		require.NoError(t, d.AcknowledgeUsage(ctx, pages[0]))
		f.retire(t, member)

		corrupt := func(seq int64) {
			switch store := s.(type) {
			case *Memory:
				store.usage.facts[seq] = UsageFact{}
			case *Redis:
				require.NoError(t, store.client.HSet(ctx, store.usageKey(), fmt.Sprintf("f:%d", seq), "malformed").Err())
			}
		}
		corrupt(1)
		pages, err = d.PendingUsage(ctx, false)
		require.NoError(t, err)
		require.Len(t, pages, 1)
		require.EqualValues(t, 1, pages[0].After)
		require.Len(t, pages[0].Events, 1)
		require.EqualValues(t, 2, pages[0].Events[0].Sequence)
		corrupt(2)
		_, err = d.PendingUsage(ctx, false)
		require.ErrorContains(t, err, "invalid retained usage fact")
	})
}

func TestPendingUsageAfterCatchUp(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		ctx := t.Context()
		s := newStore(t)
		f := newUsageFixture(t, s, DefaultUsageWindow)
		d := s.(UsageDeliveryStore)
		member := Lease{SessionID: "call", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:9001")}
		f.admit(t, "create:first", member)
		pages, err := d.PendingUsage(ctx, false)
		require.NoError(t, err)
		require.Len(t, pages, 1)
		require.NoError(t, d.AcknowledgeUsage(ctx, pages[0]))

		var commands usagePollCommands
		if r, ok := s.(*Redis); ok {
			r.client.AddHook(&commands)
		}
		pages, err = d.PendingUsage(ctx, false)
		require.NoError(t, err)
		require.Empty(t, pages)
		if r, ok := s.(*Redis); ok {
			require.Equal(t, [][]any{{"hmget", r.usageKey(), "seq", usageReceiptField}}, commands.calls)
		}

		f.retire(t, member)
		pages, err = d.PendingUsage(ctx, false)
		require.NoError(t, err)
		require.Len(t, pages, 1)
		require.Len(t, pages[0].Events, 1)
		require.EqualValues(t, 2, pages[0].Events[0].Sequence)
	})
}

type usagePollCommands struct{ calls [][]any }

func (h *usagePollCommands) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *usagePollCommands) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.calls = append(h.calls, cmd.Args())
		return next(ctx, cmd)
	}
}
func (h *usagePollCommands) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			h.calls = append(h.calls, cmd.Args())
		}
		return next(ctx, cmds)
	}
}
