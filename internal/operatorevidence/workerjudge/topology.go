package workerjudge

import (
	"slices"
	"time"
)

func (w Worker) valid() bool {
	return w.Instance != "" && w.Address != "" && w.Process != "" && w.Registration != ""
}

func distinct(a, b Worker) bool {
	return a.Instance != b.Instance && a.Address != b.Address && a.Process != b.Process && a.Registration != b.Registration
}

func member(s Snapshot, id string) (Member, bool) {
	for _, m := range s.Members {
		if m.Worker.Instance == id && m.Worker.valid() {
			return m, true
		}
	}
	return Member{}, false
}

func eligible(m Member, s Snapshot) bool {
	if !m.Healthy || !m.Serving || len(m.Unready) > 0 || len(s.Relays) != 2 || s.Relays[0].Slot == s.Relays[1].Slot || len(m.Ready) != 2 {
		return false
	}
	for _, relay := range s.Relays {
		if relay.Slot == "" || relay.Epoch == 0 || !slices.Contains(m.Ready, relay) {
			return false
		}
	}
	return true
}

func stable(s Snapshot) bool {
	if s.Group == "" || s.Control == "" || !s.Settled || !slices.Equal(s.Size, []int{2, 2, 2}) || len(s.Members) != 2 || !distinct(s.Members[0].Worker, s.Members[1].Worker) {
		return false
	}
	for _, m := range s.Members {
		if !m.Worker.valid() || m.Zone == "" || !slices.Contains(s.Zones, m.Zone) || !eligible(m, s) {
			return false
		}
	}
	return true
}

type transition struct {
	victim, survivor, fresh Worker
	attributed              bool
	launched                string
}

func (j caseJudge) topology(r *CaseResult) transition {
	c := j.c
	pre, post := c.Before, c.After
	before := j.bound(pre.Binding, "before")
	after := j.bound(post.Binding, "after")
	if !before || !stable(pre) || len(pre.Owners) != 2 {
		r.add(uncertain, "initial-membership")
	}
	if !after || !stable(post) || len(post.Owners) != len(c.Expected) {
		r.add(uncertain, "restored-membership")
	}
	t := transition{}
	if len(c.Actions) != 1 || !before || len(pre.Members) != 2 {
		r.add(uncertain, "fault-unproven")
		return t
	}
	act := c.Actions[0]
	if !j.bound(act.Binding, "fault") || act.ID == "" || act.Group != pre.Group || act.Effect != "applied" || !act.Complete || pre.Cursor == 0 {
		r.add(uncertain, "fault-unproven")
		return t
	}
	a := r.Case == "A"
	kind, cause := "restore-zone", "zone-balance"
	if a {
		kind, cause = "terminate-owner", "owner-loss"
	}
	var retire, launch Activity
	ordered := true
	cursor := pre.Cursor
	for _, e := range act.Activities {
		if e.Cursor <= cursor || e.Action != act.ID || e.Cause != cause || !e.Completed || e.Instance == "" || e.Zone == "" {
			ordered = false
		}
		cursor = e.Cursor
		switch e.Kind {
		case "launch":
			launch = e
		case "retire":
			retire = e
		default:
			ordered = false
		}
	}
	cursorMismatch := after && post.Cursor != cursor
	if cursorMismatch {
		r.add(uncertain, "activity-attribution")
	}
	v, found := member(pre, retire.Instance)
	if act.Kind != kind || !found || !ordered || len(act.Activities) != 2 || launch.Instance == "" || launch.Instance == retire.Instance || retire.Zone != v.Zone {
		r.add(uncertain, "activity-attribution")
		return t
	}
	s := pre.Members[0]
	if s.Worker.Instance == v.Worker.Instance {
		s = pre.Members[1]
	}
	if !distinct(s.Worker, v.Worker) || !s.Worker.valid() || !s.Healthy || !v.Healthy || launch.Instance == s.Worker.Instance {
		r.add(uncertain, "worker-identity")
		return t
	}
	if a {
		if !act.WithoutShutdown || act.Target != v.Worker.Instance || v.Zone == s.Zone || len(pre.Zones) != 2 {
			r.add(uncertain, "owner-target")
			return t
		}
	} else if !retire.HealthyBefore || !retire.ServingBefore || len(pre.Zones) != 1 || s.Zone != v.Zone || pre.Zones[0] != v.Zone || launch.Zone == v.Zone || act.Target != launch.Zone {
		r.add(uncertain, "zone-return")
		return t
	}
	t.victim, t.survivor, t.attributed = v.Worker, s.Worker, !cursorMismatch
	t.launched = launch.Instance
	f, found := member(post, launch.Instance)
	remaining, still := member(post, s.Worker.Instance)
	sameGroup := after && post.Control == pre.Control && post.Group == pre.Group
	survivorUnchanged := still && remaining.Worker == s.Worker && remaining.Zone == s.Zone
	newWorker := found && distinct(f.Worker, t.victim) && distinct(f.Worker, t.survivor)
	zonesRestored := f.Zone == launch.Zone && f.Zone != s.Zone && len(post.Zones) == 2 &&
		slices.Contains(post.Zones, s.Zone) && slices.Contains(post.Zones, f.Zone) && (!a || slices.Contains(pre.Zones, f.Zone))
	if !sameGroup || !survivorUnchanged || !newWorker || !zonesRestored {
		r.add(uncertain, "replacement-identity")
	} else {
		t.fresh = f.Worker
		for _, pair := range f.Unready {
			if slices.Contains(post.Relays, pair) && !slices.Contains(f.Ready, pair) {
				r.add(fail, "replacement-pair-ineligible")
			}
		}
	}
	ret := c.Retired
	switch {
	// A lease count comes from the last present poll; it cannot prove a lease outlived retirement.
	case !j.bound(ret.Binding, "retirement") || ret.Control != pre.Control || ret.Worker != t.victim || !ret.Recovered || ret.Leases == nil || *ret.Leases != 0 || ret.LastContact.Lower <= 0 || ret.LastContact.Upper < ret.LastContact.Lower || ret.LastPresent < ret.LastContact.Lower || ret.FirstAbsent <= ret.LastPresent:
		r.add(uncertain, "retirement-proof")
	// Fail only when even the longest possible grace is short; pass only when
	// even the shortest possible grace is long enough.
	case ret.FirstAbsent-ret.LastContact.Lower < 2*time.Minute:
		r.add(fail, "premature-retirement")
	case ret.LastPresent-ret.LastContact.Upper < 2*time.Minute:
		r.add(uncertain, "retirement-grace-unproven")
	}
	return t
}

// The admission path can prove a violation even when the fault reply is
// missing. An attributable launch can identify a failed new boot before
// the group ever produces a healthy final snapshot.
func (j caseJudge) admission(r *CaseResult, t transition) {
	c := j.c
	ad, pre, post := c.Admission, c.Before, c.After
	if !j.bound(ad.Binding, "admission") || !j.bound(pre.Binding, "before") || pre.Control == "" || ad.Control != pre.Control ||
		len(pre.Members) != 2 || !ad.Worker.valid() {
		r.add(uncertain, "admission-proof")
		return
	}
	for _, old := range pre.Members {
		if !old.Worker.valid() || !distinct(ad.Worker, old.Worker) {
			r.add(uncertain, "admission-identity")
			return
		}
	}
	m, found := member(post, ad.Worker.Instance)
	if j.bound(post.Binding, "after") && post.Control == pre.Control && post.Group == pre.Group && found {
		if m.Worker != ad.Worker {
			r.add(uncertain, "admission-identity")
			return
		}
	} else if t.launched != ad.Worker.Instance {
		r.add(uncertain, "admission-identity")
		return
	}
	switch {
	case ad.Source == "production-boot" && ad.Decision == "failed":
		r.add(fail, "replacement-boot-failed")
	case ad.Source != "first-registration":
		r.add(uncertain, "admission-proof")
	case ad.Decision == "denied":
		r.add(fail, "replacement-registration-denied")
	case ad.Decision == "admitted" && (ad.Heartbeat == "rejected" || ad.Challenge == "rejected"):
		r.add(fail, "unauthorized-admission")
	case ad.Decision != "admitted" || ad.Heartbeat != "verified" || ad.Challenge != "fresh-verified" || ad.Inventory == nil || *ad.Inventory != 0 || ad.Sessions == nil || *ad.Sessions != 0:
		r.add(uncertain, "admission-proof")
	case !digestPattern.MatchString(ad.SentChallenge) || ad.SentChallenge != ad.AnsweredChallenge || ad.InventoryProcess != ad.Worker.Process || ad.InventoryAddress != ad.Worker.Address:
		r.add(uncertain, "admission-challenge-binding")
	}
}

// The session ID joins the caller to a private lease. Resolve the process and
// registration together; the public row exposes only the plan's member slot.
func placement(s Snapshot, session string, r *Row) (Owner, Worker, int) {
	var owner Owner
	var worker Worker
	var slot int
	for _, o := range s.Owners {
		if o.Session != session {
			continue
		}
		for i, m := range s.Members {
			if !m.Worker.valid() || o.Process != m.Worker.Process || o.Registration != m.Worker.Registration || o.Epoch == 0 {
				continue
			}
			if slot != 0 {
				if worker != m.Worker {
					r.add(fail, "conflicting-owners")
				} else {
					r.add(uncertain, "duplicate-lease")
				}
			}
			owner, worker, slot = o, m.Worker, i+1
		}
	}
	return owner, worker, slot
}

func (j caseJudge) placement(t transition, id CallID, r *Row) {
	c := j.c
	pre, post := c.Before, c.After
	var src, dst Worker
	var from, to Owner
	if j.bound(pre.Binding, "before") {
		from, src, r.Source = placement(pre, id.Session, r)
	}
	if j.bound(post.Binding, "after") && post.Group != "" && post.Group == pre.Group && post.Control != "" && post.Control == pre.Control {
		to, dst, _ = placement(post, id.Session, r)
		for i, m := range pre.Members {
			if m.Worker == dst && dst.valid() {
				r.Destination = i + 1
			}
		}
		if dst == t.fresh && dst.valid() {
			r.Destination = 3
		}
	}
	r.FromEpoch, r.ToEpoch = from.Epoch, to.Epoch
	h := c.Handoff
	bound := j.bound(h.Binding, "handoff") && h.Control != "" && h.Control == pre.Control && from == h.From && from.Session == id.Session && src.valid() && len(c.Actions) == 1 && h.Action != "" && h.Action == c.Actions[0].ID
	knownControl := j.bound(pre.Binding, "before") && pre.Control == h.Control || j.bound(post.Binding, "after") && post.Control == h.Control
	if j.bound(h.Binding, "handoff") && knownControl && h.Control != "" && h.From.Session == id.Session && h.From.Epoch > 0 && h.From.Process != "" && h.From.Registration != "" && h.Result == "lost" {
		r.add(fail, "call-lost")
	}
	if id.Ordinal == 3 {
		r.Role = "new"
		r.Path = "placement"
		p := c.Created
		if !j.bound(p.Binding, "placement") || p.Control == "" || p.Control != pre.Control || p.Call != id || p.Owner.Session != id.Session || p.Owner.Epoch == 0 {
			r.add(uncertain, "creation-receipt")
		} else if t.fresh.valid() && (p.Owner.Process != t.fresh.Process || p.Owner.Registration != t.fresh.Registration) {
			r.add(fail, "new-call-wrong-owner")
		} else if p.Owner != to {
			r.add(uncertain, "creation-lease")
		}
		if src.valid() || !t.fresh.valid() || !dst.valid() {
			r.add(uncertain, "new-placement-unproven")
		} else if dst != t.fresh {
			r.add(fail, "new-call-wrong-owner")
		}
		return
	}
	if !src.valid() || !t.attributed {
		r.add(uncertain, "source-unproven")
		return
	}
	if src == t.survivor {
		r.Role = "unaffected"
		r.Path = "steady"
		if !dst.valid() {
			r.add(uncertain, "owner-unproven")
		} else if from != to {
			r.add(fail, "unaffected-owner-changed")
		}
		return
	}
	if src != t.victim {
		r.add(uncertain, "source-unproven")
		return
	}
	r.Role = "affected"
	if !bound || !dst.valid() || h.To != to || h.Result != "completed" || h.Path != "move" && h.Path != "takeover" {
		r.add(uncertain, "handoff-receipt")
		return
	}
	r.Path = h.Path
	if to.Epoch <= from.Epoch || src == dst || j.bind.Case == "A" && (h.Path != "takeover" || dst != t.survivor) {
		r.add(fail, "handoff-owner")
	}
	if dst != t.survivor && dst != t.fresh {
		r.add(uncertain, "destination-unproven")
	}
}
