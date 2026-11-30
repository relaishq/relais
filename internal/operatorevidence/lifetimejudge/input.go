// Package lifetimejudge replays evidence from the lifetime-limited worker experiment.
package lifetimejudge

import (
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/operatorgates/observe"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/relaishq/relais/pkg/operator"
)

// Version 1 fixes the populations before receipts arrive. Block numbers start
// at one. Memory zero denotes the ordinary host in a pacing comparison.
type Input struct {
	Version      int       `json:"version"`
	RunID        string    `json:"runId"`
	WorkerSHA256 string    `json:"workerSha256"`
	Plan         []Trial   `json:"plan"`
	Receipts     []Receipt `json:"receipts"`
}

type Slot struct {
	Phase     string `json:"phase"`
	MemoryMiB int    `json:"memoryMiB"`
	Block     int    `json:"block"`
}

type Trial struct {
	Slot
	ID             string         `json:"id"`
	Worker         string         `json:"worker"`
	CallerOrdinal  int            `json:"callerOrdinal"`
	Successor      string         `json:"successor,omitempty"`
	ScheduledStart *time.Time     `json:"scheduledStart,omitempty"` // this pacing window's start on the run timeline
	Position       *int           `json:"position,omitempty"`       // one-based position within its pacing block
	Duration       *time.Duration `json:"durationNs,omitempty"`     // pacing window length
}

// Invocation, session and epoch can be absent on a timeout before admission.
// Successful receipts carry the actual values, including the observed owner.
type Identity struct {
	RunID         string `json:"runId"`
	TrialID       string `json:"trialId"`
	Worker        string `json:"worker"`
	CallerOrdinal int    `json:"callerOrdinal"`
	Invocation    string `json:"invocation,omitempty"`
	Session       string `json:"session,omitempty"`
	Epoch         uint64 `json:"epoch,omitempty"`
}

type Receipt struct {
	Identity     Identity `json:"identity"`
	Status       string   `json:"status"` // observed, timeout, failed
	MemoryMiB    *int     `json:"memoryMiB,omitempty"`
	WorkerSHA256 string   `json:"workerSha256,omitempty"`
	Cold         *Cold    `json:"cold,omitempty"`
	Pacing       *Pacing  `json:"pacing,omitempty"`
	Move         *Move    `json:"move,omitempty"`
}

type Cold struct {
	// Classification comes from initialization evidence for this invocation.
	Class             string     `json:"class"` // cold, warm or unknown
	InitInvocation    string     `json:"initInvocation,omitempty"`
	InvocationOrdinal int        `json:"invocationOrdinal,omitempty"`
	FreshProcess      bool       `json:"freshProcess,omitempty"`
	Media             *ColdMedia `json:"media,omitempty"`
}

type Move struct {
	// The caller's armed identity, control receipt and mapped measurement.
	Report              callharness.MoveReport `json:"report"`
	Clock               *Clock                 `json:"clock,omitempty"`
	SuccessorInvocation string                 `json:"successorInvocation"`
	OwnerAfter          string                 `json:"ownerAfter"`
	EpochAfter          uint64                 `json:"epochAfter"`
	Moves               *int                   `json:"moves"` // deltas across this operation
	Takeovers           *int                   `json:"takeovers"`
	SourceCallsAfter    *int                   `json:"sourceCallsAfter"`
	// Read by the source after receiving the bound completion receipt.
	Remaining *time.Duration `json:"remainingNs"`
}

type Clock struct {
	ControlOffset *callharness.OffsetInterval `json:"controlOffset"`
	DriftPPM      *float64                    `json:"driftPpm"`
	Probes        []callharness.ClockProbe    `json:"probes"`
}

var sizes = [...]int{1024, 2048}

func slots() []Slot {
	var all []Slot
	for _, size := range sizes {
		for i := 1; i <= 20; i++ {
			all = append(all, Slot{"cold", size, i})
		}
		for i := 1; i <= 10; i++ {
			all = append(all, Slot{"move", size, i})
		}
	}
	return append(all, pacingSlots()...)
}

// The middle block reverses the platform order. This fixes the position of
// each version 1 slot even when its optional position field is absent.
func pacingSlots() []Slot {
	var ordered []Slot
	for block := 1; block <= 3; block++ {
		order := []int{0, sizes[0], sizes[1]}
		if block == 2 {
			slices.Reverse(order)
		}
		for _, size := range order {
			ordered = append(ordered, Slot{"pacing", size, block})
		}
	}
	return ordered
}

func DecodeInput(raw []byte) (Input, error) {
	var in Input
	contract := observe.Contract{
		"version", "runId", "workerSha256", "plan", "plan[].callerOrdinal", "plan[].memoryMiB",
		"receipts", "receipts[].identity.callerOrdinal",
		"receipts[].~move.~clock.~controlOffset.lower_ns", "receipts[].~move.~clock.~controlOffset.upper_ns",
		"receipts[].~move.report.~distributed.gaps[].event_gap.lower_ns", "receipts[].~move.report.~distributed.gaps[].event_gap.upper_ns",
	}
	err := observe.DecodeClosedLimit(raw, &in, contract, operator.MaxBlobBytes)
	return in, err
}

func (in Input) validatePlan() error {
	hash, err := hex.DecodeString(in.WorkerSHA256)
	if in.Version != 1 || in.RunID == "" || err != nil || len(hash) != 32 || strings.ToLower(in.WorkerSHA256) != in.WorkerSHA256 {
		return errors.New("invalid lifetime-limited worker evidence header")
	}
	expected := map[Slot]bool{}
	for _, s := range slots() {
		expected[s] = true
	}
	phases := map[string]string{}
	// A move uses two distinct lifetimes. Neither name can recur in another
	// trial. Repeated pacing windows may intentionally use the same worker.
	names := map[string]Slot{}
	for _, t := range in.Plan {
		if !expected[t.Slot] || phases[t.ID] != "" || t.ID == "" || t.Worker == "" || t.CallerOrdinal < 0 {
			return fmt.Errorf("invalid or repeated trial %q", t.ID)
		}
		if prev, ok := names[t.Worker]; ok && (prev.Phase != "pacing" || t.Phase != "pacing" || prev.MemoryMiB != t.MemoryMiB) {
			return fmt.Errorf("reused worker in %q", t.ID)
		}
		names[t.Worker] = t.Slot
		if t.Phase == "move" {
			if _, used := names[t.Successor]; t.Successor == "" || used {
				return fmt.Errorf("invalid successor in %q", t.ID)
			}
			names[t.Successor] = t.Slot
		} else if t.Successor != "" {
			return fmt.Errorf("unexpected successor in %q", t.ID)
		}
		delete(expected, t.Slot)
		phases[t.ID] = t.Phase
	}
	if len(expected) != 0 {
		return errors.New("incomplete expected trial population")
	}
	for _, r := range in.Receipts {
		phase := phases[r.Identity.TrialID]
		if phase == "" {
			return fmt.Errorf("unplanned receipt for %q", r.Identity.TrialID)
		}
		if r.Cold != nil && phase != "cold" || r.Pacing != nil && phase != "pacing" || r.Move != nil && phase != "move" {
			return fmt.Errorf("wrong evidence phase for %q", r.Identity.TrialID)
		}
	}
	return nil
}
