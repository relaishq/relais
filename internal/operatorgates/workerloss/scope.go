package workerloss

import (
	"errors"
	"slices"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
)

var errScope = errors.New("worker procedure target or observation differs from plan")

func step(b j.Binding, s string) j.Binding {
	b.Step = s
	return b
}

func sameSet[T comparable](a, b []T) bool {
	if len(a) != len(b) {
		return false
	}
	for _, v := range a {
		if !slices.Contains(b, v) {
			return false
		}
	}
	for _, v := range b {
		if !slices.Contains(a, v) {
			return false
		}
	}
	return true
}

func (v View) scoped(b j.Binding, group string, zones []string) bool {
	return v.Binding == b && v.Group == group && v.Control != "" && v.Policy != "" && v.Automatic &&
		slices.Equal(v.Size, []int{2, 2, 2}) && sameSet(v.Zones, zones)
}

// Same group settings and control process are required across every transition.
func (v View) samePolicy(saved View) bool {
	return v.Control == saved.Control && v.Policy == saved.Policy && v.CallLimit == saved.CallLimit && v.Group == saved.Group
}

func (v View) settled() bool {
	if !v.ControlReady || v.CallLimit < 2 || !v.Settled || v.Cursor == 0 || len(v.Members) != 2 || len(v.Relays) != 2 ||
		v.Relays[0].Slot == "" || v.Relays[1].Slot == "" || v.Relays[0].Slot == v.Relays[1].Slot ||
		v.Relays[0].Epoch == 0 || v.Relays[1].Epoch == 0 {
		return false
	}
	for _, m := range v.Members {
		w := m.Worker
		if !m.Healthy || !m.Serving || w.Instance == "" || w.Address == "" || w.Process == "" || w.Registration == "" ||
			!slices.Contains(v.Zones, m.Zone) || len(m.Unready) != 0 || !sameSet(m.Ready, v.Relays) {
			return false
		}
	}
	a, b := v.Members[0], v.Members[1]
	return distinct(a.Worker, b.Worker) && (len(v.Zones) == 1 || a.Zone != b.Zone)
}

func distinct(a, b j.Worker) bool {
	return a.Instance != b.Instance && a.Address != b.Address && a.Process != b.Process && a.Registration != b.Registration
}

func (v View) sameMembers(old View) bool {
	if !v.settled() || v.Cursor != old.Cursor || !sameSet(v.Relays, old.Relays) {
		return false
	}
	for _, m := range old.Members {
		if !slices.ContainsFunc(v.Members, func(n j.Member) bool { return n.Worker == m.Worker && n.Zone == m.Zone }) {
			return false
		}
	}
	return true
}

// Select by the first caller's recorded lease, independent of member order.
func ownerOfFirst(v View, calls []j.Placement) (j.Worker, error) {
	if len(v.Owners) != 2 || len(calls) != 2 {
		return j.Worker{}, errScope
	}
	var owners [2]j.Worker
	for i, p := range calls {
		if p.Control != v.Control || p.Owner.Session != p.Call.Session || p.Owner.Epoch == 0 || !slices.Contains(v.Owners, p.Owner) {
			return j.Worker{}, errScope
		}
		for _, m := range v.Members {
			if m.Worker.Process == p.Owner.Process && m.Worker.Registration == p.Owner.Registration {
				owners[i] = m.Worker
			}
		}
	}
	if owners[0].Instance == "" || owners[1].Instance == "" || owners[0] == owners[1] {
		return j.Worker{}, errScope
	}
	return owners[0], nil
}
