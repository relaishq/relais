// Package workerloss runs the fixed two-member worker replacement drill.
// Its output can be serialized directly for the independent worker judge.
package workerloss

import (
	"context"
	"errors"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
)

// Plan identifies the authorized group and its original placement. The first
// zone stays enabled during setup for B. Each case uses a fresh caller generation.
type Plan struct {
	Run            string
	Builds         j.Builds
	Group          string
	Zones          [2]string
	Generations    [2]string
	StopAfterCaseA bool // single-case omission rehearsal
}

// View joins one private control observation to the identified group. Policy
// identifies all saved settings other than placement, including process state.
// Automatic means launch, retirement, health replacement and balancing are active.
type View struct {
	j.Snapshot
	Policy       string
	Automatic    bool
	ControlReady bool // private control is ready for placement
	CallLimit    int  // configured capacity of each worker
}

type ActivityLog struct {
	Activities []j.Activity
	Complete   bool
	Kill       *WorkerKill
}

// WorkerKill records the process that the followed action abruptly terminated.
// End brackets its observed death on the caller generation's monotonic clock.
// Leave Kill nil for an orderly shutdown or when only submission is observed.
type WorkerKill struct {
	Process string
	End     j.Bounds
}

// Membership has exactly two actuators. Each must check the supplied prior
// group, settings and target before one submission. Terminate bypasses orderly
// shutdown. SetZones changes only the allowed placement. Neither retries.
// All returned observations are immutable snapshots, including their slices.
type Membership interface {
	Read(context.Context, j.Binding, string) (View, error)
	Terminate(context.Context, j.Binding, View, j.Worker) (j.Action, error)
	SetZones(context.Context, j.Binding, View, []string) (j.Action, error)
	// Follow returns the entire activity stream since the settled cursor,
	// including unrelated events. Never filter it down to a matching pair.
	Follow(context.Context, j.Action, uint64) (ActivityLog, error)
}

// Control reads retained observations from the running control named by Before.
// Admission reads its first-registration decision and both credential verifier
// results. Retirement uses that control's own last-contact clock and presence
// polls. Neither may infer these facts from a boot notice or worker status.
type Control interface {
	Admission(context.Context, j.Binding, j.Snapshot, string) (j.Admission, error)
	Retirement(context.Context, j.Binding, j.Snapshot, string) (j.Retirement, error)
	// Handoff follows both armed sessions. Return the actual control operation
	// and fenced lease transition, whichever owner the group chose.
	Handoff(context.Context, j.Binding, j.Snapshot, j.Action) (j.Handoff, error)
}

// ErrRefused means a write was definitely not submitted or had no effect.
// Any other write error, including a lost reply, latches the run.
var ErrRefused = errors.New("worker procedure write refused")

// Placement owns only this caller generation. An empty worker selects ordinary
// placement. Dial returns the new peer/session and its private initial lease.
// Arm waits for returned tracks, consent and baselines on both calls and starts
// continuous observation before the fault. Reads retain partial evidence on
// errors. All ports must honor their context's absolute deadline.
type Placement interface {
	Dial(ctx context.Context, bind j.Binding, ordinal int, worker string, lifetime time.Duration) (j.Placement, error)
	Arm(context.Context, j.Binding, []j.CallID) error
	// Mark samples the named caller generation on its monotonic clock.
	Mark(context.Context, j.Binding) (Marker, error)
	// Hold waits for concurrent media and consent over the requested interval.
	// For original calls the interval starts after the observed handoff.
	Hold(context.Context, j.Binding, []j.CallID, time.Duration) error
	Hangup(context.Context, j.Binding, []j.CallID) error
	Collect(context.Context, j.Binding) ([]j.Call, j.Generator, error)
	// Closed checks private lease release and group idle after caller hangup.
	Closed(context.Context, j.Binding, []j.CallID) (j.Close, error)
}

type Marker struct {
	Binding j.Binding
	At      time.Duration
}

type Ports struct {
	Membership Membership
	Control    Control
	Placement  Placement
}
