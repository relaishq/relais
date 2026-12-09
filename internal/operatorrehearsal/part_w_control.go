package operatorrehearsal

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/pkg/controlplane"
)

var errRegistrationMissing = errors.New("registration-missing")

// journal reads only the selected events from the original unit invocation.
// Never send the journal, errors, environment or proofs to diagnostics.
func (g *simulatedGroup) journal(ctx context.Context, event string) ([]map[string]string, error) {
	r := g.d.Runner.Run(ctx, Command{Label: "control-receipt", Args: []string{"docker", "exec", g.shared, "journalctl", "--quiet", "--no-pager", "-o", "json", "--output-fields=MESSAGE", "_SYSTEMD_INVOCATION_ID=" + g.control, "--grep", " " + event + " "}})
	if r.Err == nil && r.Code != nil && *r.Code == 1 && !r.Truncated && len(r.Stdout) == 0 && len(r.Stderr) == 0 {
		return nil, nil // journalctl --grep found no matching entry yet
	}
	if r.Err != nil || r.Code == nil || *r.Code != 0 || r.Truncated {
		return nil, errors.New("control-journal-unavailable")
	}
	var out []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(string(r.Stdout)), "\n") {
		if line == "" {
			continue
		}
		var row struct {
			Message string `json:"MESSAGE"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, err
		}
		// The default slog bridge can have a date prefix or begin directly with INFO.
		_, body, ok := strings.Cut(" "+row.Message, " INFO "+event+" ")
		if !ok {
			continue
		}
		fields := map[string]string{}
		for _, field := range strings.Fields(body) {
			k, v, ok := strings.Cut(field, "=")
			if !ok || fields[k] != "" {
				return nil, errors.New("invalid-control-receipt")
			}
			fields[k] = v
		}
		out = append(out, fields)
	}
	return out, nil
}

func (g *simulatedGroup) admission(ctx context.Context, b j.Binding, m groupMember) (j.Admission, error) {
	rows, err := g.journal(ctx, "first-registration")
	if err != nil {
		return j.Admission{}, err
	}
	var found *j.Admission
	for _, r := range rows {
		if r["address"] != m.ip+":24711" {
			continue
		}
		inv, e := strconv.Atoi(r["inventory"])
		ns, f := strconv.Atoi(r["sessions"])
		if found != nil || e != nil || f != nil || r["process"] == "" || r["registration"] == "" {
			return j.Admission{}, errors.New("ambiguous-registration")
		}
		w := j.Worker{Instance: m.id, Address: r["address"], Process: r["process"], Registration: r["registration"]}
		found = &j.Admission{Binding: b, Control: g.control, Worker: w, Source: "first-registration", Decision: r["decision"], Heartbeat: r["heartbeat"], Challenge: r["challenge"], SentChallenge: r["verified_nonce_sha256"], AnsweredChallenge: r["verified_nonce_sha256"], InventoryProcess: w.Process, InventoryAddress: w.Address, Inventory: &inv, Sessions: &ns}
	}
	if found == nil {
		return j.Admission{}, errRegistrationMissing
	}
	return *found, nil
}

func (g *simulatedGroup) Admission(ctx context.Context, b j.Binding, s j.Snapshot, id string) (j.Admission, error) {
	for _, m := range g.members {
		if m.id == id && s.Control == g.control {
			var ad j.Admission
			err := pollWorker(ctx, 250*time.Millisecond, func() (bool, error) {
				var err error
				ad, err = g.admission(ctx, b, m)
				if errors.Is(err, errRegistrationMissing) {
					return false, nil
				}
				return err == nil, err
			})
			return ad, err
		}
	}
	return j.Admission{}, errors.New("admission-member-missing")
}

func (g *simulatedGroup) workerObservation(ctx context.Context, m groupMember, w controlplane.WorkerStatus) (j.Worker, map[string]uint64, error) {
	ad, err := g.admission(ctx, j.Binding{}, m)
	if err != nil {
		return j.Worker{}, nil, err
	}
	if ad.Worker.Registration != w.Name || ad.Worker.Address != w.Address.String() ||
		ad.Decision != "admitted" || ad.Heartbeat != "verified" || ad.Challenge != "fresh-verified" ||
		!fullDigest.MatchString(ad.AnsweredChallenge) || *ad.Inventory != 0 || *ad.Sessions != 0 {
		return j.Worker{}, nil, errors.New("worker-identity-unbound")
	}
	return ad.Worker, w.RelayPairEpochs, nil
}

type retirementPoll struct {
	victim          j.Worker
	done            chan struct{}
	cancel          context.CancelFunc
	present, absent time.Time
	leases          *int
	recovered       bool
	skew            time.Duration // largest wall/monotonic divergence from origin seen while watching
}

func (g *simulatedGroup) watchRetirement(ctx context.Context, victim j.Worker) {
	if g.presence != nil {
		g.presence.cancel()
		<-g.presence.done
	}
	watch, cancel := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Minute)
	p := &retirementPoll{victim: victim, done: make(chan struct{}), cancel: cancel}
	g.presence = p
	go func() {
		defer close(p.done)
		// Bracket disappearance with the status read itself. The event's
		// last_control_contact is an independent clock on the same kernel.
		_ = pollWorker(watch, 100*time.Millisecond, func() (bool, error) {
			start := time.Now()
			p.skew = max(p.skew, (start.Sub(g.origin) - start.Round(0).Sub(g.origin.Round(0))).Abs())
			s, err := g.status(watch)
			// A reply without a complete worker list proves nothing about absence.
			if err != nil || s.Workers == nil || slices.ContainsFunc(s.Workers, func(w controlplane.WorkerStatus) bool { return w.Name == "" }) {
				return false, nil
			}
			for _, w := range s.Workers {
				if w.Name != victim.Registration {
					continue
				}
				if w.Address.String() != victim.Address {
					return false, errors.New("retirement-identity-changed")
				}
				p.present = start
				p.leases = &w.Calls
				p.recovered = w.Calls == 0 && !w.Recovering
				return false, nil
			}
			p.absent = time.Now()
			return true, nil
		})
	}()
}

func (g *simulatedGroup) Retirement(ctx context.Context, b j.Binding, s j.Snapshot, id string) (j.Retirement, error) {
	p := g.presence
	if p == nil || p.victim.Instance != id || s.Control != g.control {
		return j.Retirement{}, errors.New("retirement-member-missing")
	}
	select {
	case <-ctx.Done():
		return j.Retirement{}, ctx.Err()
	case <-p.done:
	}
	rows, err := g.journal(ctx, "registration-retired")
	if err != nil {
		return j.Retirement{}, err
	}
	for _, r := range rows {
		if r["registration"] != p.victim.Registration || r["process"] != p.victim.Process || r["address"] != p.victim.Address {
			continue
		}
		last, err := time.Parse(time.RFC3339Nano, r["last_control_contact"])
		if err != nil || p.present.IsZero() || p.absent.IsZero() {
			return j.Retirement{}, errors.New("retirement-clock-missing")
		}
		// The contact is a wall time and the polls are monotonic. Widen the contact by
		// the largest divergence of the two clocks from origin seen at any poll or now,
		// so a wall step seen by any sample, even one later reversed, cannot shorten or
		// lengthen the grace. A step that starts and reverses between samples is missed.
		now := time.Now()
		step := max(p.skew, (now.Sub(g.origin) - now.Round(0).Sub(g.origin.Round(0))).Abs())
		at := last.Sub(g.origin)
		contact := j.Bounds{Lower: at - step, Upper: at + step}
		return j.Retirement{Binding: b, Control: g.control, Worker: p.victim, Recovered: p.recovered, Leases: p.leases, LastContact: contact, LastPresent: p.present.Sub(g.origin), FirstAbsent: p.absent.Sub(g.origin)}, nil
	}
	return j.Retirement{}, errors.New("retirement-event-missing")
}

func (g *simulatedGroup) Handoff(ctx context.Context, b j.Binding, before j.Snapshot, a j.Action) (j.Handoff, error) {
	h := j.Handoff{Binding: b, Control: g.control, Action: a.ID}
	var assignment *controlplane.CallRelayStatus
	err := pollWorker(ctx, 200*time.Millisecond, func() (bool, error) {
		s, err := g.status(ctx)
		if err != nil {
			return false, err
		}
		for _, c := range s.Calls {
			idx := slices.IndexFunc(before.Owners, func(o j.Owner) bool { return c.ID == o.Session && c.Epoch > o.Epoch && c.Owner != o.Registration })
			if idx < 0 {
				continue
			}
			to := slices.IndexFunc(before.Members, func(m j.Member) bool {
				return m.Worker.Registration == c.Owner && m.Worker.Address == c.Address.String()
			})
			if to < 0 {
				continue
			}
			h.From = before.Owners[idx]
			h.To = j.Owner{Session: c.ID, Epoch: c.Epoch, Registration: c.Owner, Process: before.Members[to].Worker.Process}
			assignment = c.Relay
			switch c.LastMoveKind {
			case "takeover":
				for _, m := range s.Takeovers {
					if m.ID != c.ID || m.Kind != "takeover" || m.From != h.From.Registration || m.To != h.To.Registration || m.Error != "" || m.Lost || m.End.IsZero() {
						continue
					}
					h.Completion = g.mapTime(m.End)
					h.Path, h.Result = "takeover", "completed"
					return true, nil
				}
			case "move":
				if c.LastMoveStart == nil || c.LastMove == nil || c.LastMoveStart.IsZero() || c.LastMove.Before(*c.LastMoveStart) {
					return false, errors.New("move-clock-missing")
				}
				h.Path, h.Result, h.Origin, h.OriginProcess = "move", "completed", "control-move", g.control
				h.ActualStart, h.Completion = g.mapTime(*c.LastMoveStart), g.mapTime(*c.LastMove)
				return true, nil
			}
		}
		return false, nil
	})
	if d := g.handoffRelays[b.Case]; d != nil && err == nil && assignment != nil && assignment.Pending == "" {
		switch assignment.Slot {
		case "preview":
			d.AssignedSlot = 1
		case "preview-two":
			d.AssignedSlot = 2
		}
	}
	return h, err
}

// All local containers share the runner's realtime and monotonic clocks.
// Include the observed wall/monotonic offset change across this generation.
func (g *simulatedGroup) mapTime(event time.Time) *j.Bounds {
	now := time.Now()
	a := event.Sub(g.origin)
	b := now.Sub(g.origin) + event.Sub(now)
	return &j.Bounds{Lower: min(a, b) - time.Microsecond, Upper: max(a, b) + time.Microsecond}
}
