package workerjudge

import (
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/relaishq/relais/internal/operatorgates/observe"
	"github.com/relaishq/relais/pkg/operator"
)

const (
	pass      = "pass"
	fail      = "fail"
	uncertain = "inconclusive"
	skipped   = "not-run"
)

type Verdict struct {
	Outcome string   `json:"outcome"`
	Causes  []string `json:"causes"`
}

func accepted() Verdict { return Verdict{Outcome: pass, Causes: []string{}} }

func (v *Verdict) add(outcome, cause string) {
	if outcome == fail || v.Outcome == pass {
		v.Outcome = outcome
	}
	if !slices.Contains(v.Causes, cause) {
		v.Causes = append(v.Causes, cause)
	}
}

type Result struct {
	Cases   []CaseResult `json:"cases"`
	Latched bool         `json:"latched"`
}

type CaseResult struct {
	Verdict
	Case                 string `json:"case"`
	Procedure            string `json:"procedure"`
	Cleanup              string `json:"cleanup"`
	Cost                 string `json:"costRecord"`
	Calls                []Row  `json:"calls"`
	Moves                int    `json:"moves"`
	Takeovers            int    `json:"takeovers"`
	Qualification        string `json:"campaignQualification"`
	HealthyOwnerTakeover string `json:"healthyOwnerTakeover,omitempty"`
}

type Row struct {
	Verdict
	Ordinal     int           `json:"ordinal"`
	Role        string        `json:"role"`
	Source      int           `json:"sourceSlot,omitempty"`
	Destination int           `json:"destinationSlot,omitempty"`
	FromEpoch   uint64        `json:"fromEpoch,omitempty"`
	ToEpoch     uint64        `json:"toEpoch,omitempty"`
	Path        string        `json:"path"`
	Audio       TrackResult   `json:"audio"`
	Video       TrackResult   `json:"video"`
	ConsentHold time.Duration `json:"consentHoldNs"`
	KillToLive  *Bounds       `json:"killToLive"`
}

type TrackResult struct {
	Verdict
	Packets        int           `json:"packets"`
	Returned       int           `json:"returned"`
	Settled        int           `json:"settled"`
	BudgetedLosses int           `json:"budgetedLosses,omitempty"`
	Event          *Bounds       `json:"eventGap"`
	Baseline       int           `json:"baselineIntervals"`
	Outside        time.Duration `json:"outsideGapNs"`
	Tail           time.Duration `json:"tailNs"`
	LastLiveSent   time.Duration `json:"lastLiveSentNs,omitempty"`
	FirstLive      time.Duration `json:"firstLiveNs,omitempty"`
}

var digestPattern = regexp.MustCompile("^[0-9a-f]{64}$")

func DecodeInput(raw []byte) (Input, error) {
	var in Input
	if err := observe.DecodeClosedLimit(raw, &in, nil, operator.MaxBlobBytes); err != nil {
		return in, err
	}
	if in.Version != Version {
		return in, errors.New("unsupported worker evidence version")
	}
	return in, nil
}

func validBuilds(b Builds) bool {
	for _, s := range []string{b.Operator, b.Server, b.Caller, b.Judge, b.Template, b.Boot} {
		if !digestPattern.MatchString(s) {
			return false
		}
	}
	return true
}

func sanitized(s string, allowed ...string) string {
	if slices.Contains(allowed, s) {
		return s
	}
	return "unknown"
}

func Judge(in Input) Result {
	var out Result
	for i, c := range []*Case{&in.A, &in.B} {
		name := []string{"A", "B"}[i]
		bind := Binding{Run: in.Run, Case: name, Step: "plan", Builds: in.Builds.Digest(), Generation: c.Binding.Generation}
		j := caseJudge{c: c, bind: bind, valid: in.Version == Version && in.Run != "" && bind.Generation != "" && validBuilds(in.Builds)}
		res := j.evaluate()
		if res.Procedure != skipped && i == 1 {
			if out.Cases[0].Outcome != pass || c.Before.Group != in.A.After.Group || c.Before.Control != in.A.After.Control ||
				len(in.A.Before.Zones) != 2 || !slices.Contains(c.After.Zones, in.A.Before.Zones[0]) || !slices.Contains(c.After.Zones, in.A.Before.Zones[1]) {
				res.add(uncertain, "prerequisite-unproven")
			}
			for _, id := range c.Expected {
				for _, prior := range in.A.Expected {
					if id.Session == prior.Session || id.Peer == prior.Peer {
						res.add(uncertain, "reused-call")
					}
				}
			}
		}
		if (out.Latched || res.Procedure == skipped) && len(c.Actions) > 0 {
			res.add(uncertain, "unexpected-fault")
		}
		for _, act := range c.Actions {
			if out.Latched {
				res.add(uncertain, "fault-after-latch")
			}
			if !j.bound(act.Binding, "fault") || act.Effect != "applied" && act.Effect != "refused" {
				out.Latched = true
			}
		}
		out.Cases = append(out.Cases, res)
	}
	return out
}

type caseJudge struct {
	c     *Case
	bind  Binding
	valid bool
}

func (j caseJudge) bound(b Binding, step string) bool {
	expected := j.bind
	expected.Step = step
	return j.valid && expected == b
}

func (j caseJudge) evaluate() CaseResult {
	c := j.c
	r := CaseResult{Verdict: accepted(), Case: j.bind.Case, Procedure: sanitized(c.Procedure, "complete", "failed", skipped), Cleanup: sanitized(c.Cleanup, "confirmed", "failed", skipped), Cost: sanitized(c.Cost, "recorded", "pending", skipped), Qualification: uncertain}
	n := 2
	if r.Case == "A" {
		n = 3
	} else {
		r.HealthyOwnerTakeover = skipped
	}
	planned := j.bound(c.Binding, "plan")
	if !planned {
		r.Procedure, r.Cleanup, r.Cost = "unknown", "unknown", "unknown"
		r.add(uncertain, "plan-binding")
	}
	if r.Procedure == skipped && len(c.Actions) == 0 {
		r.Outcome = skipped
		for i := range n {
			row := newRow(i + 1)
			row.Outcome = skipped
			r.Calls = append(r.Calls, row)
		}
		return r
	}
	if r.Procedure != "complete" {
		r.add(uncertain, "procedure-incomplete")
	}
	if !j.bound(c.Close.Binding, "close") || c.Close.Control == "" || c.Close.Control != c.Before.Control || !c.Close.Idle || !c.Close.Unassisted {
		r.add(uncertain, "close-unproven")
	}
	top := j.topology(&r)
	j.admission(&r, top)
	samples := j.samples()
	for i := range n {
		row := newRow(i + 1)
		if !planned || !validCallPlan(c.Expected, i) {
			row.add(uncertain, "call-identity")
		} else {
			id := c.Expected[i]
			j.placement(top, id, &row)
			j.media(id, &row, samples)
			if !j.bound(c.Close.Binding, "close") || c.Close.Control == "" || c.Close.Control != c.Before.Control || !slices.Contains(c.Close.Released, id.Session) {
				row.add(uncertain, "lease-release")
			}
		}
		for _, cause := range row.Causes {
			r.add(row.Outcome, cause)
		}
		if row.Path == "move" {
			r.Moves++
		}
		if row.Path == "takeover" {
			r.Takeovers++
			if r.Case == "B" {
				r.HealthyOwnerTakeover = row.Outcome
			}
		}
		r.Calls = append(r.Calls, row)
	}
	if r.Moves+r.Takeovers != 1 || r.Calls[0].Role != "unaffected" && r.Calls[1].Role != "unaffected" {
		r.add(uncertain, "initial-call-distribution")
	}
	if len(c.Expected) != n || len(c.Calls) != n {
		r.add(uncertain, "call-count")
	}
	return r
}

func newRow(ordinal int) Row {
	missing := TrackResult{Verdict: Verdict{Outcome: uncertain, Causes: []string{"track-missing"}}}
	return Row{Verdict: accepted(), Ordinal: ordinal, Role: "unknown", Path: "unknown", Audio: missing, Video: missing}
}

func validCallPlan(ids []CallID, i int) bool {
	if i >= len(ids) {
		return false
	}
	id := ids[i]
	if id.Ordinal != i+1 || id.Session == "" || id.Peer == "" {
		return false
	}
	for k, other := range ids {
		if k != i && (other.Session == id.Session || other.Peer == id.Peer || other.Ordinal == id.Ordinal) {
			return false
		}
	}
	return true
}
