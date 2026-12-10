package workerloss

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
)

const (
	prepare        = 12 * time.Minute // idle changes before B
	baseline       = 2 * time.Minute
	recovery       = 12 * time.Minute
	service        = 2 * time.Minute
	collection     = 3 * time.Minute
	callerLifetime = baseline + recovery + service + collection
)

// PlannedInput preserves all expected call rows when setup refuses the run
// before any caller or group port is opened.
func PlannedInput(plan Plan) j.Input {
	in := j.Input{Version: j.Version, Run: plan.Run, Builds: plan.Builds}
	for i, c := range []*j.Case{&in.A, &in.B} {
		c.Binding = j.Binding{Run: plan.Run, Case: []string{"A", "B"}[i], Step: "plan", Builds: plan.Builds.Digest(), Generation: plan.Generations[i]}
		c.Procedure, c.Cleanup, c.Cost = "not-run", "not-run", "not-run"
		for n := range []int{3, 2}[i] {
			c.Expected = append(c.Expected, j.CallID{Ordinal: n + 1})
		}
	}
	return in
}

// Run uses one group for A and B. It returns judge input even on refusal or
// timeout. Deployment cleanup and cost accounting belong to the outer operator.
func Run(ctx context.Context, plan Plan, ports Ports) (j.Input, error) {
	in := PlannedInput(plan)
	if plan.Group == "" || plan.Zones[0] == "" || plan.Zones[1] == "" || plan.Zones[0] == plan.Zones[1] || plan.Run == "" ||
		plan.Generations[0] == "" || plan.Generations[1] == "" || plan.Generations[0] == plan.Generations[1] ||
		ports.Membership == nil || ports.Placement == nil || ports.Control == nil {
		return in, errScope
	}
	for _, digest := range []string{plan.Builds.Operator, plan.Builds.Server, plan.Builds.Caller, plan.Builds.Judge, plan.Builds.Template, plan.Builds.Boot} {
		if !validDigest(digest) {
			return in, errScope
		}
	}
	r := runner{Ports: ports, plan: plan, c: &in.A}
	if err := r.runCase(ctx); err != nil {
		return in, err
	}
	if plan.StopAfterCaseA || j.Judge(in).Cases[0].Outcome != "pass" {
		return in, nil
	}
	r.c = &in.B
	r.calls = nil
	err := r.runCase(ctx)
	return in, err
}

func validDigest(digest string) bool {
	raw, err := hex.DecodeString(digest)
	return err == nil && len(raw) == 32 && hex.EncodeToString(raw) == digest
}

type runner struct {
	Ports
	plan     Plan
	c        *j.Case
	calls    []j.Placement
	saved    View
	final    View
	narrowed bool
	latched  bool
}

func (r *runner) bind(s string) j.Binding { return step(r.c.Binding, s) }
func (r *runner) a() bool                 { return r.c.Binding.Case == "A" }

func (r *runner) read(ctx context.Context, name string) (View, error) {
	if err := ctx.Err(); err != nil {
		return View{}, err
	}
	v, err := r.Membership.Read(ctx, r.bind(name), r.plan.Group)
	return v, errors.Join(err, ctx.Err())
}

// Wait on one absolute phase context. An unexpected group or changed policy
// is a refusal, while eligible members may still be converging.
func (r *runner) settled(ctx context.Context, name string, zones []string, minCursor uint64) (View, error) {
	for {
		v, err := r.read(ctx, name)
		if err != nil {
			return v, err
		}
		expected := v.scoped(r.bind(name), r.plan.Group, zones)
		if !v.samePolicy(r.saved) || !expected && !v.scoped(r.bind(name), r.plan.Group, r.plan.Zones[:]) && !v.scoped(r.bind(name), r.plan.Group, r.plan.Zones[:1]) {
			return v, errScope
		}
		if expected && v.settled() && v.Cursor >= minCursor {
			return v, nil
		}
		select {
		case <-ctx.Done():
			return v, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (r *runner) runCase(ctx context.Context) error {
	workBudget := callerLifetime - collection
	var undoBudget time.Duration
	if !r.a() {
		workBudget += prepare
		undoBudget = recovery
	}
	budget := workBudget + collection + undoBudget
	if end, ok := ctx.Deadline(); ok && time.Until(end) < budget {
		return context.DeadlineExceeded
	}
	caseCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	work, stop := context.WithTimeout(caseCtx, workBudget)
	err := r.measure(work)
	stop()
	closeCtx, done := context.WithTimeout(caseCtx, collection)
	defer done()
	if len(r.calls) > 0 || r.latched {
		err = errors.Join(err, r.closeCalls(closeCtx))
	}
	if r.narrowed && !r.latched {
		undoCtx, cancelUndo := context.WithTimeout(caseCtx, undoBudget)
		err = errors.Join(err, r.undoNarrow(undoCtx))
		cancelUndo()
	}
	if err == nil {
		end, readErr := r.read(closeCtx, "idle-end")
		if readErr != nil {
			err = readErr
		} else if !end.scoped(r.bind("idle-end"), r.plan.Group, r.plan.Zones[:]) || !end.samePolicy(r.saved) ||
			!end.sameMembers(View{Snapshot: r.c.After}) || len(end.Owners) != 0 {
			err = errScope
		} else {
			r.final = end
		}
	}
	if err == nil {
		r.c.Procedure = "complete"
	}
	return err
}

func (r *runner) measure(ctx context.Context) error {
	initial := prepare
	if r.a() {
		initial = baseline
	}
	prep, done := context.WithTimeout(ctx, initial)
	defer done()
	zones := r.plan.Zones[:]
	idle, err := r.read(prep, "idle")
	if err != nil {
		return err
	}
	if !idle.scoped(r.bind("idle"), r.plan.Group, zones) || !idle.settled() || len(idle.Owners) != 0 || !r.a() && (!idle.samePolicy(r.final) || !idle.sameMembers(r.final)) {
		return errScope
	}
	r.c.Procedure = "failed"
	r.saved = idle
	if !r.a() {
		zones = zones[:1]
		if _, err = r.change(prep, "narrow", idle, j.Worker{}, zones); err != nil {
			return err
		}
		r.narrowed = true
		idle, err = r.settled(prep, "settled", zones, r.saved.Cursor)
		if err != nil {
			return err
		}
		if len(idle.Owners) != 0 || idle.Cursor <= r.saved.Cursor {
			return errScope
		}
	}
	setupParent := ctx
	if r.a() {
		setupParent = prep
	}
	setup, cancel := context.WithTimeout(setupParent, baseline)
	defer cancel()
	for i, m := range idle.Members {
		if err = r.dial(setup, i+1, m.Worker.Registration, callerLifetime); err != nil {
			return err
		}
	}
	if err = r.Placement.Arm(setup, r.bind("arm"), slices.Clone(r.c.Expected[:2])); err != nil {
		return err
	}
	before, err := r.read(setup, "before")
	r.c.Before = before.Snapshot
	if err != nil {
		return err
	}
	if !before.scoped(r.bind("before"), r.plan.Group, zones) || !before.samePolicy(idle) || !before.sameMembers(idle) {
		return errScope
	}
	owner, err := ownerOfFirst(before, r.calls)
	if err != nil {
		return err
	}
	follow, cancelFollow := context.WithTimeout(ctx, recovery)
	defer cancelFollow()
	start, err := r.Placement.Mark(follow, r.bind("submission-start"))
	if err != nil {
		return err
	}
	if start.Binding != r.bind("submission-start") || start.At <= 0 {
		return errScope
	}
	var action j.Action
	if r.a() {
		action, err = r.change(follow, "fault", before, owner, nil)
	} else {
		action, err = r.change(follow, "fault", before, j.Worker{}, r.plan.Zones[:])
		// An expired preflight or a definite refusal without a submission ID
		// leaves the confirmed narrowing for cleanup. Never replay a submission.
		if action.ID != "" || action.Effect == "applied" || r.latched {
			r.narrowed = false
		}
	}
	if err != nil && (!r.latched || action.ID == "") {
		return err
	}
	finish, markErr := r.Placement.Mark(follow, r.bind("submission-end"))
	var bracket *j.Bounds
	if markErr == nil && finish.Binding == r.bind("submission-end") && finish.At >= start.At {
		bracket = &j.Bounds{Lower: start.At, Upper: finish.At}
	} else if markErr == nil {
		markErr = errScope
	}
	return errors.Join(err, markErr, r.observe(ctx, follow, before, action, bracket))
}

// Receipt fields describe the actual submission. An absent, late or mismatched
// reply cannot certify its effect. Reconcile by reading the authorized group;
// a visible effect never clears the latch.
func (r *runner) change(ctx context.Context, name string, v View, target j.Worker, zones []string) (j.Action, error) {
	if err := ctx.Err(); err != nil {
		return j.Action{}, err
	}
	b := r.bind(name)
	var a j.Action
	var err error
	kind, want := "terminate-owner", target.Instance
	if target.Instance != "" {
		a, err = r.Membership.Terminate(ctx, b, v, target)
	} else {
		kind, want = "restore-zone", r.plan.Zones[1]
		if len(zones) == 1 {
			kind, want = "narrow-zone", zones[0]
		}
		a, err = r.Membership.SetZones(ctx, b, v, slices.Clone(zones))
	}
	if errors.Is(err, ErrRefused) && a.Effect == "" && a.ID == "" {
		a = j.Action{Binding: b, Group: v.Group, Kind: kind, Target: want, Effect: "refused", WithoutShutdown: target.Instance != ""}
	}
	bound := a.Binding == b && a.Group == v.Group && a.Kind == kind && a.Target == want && a.WithoutShutdown == (target.Instance != "")
	applied := a.Effect == "applied" && a.ID != "" && err == nil
	refused := a.Effect == "refused" && (err == nil || errors.Is(err, ErrRefused))
	if !bound || !applied && !refused || ctx.Err() != nil {
		// Never follow an ID from a reply for a different submission.
		id := ""
		if bound {
			id = a.ID
		}
		a = j.Action{Binding: b, ID: id, Group: v.Group, Kind: kind, Target: want, Effect: "unknown", WithoutShutdown: target.Instance != ""}
		r.latched = true
	}
	if name == "fault" || r.latched {
		r.c.Actions = append(r.c.Actions, a)
	}
	if r.latched {
		return a, fmt.Errorf("%s effect unknown", kind)
	}
	if a.Effect != "applied" || err != nil {
		return a, ErrRefused
	}
	return a, nil
}

func (r *runner) dial(ctx context.Context, ordinal int, worker string, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := r.Placement.Dial(ctx, r.bind("placement"), ordinal, worker, d)
	if errors.Is(err, ErrRefused) {
		return err
	}
	if err != nil || ctx.Err() != nil || p.Binding != r.bind("placement") || p.Control != r.saved.Control || p.Call.Ordinal != ordinal ||
		p.Call.Session == "" || p.Call.Peer == "" || slices.ContainsFunc(r.calls, func(old j.Placement) bool { return old.Call.Session == p.Call.Session || old.Call.Peer == p.Call.Peer }) {
		return r.unknownCaller("dial")
	}
	r.c.Expected[ordinal-1] = p.Call
	r.calls = append(r.calls, p)
	if ordinal == 3 {
		r.c.Created = p
	}
	return nil
}

func (r *runner) unknownCaller(kind string) error {
	r.latched = true
	r.c.Actions = append(r.c.Actions, j.Action{Binding: r.bind("caller"), Group: r.plan.Group, Kind: kind, Effect: "unknown"})
	return fmt.Errorf("caller %s effect unknown", kind)
}

func (r *runner) closeCalls(ctx context.Context) error {
	ids := slices.Clone(r.c.Expected[:len(r.calls)])
	var err error
	if r.latched {
		// Reserve the rest of collection for hangup even if the group read stalls.
		readCtx, cancel := context.WithTimeout(ctx, collection/2)
		_, err = r.read(readCtx, "reconcile")
		cancel()
	}
	// Hanging up this generation's known sessions cannot mutate the group.
	if len(ids) > 0 && ctx.Err() == nil {
		hangupErr := r.Placement.Hangup(ctx, r.bind("hangup"), ids)
		if (hangupErr != nil || ctx.Err() != nil) && !errors.Is(hangupErr, ErrRefused) {
			hangupErr = r.unknownCaller("hangup")
			_, readErr := r.read(ctx, "reconcile")
			hangupErr = errors.Join(hangupErr, readErr)
		}
		err = errors.Join(err, hangupErr)
	}
	var collectErr, closeErr error
	r.c.Calls, r.c.Generator, collectErr = r.Placement.Collect(ctx, r.bind("generator"))
	r.c.Close, closeErr = r.Placement.Closed(ctx, r.bind("close"), ids)
	return errors.Join(err, collectErr, closeErr, ctx.Err())
}

// Only undo a confirmed setup write after a fresh, scoped settings read.
func (r *runner) undoNarrow(ctx context.Context) error {
	v, err := r.read(ctx, "reconcile")
	if err != nil {
		return err
	}
	if !v.samePolicy(r.saved) {
		return errScope
	}
	if v.scoped(r.bind("reconcile"), r.plan.Group, r.plan.Zones[:]) {
		return nil
	}
	if !v.scoped(r.bind("reconcile"), r.plan.Group, r.plan.Zones[:1]) || !v.ControlReady || len(v.Owners) != 0 {
		return errScope
	}
	_, err = r.change(ctx, "cleanup", v, j.Worker{}, r.plan.Zones[:])
	if r.latched {
		_, readErr := r.read(ctx, "reconcile")
		return errors.Join(err, readErr)
	}
	if err != nil {
		return err
	}
	_, err = r.settled(ctx, "restored", r.plan.Zones[:], v.Cursor)
	return err
}
