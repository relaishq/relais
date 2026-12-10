package workerloss

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/stretchr/testify/require"
)

// The stored media and verifier histories are synthetic. Membership and live
// leases below change only in response to procedure calls.
type groupFake struct {
	dialed               map[string]int
	t                    *testing.T
	in                   j.Input
	plan                 Plan
	mode                 string
	kills                map[string]*WorkerKill // membership observations by action ID
	current              j.Snapshot
	active               []j.Owner
	writes, reads, holds []string
	narrow               bool
	hung                 bool
	hungCalls            []j.CallID
	started              chan struct{}
	deadlines            map[string]time.Time
	mu                   sync.Mutex
}

func newGroup(t *testing.T, mode string) *groupFake {
	t.Helper()
	f, err := os.Open("../../operatorevidence/workerjudge/testdata/replacement.json.gz")
	require.NoError(t, err)
	defer f.Close()
	z, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer z.Close()
	g := &groupFake{t: t, mode: mode, started: make(chan struct{}), deadlines: make(map[string]time.Time), dialed: make(map[string]int)}
	require.NoError(t, json.NewDecoder(z).Decode(&g.in))
	g.plan = Plan{Run: g.in.Run, Builds: g.in.Builds, Group: g.in.A.Before.Group, Zones: [2]string{"left", "right"}, Generations: [2]string{g.in.A.Binding.Generation, g.in.B.Binding.Generation}}
	g.current = g.in.A.Before
	// Setup activity advances on the same group across both cases.
	g.in.B.Before.Cursor += 10
	g.in.B.After.Cursor += 10
	for i := range g.in.B.Actions[0].Activities {
		g.in.B.Actions[0].Activities[i].Cursor += 10
	}
	if mode == "second-victim" {
		c := &g.in.B
		slices.Reverse(c.Before.Members)
		slices.Reverse(c.Before.Owners)
		slices.Reverse(c.After.Owners)
		slices.Reverse(c.Expected)
		slices.Reverse(c.Calls)
		for i := range c.Expected {
			c.Expected[i].Ordinal = i + 1
			c.Calls[i].ID.Ordinal = i + 1
		}
	}
	if mode == "move-to-takeover" {
		h := &g.in.B.Handoff
		h.Path, h.Origin, h.OriginProcess, h.ActualStart = "takeover", "", "", nil
	}
	return g
}

func (g *groupFake) c(b j.Binding) *j.Case {
	if b.Case == "A" {
		return &g.in.A
	}
	return &g.in.B
}
func (g *groupFake) bound(ctx context.Context, b j.Binding) {
	g.t.Helper()
	end, ok := ctx.Deadline()
	require.True(g.t, ok)
	g.mu.Lock()
	defer g.mu.Unlock()
	key := b.Case + b.Step
	if old := g.deadlines[key]; !old.IsZero() && b.Step != "placement" && b.Step != "after" && b.Step != "reconcile" {
		require.Equal(g.t, old, end)
	}
	g.deadlines[key] = end
}

func (g *groupFake) Read(ctx context.Context, b j.Binding, group string) (View, error) {
	g.bound(ctx, b)
	g.reads = append(g.reads, b.Case+"-"+b.Step)
	s := g.current
	s.Binding = b
	s.Owners = slices.Clone(g.active)
	v := View{Snapshot: s, Policy: "original-policy", Automatic: true, ControlReady: true, CallLimit: 2}
	switch {
	case g.mode == "slow-reconcile" && b.Step == "reconcile":
		<-ctx.Done()
		return View{}, ctx.Err()
	case g.mode == "no-capacity":
		v.CallLimit = 1
	case g.mode == "different-group" && b.Step == "before":
		v.Group = "another"
	case g.mode == "owner-changed" && b.Step == "before":
		v.Owners[0].Epoch++
	case g.mode == "duplicate-address" && b.Step == "before":
		v.Members = slices.Clone(v.Members)
		v.Members[1].Worker.Address = v.Members[0].Worker.Address
	case g.mode == "not-idle" && b.Step == "idle":
		v.Owners = []j.Owner{{Session: "existing"}}
	case g.mode == "ineligible-pair" && b.Step == "before":
		v.Members = slices.Clone(v.Members)
		v.Members[0].Unready = v.Relays
	case g.mode == "before-stale" && b.Step == "before":
		v.Binding.Generation = "old"
	case g.mode == "settings-changed" && b.Case == "B" && b.Step == "reconcile":
		v.Policy = "changed"
	case g.mode == "slow-undo" && b.Step == "restored":
		select {
		case <-time.After(11 * time.Minute):
		case <-ctx.Done():
			return View{}, ctx.Err()
		}
	case g.mode == "blocked-settle" && b.Step == "settled":
		v.Settled = false
	case g.mode == "no-auto" && b.Case == "B" && b.Step == "idle":
		v.Automatic = false
	case g.mode == "extra-activity" && b.Step == "after":
		v.Cursor++
	}
	if b.Step == "before" {
		v.Members = slices.Clone(v.Members)
		slices.Reverse(v.Members)
	}
	return v, nil
}

func (g *groupFake) Terminate(ctx context.Context, b j.Binding, v View, w j.Worker) (j.Action, error) {
	g.bound(ctx, b)
	require.Equal(g.t, "A", b.Case)
	require.Equal(g.t, g.in.A.Before.Members[0].Worker, w)
	require.Equal(g.t, g.plan.Group, v.Group)
	g.writes = append(g.writes, "terminate "+w.Instance)
	a := g.in.A.Actions[0]
	a.Activities, a.Complete = nil, false
	if g.mode == "known-refusal" {
		a.Effect = "refused"
		return a, ErrRefused
	}
	g.current = g.in.A.After
	g.active = slices.Clone(g.current.Owners[:2])
	if g.mode == "lost-terminate" || g.mode == "slow-reconcile" {
		return j.Action{}, errors.New("reply lost")
	}
	return a, nil
}

func (g *groupFake) SetZones(ctx context.Context, b j.Binding, v View, zones []string) (j.Action, error) {
	g.bound(ctx, b)
	require.Equal(g.t, "B", b.Case)
	require.Equal(g.t, g.plan.Group, v.Group)
	a := g.in.B.Actions[0]
	a.Binding = b
	a.Complete, a.Activities = false, nil
	g.writes = append(g.writes, b.Step)
	if b.Step == "narrow" {
		require.Empty(g.t, g.active)
		require.Equal(g.t, []string{"left", "right"}, v.Zones)
		require.Equal(g.t, []string{"left"}, zones)
		g.current = g.in.B.Before
		g.narrow = true
		a.Kind, a.Target = "narrow-zone", "left"
		if g.mode == "lost-narrow" {
			return j.Action{}, errors.New("reply lost")
		}
	} else {
		require.True(g.t, g.narrow)
		require.Equal(g.t, g.plan.Zones[:], zones)
		require.Equal(g.t, []string{"left"}, v.Zones)
		if b.Step == "cleanup" {
			require.Empty(g.t, g.active)
			require.Equal(g.t, "B-reconcile", g.reads[len(g.reads)-1])
		} else {
			require.Equal(g.t, g.in.B.Before.Cursor, v.Cursor)
			require.Len(g.t, g.active, 2)
			if g.mode == "refused-restore" {
				return j.Action{}, ErrRefused
			}
			if g.mode == "refused-restore-with-id" {
				a.Effect = "refused"
				return a, ErrRefused
			}
			g.active = slices.Clone(g.in.B.After.Owners)
		}
		g.current = g.in.B.After
		g.narrow = false
		if g.mode == "lost-restore" {
			return a, errors.New("reply lost")
		}
	}
	return a, nil
}

func (g *groupFake) Follow(ctx context.Context, a j.Action, cursor uint64) (ActivityLog, error) {
	g.bound(ctx, step(a.Binding, "activity"))
	require.Equal(g.t, g.c(a.Binding).Before.Cursor, cursor)
	// A sequential implementation cannot collect both sources before timeout.
	select {
	case <-g.started:
	case <-ctx.Done():
		return ActivityLog{}, ctx.Err()
	}
	return ActivityLog{Activities: g.c(a.Binding).Actions[0].Activities, Complete: true, Kill: g.kills[a.ID]}, nil
}

func (g *groupFake) Handoff(ctx context.Context, b j.Binding, s j.Snapshot, a j.Action) (j.Handoff, error) {
	g.bound(ctx, b)
	close(g.started)
	h := g.c(b).Handoff
	h.Request = nil
	if g.mode == "lost-call" {
		h.Result = "lost"
	}
	return h, nil
}

func (g *groupFake) Admission(ctx context.Context, b j.Binding, s j.Snapshot, id string) (j.Admission, error) {
	g.bound(ctx, b)
	ad := g.c(b).Admission
	require.Equal(g.t, id, ad.Worker.Instance)
	if g.mode == "unsigned" {
		ad.Source = "status"
	}
	return ad, nil
}

func (g *groupFake) Retirement(ctx context.Context, b j.Binding, s j.Snapshot, id string) (j.Retirement, error) {
	g.bound(ctx, b)
	r := g.c(b).Retired
	require.Equal(g.t, id, r.Worker.Instance)
	if g.mode == "early-retirement" {
		r.LastPresent -= 2 * time.Second
		r.FirstAbsent -= 2 * time.Second
	}
	return r, nil
}

func (g *groupFake) Dial(ctx context.Context, b j.Binding, ordinal int, worker string, lifetime time.Duration) (j.Placement, error) {
	g.bound(ctx, b)
	c := g.c(b)
	require.Len(g.t, g.active, ordinal-1)
	if ordinal == 1 {
		g.started = make(chan struct{})
		g.hung = false
	}
	g.dialed[b.Case]++
	o := c.After.Owners[len(c.After.Owners)-1]
	if ordinal < 3 {
		o = c.Before.Owners[ordinal-1]
		require.Equal(g.t, o.Registration, worker)
		require.Equal(g.t, 19*time.Minute, lifetime)
	} else {
		require.Empty(g.t, worker)
		require.Equal(g.t, service+collection, lifetime)
	}
	g.active = append(g.active, o)
	g.writes = append(g.writes, b.Case+"-dial")
	if g.mode == "lost-dial" && ordinal == 2 {
		return j.Placement{}, errors.New("dial reply lost")
	}
	return j.Placement{Binding: b, Call: c.Expected[ordinal-1], Control: c.Before.Control, Owner: o}, nil
}

func (g *groupFake) Arm(ctx context.Context, b j.Binding, ids []j.CallID) error {
	g.bound(ctx, b)
	require.Equal(g.t, g.c(b).Expected[:2], ids)
	if g.mode == "expired-baseline" {
		<-ctx.Done()
		return ctx.Err()
	}
	if b.Case == "B" && (g.mode == "arm-refused" || g.mode == "settings-changed" || g.mode == "slow-undo") {
		return errors.New("baseline unavailable")
	}
	return nil
}
func (g *groupFake) Mark(ctx context.Context, b j.Binding) (Marker, error) {
	g.bound(ctx, b)
	at := g.c(b).Handoff.Request.Lower
	if b.Step == "submission-end" {
		at = g.c(b).Handoff.Request.Upper
	}
	return Marker{Binding: b, At: at}, nil
}
func (g *groupFake) Hold(ctx context.Context, b j.Binding, ids []j.CallID, d time.Duration) error {
	g.bound(ctx, b)
	require.False(g.t, g.hung)
	if len(ids) == 1 {
		require.Equal(g.t, g.in.A.Expected[2:], ids)
		require.Equal(g.t, 30*time.Second, d)
	} else {
		require.Equal(g.t, g.c(b).Expected[:2], ids)
		require.Equal(g.t, 60*time.Second, d)
	}
	g.holds = append(g.holds, b.Case)
	return nil
}
func (g *groupFake) Hangup(ctx context.Context, b j.Binding, ids []j.CallID) error {
	g.bound(ctx, b)
	if b.Case == "A" && (g.mode == "lost-terminate" || g.mode == "lost-dial" || g.mode == "slow-reconcile") || b.Case == "B" && g.mode == "lost-restore" {
		require.Equal(g.t, b.Case+"-reconcile", g.reads[len(g.reads)-1])
	}
	g.hung = true
	g.hungCalls = slices.Clone(ids)
	for _, id := range ids {
		g.active = slices.DeleteFunc(g.active, func(o j.Owner) bool { return o.Session == id.Session })
	}
	g.writes = append(g.writes, b.Case+"-hangup")
	return nil
}
func (g *groupFake) Collect(ctx context.Context, b j.Binding) ([]j.Call, j.Generator, error) {
	g.bound(ctx, b)
	c := g.c(b)
	if g.mode == "slow-undo" && b.Case == "B" {
		select {
		case <-time.After(2 * time.Minute):
		case <-ctx.Done():
			return nil, j.Generator{}, ctx.Err()
		}
	}
	calls := slices.Clone(c.Calls[:g.dialed[b.Case]])
	if g.mode == "integrity" {
		one := 1
		calls[0].Transport.IntegrityErrors = &one
	}
	return calls, c.Generator, nil
}
func (g *groupFake) Closed(ctx context.Context, b j.Binding, ids []j.CallID) (j.Close, error) {
	g.bound(ctx, b)
	c := g.c(b).Close
	c.Idle = g.hung && len(g.active) == 0
	c.Released = nil
	for _, id := range ids {
		c.Released = append(c.Released, id.Session)
	}
	if !c.Idle {
		c.Released = nil
	}
	return c, nil
}

func TestTakeoverPauseWithMeasuredKill(t *testing.T) {
	// The affected caller receives the queued packets at 3.5 s. Control
	// records completion at 4 s, after both tracks have already resumed.
	for _, tc := range []struct {
		name, process    string
		lowerMS, upperMS int
	}{
		{name: "missing"},
		{"owner kill", "process-1", 3101, 3110},
		{"zone return kill", "process-3", 3101, 3110},
		{"another process", "process-2", 3101, 3110},
		{"unbounded", "process-1", 3101, 0},
		{"before request", "process-1", 2999, 3110},
		{"after completion", "process-1", 3101, 4001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGroup(t, "move-to-takeover")
			caseIndex := 0
			c := &g.in.A
			if tc.name == "zone return kill" {
				caseIndex, c = 1, &g.in.B
			}
			c.Handoff.Request.Upper = 3120 * time.Millisecond
			for _, track := range []*j.Track{c.Calls[0].Audio, c.Calls[0].Video} {
				for i, at := range track.Arrivals {
					if at > 3100*time.Millisecond && at < 3500*time.Millisecond {
						track.Arrivals[i] = 3500 * time.Millisecond
					}
				}
			}
			end := j.Bounds{Lower: time.Duration(tc.lowerMS) * time.Millisecond, Upper: time.Duration(tc.upperMS) * time.Millisecond}
			if tc.process != "" {
				g.kills = map[string]*WorkerKill{c.Actions[0].ID: {Process: tc.process, End: end}}
			}
			in, err := Run(t.Context(), g.plan, Ports{g, g, g})
			require.NoError(t, err)
			row := j.Judge(in).Cases[caseIndex].Calls[0]
			h := in.A.Handoff
			if caseIndex == 1 {
				h = in.B.Handoff
			}
			if tc.name == "owner kill" || tc.name == "zone return kill" {
				require.Equal(t, "pass", row.Outcome, row.Causes)
				require.Equal(t, "worker-kill", h.Origin)
				require.Equal(t, tc.process, h.OriginProcess)
				require.Equal(t, &end, h.ActualStart)
				for _, track := range []j.TrackResult{row.Audio, row.Video} {
					require.Equal(t, 400*time.Millisecond, track.Event.Lower)
					require.Equal(t, track.Event.Lower, track.Event.Upper)
				}
				require.Equal(t, "complete", in.B.Procedure)
				return
			}
			require.Equal(t, "inconclusive", row.Outcome)
			require.ElementsMatch(t, []string{"audio-outside-gap-unproven", "video-outside-gap-unproven"}, row.Causes)
			for _, track := range []j.TrackResult{row.Audio, row.Video} {
				require.Equal(t, 400*time.Millisecond, track.Event.Upper)
				require.Less(t, track.Event.Lower, track.Event.Upper)
			}
			require.Empty(t, h.Origin)
			require.Empty(t, h.OriginProcess)
			require.Nil(t, h.ActualStart)
			require.Equal(t, "not-run", in.B.Procedure)
		})
	}
}

func TestProceduresThroughWorkerJudge(t *testing.T) {
	for _, tc := range []struct {
		name, a, b, cause string
		latched           bool
	}{
		{"pass", "pass", "pass", "", false},
		{"stop-after-A", "pass", "not-run", "", false},
		{"second-victim", "pass", "pass", "", false},
		{"move-to-takeover", "pass", "pass", "", false},
		{"lost-call", "fail", "not-run", "call-lost", false},
		{"unsigned", "inconclusive", "not-run", "admission-proof", false},
		{"early-retirement", "fail", "not-run", "premature-retirement", false},
		{"extra-activity", "inconclusive", "not-run", "activity-attribution", false},
		{"lost-terminate", "inconclusive", "not-run", "fault-unproven", true},
		{"known-refusal", "inconclusive", "not-run", "fault-unproven", false},
		{"integrity", "fail", "not-run", "", false},
		{"lost-narrow", "pass", "inconclusive", "", true},
		{"lost-restore", "pass", "inconclusive", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGroup(t, tc.name)
				g.plan.StopAfterCaseA = tc.name == "stop-after-A"
				in, err := Run(t.Context(), g.plan, Ports{g, g, g})
				if g.plan.StopAfterCaseA {
					require.NoError(t, err)
					require.Equal(t, []string{"A-dial", "A-dial", "terminate instance-1", "A-dial", "A-hangup"}, g.writes)
				}
				if tc.name == "pass" {
					body, encodeErr := json.Marshal(in)
					require.NoError(t, encodeErr)
					in, encodeErr = j.DecodeInput(body)
					require.NoError(t, encodeErr)
				}
				got := j.Judge(in)
				require.Equal(t, tc.a, got.Cases[0].Outcome, got)
				require.Equal(t, tc.b, got.Cases[1].Outcome, got)
				require.Len(t, got.Cases[0].Calls, 3)
				require.Len(t, got.Cases[1].Calls, 2)
				require.Equal(t, tc.latched, got.Latched)
				if tc.cause != "" {
					require.Contains(t, got.Cases[0].Causes, tc.cause)
				}
				if tc.latched {
					require.Error(t, err)
					require.Contains(t, g.reads, map[bool]string{true: "A-reconcile", false: "B-reconcile"}[tc.name == "lost-terminate"])
					switch tc.name {
					case "lost-terminate":
						require.Equal(t, []string{"A-dial", "A-dial", "terminate instance-1", "A-hangup"}, g.writes)
						require.Equal(t, in.A.Expected[:2], g.hungCalls)
						require.True(t, in.A.Close.Idle)
					case "lost-restore":
						require.Equal(t, []string{"fault", "B-hangup"}, g.writes[len(g.writes)-2:])
						require.Equal(t, in.B.Expected, g.hungCalls)
						require.True(t, in.B.Close.Idle)
					case "lost-narrow":
						require.Equal(t, "narrow", g.writes[len(g.writes)-1])
					}
				}
				if tc.b == "pass" {
					require.NoError(t, err)
					require.Equal(t, []string{"A-dial", "A-dial", "terminate instance-1", "A-dial", "A-hangup", "narrow", "B-dial", "B-dial", "fault", "B-hangup"}, g.writes)
					require.Equal(t, []string{"A", "A", "B"}, g.holds)
					require.Equal(t, "takeover", got.Cases[0].Calls[0].Path)
					path := "move"
					if tc.name == "move-to-takeover" {
						path = "takeover"
					}
					victim := 0
					if tc.name == "second-victim" {
						victim = 1
					}
					require.Equal(t, path, got.Cases[1].Calls[victim].Path)
					require.Equal(t, "steady", got.Cases[1].Calls[1-victim].Path)
					require.False(t, g.narrow)
				}
			})
		})
	}
}

func TestUnsafeTargetsAndRestore(t *testing.T) {
	for _, mode := range []string{"expired-baseline", "no-capacity", "different-group", "owner-changed", "before-stale", "not-idle", "duplicate-address", "ineligible-pair", "arm-refused", "settings-changed", "no-auto", "blocked-settle"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGroup(t, mode)
				in, err := Run(t.Context(), g.plan, Ports{g, g, g})
				require.Error(t, err)
				require.False(t, j.Judge(in).Latched)
				switch mode {
				case "arm-refused", "blocked-settle":
					require.Equal(t, "cleanup", g.writes[len(g.writes)-1])
					require.False(t, g.narrow)
					require.NotContains(t, g.writes, "fault")
					if mode == "blocked-settle" {
						require.ErrorIs(t, err, context.DeadlineExceeded)
					}
				case "settings-changed":
					require.True(t, g.narrow)
					require.NotContains(t, g.writes, "cleanup")
				case "no-auto":
					require.Equal(t, "not-run", in.B.Procedure)
					require.NotContains(t, g.writes, "narrow")
				default:
					require.Empty(t, in.A.Actions)
					require.NotContains(t, g.writes, "terminate instance-1")
					require.NotContains(t, g.writes, "narrow")
				}
			})
		})
	}
}

func TestShortSessionRefusesBeforeFirstDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGroup(t, "")
		ctx, cancel := context.WithTimeout(t.Context(), callerLifetime-time.Nanosecond)
		defer cancel()
		in, err := Run(ctx, g.plan, Ports{g, g, g})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Empty(t, g.writes)
		for _, res := range j.Judge(in).Cases {
			require.Equal(t, "not-run", res.Procedure)
		}
	})
}

func TestUnknownDialHangsUpOnlyKnownSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGroup(t, "lost-dial")
		in, err := Run(t.Context(), g.plan, Ports{g, g, g})
		require.Error(t, err)
		require.True(t, j.Judge(in).Latched)
		require.Equal(t, []string{"A-dial", "A-dial", "A-hangup"}, g.writes)
		require.Equal(t, g.in.A.Expected[:1], g.hungCalls)
		require.Equal(t, g.in.A.Before.Owners[1:], g.active)
		require.False(t, in.A.Close.Idle)
	})
}

func TestRestoreRefusalReconciledBeforeUndo(t *testing.T) {
	for _, mode := range []string{"refused-restore", "refused-restore-with-id"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGroup(t, mode)
				in, err := Run(t.Context(), g.plan, Ports{g, g, g})
				require.ErrorIs(t, err, ErrRefused)
				require.False(t, j.Judge(in).Latched)
				require.Len(t, in.B.Actions, 1)
				require.Equal(t, "refused", in.B.Actions[0].Effect)
				if mode == "refused-restore" {
					require.Equal(t, []string{"fault", "B-hangup", "cleanup"}, g.writes[len(g.writes)-3:])
					require.False(t, g.narrow)
					require.Contains(t, g.reads, "B-restored")
				} else {
					require.NotContains(t, g.writes, "cleanup")
				}
			})
		})
	}
}

func TestUndoHasIndependentRecoveryDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGroup(t, "slow-undo")
		start := time.Now()
		_, err := Run(t.Context(), g.plan, Ports{g, g, g})
		require.EqualError(t, err, "baseline unavailable")
		require.Equal(t, start.Add(3*time.Minute), g.deadlines["Bclose"])
		require.Equal(t, start.Add(2*time.Minute+12*time.Minute), g.deadlines["Bcleanup"])
		require.Equal(t, g.deadlines["Bcleanup"], g.deadlines["Brestored"])
		require.Equal(t, 13*time.Minute, time.Since(start))
	})
}

func TestBRequiresUndoReserveBeforeNarrow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGroup(t, "")
		ctx, cancel := context.WithTimeout(t.Context(), prepare+callerLifetime+12*time.Minute-time.Nanosecond)
		defer cancel()
		in, err := Run(ctx, g.plan, Ports{g, g, g})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, "not-run", in.B.Procedure)
		require.NotContains(t, g.writes, "narrow")
	})
}

func TestReconcileTimeoutLeavesTimeToHangUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGroup(t, "slow-reconcile")
		in, err := Run(t.Context(), g.plan, Ports{g, g, g})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, j.Judge(in).Latched)
		require.Equal(t, []string{"A-dial", "A-dial", "terminate instance-1", "A-hangup"}, g.writes)
		require.True(t, in.A.Close.Idle)
	})
}
