package lifetimejudge

import (
	"slices"

	"github.com/relaishq/relais/pkg/callharness"
)

type Row struct {
	Trial
	Status   string     `json:"status"`
	Identity *Identity  `json:"identity,omitempty"`
	Media    *ColdMedia `json:"media,omitempty"`
	Pacing   *PacingRow `json:"pacing,omitempty"`
	Move     *MoveRow   `json:"move,omitempty"`
}

type Campaign struct {
	Outcome string   `json:"outcome"`
	Causes  []string `json:"causes"`
}

type Result struct {
	Version      int              `json:"version"`
	RunID        string           `json:"runId"`
	Rows         []Row            `json:"rows"`
	Cold         []ColdSummary    `json:"cold"`
	ColdOutcome  string           `json:"coldOutcome"`
	Pacing       []Comparison     `json:"pacing"`
	PacingBySize []SizeComparison `json:"pacingBySize"`
	Moves        []MoveSummary    `json:"moves"`
	FullCampaign Campaign         `json:"fullCampaign"`
}

func (id Identity) bound(run string, t Trial) bool {
	return id.RunID == run && id.TrialID == t.ID && id.Worker == t.Worker && id.CallerOrdinal == t.CallerOrdinal
}

// A name owns one lifetime and a session has one source in the plan. Pacing
// may reuse that lifetime across windows. Empty values are censored evidence.
type bindings map[string]string

func (b bindings) claim(key, owner string) {
	if key == "" || owner == "" {
		return
	}
	if old, ok := b[key]; ok && old != owner {
		b[key] = ""
	} else {
		b[key] = owner
	}
}

type inventory struct {
	receipts                       map[string][]Receipt
	invocations, workers, sessions bindings
}

func indexReceipts(in Input) inventory {
	i := inventory{map[string][]Receipt{}, bindings{}, bindings{}, bindings{}}
	trials := map[string]Trial{}
	for _, t := range in.Plan {
		trials[t.ID] = t
	}
	for _, r := range in.Receipts {
		id := r.Identity
		t := trials[id.TrialID]
		i.receipts[t.ID] = append(i.receipts[t.ID], r)
		if !id.bound(in.RunID, t) {
			continue
		}
		i.invocations.claim(id.Invocation, t.Worker)
		i.workers.claim(t.Worker, id.Invocation)
		i.sessions.claim(id.Session, t.Worker)
		if t.Phase == "move" && r.Move != nil {
			i.invocations.claim(r.Move.SuccessorInvocation, t.Successor)
			i.workers.claim(t.Successor, r.Move.SuccessorInvocation)
		}
	}
	return i
}

func (i inventory) row(run, sha string, t Trial) (Row, *callharness.MoveReport) {
	row := Row{Trial: t, Status: "missing"}
	batch := i.receipts[t.ID]
	if len(batch) == 0 {
		return row, nil
	}
	if len(batch) > 1 {
		row.Status = "duplicate receipt"
		if t.Phase == "move" {
			row.Move = &MoveRow{Excluded: row.Status}
			for _, r := range batch {
				if r.Identity.bound(run, t) {
					if m, _ := moveEvidence(t, r, false); m != nil && m.Failure != "" {
						row.Move.Failure = "bound failure in duplicate receipts"
					}
				}
			}
		}
		return row, nil
	}
	r := batch[0]
	id := r.Identity
	if !id.bound(run, t) {
		row.Status = "identity mismatch"
		return row, nil
	}
	row.Identity = &id
	if r.Status == "timeout" || r.Status == "failed" {
		row.Status = r.Status
	} else if r.Status != "observed" || id.Invocation == "" || id.Session == "" || id.Epoch == 0 || r.WorkerSHA256 != sha || r.MemoryMiB == nil || *r.MemoryMiB != t.MemoryMiB {
		row.Status = "invalid"
	} else if i.invocations[id.Invocation] != t.Worker || i.workers[t.Worker] != id.Invocation || i.sessions[id.Session] != t.Worker ||
		t.Phase == "move" && r.Move != nil && r.Move.SuccessorInvocation != "" && (i.invocations[r.Move.SuccessorInvocation] != t.Successor || i.workers[t.Successor] != r.Move.SuccessorInvocation) {
		row.Status = "conflicting lifetime or session"
	} else {
		switch t.Phase {
		case "cold":
			row.Status = coldStatus(r.Cold, id.Invocation)
			if r.Cold != nil {
				row.Media = r.Cold.Media
			}
		case "pacing":
			var ok bool
			row.Pacing, ok = judgePacing(r.Pacing, id, t.ScheduledStart)
			if ok {
				row.Status = "observed"
			} else {
				row.Status = "incomplete"
			}
		case "move":
			var report *callharness.MoveReport
			row.Move, report = moveEvidence(t, r, true)
			row.Status = "incomplete"
			if row.Move != nil && row.Move.Included {
				row.Status = "observed"
				if row.Move.Failure != "" {
					row.Status = "fail"
				}
				return row, report
			}
			return row, nil
		}
	}
	if t.Phase == "move" {
		row.Move, _ = moveEvidence(t, r, false)
		if row.Move != nil && row.Move.Included {
			row.Move.Included = false
			row.Move.Excluded = row.Status
		}
	}
	return row, nil
}

// Judge requires a complete plan. Missing, duplicate and censored attempts
// keep their original slots in the output.
func Judge(in Input) (Result, error) {
	if err := in.validatePlan(); err != nil {
		return Result{}, err
	}
	index := indexReceipts(in)
	out := Result{Version: 1, RunID: in.RunID}
	reports := map[string]callharness.MoveReport{}
	for _, t := range in.Plan {
		row, report := index.row(in.RunID, in.WorkerSHA256, t)
		if report != nil {
			reports[t.ID] = *report
		}
		out.Rows = append(out.Rows, row)
	}
	pacing := pacingSchedule(out.Rows)
	for _, size := range sizes {
		out.Cold = append(out.Cold, summarizeCold(out.Rows, size))
		var hosts, workers []Row
		for block := 1; block <= 3; block++ {
			host, worker := *pacing[Slot{"pacing", 0, block}], *pacing[Slot{"pacing", size, block}]
			score, eligible := comparePacing([]Row{host}, []Row{worker})
			out.Pacing = append(out.Pacing, Comparison{
				Block: block, MemoryMiB: size, HostTrial: host.ID, WorkerTrial: worker.ID,
				PacingScore: score,
			})
			if eligible {
				hosts, workers = append(hosts, host), append(workers, worker)
			}
		}
		summary := SizeComparison{MemoryMiB: size, PairedBlocks: len(hosts), PacingScore: PacingScore{Outcome: "inconclusive"}}
		if summary.PairedBlocks >= 2 {
			summary.PacingScore, _ = comparePacing(hosts, workers)
		}
		out.PacingBySize = append(out.PacingBySize, summary)
		moves, _ := summarizeMoves(out.Rows, reports, size)
		out.Moves = append(out.Moves, moves)
	}
	out.ColdOutcome = coldOutcome(out.Cold)
	all, included := summarizeMoves(out.Rows, reports, 0)
	out.Moves = append(out.Moves, all)
	out.FullCampaign.Outcome, out.FullCampaign.Causes = callharness.JudgeDistributedTrials(included)
	slices.Sort(out.FullCampaign.Causes)
	return out, nil
}
