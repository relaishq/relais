package workerloss

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/internal/operatorgates/observe"
)

// Control and group history start from the pre-fault observation. Either may
// finish first. Preserve both receipts even if one observation times out.
func (r *runner) observe(ctx, follow context.Context, before View, action j.Action, bracket *j.Bounds) error {
	var wg sync.WaitGroup
	var handoffErr error
	wg.Go(func() {
		r.c.Handoff, handoffErr = r.Control.Handoff(follow, r.bind("handoff"), before.Snapshot, action)
	})
	log, activityErr := r.Membership.Follow(follow, action, before.Cursor)
	r.c.Actions[0].Activities, r.c.Actions[0].Complete = log.Activities, log.Complete
	var launch, retire string
	cursor := before.Cursor
	for _, a := range log.Activities {
		cursor = max(cursor, a.Cursor)
		if a.Action != action.ID || a.Cursor <= before.Cursor {
			continue
		}
		switch a.Kind {
		case "launch":
			launch = a.Instance
		case "retire":
			retire = a.Instance
		}
	}
	var retireWG sync.WaitGroup
	var retireErr error
	if retire != "" {
		retireWG.Go(func() {
			r.c.Retired, retireErr = r.Control.Retirement(follow, r.bind("retirement"), before.Snapshot, retire)
		})
	}
	var admissionErr error
	if launch != "" {
		wg.Go(func() {
			r.c.Admission, admissionErr = r.Control.Admission(follow, r.bind("admission"), before.Snapshot, launch)
		})
	}
	// Read the post-handoff leases after both independent observations return.
	wg.Wait()
	h := &r.c.Handoff
	h.Request = bracket
	if h.Path == "takeover" {
		// Control observes recovery. Only membership observes the process death.
		h.Origin, h.OriginProcess, h.ActualStart = "", "", nil
		k := log.Kill
		if action.Effect == "applied" && h.Action == action.ID && k != nil && k.Process != "" && k.Process == h.From.Process &&
			bracket != nil && h.Completion != nil && k.End.Lower >= bracket.Lower && k.End.Upper <= h.Completion.Lower && observe.Numbers(k.End) == nil {
			h.Origin, h.OriginProcess, h.ActualStart = "worker-kill", k.Process, &k.End
		}
	}
	v, viewErr := r.settled(follow, "after", r.plan.Zones[:], cursor)
	r.c.After = v.Snapshot
	err := errors.Join(handoffErr, activityErr, admissionErr, viewErr)
	if err == nil && !r.latched && bracket != nil {
		err = r.serve(ctx, v, launch, retire)
	}
	retireWG.Wait()
	return errors.Join(err, retireErr)
}

func (r *runner) serve(ctx context.Context, v View, launch, retire string) error {
	hold, cancel := context.WithTimeout(ctx, service)
	defer cancel()
	if r.a() {
		// The original calls occupy the survivor. Only ordinary placement
		// can now demonstrate that the newly admitted member serves calls.
		if !r.readyForNewCall(v, launch, retire) {
			return errScope
		}
		if err := r.dial(hold, 3, "", service+collection); err != nil {
			return err
		}
		after, err := r.read(hold, "after")
		r.c.After = after.Snapshot
		if err != nil {
			return err
		}
		if !after.scoped(r.bind("after"), r.plan.Group, r.plan.Zones[:]) || !after.samePolicy(v) ||
			!after.sameMembers(v) {
			return errScope
		}
		if err = r.Placement.Hold(hold, r.bind("service"), slices.Clone(r.c.Expected[2:]), 30*time.Second); err != nil {
			return err
		}
	}
	return r.Placement.Hold(hold, r.bind("service"), slices.Clone(r.c.Expected[:2]), 60*time.Second)
}

func (r *runner) readyForNewCall(v View, launch, retire string) bool {
	action := r.c.Actions[0]
	h := r.c.Handoff
	ad := r.c.Admission
	if action.Target != retire || !action.Complete || len(action.Activities) != 2 || v.Cursor != action.Activities[1].Cursor ||
		!r.admitted(ad, v.Control, launch) {
		return false
	}
	if h.Binding != r.bind("handoff") || h.Control != v.Control || h.Action != action.ID || h.Path != "takeover" || h.Result != "completed" ||
		h.From != r.calls[0].Owner || h.To.Epoch <= h.From.Epoch || h.To.Session != h.From.Session {
		return false
	}
	steady := r.calls[1].Owner
	if len(v.Owners) != 2 || !slices.Contains(v.Owners, steady) || !slices.Contains(v.Owners, h.To) ||
		h.To.Process != steady.Process || h.To.Registration != steady.Registration {
		return false
	}
	var survivor j.Member
	for _, m := range r.c.Before.Members {
		if !distinct(m.Worker, ad.Worker) {
			return false
		}
		if m.Worker.Process == steady.Process && m.Worker.Registration == steady.Registration {
			survivor = m
		}
	}
	foundSurvivor := slices.ContainsFunc(v.Members, func(m j.Member) bool { return m.Worker == survivor.Worker && m.Zone == survivor.Zone })
	return foundSurvivor && slices.ContainsFunc(v.Members, func(m j.Member) bool { return m.Worker == ad.Worker })
}

func (r *runner) admitted(ad j.Admission, control, instance string) bool {
	return ad.Binding == r.bind("admission") && ad.Control == control && ad.Worker.Instance == instance &&
		ad.Source == "first-registration" && ad.Decision == "admitted" && ad.Heartbeat == "verified" && ad.Challenge == "fresh-verified" &&
		validDigest(ad.SentChallenge) && ad.SentChallenge == ad.AnsweredChallenge && ad.InventoryProcess == ad.Worker.Process &&
		ad.InventoryAddress == ad.Worker.Address && ad.Inventory != nil && *ad.Inventory == 0 && ad.Sessions != nil && *ad.Sessions == 0
}
