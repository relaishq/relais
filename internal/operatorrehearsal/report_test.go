package operatorrehearsal

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/operatorevidence"
	"github.com/relaishq/relais/internal/operatorgates"
	"github.com/relaishq/relais/internal/operatorgates/clocks"
	"github.com/relaishq/relais/internal/relayloss"
	"github.com/relaishq/relais/pkg/operator"
)

func passingReport() Report {
	r := Report{ScenarioSHA256: strings.Repeat("a", 64), Cleanup: true, CPU: CPUReport{Calibration: Calibration{Passed: true}}, Pool: &operatorevidence.Summary{CompleteMedia: true, Status: operator.Passed, QualifiedMoves: 20, QualifiedTakeovers: 16, ExpectedCalls: 4, CompletedCalls: 4, RelayCalls: 1, MetricCount: 1, EventCount: 36, IncludedPhases: 4}}
	r.RelayLoss = &relayloss.Report{Completed: true}
	for i := range relayloss.CallCount {
		r.RelayLoss.Calls = append(r.RelayLoss.Calls, relayloss.Call{Number: i + 1, Gap: time.Second, Recovered: true})
	}
	for _, g := range CoveredGates {
		r.Gates = append(r.Gates, GateReport{Gate: g, ProcedureCompleted: true, ProcedureResult: operatorgates.ProcedureResult{Status: operator.Passed, Process: operatorgates.ProcessEvidence{CompletedSteps: 1}, Media: &operatorgates.MediaSummary{Status: operator.Passed}}, CallerStopped: true})
	}
	for i, g := range CoveredGates {
		target := operatorgates.TrialTargets(g)
		n := target.Moves + target.Takeovers
		r.Pool.PhaseDiagnostics = append(r.Pool.PhaseDiagnostics, operatorevidence.PhaseDiagnostic{Phase: i, Gate: string(g), EventCount: n, Included: true})
	}
	zero, one := uint64(0), uint64(1)
	r.Gates[3].Status = operator.Inconclusive
	r.Gates[3].Process = operatorgates.ProcessEvidence{CompletedSteps: 5, Restarts: 1, DuplicatePackets: &zero, RelayEpochDelta: &one, RoutesRestored: &one, RelayLocalTiming: "inconclusive", RelayConnectionInvariants: "inconclusive"}
	return r
}

func TestRecordedClockLeasePreservesReportsAndJudgeInput(t *testing.T) {
	strip := func(raw []byte) []byte {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		var visit func(any)
		visit = func(v any) {
			switch v := v.(type) {
			case map[string]any:
				delete(v, "lease")
				delete(v, "recordedLease")
				delete(v, "maxErrorDecimal")
				for _, child := range v {
					visit(child)
				}
			case []any:
				for _, child := range v {
					visit(child)
				}
			}
		}
		visit(value)
		out, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for i, available := range []bool{false, true} {
		r := passingReport()
		r.Clocks = []clocks.Evidence{{Version: 2, Clocks: map[string]clocks.Sample{"relay": {ErrorBoundNS: 1, RateErrorPPM: 0.1, MeasuredUnixNS: "1792886400000000000", TrackingLog: &clocks.TrackingLog{ReadComplete: true, Rows: []clocks.TrackingRow{{UnixSeconds: 1792886400, MaxErrorSeconds: 1e-6, LeapStatus: "N"}, {UnixSeconds: 1792886401, MaxErrorSeconds: 1e-6, LeapStatus: "N"}}}}}}}
		var before, after bytes.Buffer
		if err := r.Write(&before); err != nil {
			t.Fatal(err)
		}
		pool := operatorevidence.Pool{ClockCoverage: &clocks.CoverageEvidence{Bounds: clocks.FixedCoverageBounds()}}
		for _, e := range r.Clocks {
			pool.ClockCoverage.Attempts = append(pool.ClockCoverage.Attempts, clocks.NewCoverageAttempt(e))
		}
		judgeBefore, err := operatorevidence.MarshalJudgeInput(pool)
		if err != nil {
			t.Fatal(err)
		}
		for j := range r.Clocks {
			for slot, s := range r.Clocks[j].Clocks {
				s.Lease = &clocks.LeaseObservation{Reason: "unavailable"}
				if available {
					s.Lease = &clocks.LeaseObservation{Available: true, ErrorBoundNS: 1000, MeasuredUnixNS: "1792886400000000000", ReferenceUnixNS: "1792886400000000000", PollSeconds: "1", ResidualPPM: "-0.1", SkewPPM: "0.2", DispersionStartSeconds: "0.000001000", DispersionEndSeconds: "0.000001001", IntervalNS: 1000000000, HostElapsedNS: 1000000000}
					for k := range s.TrackingLog.Rows {
						s.TrackingLog.Rows[k].MaxErrorDecimal = "1.000e-06"
					}
				}
				r.Clocks[j].Clocks[slot] = s
			}
		}
		if err := r.Write(&after); err != nil {
			t.Fatal(err)
		}
		if available {
			var retained Report
			if err := json.Unmarshal(after.Bytes(), &retained); err != nil {
				t.Fatal(err)
			}
			s := retained.Clocks[0].Clocks["relay"]
			if s.Lease == nil || !s.Lease.Available || s.RecordedLease == nil || s.TrackingLog.Rows[0].MaxErrorDecimal != "1.000e-06" {
				t.Fatal("available lease/precision fixture was not retained")
			}
		}
		if !bytes.Equal(strip(before.Bytes()), strip(after.Bytes())) {
			t.Fatalf("recorded lease changed report %d", i)
		}
		pool.ClockCoverage.Attempts = nil
		for _, e := range r.Clocks {
			pool.ClockCoverage.Attempts = append(pool.ClockCoverage.Attempts, clocks.NewCoverageAttempt(e))
		}
		judgeAfter, err := operatorevidence.MarshalJudgeInput(pool)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(judgeBefore, judgeAfter) {
			t.Fatalf("recorded lease changed judge input %d", i)
		}
	}
}
func TestRehearsalPassRule(t *testing.T) {
	r := passingReport()
	r.Evaluate()
	if r.Verdict != operator.Passed || len(r.Exemptions) != 2 {
		t.Fatal(r)
	}
	for name, mutate := range map[string]func(*Report){
		"relay loss missing":     func(r *Report) { r.RelayLoss = nil },
		"relay loss slow":        func(r *Report) { r.RelayLoss.Calls[7].Gap = 5*time.Second + 1 },
		"relay loss incomplete":  func(r *Report) { r.RelayLoss.Completed = false },
		"relay loss unknown":     func(r *Report) { r.RelayLoss.Calls[7].Recovered = false },
		"unknown":                func(r *Report) { r.Latched = true },
		"precondition":           func(r *Report) { r.Gates[0].Reason = "precondition-failed" },
		"known failure":          func(r *Report) { r.Gates[0].Status = operator.Failure },
		"missing gate":           func(r *Report) { r.Gates = r.Gates[:3] },
		"duplicate gate":         func(r *Report) { r.Gates[2].Gate = operator.Rollout },
		"wrong order":            func(r *Report) { r.Gates[0], r.Gates[1] = r.Gates[1], r.Gates[0] },
		"driver":                 func(r *Report) { r.Errors = []string{"sequence-failed"} },
		"gate media failure":     func(r *Report) { r.Gates[0].Media.Status = operator.Failure },
		"stop":                   func(r *Report) { r.Gates[1].CallerStopped = false },
		"cleanup":                func(r *Report) { r.Cleanup = false },
		"calibration":            func(r *Report) { r.CPU.Calibration.Passed = false },
		"pool missing":           func(r *Report) { r.Pool = nil },
		"pool unknown":           func(r *Report) { r.Pool.Status = operator.Inconclusive },
		"phase dropped":          func(r *Report) { r.Pool.DroppedPhases = 1 },
		"relay call missing":     func(r *Report) { r.Pool.RelayCalls = 0 },
		"relay counted twice":    func(r *Report) { r.Pool.RelayCalls = 2 },
		"phase count":            func(r *Report) { r.Pool.IncludedPhases = 3 },
		"missing trial phase":    func(r *Report) { r.Pool.PhaseDiagnostics[2].EventCount = 0 },
		"duplicates":             func(r *Report) { r.Pool.DuplicatePackets = 1 },
		"decryption":             func(r *Report) { r.Pool.DecryptionFailures = 1 },
		"relay unknown":          func(r *Report) { r.Gates[3].Reason = "command-result-unknown" },
		"relay duplicate absent": func(r *Report) { r.Gates[3].Process.DuplicatePackets = nil },
		"relay media missing":    func(r *Report) { r.Gates[3].Media = nil },
		"relay extra unknown":    func(r *Report) { r.Gates[3].Category = "precondition-failed" },
		"relay missing evidence": func(r *Report) { r.Gates[3].Process.RoutesRestored = nil },
	} {
		t.Run(name, func(t *testing.T) {
			r := passingReport()
			mutate(&r)
			r.Evaluate()
			if r.Verdict != operator.Failure || len(r.Failures) == 0 {
				t.Fatal("unsafe rehearsal pass", r)
			}
		})
	}
}
func TestReportDropsFreeText(t *testing.T) {
	r := passingReport()
	secret := "BEARER-private-value"
	r.RelayLoss.FailedPhase = secret
	r.Errors = []string{"error " + secret}
	r.Gates[0].Reason = secret
	r.Gates[1].Category = secret
	r.Commit = secret
	r.HeadCommit = secret
	r.Event = secret
	var b bytes.Buffer
	if e := r.Write(&b); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(b.String(), secret) {
		t.Fatal("free text reached public report")
	}
	var parsed Report
	if e := json.Unmarshal(b.Bytes(), &parsed); e != nil {
		t.Fatal(e)
	}
	if parsed.Verdict != operator.Failure || parsed.Gates[0].Reason != "unclassified" {
		t.Fatal(parsed)
	}
}

func TestReportPreservesRestoreFailedReason(t *testing.T) {
	r := passingReport()
	r.Gates[0].Status = operator.Inconclusive
	r.Gates[0].Reason = "restore-failed"
	var out bytes.Buffer
	if err := r.Write(&out); err != nil {
		t.Fatal(err)
	}
	var saved Report
	if err := json.Unmarshal(out.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Gates[0].Reason != "restore-failed" {
		t.Fatal("restoration reason lost during sanitization", saved.Gates[0].Reason)
	}
}

func TestBootReportsOnlyKnownReadinessCauses(t *testing.T) {
	for _, cause := range []string{"template-chrony-missing", "container-unready:store-ready", "container-step-failed:template-chrony-w1", "container-step-failed:clock-resync-shared", "container-step-failed:verify-relay-two"} {
		if PublicCode(cause) != cause {
			t.Errorf("lost boot cause %q", cause)
		}
		if PublicCode(cause+":private-detail") != "unclassified" {
			t.Errorf("free-form boot detail escaped for %q", cause)
		}
	}
}

func TestReportPreservesPreconditionCategories(t *testing.T) {
	for _, category := range []string{"inventory", "relay-manifest-identity", "w1-not-running", "ssl-cert-verification-error", "store-incomplete", "observation", "compatibility-refused", "precondition-failed:inventory", "precondition-failed:status", "precondition-failed:live-calls", "precondition-failed:w2-local-inventory"} {
		r := passingReport()
		r.Gates[0].Reason, r.Gates[0].Category = "precondition-failed", category
		var out bytes.Buffer
		if err := r.Write(&out); err != nil {
			t.Fatal(err)
		}
		var saved Report
		if err := json.Unmarshal(out.Bytes(), &saved); err != nil || saved.Gates[0].Category != category {
			t.Fatalf("precondition category lost: want %q got %q: %v", category, saved.Gates[0].Category, err)
		}
	}
	for _, category := range []string{"precondition-failed:customer-production-db", "inventory:secret-value", "w1-private-account", "CustomSecretError"} {
		if publicCode(category) != "unclassified" {
			t.Fatal("free-form precondition code escaped", category)
		}
	}
}

func TestReportPreservesSafeUnknownContext(t *testing.T) {
	r := passingReport()
	r.Uncertainties = []operator.Uncertainty{{Kind: "mailbox.read", RequestID: "7", Target: "caller", CallerID: "1", Action: "caller-probes", DeadlineUnixMS: "1800000000000", RemainingMS: 0, Rule: "timeout"}}
	var out bytes.Buffer
	if err := r.Write(&out); err != nil {
		t.Fatal(err)
	}
	var saved Report
	if err := json.Unmarshal(out.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Uncertainties) != 1 || !reflect.DeepEqual(saved.Uncertainties[0], r.Uncertainties[0]) {
		t.Fatal("unknown context lost from report", out.String())
	}
	secret := "BEARER-private-value"
	r.Uncertainties = []operator.Uncertainty{{Kind: secret, RequestID: secret, Target: secret, CallerID: secret, Action: secret, DeadlineUnixMS: secret, Rule: secret}}
	out.Reset()
	if err := r.Write(&out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), secret) {
		t.Fatal("unknown diagnostics disclosed free text")
	}
}

func TestReportSanitizesEveryTextSurface(t *testing.T) {
	r := passingReport()
	secret := "private-secret"
	r.TemplateSHA256 = secret
	r.BinarySHA256 = secret
	r.CallerSHA256 = secret
	r.JudgeSHA256 = []string{secret}
	r.ReleaseCommits = []string{secret}
	r.ArchiveSHA256 = []string{secret}
	r.CPU.Topology = "# private-secret\n0,0,0,Y\nprivate-secret"
	r.CPU.DriverAffinity = secret
	r.CPU.CallerAffinities = []string{secret}
	r.CPU.Calibration.Causes = []string{secret}
	r.Gates[0].Status = operator.Verdict(secret)
	r.Gates[1].Gate = operator.Gate(secret)
	r.Gates[2].Process.RelayWindows = secret
	r.Gates[3].Media.Status = operator.Verdict(secret)
	r.Pool.PhaseDiagnostics = []operatorevidence.PhaseDiagnostic{{Cause: secret}}
	var out bytes.Buffer
	if e := r.Write(&out); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(out.String(), secret) {
		t.Fatal(out.String())
	}
}

// An expired gate wait reaches the public report with its fixed codes; any
// free text in it is replaced.
func TestReportPublishesExpiredWaitCodesOnly(t *testing.T) {
	r := passingReport()
	secret := "private-secret 192.0.2.7"
	r.Gates[1].Process.ExpiredWait = &operatorgates.WaitDiagnostic{Purpose: "control-reconstructed", WaitedMS: 1702000, Polls: 3404, Last: []string{"control-not-ready", "calls-none", "w1-live", secret}}
	r.Gates[2].Process.ExpiredWait = &operatorgates.WaitDiagnostic{Purpose: secret, Last: []string{}}
	var out bytes.Buffer
	if e := r.Write(&out); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(out.String(), "private-secret") || strings.Contains(out.String(), "192.0.2.7") {
		t.Fatal("MUTATION: expired-wait-report-free-text", out.String())
	}
	var saved Report
	if err := json.Unmarshal(out.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	got, other := saved.Gates[1].Process.ExpiredWait, saved.Gates[2].Process.ExpiredWait
	want := operatorgates.WaitDiagnostic{Purpose: "control-reconstructed", WaitedMS: 1702000, Polls: 3404, Last: []string{"control-not-ready", "calls-none", "w1-live", "unavailable"}}
	if got == nil || !reflect.DeepEqual(*got, want) || other == nil || other.Purpose != "unavailable" {
		t.Fatalf("MUTATION: expired-wait-report-free-text got %+v and %+v", got, other)
	}
}

func TestRehearsalRejectsInconclusive(t *testing.T) {
	for _, target := range []string{"gate", "pool"} {
		r := passingReport()
		if target == "gate" {
			r.Gates[0].Status = operator.Inconclusive
		} else {
			r.Pool.Status = operator.Inconclusive
		}
		r.Evaluate()
		if r.Verdict != operator.Failure {
			t.Fatal("MUTATION: rehearsal-pass-accepts-inconclusive", target, r)
		}
	}
}

func TestRehearsalExemptionOnlyRelay(t *testing.T) {
	r := passingReport()
	// A non-relay gate cannot borrow the relay's two criterion exemptions even
	// when it supplies every other field of a completed relay procedure.
	r.Gates[0].Status = operator.Inconclusive
	r.Gates[0].Process = r.Gates[3].Process
	r.Evaluate()
	if r.Verdict != operator.Failure || len(r.Exemptions) != 2 {
		t.Fatal("MUTATION: rehearsal-exemption-widened", r)
	}
}

func TestReportRefusesMissingScenarioIdentity(t *testing.T) {
	for _, identity := range []string{"", "not-a-digest"} {
		r := passingReport()
		r.ScenarioSHA256 = identity
		r.Evaluate()
		if r.Verdict != operator.Failure {
			t.Fatal("MUTATION: scenario-report-identity", r)
		}
		var out bytes.Buffer
		if err := r.Write(&out); err == nil || out.Len() != 0 {
			t.Fatal("MUTATION: scenario-report-identity", err)
		}
		name := filepath.Join(t.TempDir(), "report.json")
		if err := r.Save(name); err == nil {
			t.Fatal("invalid identity report was saved")
		}
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatal("identity refusal left a report artifact", err)
		}
	}
}

func TestReportRecordsTrackingWithoutChangingVerdict(t *testing.T) {
	r := passingReport()
	r.Evaluate()
	before, _ := json.Marshal(r.Verdict)
	r.Clocks = []clocks.Evidence{{Version: clocks.EvidenceVersion, Clocks: map[string]clocks.Sample{"relay": {TrackingLog: &clocks.TrackingLog{
		Cursor: json.RawMessage(`{"position":1,"anchor":"abc","private-label":true}`),
		Rows:   []clocks.TrackingRow{{Reference: "private-label", LeapStatus: "+", MaxErrorSeconds: 0.000009}},
		Breaks: []clocks.TrackingBreak{{Kind: "leap-status", UnixSeconds: 2}},
	}}}}}
	r.Evaluate()
	after, _ := json.Marshal(r.Verdict)
	var out bytes.Buffer
	if err := r.Write(&out); err != nil {
		t.Fatal(err)
	}
	var saved Report
	if err := json.Unmarshal(out.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	log := saved.Clocks[0].Clocks["relay"].TrackingLog
	if !bytes.Equal(before, after) || log == nil || len(log.Rows) != 1 || len(log.Breaks) != 1 || strings.Contains(out.String(), "private-label") {
		t.Fatal("tracking changed policy or was lost", out.String())
	}
}
