package sessionstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A lost terminal reply may be retried after another admission and a new
// control term. The old cleanup receipt and the new tenure survive together.
func TestRetriedRetirementPreservesNewAdmissionAndOldDebt(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		s := newStore(t)
		j := s.(CleanupJournal)
		m := s.(MembershipJournal)
		ctx := t.Context()
		g, err := j.ClaimControl(ctx, "first", 10*time.Second)
		require.NoError(t, err)
		old := Lease{SessionID: "reused", Epoch: 11, Worker: netip.MustParseAddrPort("127.0.0.1:9001")}
		next := old
		next.Epoch++
		body := json.RawMessage(`{"exact":11}`)
		admit := func(key string, l Lease) {
			require.NoError(t, j.PutControlRecord(WithMembershipReservation(ctx), g, key, body))
			require.NoError(t, j.PutControlRecord(WithMembershipAdmission(ctx, l), g, key, nil))
		}
		admit("create:one", old)
		terminal := WithRetiredMembership(ctx, old, nil)
		debt := "cleanup:observed:11:reused"
		require.NoError(t, j.PutCleanupRecord(terminal, g, debt, body))
		admit("create:two", next)
		require.NoError(t, j.ReleaseControl(ctx, g))
		g, err = j.ClaimControl(ctx, "second", 10*time.Second)
		require.NoError(t, err)
		require.NoError(t, j.PutCleanupRecord(terminal, g, debt, json.RawMessage(`{}`)))
		require.NoError(t, j.PutControlRecord(WithMembershipAdmission(ctx, old), g, "create:one", nil))
		rows, err := j.CleanupRecords(ctx, g)
		require.NoError(t, err)
		require.Equal(t, body, rows[debt])
		live, err := m.LiveTenures(ctx, g)
		require.NoError(t, err)
		require.Equal(t, []Lease{next}, live)
	})
}

type usageFixture struct {
	Store
	CleanupJournal
	MembershipJournal
	UsageJournal
	guard ControlLease
}

func newUsageFixture(t *testing.T, s Store, width time.Duration) *usageFixture {
	t.Helper()
	j := s.(UsageJournal)
	require.NoError(t, j.ConfigureUsage(width))
	f := &usageFixture{Store: s, CleanupJournal: s.(CleanupJournal), MembershipJournal: s.(MembershipJournal), UsageJournal: j}
	var err error
	f.guard, err = f.ClaimControl(t.Context(), "control", 10*time.Second)
	require.NoError(t, err)
	return f
}

func (f *usageFixture) admit(t *testing.T, key string, member Lease) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, f.PutControlRecord(WithMembershipReservation(ctx), f.guard, key, json.RawMessage(`{"offer":"sdp-canary"}`)))
	require.NoError(t, f.PutControlRecord(WithMembershipAdmission(ctx, member), f.guard, key, nil))
}

func (f *usageFixture) retire(t *testing.T, l Lease) {
	t.Helper()
	key := fmt.Sprintf("cleanup:observed:%d:%s", l.Epoch, l.SessionID)
	require.NoError(t, f.PutCleanupRecord(WithRetiredMembership(t.Context(), l, nil), f.guard, key, json.RawMessage(`{"frames":true}`)))
}

func (f *usageFixture) report(t *testing.T) UsageReport {
	t.Helper()
	report, err := f.UsagePeak(t.Context(), true)
	require.NoError(t, err)
	return report
}

func assertUsage(t *testing.T, w UsageWindow, peak int, seq int64) {
	t.Helper()
	require.True(t, w.Complete, "%+v", w)
	require.Equal(t, &peak, w.Peak)
	require.Equal(t, seq, w.Watermark)
}

func TestUsageCountsOnlyCommittedMembershipEdges(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		f := newUsageFixture(t, newStore(t), DefaultUsageWindow)
		ctx := t.Context()
		a := Lease{SessionID: "A", Epoch: 1<<54 + 7, Worker: netip.MustParseAddrPort("127.0.0.1:10001")}
		b := a
		b.SessionID = "B"
		b.Epoch++
		f.admit(t, "create:a", a)
		// Exercise the public-answer writer as well as the plain create writer.
		public := f.Store.(PublicCreateStore)
		req := WakeReservation{RequestID: "create:b"}
		prior, next := json.RawMessage(`{"phase":"pending"}`), json.RawMessage(`{"phase":"answered"}`)
		require.NoError(t, public.BeginWakeCreate(ctx, f.guard, req, "binding", prior))
		require.NoError(t, public.AdvancePublicCreate(WithMembershipAdmission(ctx, b), f.guard, req, prior, next, true, "sdp-canary", time.Now().Add(time.Minute)))
		moved := a
		moved.Worker = netip.MustParseAddrPort("127.0.0.1:10002")
		moved.Epoch += 2
		require.NoError(t, f.ReplaceLiveTenure(ctx, f.guard, a, moved))
		require.NoError(t, f.ReplaceLiveTenure(ctx, f.guard, a, moved))
		require.NoError(t, public.AdvancePublicCreate(WithMembershipAdmission(ctx, b), f.guard, req, next, next, true, "", time.Time{}))
		require.NoError(t, f.PutControlRecord(WithMembershipReservation(ctx), f.guard, "create:refused", prior))
		require.NoError(t, f.PutControlRecord(ctx, f.guard, "create:refused", nil))
		f.retire(t, b)
		f.retire(t, moved)
		f.retire(t, moved)
		live, err := f.LiveTenures(ctx, f.guard)
		require.NoError(t, err)
		require.Empty(t, live)
		require.NoError(t, f.ReleaseControl(ctx, f.guard))
		assertUsage(t, f.report(t).Current, 2, 4)
		var facts []UsageFact
		switch s := f.Store.(type) {
		case *Memory:
			require.Empty(t, s.usage.members)
			require.Zero(t, s.usage.active)
			require.Len(t, s.usage.facts, 4)
			for seq := int64(1); seq <= 4; seq++ {
				facts = append(facts, s.usage.facts[seq])
			}
		case *Redis:
			entries, err := s.client.HGetAll(ctx, s.usageKey()).Result()
			require.NoError(t, err)
			require.Equal(t, "0", entries["active"])
			for k, v := range entries {
				require.False(t, strings.HasPrefix(k, "m:"), "terminal binding %s", k)
				require.NotContains(t, v, "sdp-canary")
			}
			for seq := 1; seq <= 4; seq++ {
				raw := entries[fmt.Sprintf("f:%d", seq)]
				var fact UsageFact
				require.NoError(t, json.Unmarshal([]byte(raw), &fact))
				var fields map[string]any
				require.NoError(t, json.Unmarshal([]byte(raw), &fields))
				require.ElementsMatch(t, []string{"seq", "at", "prev", "window", "event", "inc"}, slices.Collect(maps.Keys(fields)))
				facts = append(facts, fact)
			}
		}
		require.NotEqual(t, facts[0].Incarnation, facts[1].Incarnation)
		for i, fact := range facts {
			require.Equal(t, int64(i+1), fact.Sequence)

			require.Equal(t, []int{1, 1, -1, -1}[i], fact.delta())
		}
		require.Equal(t, facts[0].Incarnation, facts[3].Incarnation)
		require.Equal(t, facts[1].Incarnation, facts[2].Incarnation)
	})
}

func TestUsageTerminalBeforeReusedAdmissionSurvivesControlExit(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		f := newUsageFixture(t, newStore(t), DefaultUsageWindow)
		ctx := t.Context()
		a := Lease{SessionID: "reused", Worker: netip.MustParseAddrPort("127.0.0.1:9001"), Epoch: 5}
		f.admit(t, "create:first", a)
		f.retire(t, a)
		b := a
		b.Epoch++
		f.admit(t, "create:replacement", b)
		var first, replacement UsageFact
		switch s := f.Store.(type) {
		case *Memory:
			first, replacement = s.usage.facts[1], s.usage.facts[3]
		case *Redis:
			require.NoError(t, json.Unmarshal([]byte(s.client.HGet(ctx, s.usageKey(), "f:1").Val()), &first))
			require.NoError(t, json.Unmarshal([]byte(s.client.HGet(ctx, s.usageKey(), "f:3").Val()), &replacement))
		}
		require.NotEmpty(t, first.Incarnation)
		require.NotEmpty(t, replacement.Incarnation)
		require.NotEqual(t, first.Incarnation, replacement.Incarnation)
		// No shutdown or cleanup acknowledgement from the old control term.
		assertUsage(t, f.report(t).Current, 1, 3)
		_, err := f.RenewControl(ctx, f.guard, time.Millisecond)
		require.NoError(t, err)
		var guard ControlLease
		require.Eventually(t, func() bool {
			guard, err = f.ClaimControl(ctx, "successor", 10*time.Second)
			return !errors.Is(err, ErrLeaseHeld)
		}, 3*time.Second, 10*time.Millisecond)
		require.NoError(t, err)
		rows, err := f.CleanupRecords(ctx, guard)
		require.NoError(t, err)
		require.Contains(t, rows, "cleanup:observed:5:reused")
		members, err := f.LiveTenures(ctx, guard)
		require.NoError(t, err)
		require.Equal(t, []Lease{b}, members)
	})
}

func TestUsageRolloverAndIdleEvidence(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		const width = 500 * time.Millisecond
		f := newUsageFixture(t, newStore(t), width)
		ctx := t.Context()
		a := Lease{SessionID: "carry", Worker: netip.MustParseAddrPort("127.0.0.1:9001"), Epoch: 1}
		f.admit(t, "create:carry", a)
		first := f.report(t)
		assertUsage(t, first.Current, 1, 1)
		require.NoError(t, f.ReleaseControl(ctx, f.guard))
		require.Eventually(t, func() bool { return !f.report(t).Current.Start.Before(first.Current.End) }, 4*time.Second, 20*time.Millisecond)
		rolled := f.report(t)
		assertUsage(t, rolled.Current, 1, 1)
		assertUsage(t, rolled.Previous, 1, 1)
		var err error
		f.guard, err = f.ClaimControl(ctx, "after-rollover", 10*time.Second)
		require.NoError(t, err)
		f.retire(t, a)
		terminal := f.report(t)
		assertUsage(t, terminal.Current, 1, 2)
		require.NoError(t, f.ReleaseControl(ctx, f.guard))
		require.Eventually(t, func() bool { return !f.report(t).Previous.Start.Before(terminal.Current.End) }, 5*time.Second, 25*time.Millisecond)
		idle := f.report(t)
		assertUsage(t, idle.Previous, 0, 2)
		assertUsage(t, idle.Current, 0, 2)
		weaker, err := f.UsagePeak(ctx, false)
		require.NoError(t, err)
		for _, w := range []UsageWindow{weaker.Previous, weaker.Current} {
			require.False(t, w.Complete)
			require.Nil(t, w.Peak)
		}
	})
}

func TestUsageReadsOrderedFactsAcrossMissingEvidence(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		f := newUsageFixture(t, newStore(t), DefaultUsageWindow)
		a := Lease{SessionID: "A", Worker: netip.MustParseAddrPort("127.0.0.1:9001"), Epoch: 1}
		f.admit(t, "create:one", a)
		f.retire(t, a)
		f.admit(t, "create:two", Lease{SessionID: "B", Worker: a.Worker, Epoch: 2})
		switch s := f.Store.(type) {
		case *Redis:
			// Stale active membership: the read must use the ordered facts.
			require.NoError(t, s.client.HSet(t.Context(), s.usageKey(), "m:stale", "stale").Err())
			assertUsage(t, f.report(t).Current, 1, 3)
			require.Equal(t, "stale", s.client.HGet(t.Context(), s.usageKey(), "m:stale").Val())
			require.NoError(t, s.client.HDel(t.Context(), s.usageKey(), "f:2").Err())
		case *Memory:
			delete(s.usage.facts, 2)
		}
		w := f.report(t).Current
		require.False(t, w.Complete)
		require.Nil(t, w.Peak)
		require.EqualValues(t, 1, w.Watermark)
	})
}

func TestUsageLossAndRetentionBoundaries(t *testing.T) {
	const width = int64(100)
	fact := func(seq, at, prev int64, delta int) UsageFact {
		inc := fmt.Sprint(seq)
		kind := "admit/"
		if delta < 0 {
			kind = "terminal/"
		}
		return UsageFact{Sequence: seq, Time: at, Previous: prev, Window: at - at%width, Incarnation: inc, Event: kind + inc}
	}
	u := usageEvidence{origin: 100, width: width, head: 3, last: 305, facts: map[int64]UsageFact{1: fact(1, 110, 100, 1), 2: fact(2, 210, 110, 1)}}
	report := u.report(320, true)
	assertUsage(t, report.Previous, 2, 2)
	require.Nil(t, report.Current.Peak)
	require.EqualValues(t, 2, report.Current.Watermark)
	u.head = usageCapacity + 1
	u.last = 302
	u.facts = make(map[int64]UsageFact)
	// The retained suffix spans the entire current window. A hole in the
	// preceding window must not invalidate the carry at the later boundary.
	u.facts[u.head] = fact(u.head, 302, 210, -1)
	report = u.report(320, true)
	assertUsage(t, report.Current, 1, u.head)
	require.Nil(t, report.Previous.Peak)
	report = u.report(299, true)
	require.Nil(t, report.Current.Peak)
}

func TestUsageFinishWakeWritesOnlyOnFirstPromotion(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		f := newUsageFixture(t, newStore(t), DefaultUsageWindow)
		wakes := f.Store.(PublicCreateStore)
		ctx := t.Context()
		req := WakeRequest{ID: "create:cold"}
		res, err := wakes.ReserveWake(ctx, req, 10*time.Second)
		require.NoError(t, err)
		body := json.RawMessage(`{}`)
		require.NoError(t, wakes.BeginWakeCreate(ctx, f.guard, res, fmt.Sprintf("%x", req.Digest), body))
		l := Lease{SessionID: "cold", Worker: netip.MustParseAddrPort("127.0.0.1:9001"), Epoch: 1}
		for range 2 {
			require.NoError(t, wakes.FinishWakeCreate(WithMembershipAdmission(ctx, l), f.guard, res, body))
		}
		assertUsage(t, f.report(t).Current, 1, 1)
	})
}

func TestUsageMissingJournalKeepsUnknownBoundary(t *testing.T) {
	r := testRedis(t)
	f := newUsageFixture(t, r, time.Hour)
	f.admit(t, "create:first", Lease{SessionID: "lost", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:9001")})
	require.NoError(t, r.client.Del(t.Context(), r.usageKey()).Err())
	report := f.report(t)
	require.False(t, report.ObservedAt.IsZero())
	wire, err := json.Marshal(report)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(wire, &fields))
	require.NotContains(t, fields, "origin")
	require.JSONEq(t, `"operator_asserted"`, string(fields["durability"]))
	require.True(t, report.Current.Start.IsZero())
	require.False(t, report.Current.Complete)
	require.Nil(t, report.Previous.Peak)
	f.admit(t, "create:next", Lease{SessionID: "new", Epoch: 2, Worker: netip.MustParseAddrPort("127.0.0.1:9001")})
	// The next decision still produces a fact. Its missing predecessor prevents
	// any complete historical report.
	require.True(t, r.client.HExists(t.Context(), r.usageKey(), "f:1").Val())
	recovered := f.report(t)
	require.False(t, recovered.Current.Start.IsZero())
	require.False(t, recovered.Current.Complete)
	require.Nil(t, recovered.Current.Peak)
}

// Give the preceding admission a future store timestamp. Its terminal edge
// then sees the primary clock go backward without changing the host clock.
func TestUsageClockReversalAcrossWindows(t *testing.T) {
	forStores(t, func(t *testing.T, newStore func(*testing.T) Store) {
		const width = 300 * time.Millisecond
		f := newUsageFixture(t, newStore(t), width)
		a := Lease{SessionID: "reversed", Epoch: 1, Worker: netip.MustParseAddrPort("127.0.0.1:9001")}
		f.admit(t, "create:reversed", a)
		high := f.report(t).Current.End.Add(2 * width)
		switch s := f.Store.(type) {
		case *Memory:
			prior := s.usage.facts[1]
			prior.Time, prior.Window = high.UnixMilli(), high.UnixMilli()
			s.usage.facts[1], s.usage.last = prior, prior.Time
		case *Redis:
			var prior UsageFact
			ctx := t.Context()
			raw, err := s.client.HGet(ctx, s.usageKey(), "f:1").Bytes()
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &prior))
			prior.Time, prior.Window = high.UnixMilli(), high.UnixMilli()
			raw, err = json.Marshal(prior)
			require.NoError(t, err)
			require.NoError(t, s.client.HSet(ctx, s.usageKey(), "f:1", raw, "last", prior.Time).Err())
		}
		f.retire(t, a)
		switch s := f.Store.(type) {
		case *Memory:
			require.Equal(t, high.UnixMilli(), s.usage.reversedUntil)
		case *Redis:
			until, err := s.client.HGet(t.Context(), s.usageKey(), "reversed_until").Int64()
			require.NoError(t, err)
			require.Equal(t, high.UnixMilli(), until)
		}
		affected := f.report(t)
		require.True(t, affected.ObservedAt.Before(high), "fixture must reverse the store clock")
		require.False(t, affected.Current.Complete)
		require.Nil(t, affected.Current.Peak)
		require.Eventually(t, func() bool { return f.report(t).Previous.Start.After(high) }, 5*time.Second, 20*time.Millisecond)
		later := f.report(t)
		assertUsage(t, later.Current, 0, 2)
		assertUsage(t, later.Previous, 0, 2)
	})
}

func TestUsageReversalWithinOneWindow(t *testing.T) {
	u := usageEvidence{origin: 100, width: 100, head: 3, last: 320, reversedUntil: 335, activeUnverified: true,
		facts: map[int64]UsageFact{
			1: {Sequence: 1, Time: 110, Previous: 100, Window: 100, Incarnation: "a", Event: "admit/a"},
			2: {Sequence: 2, Time: 335, Previous: 110, Window: 300, Incarnation: "b", Event: "admit/b"},
			3: {Sequence: 3, Time: 320, Previous: 335, Window: 300, Incarnation: "b", Event: "terminal/b"},
		},
	}
	affected := u.report(350, true)
	assertUsage(t, affected.Previous, 1, 1)
	require.False(t, affected.Current.Complete)
	require.Nil(t, affected.Current.Peak)
	later := u.report(450, true)
	assertUsage(t, later.Current, 1, 3)
	require.False(t, later.Previous.Complete)
	require.Nil(t, later.Previous.Peak)
}

func TestUsageReversalGuardsBackwardReplayAfterFactLoss(t *testing.T) {
	// The latest decision predates both queried windows, but its predecessor
	// reached the first millisecond of [300,400) before the clock went back.
	u := usageEvidence{origin: 100, width: 100, head: 2, last: 180, reversedUntil: 300}
	affected := u.report(350, true)
	for _, w := range []UsageWindow{affected.Previous, affected.Current} {
		require.False(t, w.Complete)
		require.Nil(t, w.Peak)
	}
	later := u.report(450, true)
	assertUsage(t, later.Current, 0, 2)
	require.False(t, later.Previous.Complete)
	require.Nil(t, later.Previous.Peak)
}
