package operatorrehearsal

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/relaishq/relais/internal/operatorevidence"
	"github.com/relaishq/relais/internal/operatorgates"
	"github.com/relaishq/relais/internal/operatorgates/clocks"
	"github.com/relaishq/relais/internal/relayloss"
	"github.com/relaishq/relais/pkg/operator"
)

var CoveredGates = []operator.Gate{operator.Rollout, operator.ControlRestart, operator.UpgradeRollback, operator.RelayDeploy}

type GateReport struct {
	Gate operator.Gate `json:"gate"`
	operatorgates.ProcedureResult
	ProcedureCompleted bool `json:"procedureCompleted"`
	CallerStopped      bool `json:"callerStopped"`
}
type CPUReport struct {
	PhaseCauseScope  string        `json:"phaseCauseScope,omitempty"`
	Layout           CPULayout     `json:"layout"`
	Topology         string        `json:"topology"`
	DriverAffinity   string        `json:"driverAffinity"`
	CallerAffinities []string      `json:"callerAffinities"`
	Calibration      Calibration   `json:"calibration"`
	Phases           []Calibration `json:"phases"`
}
type Report struct {
	ReleaseVersion  string                    `json:"releaseVersion,omitempty"`
	PartR           bool                      `json:"partR,omitempty"`
	RelayLoss       *relayloss.Report         `json:"relayLoss,omitempty"`
	ClockSelection  *ClockSelectionReport     `json:"clockSelection,omitempty"`
	TimingUndecided []TimingUndecided         `json:"timingUndecided"`
	Uncertainties   []operator.Uncertainty    `json:"uncertainties"`
	SchemaVersion   int                       `json:"schemaVersion"`
	Commit          string                    `json:"commit"`
	HeadCommit      string                    `json:"headCommit,omitempty"`
	Event           string                    `json:"event"`
	ScenarioSHA256  string                    `json:"scenarioSha256"`
	TemplateSHA256  string                    `json:"templateSha256"`
	BinarySHA256    string                    `json:"binarySha256"`
	CallerSHA256    string                    `json:"callerSha256"`
	JudgeSHA256     []string                  `json:"judgeSha256"`
	ReleaseCommits  []string                  `json:"releaseCommits"`
	ArchiveSHA256   []string                  `json:"archiveSha256"`
	Bounds          clocks.Bounds             `json:"bounds"`
	CPU             CPUReport                 `json:"cpu"`
	Gates           []GateReport              `json:"gates"`
	Pool            *operatorevidence.Summary `json:"pooledMedia"`
	ClockCoverage   *clocks.CoverageEvidence  `json:"clockCoverage,omitempty"`
	Clocks          []clocks.Evidence         `json:"clocks"`
	Errors          []string                  `json:"errors"`
	Latched         bool                      `json:"latched"`
	Cleanup         bool                      `json:"cleanup"`
	Verdict         operator.Verdict          `json:"verdict"`
	Failures        []string                  `json:"failures"`
	Exemptions      []string                  `json:"exemptions"`
	Limitations     []string                  `json:"limitations"`

	// CallerTiming and HeadCaller are diagnostics; Evaluate never reads them.
	CallerTiming []CallerTiming    `json:"callerTiming"`
	HeadCaller   *HeadCallerReport `json:"headCaller,omitempty"`
}

// Evaluate applies the free-rehearsal rule. The pinned media status remains
// strict; only the three fully reported timing metrics may remain undecided.
func (r *Report) Evaluate() {
	if r.PartR {
		r.evaluatePartR()
		return
	}
	r.Failures = append([]string{}, r.Errors...)
	r.Exemptions = []string{}
	r.TimingUndecided = []TimingUndecided{}
	if r.Pool != nil {
		for _, row := range r.Pool.UndecidedMetrics {
			if !operatorevidence.TimingMetric(row.Metric) {
				continue
			}
			gate := operator.Gate("unavailable")
			if row.Phase >= 0 && row.Phase < len(CoveredGates) {
				gate = CoveredGates[row.Phase]
			}
			r.TimingUndecided = append(r.TimingUndecided, TimingUndecided{Gate: gate, UndecidedMetric: row})
		}
	}
	fail := func(s string) { r.Failures = append(r.Failures, s) }
	if !fullDigest.MatchString(r.ScenarioSHA256) {
		fail("invalid-scenario-identity")
	}
	if len(r.Uncertainties) > 0 {
		fail("command-result-unknown")
	}
	if r.Latched {
		fail("session-latched")
	}
	if !r.Cleanup {
		fail("cleanup-unconfirmed")
	}
	if !r.CPU.Calibration.Passed {
		fail("calibration-failed")
	}
	if len(r.Gates) != len(CoveredGates) {
		fail("gate-count-differs")
	}
	for i, g := range r.Gates {
		if i >= len(CoveredGates) || g.Gate != CoveredGates[i] {
			fail("gate-order-differs")
		}
		if !g.ProcedureCompleted || g.Process.CompletedSteps <= 0 {
			fail(string(g.Gate) + ":procedure-incomplete")
		}
		if !g.CallerStopped {
			fail(string(g.Gate) + ":caller-stop-unconfirmed")
		}
		if g.Media == nil || (g.Media.Status != operator.Passed && g.Media.Status != operator.Inconclusive) || g.Media.FailedMetrics != 0 || g.Media.DecryptionFailures != 0 || g.Media.ICERestarts != 0 {
			fail(string(g.Gate) + ":media-missing-or-failed")
		}
		if g.Reason != "" || g.Category != "" {
			fail(string(g.Gate) + ":procedure-error")
		}
		timingOnly := g.Status == operator.Inconclusive && g.ProcedureCompleted && g.Gate != operator.RelayDeploy && g.Media != nil && g.Media.Status == operator.Inconclusive
		exempt := g.Gate == operator.RelayDeploy && g.Status == operator.Inconclusive && g.Reason == "" && g.Category == "" && g.Process.CompletedSteps > 0 && g.Process.Restarts == 1 && g.Process.DuplicatePackets != nil && *g.Process.DuplicatePackets == 0 && g.Process.RelayEpochDelta != nil && *g.Process.RelayEpochDelta > 0 && g.Process.RoutesRestored != nil && *g.Process.RoutesRestored > 0 && g.Process.RelayLocalTiming == "inconclusive" && g.Process.RelayConnectionInvariants == "inconclusive" && g.Media != nil && g.Media.Status != operator.Failure
		if exempt {
			r.Exemptions = append(r.Exemptions, "relayLocalTiming", "relayConnectionInvariants")
		} else if g.Status != operator.Passed && !timingOnly {
			fail(string(g.Gate) + ":not-passed")
		}
	}
	if !rehearsalMedia(r.Pool) {
		fail("pooled-media-not-passed")
	}
	if r.RelayLoss == nil || !r.RelayLoss.Passed() {
		fail("relay-host-loss-not-passed")
	}
	r.Verdict = operator.Passed
	if len(r.Failures) > 0 {
		r.Verdict = operator.Failure
	}
}

// PublicCode returns s when it is a known public label, else "unclassified".
func PublicCode(s string) string {
	if s == "" {
		return "unclassified"
	}
	return publicCode(s)
}

// Reports are typed projections: no raw mailbox, script, environment, product
// response or error string is serializable here. Restrict all remaining labels.
func publicCode(s string) string {
	if relayLossCause(s) {
		return s
	}
	if calibrationCause(s) || publicPreconditionCategory(s) {
		return s
	}
	if step, ok := strings.CutPrefix(s, "container-step-failed:"); ok {
		for _, slot := range operator.HostSlots(true) {
			switch step {
			case "setup-" + slot, "boot-" + slot, "template-chrony-" + slot, "clock-resync-" + slot, "verify-" + slot:
				return s
			}
		}
	}
	switch s {
	case registryRateLimited, "template-chrony-missing", "container-unready:store-ready", "container-unready:store-cluster", "container-unready:time-ready", "container-unready:systemd":
		return s
	case "diagnostics-save-failed", "clock-binding-failed", "clock-history-incomplete", "clock-binding-missing", "clock-select-ceiling":
		return s
	case "clock-lease-missing", "clock-lease-expired", "clock-lease-bound", "clock-config-differ":
		return s
	case "compatibility-refused", "invalid-gate", "invalid-process-endpoints", "invalid-process-measurement", "invalid-process-scope", "invalid-receipt-count", "invalid-release-pins", "known-call-loss", "known-relay-failure", "missing-clock-assumptions", "missing-completion-proof", "missing-drain-evidence", "missing-drain-receipt", "missing-fault-proof", "missing-independent-admission-inventory", "missing-live-call", "missing-live-inventory", "missing-live-workers", "missing-move-evidence", "missing-move-receipt", "missing-original-call", "missing-readiness-evidence", "missing-relay-continuity", "missing-relay-evidence", "missing-synchronous-primary", "missing-takeover-receipt", "missing-target-inventory", "missing-trial-call", "missing-trial-identity", "missing-trial-inventory", "relay-continuity-failed", "relay-self-fence", "restore-failed", "restore-unconfirmed", "restore-unsettled", "unknown-drain", "unsupported-capability", "unsupported-relay-criterion":
		return s
	case "media-evidence-save-failed", "release-stage-copy-failed", "release-stage-failed", "negative-control-setup-failed", "negative-control-refusal-failed", "negative-control-restore-failed", "negative-control-command-unconfirmed", "negative-control-verification-failed", "media-judge-failed", "source-not-clean", "tested-commit-differs", "linux-affinity-unavailable", "rehearsal-needs-four-allowed-cpus", "judge-compiler-version", "release-digest-differs", "release-manifest-differs", "local-file-unavailable", "read-rate-limited", "read-failed", "release-missing", "release-draft", "release-prerelease", "planned-digest-mismatch", "archive-digest-mismatch", "manifest-policy-drift", "reply-invalid", "asset-missing", "asset-size", "asset-digest-mismatch", "release-changed", "architecture-invalid", "architecture-mismatch", "archive-invalid", "asset-ambiguous", "asset-incomplete", "checksums-invalid", "manifest-identity", "manifest-invalid", "manifest-missing", "pagination-invalid", "planned-digest-invalid", "reply-mismatch", "version-invalid", "version-order", "version-same", "version-unstable", "version-unsupported", "upgrade-refused", "rollback-refused", "", "release-read-failed", "release-profile-differs", "setup-failed", "boot-failed", "negative-controls-failed", "calibration-failed", "calibration-cleanup-failed", "sequence-failed", "cleanup-failed", "caller-stop-unconfirmed", "interrupted", "command-result-unknown", "gate-deadline", "precondition-failed", "precondition-unhealthy", "caller-not-near", "prior-gate-stopped", "not-implemented":
		return s
	case "caller-route-invalid", "caller-not-ready", "caller-deadline", "caller-stopped", "missing-raw-caller", "final-caller-sessions", "caller-affinity-unavailable", "caller-affinity-differs", "proved-not-started", "unknown":
		return s
	}
	return "unclassified"
}
func (r Report) Write(w io.Writer) error {
	if !fullDigest.MatchString(r.ScenarioSHA256) {
		return errors.New("invalid-scenario-identity")
	}
	return r.write(w)
}
func (r Report) write(w io.Writer) error {
	r.sanitize()
	if r.PartR {
		r.ReleaseVersion = ReleaseRVersion
	} else {
		r.ReleaseVersion = ""
	}
	switch r.Event {
	case "pull_request", "push", "schedule", "workflow_dispatch", "local":
	default:
		r.Event = "unavailable"
	}
	r.Evaluate()
	r.Limitations = []string{"local TLS proxy and time reference; shared runner clock", "linux_amd64 only", "store failover and load admission not covered", "one execution; three fixed complete executions are required for initial calibration", "CPU affinity does not prove physical-core or VM scheduling isolation", "on a shared runner, pinned media timing is judged strictly only in the paid run"}
	if r.PartR {
		r.Limitations = []string{"container rehearsal; shared runner clock and local TLS proxy", "linux_amd64 only", "one execution; three complete executions on one commit are required", "no deployed network or paid run evidence"}
	}
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(r)
}
func (r Report) Save(name string) error {
	var data bytes.Buffer
	if err := r.Write(&data); err != nil {
		return err
	}
	return os.WriteFile(name, data.Bytes(), 0600)
}

// SaveReleaseReadFailure saves the only report without a scenario identity.
// The release read runs before the scenario exists, so this report carries
// only release-read-failed and the public refusal code, and always fails.
func SaveReleaseReadFailure(name, code string) error {
	r := Report{SchemaVersion: 1, Errors: []string{"release-read-failed", PublicCode(code)}, Gates: []GateReport{}}
	var data bytes.Buffer
	if err := r.write(&data); err != nil {
		return err
	}
	return os.WriteFile(name, data.Bytes(), 0600)
}
