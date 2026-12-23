package operatorrehearsal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/httpidle"
	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/internal/operatorgates/workerloss"
	"github.com/relaishq/relais/internal/packettrace"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/relay"
)

const simZoneOne = "simulated-zone-one"
const simZoneTwo = "simulated-zone-two"

type groupMember struct{ slot, ip, zone, id string }
type simulatedGroup struct {
	d                           *Deployment
	client                      *http.Client
	name, mode, control, shared string
	controlStart                time.Time
	origin                      time.Time
	members                     [2]groupMember
	zones                       []string
	history                     []groupActivity
	next                        int
	pending                     *groupChurn
	presence                    *retirementPoll
	handoffRelays               map[string]*workerHandoffRelays
}
type groupChurn struct {
	action      j.Action
	index       int
	zone, cause string
}

type groupActivity struct {
	j.Activity
	kill *workerloss.WorkerKill
}

func (g *simulatedGroup) cursor() uint64 { return uint64(1 + len(g.history)) }
func newSimulatedGroup(ctx context.Context, d *Deployment, mode string) (*simulatedGroup, error) {
	g := &simulatedGroup{d: d, client: &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{IdleConnTimeout: httpidle.ClientTimeout}}, name: d.Topology.Config.Name, mode: mode, shared: d.containerIDs["shared"], zones: []string{simZoneOne, simZoneTwo}}
	for i, slot := range []string{"w1", "w2"} {
		g.members[i] = groupMember{slot, d.Topology.Hosts[slot].IP, g.zones[i], d.containerIDs[slot]}
	}
	id := func() (string, error) {
		r := d.Runner.Run(ctx, Command{Label: "control-invocation", Args: []string{"docker", "exec", g.shared, "systemctl", "show", "--value", "-p", "InvocationID", "relais-control.service"}})
		v := strings.TrimSpace(string(r.Stdout))
		if r.Err != nil || r.Code == nil || *r.Code != 0 || r.Truncated || len(v) != 32 {
			return "", errors.New("control-invocation-unproven")
		}
		return v, nil
	}
	var err error
	if g.control, err = id(); err != nil {
		return nil, err
	}
	s, err := g.status(ctx)
	if err != nil || s.Rebuild == nil || s.Rebuild.Started.IsZero() {
		return nil, errors.New("control-start-unproven")
	}
	g.controlStart = s.Rebuild.Started
	after, err := id()
	if err != nil || after != g.control {
		return nil, errors.New("control-invocation-changed")
	}
	return g, nil
}

func (g *simulatedGroup) readHostJSON(ctx context.Context, addr string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/status", nil)
	if err != nil {
		return err
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("status-unavailable")
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func (g *simulatedGroup) status(ctx context.Context) (controlplane.Status, error) {
	var s controlplane.Status
	err := g.readHostJSON(ctx, g.d.Topology.Hosts["shared"].IP+":24710", &s)
	if err == nil && !g.controlStart.IsZero() && (s.Rebuild == nil || s.Rebuild.Started != g.controlStart) {
		err = errors.New("control-invocation-changed")
	}
	return s, err
}

func (g *simulatedGroup) runningMember(ctx context.Context, m groupMember) bool {
	result := g.d.Runner.Run(ctx, Command{Label: "member-identity", Args: []string{"docker", "inspect", "--type", "container", "--format",
		`{{.Id}} {{.State.Running}} {{index .Config.Labels "relais.rehearsal.container-owner"}} {{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}`, m.id}})
	return result.Err == nil && result.Code != nil && *result.Code == 0 && !result.Truncated && strings.TrimSpace(string(result.Stdout)) == m.id+" true "+g.d.owner+" "+m.ip
}

func (g *simulatedGroup) Read(ctx context.Context, b j.Binding, name string) (workerloss.View, error) {
	if name != g.name || b.Run != g.name {
		return workerloss.View{}, workerloss.ErrRefused
	}
	s, err := g.status(ctx)
	if err != nil {
		return workerloss.View{}, err
	}
	v := workerloss.View{Snapshot: j.Snapshot{Binding: b, Group: name, Control: g.control, Size: []int{2, 2, 2}, Zones: slices.Clone(g.zones), Cursor: g.cursor(), Settled: true}, Policy: "simulated-fixed-two", Automatic: true, ControlReady: s.Ready && !s.Pool.Stale, CallLimit: s.Pool.Cap}
	var counters [2]workerRelayCounters
	for i, slot := range []string{"relay", "relay-two"} {
		var rs relay.RelayStatus
		if err = g.readHostJSON(ctx, g.d.Topology.Hosts[slot].IP+":24700", &rs); err != nil {
			return v, err
		}
		label := map[string]string{"relay": "preview", "relay-two": "preview-two"}[slot]
		if rs.Continuity == nil || rs.Continuity.Epoch == 0 {
			return v, errors.New("relay-epoch-unavailable")
		}
		counters[i] = workerRelayCounters{Epoch: rs.Continuity.Epoch, PlannedReleases: rs.Stats.PlannedReleases, Replays: rs.Stats.Replays, FlowPromotions: rs.Stats.FlowsPromoted}
		if !slices.ContainsFunc(s.Relays, func(r controlplane.RelayStatus) bool {
			return r.Name == label && !r.Lost && !r.Pending && !r.Draining && r.Error == ""
		}) {
			v.Settled = false
		}
		v.Relays = append(v.Relays, j.Relay{Slot: label, Epoch: rs.Continuity.Epoch})
	}
	for _, m := range g.members {
		member := j.Member{Zone: m.zone}
		running := g.runningMember(ctx, m)
		for _, w := range s.Workers {
			if !w.Address.IsValid() || w.Address.Addr().String() != m.ip {
				continue
			}
			worker, pairs, err := g.workerObservation(ctx, m, w)
			if errors.Is(err, errRegistrationMissing) {
				continue
			}
			if err != nil {
				return v, err
			}
			member.Worker = worker
			member.Healthy = running && !w.Dead && !w.LivenessUnknown
			member.Serving = member.Healthy && !w.Recovering && !w.Draining && !w.LastHeartbeat.IsZero()
			for _, r := range v.Relays {
				if pairs[r.Slot] == r.Epoch {
					member.Ready = append(member.Ready, r)
				} else {
					member.Unready = append(member.Unready, r)
				}
			}
		}
		if !member.Serving || len(member.Ready) != 2 {
			v.Settled = false
		}
		v.Members = append(v.Members, member)
	}
	if len(s.Workers) != len(g.members) {
		// During replacement service the old control registration survives its
		// grace period. Every other extra registration blocks ordinary placement.
		old := g.presence
		allowRetiring := (b.Step == "after" || b.Step == "placement") && old != nil && len(s.Workers) == len(g.members)+1 &&
			slices.ContainsFunc(s.Workers, func(w controlplane.WorkerStatus) bool {
				return w.Name == old.victim.Registration && w.Address.String() == old.victim.Address && w.Dead && w.Calls == 0
			})
		v.Settled = v.Settled && allowRetiring
	}
	for _, c := range s.Calls {
		o := j.Owner{Session: c.ID, Registration: c.Owner, Epoch: c.Epoch}
		for _, m := range v.Members {
			if m.Worker.Registration == c.Owner && m.Worker.Address == c.Address.String() {
				o.Process = m.Worker.Process
			}
		}
		v.Owners = append(v.Owners, o)
	}
	if v.Settled && (b.Case == "A" || b.Case == "B") {
		switch b.Step {
		case "before":
			if g.handoffRelays == nil {
				g.handoffRelays = make(map[string]*workerHandoffRelays)
			}
			g.handoffRelays[b.Case] = &workerHandoffRelays{Before: counters}
		case "after":
			if d := g.handoffRelays[b.Case]; d != nil && d.After == nil {
				d.After = &counters
			}
		}
	}
	return v, nil
}

func (g *simulatedGroup) Terminate(ctx context.Context, b j.Binding, v workerloss.View, w j.Worker) (j.Action, error) {
	for i, m := range v.Members {
		if m.Worker == w && slices.ContainsFunc(v.Owners, func(o j.Owner) bool { return o.Registration == w.Registration && o.Process == w.Process }) {
			return g.change(ctx, b, v, i, m.Zone, "terminate-owner", w.Instance, "owner-loss")
		}
	}
	return j.Action{}, workerloss.ErrRefused
}

func (g *simulatedGroup) SetZones(ctx context.Context, b j.Binding, v workerloss.View, zones []string) (j.Action, error) {
	if slices.Equal(zones, []string{simZoneOne}) && len(v.Owners) == 0 && len(v.Zones) == 2 {
		for i, m := range v.Members {
			if m.Zone == simZoneTwo {
				return g.change(ctx, b, v, i, simZoneOne, "narrow-zone", simZoneOne, "zone-balance")
			}
		}
	}
	if slices.Equal(zones, []string{simZoneOne, simZoneTwo}) && slices.Equal(v.Zones, []string{simZoneOne}) {
		// The local group chooses the victim by membership order, independently of caller ordinals.
		return g.change(ctx, b, v, 1, simZoneTwo, "restore-zone", simZoneTwo, "zone-balance")
	}
	return j.Action{}, workerloss.ErrRefused
}

func (g *simulatedGroup) change(ctx context.Context, b j.Binding, prior workerloss.View, i int, zone, kind, target, cause string) (j.Action, error) {
	check := b
	check.Step = prior.Binding.Step
	if check != prior.Binding || prior.Group != g.name {
		return j.Action{}, workerloss.ErrRefused
	}
	now, err := g.Read(ctx, prior.Binding, g.name)
	if err != nil || i < 0 || g.pending != nil || !reflect.DeepEqual(now, prior) || !now.Settled || i >= len(g.members) || now.Members[i].Worker.Instance != g.members[i].id {
		return j.Action{}, workerloss.ErrRefused
	}
	m := g.members[i]
	if g.d.containerIDs[m.slot] != m.id {
		return j.Action{}, workerloss.ErrRefused
	}
	g.next++
	action := j.Action{Binding: b, ID: "simulated-" + strconv.Itoa(g.next), Group: g.name, Kind: kind, Target: target, WithoutShutdown: kind == "terminate-owner", Effect: "unknown"}
	var origin time.Time
	if b.Step == "fault" {
		origin = g.origin
		g.watchRetirement(ctx, now.Members[i].Worker)
	}
	end, err := g.d.removeMember(ctx, m.slot, kind != "terminate-owner" && g.mode == "orderly", origin)
	if err != nil {
		return action, err
	}
	retired := groupActivity{Activity: j.Activity{Cursor: g.cursor() + 1, Action: action.ID, Kind: "retire", Cause: cause, Instance: m.id, Zone: m.zone, Completed: true, HealthyBefore: now.Members[i].Healthy, ServingBefore: now.Members[i].Serving}}
	if end != nil {
		retired.kill = &workerloss.WorkerKill{Process: now.Members[i].Worker.Process, End: *end}
	}
	g.history = append(g.history, retired)
	if kind == "narrow-zone" {
		g.zones = []string{simZoneOne}
	}
	if kind == "restore-zone" {
		g.zones = []string{simZoneOne, simZoneTwo}
	}
	g.pending = &groupChurn{action: action, index: i, zone: zone, cause: cause}
	if b.Step != "fault" {
		if err = g.launch(ctx); err != nil {
			return action, err
		}
	}
	action.Effect = "applied"
	return action, nil
}

func (g *simulatedGroup) launch(ctx context.Context) error {
	p := g.pending
	slot := fmt.Sprintf("member-%d", g.next)
	subnet := 10
	if p.zone == simZoneTwo {
		subnet = 11
	}
	ip := fmt.Sprintf("10.42.%d.%d", subnet, 100+g.next)
	topology, err := g.d.newGroupHost(ctx, slot, ip)
	if err != nil {
		return err
	}
	if g.d.trace != nil {
		if err = g.d.armTrace(ctx, slot, ip, packettrace.ReplacementOne+packettrace.Source(g.next-1)); err != nil {
			return err
		}
	}
	if err = g.d.bootHost(ctx, topology, slot, true); err != nil {
		return err
	}
	m := groupMember{slot: slot, ip: ip, zone: p.zone, id: g.d.containerIDs[slot]}
	g.members[p.index] = m
	g.history = append(g.history, groupActivity{Activity: j.Activity{Cursor: g.cursor() + 1, Action: p.action.ID, Kind: "launch", Cause: p.cause, Instance: m.id, Zone: p.zone, Completed: true}})
	g.pending = nil
	return nil
}

func (g *simulatedGroup) Follow(ctx context.Context, action j.Action, cursor uint64) (workerloss.ActivityLog, error) {
	var err error
	if g.pending != nil && g.pending.action.ID == action.ID && action.Effect == "applied" {
		err = g.launch(ctx)
	}
	log := workerloss.ActivityLog{Complete: err == nil && action.Effect == "applied"}
	for _, e := range g.history {
		if e.Cursor > cursor {
			log.Activities = append(log.Activities, e.Activity)
			if e.Action == action.ID && e.kill != nil {
				log.Kill = e.kill
			}
		}
	}
	return log, err
}
