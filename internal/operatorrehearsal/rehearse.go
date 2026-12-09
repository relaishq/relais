package operatorrehearsal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/operatorcaller"
	"github.com/relaishq/relais/internal/operatorevidence"
	"github.com/relaishq/relais/internal/operatorgates"
	"github.com/relaishq/relais/internal/operatorgates/artifacts"
	"github.com/relaishq/relais/internal/operatorgates/clocks"
	"github.com/relaishq/relais/internal/operatorgates/inventory"
	"github.com/relaishq/relais/pkg/operator"
)

type RehearseConfig struct {
	TraceWorkers, InjectEcho                                                           bool
	PartR                                                                              bool
	Checkout, Assets, Output, GoExecutable, RedisExecutable, Commit, HeadCommit, Event string
}

type rehearsal struct {
	relayJudge              operatorevidence.RelayLossJudge
	boundInit               operator.Init
	clockCoverageFalsified  bool
	c                       RehearseConfig
	report                  *Report
	topology                *Topology
	deployment              *Deployment
	runner                  Runner
	diagnostics             io.Writer
	clock                   operatorgates.Clock
	session                 *operatorgates.Session
	peer                    *LocalPeer
	pins                    []inventory.Pin
	process                 *operatorgates.ProcessConfig
	runtime                 *operatorgates.ProcessRuntime
	judge                   *recordingJudge
	box                     *operatorcaller.Mailbox
	store                   *operatorcaller.Directory
	load, bridge, work, run string
	callerBind              string
	active                  *operatorcaller.Broker
	launcher                *operatorcaller.FixedLauncher
	units                   []operatorcaller.Identity
}
type recordingJudge struct {
	requests    uint64
	note        func(operator.Uncertainty)
	pinned      operatorevidence.PinnedJudge
	last        *operatorevidence.Summary
	cpu         []Calibration
	timing      []CallerTiming
	retain      func(operatorevidence.Pool) error
	diagnostics io.Writer
}

func (j *recordingJudge) Judge(ctx context.Context, p operatorevidence.Pool) (operatorevidence.Summary, error) {
	j.requests++
	if j.retain != nil {
		if err := j.retain(p); err != nil {
			return operatorevidence.Summary{}, errors.New("media-evidence-save-failed")
		}
	}
	j.timing = callerTiming(p)
	s, e := j.pinned.Judge(ctx, p)
	if e != nil && j.note != nil {
		end, _ := ctx.Deadline()
		u := operator.Uncertainty{Kind: "judge", RequestID: strconv.FormatUint(j.requests, 10), Target: "judge", Action: "judge", Rule: "judge-unavailable"}
		if errors.Is(e, context.DeadlineExceeded) {
			u.Rule = "timeout"
		} else if errors.Is(e, context.Canceled) {
			u.Rule = "cancelled"
		}
		if !end.IsZero() {
			u.DeadlineUnixMS = strconv.FormatInt(end.UnixMilli(), 10)
			u.RemainingMS = time.Until(end).Milliseconds()
		}
		j.note(u)
	}
	if e == nil {
		j.last = &s
		if j.diagnostics != nil {
			for _, d := range sanitizePool(&s).PhaseDiagnostics {
				if !d.Included {
					_, _ = fmt.Fprintf(j.diagnostics, "media-phase phase=%d cause=%s contract_path=%s reason=%s\n", d.Phase, d.Cause, d.Issue.Path, d.Issue.Reason)
				}
			}
		}
		j.cpu = nil
		for _, phase := range p.Phases {
			c, _ := Calibrate(ctx, j.pinned, phase.CallerJSONL)
			j.cpu = append(j.cpu, c)
		}
	}
	return s, e
}

type redactingWriter struct{ r *rehearsal }

func (w redactingWriter) Write(p []byte) (int, error) {
	_, e := io.WriteString(w.r.diagnostics, w.r.topology.Redact(string(p)))
	return len(p), e
}

type callerExecutor struct{ r *rehearsal }

func (e callerExecutor) Execute(ctx context.Context, script []byte, end time.Time) operatorcaller.Execution {
	bounded, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	result := e.r.runner.Run(bounded, Command{Label: "caller-service", Args: []string{"sh", "-s"}, Input: script})
	if result.Err != nil || result.Code == nil || result.Truncated || *result.Code < 0 {
		e.r.failure("caller-service", result)
		rule := "lost-reply"
		if errors.Is(result.Err, context.DeadlineExceeded) {
			rule = "timeout"
		} else if errors.Is(result.Err, context.Canceled) {
			rule = "cancelled"
		} else if result.Truncated {
			rule = "truncated-output"
		} else if result.Code == nil && result.Err == nil {
			rule = "missing-exit-status"
		}
		return operatorcaller.Execution{Certainty: operator.Unknown, UncertaintyRule: rule}
	}
	certainty := operator.Succeeded
	if *result.Code != 0 {
		certainty = operator.Failed
		e.r.failure("caller-service", result)
	}
	return operatorcaller.Execution{Certainty: certainty, ExitCode: *result.Code, Output: string(result.Stdout)}
}
func (r *rehearsal) failure(label string, result CommandResult) {
	topology := r.topology
	if topology == nil {
		topology = &Topology{}
	}
	_, _ = fmt.Fprintf(r.diagnostics, "step %s failed\n%s", label, topology.diagnosticStreams(result))
}
func (r *rehearsal) command(ctx context.Context, label string, args ...string) (string, error) {
	out := r.runner.Run(ctx, Command{Label: label, Args: args})
	if out.Err != nil || out.Code == nil || *out.Code != 0 || out.Truncated {
		r.failure(label, out)
		return "", errors.New("step-failed")
	}
	return string(out.Stdout), nil
}

// Rehearse runs resource ownership outside one shared gate session. After scoped
// cleanup, exits write a report if setup established the scenario identity.
func Rehearse(ctx context.Context, c RehearseConfig, diagnostics io.Writer) (Report, error) {
	return rehearse(ctx, c, diagnostics, (*rehearsal).setup)
}

func rehearse(ctx context.Context, c RehearseConfig, diagnostics io.Writer, setup func(*rehearsal, context.Context) error) (report Report, err error) {
	report = Report{PartR: c.PartR, SchemaVersion: 1, Commit: c.Commit, HeadCommit: c.HeadCommit, Event: c.Event, Errors: []string{}, Gates: []GateReport{}, Bounds: clocks.Bounds{}}
	if e := os.MkdirAll(c.Output, 0700); e != nil {
		return report, e
	}
	publicLog, e := os.OpenFile(filepath.Join(c.Output, "host-diagnostics.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return report, e
	}
	defer publicLog.Close()
	log := publicLog
	if c.PartR {
		// Raw R diagnostics never enter an upload path. Publish only the completed
		// projection after scoped cleanup has emitted its final host observations.
		log, e = os.CreateTemp("", "relais-private-diagnostics-")
		if e != nil {
			return report, e
		}
		defer func() { _ = log.Close(); _ = os.Remove(log.Name()) }()
	}
	work, e := os.MkdirTemp("", "relais-rehearsal-")
	if e != nil {
		return report, e
	}
	defer os.RemoveAll(work)
	r := &rehearsal{c: c, report: &report, runner: LocalRunner{}, diagnostics: io.MultiWriter(diagnostics, log), work: work}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		report.Cleanup = r.close(cleanup)
		if !report.Cleanup {
			report.Errors = append(report.Errors, "cleanup-failed")
		}
		if ctx.Err() != nil {
			report.Errors = append(report.Errors, "interrupted")
		}
		if r.session != nil {
			report.Latched = r.session.Latched()
			report.Uncertainties = r.session.Uncertainties()
		}
		if c.PartR {
			if e := savePartRDiagnostics(log.Name(), publicLog, r.topology); e != nil {
				report.Errors = append(report.Errors, "diagnostics-save-failed")
				err = errors.Join(err, e)
			}
		}
		report.Evaluate()
		if e := report.Save(filepath.Join(c.Output, "report.json")); e != nil {
			err = errors.Join(err, e)
		}
	}()
	if e = setup(r, ctx); e != nil {
		r.recordError("setup-failed", e)
		return report, errors.New("setup-failed")
	}
	if c.PartR {
		err = r.rehearsePartR(ctx)
		return report, err
	}
	scenario := operator.Scenario{SchemaVersion: 1, Gates: CoveredGates, Template: operator.Identity{SourceCommit: r.c.templatePin().SourceCommit, SHA256: report.TemplateSHA256}, ReleaseA: operator.Identity{SourceCommit: ReleaseACommit, SHA256: ReleaseASHA256}, ReleaseB: operator.Identity{SourceCommit: ReleaseBCommit, SHA256: ReleaseBSHA256}, Judge: operator.Identity{SourceCommit: ReleaseACommit, SHA256: r.judge.pinned.SHA256}, Caller: operator.Identity{SourceCommit: ReleaseACommit, SHA256: report.CallerSHA256}}
	// The plan identity is fixed here, before any host is booted.
	scenario.Digest, _ = operator.PlanIdentity(scenario)
	report.ScenarioSHA256 = scenario.Digest
	if e = r.deployment.Boot(ctx); e != nil {
		r.recordError("boot-failed", e)
		return report, errors.New("boot-failed")
	}
	adapter := &Adapter{Topology: r.topology, Containers: r.deployment.ContainerIDs(), Runner: r.runner, Diagnostics: r.diagnostics}
	if e = r.stage(ctx); e != nil {
		r.recordError("setup-failed", e)
		return report, errors.New("setup-failed")
	}
	r.clock = operatorgates.NewRealClock()
	armed := r.clock.Wall()
	init := operator.Init{Scenario: scenario, ArmedAtUnixMS: strconv.FormatInt(armed.UnixMilli(), 10), EndUnixMS: strconv.FormatInt(armed.Add(operatorgates.SessionMaximum).UnixMilli(), 10), Capabilities: adapter.Capabilities()}
	r.session, e = operatorgates.NewSession(r.run, init, r.clock)
	if e != nil {
		report.Errors = append(report.Errors, "setup-failed")
		return report, e
	}
	r.session.SetUncertaintySink(func(u operator.Uncertainty) {
		raw, _ := json.Marshal(u)
		_, _ = fmt.Fprintf(r.diagnostics, "command-result-unknown %s\n", raw)
	})
	r.session.SetObservationFailureSink(r.preconditionDiagnostic)
	r.judge.note = r.session.RecordUncertainty
	r.peer = NewLocalPeer(adapter, r.run, init)
	defer func() { _ = r.peer.Close() }()
	r.process = &operatorgates.ProcessConfig{Parameters: r.parameters(), ArmedAt: armed, Trials: true, Pool: true}
	r.runtime = &operatorgates.ProcessRuntime{Session: r.session, Peer: r.peer, Config: r.process, Architecture: "x86_64", Pins: r.pins}
	if e = r.deployment.NegativeControls(ctx, r.restoreControl); e != nil {
		r.recordError("negative-controls-failed", e)
		return report, errors.New("negative-controls-failed")
	}
	r.boundInit = init
	r.recordClockSelection(ctx)
	if e = r.bindAdmission(ctx, scenario); e != nil {
		r.recordError("clock-binding-failed", e)
		return report, e
	}
	init = r.boundInit
	scenario = init.Scenario
	if e = r.calibrate(ctx); e != nil || !report.CPU.Calibration.Passed {
		r.recordError("calibration-failed", e)
		return report, errors.New("calibration-failed")
	}
	if e = r.verifyIdle(ctx, r.clock.Elapsed()+2*time.Minute); e != nil {
		r.recordError("calibration-cleanup-failed", e)
		return report, errors.New("calibration-cleanup-failed")
	}
	// Carry setup trust loss before the first resource sequence starts.
	r.clockCoverageFalsified = r.clockCoverageFalsified || r.session.ClockCoverageFalsified()
	if e = r.runPinnedSequence(ctx); e != nil {
		r.recordError("operator-session-incomplete", e)
		return report, e
	}
	report.Pool = r.judge.last
	report.CPU.Phases = r.judge.cpu
	report.CallerTiming = r.judge.timing
	// The pinned verdict inputs are final here. The head-caller phase only adds
	// its own diagnostic section; Evaluate never reads it.
	report.HeadCaller = r.runHeadCaller(ctx, scenario)
	report.RelayLoss = r.runRelayLoss(ctx)
	return report, nil
}
func (r *rehearsal) recordSequence(sequence operatorgates.SequenceResult, stops map[operator.Gate]bool) {
	r.report.Gates = gateRows(r.report.Gates, sequence, stops)
}
func gateRows(prior []GateReport, sequence operatorgates.SequenceResult, stops map[operator.Gate]bool) []GateReport {
	completed := map[operator.Gate]GateReport{}
	for _, g := range prior {
		completed[g.Gate] = g
	}
	var rows []GateReport
	for i, g := range sequence.Gates {
		row := completed[g.Gate]
		row.Gate = g.Gate
		row.ProcedureResult = sequence.Procedures[i]
		row.ProcedureCompleted = sequence.Procedures[i].Completed
		row.Status = g.Status
		row.Reason = g.Reason
		// Preparation can fail before gate() creates a row or a caller. Retain
		// the release callback's proof rather than a zero-value false report.
		row.CallerStopped = true
		if stopped, attempted := stops[g.Gate]; attempted {
			row.CallerStopped = stopped
		}
		rows = append(rows, row)
	}
	return rows
}

func (r *rehearsal) recordError(stage string, err error) {
	r.report.Errors = append(r.report.Errors, stage)
	var cause string
	var path *os.PathError
	var classified *operatorgates.ProcedureError
	switch {
	case err == nil:
		cause = stage
	case errors.As(err, &path):
		cause = "local-file-unavailable"
	case errors.Is(err, context.Canceled):
		cause = "interrupted"
	case errors.Is(err, context.DeadlineExceeded):
		cause = "gate-deadline"
	case errors.As(err, &classified):
		cause = publicCode(classified.Code)
		if classified.Category != "" {
			cause = publicCode("precondition-failed:" + classified.Category)
		}
	default:
		cause = publicCode(err.Error())
	}
	if stage == "calibration-failed" && len(r.report.CPU.Calibration.Causes) > 0 {
		cause = publicCode(r.report.CPU.Calibration.Causes[0])
	}
	if cause != stage {
		r.report.Errors = append(r.report.Errors, cause)
	}
	detail := ""
	if cause == "command-result-unknown" && r.session != nil {
		rows := r.session.Uncertainties()
		if len(rows) > 0 {
			raw, _ := json.Marshal(rows[len(rows)-1])
			detail = " " + string(raw)
		}
	}
	_, _ = fmt.Fprintf(r.diagnostics, "%s: %s%s\n", stage, cause, detail)
}

func (c RehearseConfig) templatePin() operator.Identity {
	if c.PartR {
		return operator.Identity{SourceCommit: partRTemplateCommit, SHA256: partRTemplateSHA256}
	}
	return operator.Identity{SourceCommit: comparisonTemplateCommit}
}

func (r *rehearsal) loadBootTemplate(ctx context.Context, server artifacts.Pin) (*Topology, error) {
	template := r.c.templatePin()
	cfg := Config{
		Name: "relais-gates-" + strconv.Itoa(os.Getpid()), Version: server.Version,
		Architecture: "x86_64", ArchiveSHA256: server.ArchiveSHA256, RelayTwo: r.c.PartR,
		ExpectedTemplateSHA256: template.SHA256,
	}
	return loadTemplateAt(ctx, r.c.Checkout, template.SourceCommit, cfg)
}

func (r *rehearsal) setup(ctx context.Context) error {
	plan, e := r.releasePlan()
	if e != nil {
		return e
	}
	commit, e := r.command(ctx, "tested-commit", "git", "--no-optional-locks", "-C", r.c.Checkout, "rev-parse", "HEAD")
	if r.c.Commit == "" {
		r.c.Commit = strings.TrimSpace(commit)
		r.report.Commit = r.c.Commit
	}
	if e != nil || strings.TrimSpace(commit) != r.c.Commit || !fullCommit.MatchString(r.c.Commit) {
		return errors.New("tested-commit-differs")
	}
	dirty, e := r.command(ctx, "source-state", "git", "--no-optional-locks", "-C", r.c.Checkout, "status", "--porcelain", "--untracked-files=normal")
	if e != nil || strings.TrimSpace(dirty) != "" {
		return errors.New("source-not-clean")
	}
	layout, e := DetectLayout(nil)
	if e != nil {
		return e
	}
	r.report.CPU.Layout = layout
	// Pin all current Go threads; future threads inherit a services mask. Caller
	// systemd units get their own explicit two-CPU mask and GOMAXPROCS=2.
	r.topology, e = r.loadBootTemplate(ctx, plan.From)
	if e != nil {
		return e
	}
	r.report.TemplateSHA256 = r.topology.TemplateSHA256
	if _, e = r.command(ctx, "driver-affinity", "taskset", "-apc", CPUList(layout.Services), strconv.Itoa(os.Getpid())); e != nil {
		return e
	}
	r.report.CPU.DriverAffinity = CPUList(layout.Services)
	r.report.CPU.Topology, e = r.command(ctx, "cpu-topology", "lscpu", "--parse=CPU,CORE,SOCKET,ONLINE")
	if e != nil {
		return e
	}
	r.bridge, e = os.Executable()
	if e != nil {
		return e
	}
	r.report.BinarySHA256, e = fileHash(r.bridge)
	if e != nil {
		return e
	}
	if r.c.PartR {
		r.load = filepath.Join(r.work, "relais-load-head")
		if e = copyExecutable(filepath.Join(filepath.Dir(r.bridge), "relais-load"), r.load); e != nil {
			return e
		}
		r.report.CallerSHA256, e = fileHash(r.load)
		if e != nil {
			return e
		}
		r.relayJudge, e = operatorevidence.BuildRelayLossPinned(ctx, r.c.Checkout, r.c.Commit, r.c.GoExecutable, filepath.Join(r.work, "judge-r"), redactingWriter{r})
		if e != nil {
			return e
		}
		identity := r.relayJudge.Identity()
		// The shared clock/resource wiring needs an executable descriptor. R
		// never calls recordingJudge.Judge: its resource sequence invokes the
		// separate RelayLossJudge and bypasses the A/B/M media pool.
		r.judge = &recordingJudge{pinned: operatorevidence.PinnedJudge{Commit: identity.SourceCommit, SHA256: identity.SHA256, Binary: r.relayJudge.Binary()}}
		r.report.JudgeSHA256 = []string{identity.SHA256}
		r.report.ReleaseCommits = []string{ReleaseRCommit}
		r.report.ArchiveSHA256 = []string{ReleaseRSHA256}
	} else {
		r.load = filepath.Join(r.work, "relais-load")
		if e = extractLoad(filepath.Join(r.c.Assets, plan.From.Archive), r.load); e != nil {
			return e
		}
		r.report.CallerSHA256, e = fileHash(r.load)
		if e != nil {
			return e
		}
		for i, pin := range []struct{ commit string }{{ReleaseACommit}, {ReleaseBCommit}} {
			pinned, x := operatorevidence.BuildPinned(ctx, r.c.Checkout, pin.commit, r.c.GoExecutable, filepath.Join(r.work, "judge-"+strconv.Itoa(i)), redactingWriter{r})
			if x != nil {
				_, _ = io.WriteString(r.diagnostics, "pinned judge preparation failed\nstdout/stderr:\n"+r.topology.Redact(x.Error())+"\n")
				return x
			}
			r.report.JudgeSHA256 = append(r.report.JudgeSHA256, pinned.SHA256)
			if i == 0 {
				r.judge = &recordingJudge{pinned: pinned, diagnostics: r.diagnostics, retain: func(p operatorevidence.Pool) error {
					return saveMediaEvidence(r.c.Output, "media-evidence.json", p, pinned.SHA256, nil)
				}}
			}
		}
		r.report.ReleaseCommits = []string{ReleaseACommit, ReleaseBCommit}
		r.report.ArchiveSHA256 = []string{ReleaseASHA256, ReleaseBSHA256}
	}
	boot := []byte(r.topology.Common.Files["/opt/relais/boot/run.sh"].Content)
	releasePins := []artifacts.Pin{plan.From}
	if !r.c.PartR {
		releasePins = append(releasePins, plan.To)
	}
	for _, p := range releasePins {
		r.pins = append(r.pins, inventory.Pin{Architecture: "x86_64", Version: p.Version, Commit: p.Commit, ArchiveSHA256: p.ArchiveSHA256, ManifestSHA256: p.ManifestSHA256, BootSHA256: hash(boot)})
	}
	var id [10]byte
	if _, e = rand.Read(id[:]); e != nil {
		return e
	}
	r.run = "run-" + hex.EncodeToString(id[:])
	mailbox := filepath.Join(r.work, "mailbox")
	if e = os.Mkdir(mailbox, 0700); e != nil {
		return e
	}
	r.store, e = operatorcaller.OpenDirectory(mailbox)
	if e != nil {
		return e
	}
	r.box = operatorcaller.NewMailbox(r.store)
	r.deployment, e = NewDeployment(r.topology, filepath.Join(r.work, "topology"), filepath.Join(r.c.Assets, plan.From.Archive), layout, r.runner, r.diagnostics)
	return e
}
func duration(g operator.Gate) int {
	return int(operatorgates.CampaignDuration(g) / time.Second)
}
func campaignMinimum(g operator.Gate) time.Duration {
	return operatorgates.CampaignMinimum(g)
}

// Caller preparation precedes the gate window. Its immutable manifest still
// needs the campaign's media plus the same two-minute fit reserve at launch.
func callerWindow(g operator.Gate, now, gateEnd time.Duration) (time.Duration, bool) {
	return operatorgates.CallerWindow(g, now, gateEnd)
}
func (r *rehearsal) parameters() operatorgates.ProcessParameters {
	p := operatorgates.ProcessParameters{ClockProbeFile: clockProbePath, Control: "http://" + r.topology.Hosts["shared"].IP + ":24710", Relay: "http://" + r.topology.Hosts["relay"].IP + ":24700", Store: StoreEndpoint, StorePort: 16379, Workers: map[string]operatorgates.WorkerEndpoint{}}
	for _, w := range []string{"w1", "w2"} {
		ip := r.topology.Hosts[w].IP
		p.Workers[w] = operatorgates.WorkerEndpoint{HTTP: "http://" + ip + ":24701", Media: netip.MustParseAddrPort(ip + ":24711")}
	}
	if r.topology.Config.RelayTwo {
		p.RelayTwo = "http://" + r.topology.Hosts["relay-two"].IP + ":24700"
	}
	return p
}
func (r *rehearsal) wall(end time.Duration) time.Time {
	return r.clock.Wall().Add(max(0, end-r.clock.Elapsed()))
}
func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(max(0, d))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func (r *rehearsal) ports() operatorgates.ProcedurePorts {
	return operatorgates.ProcedurePorts{Clock: r.clock, Sleep: pause, Step: r.runtime.Step, Inventory: r.runtime.Inventory}
}

func (r *rehearsal) newCaller(ctx context.Context, g operator.Gate, seconds int, id string, end time.Duration) error {
	if err := r.ensureCallerBind(ctx); err != nil {
		return err
	}
	now := r.clock.Wall()
	deadline := r.wall(end)
	if maximum := now.Add(operatorcaller.CallerMaximum); maximum.Before(deadline) {
		deadline = maximum
	}
	identity := operatorcaller.Identity{RunID: r.run, Gate: g, Phase: operatorcaller.Survivor, CallerID: id, Attempt: "1", PublicSHA: ReleaseACommit}
	manifest := operatorcaller.Manifest{Version: 1, Identity: identity, ArmedAt: r.process.ArmedAt.UnixMilli(), CreatedAt: now.UnixMilli(), Deadline: deadline.UnixMilli(), Plan: operatorcaller.NewPlan(identity.Phase, seconds, ReleaseACommit), Endpoints: operatorcaller.Endpoints{RunID: r.run, Signaling: SignalingURL + "/calls", Relay: r.topology.Hosts["relay"].IP + ":24780", FrontendControlBoundNS: r.report.Bounds.FrontendControlBoundNS, FrontendWorkerBoundNS: r.report.Bounds.FrontendWorkerBoundNS, DriftPPM: int(r.report.Bounds.DriftPPM)}}
	b, err := operatorcaller.NewBroker(manifest, r.box, operatorcaller.SystemClock{}, r.session)
	if err != nil {
		return err
	}
	if err = r.configureCaller(ctx, manifest, r.session, callerBinary{r.load, r.report.CallerSHA256}); err != nil {
		return err
	}
	r.active = b
	return nil
}

// callerBinary is the relais-load executable one sequence launches.
type callerBinary struct{ path, sha256 string }

func (r *rehearsal) configureCaller(ctx context.Context, manifest operatorcaller.Manifest, fence operatorcaller.Fence, load callerBinary) error {
	if err := r.ensureCallerBind(ctx); err != nil {
		return err
	}

	identity := manifest.Identity
	deadline := time.UnixMilli(manifest.Deadline)
	config := operatorcaller.BridgeConfig{Identity: identity, Bind: r.callerBind, CertificateFile: filepath.Join(r.deployment.Work, "tls/signal/server.crt"), LoadSHA256: load.sha256}
	raw, e := json.Marshal(config)
	if e != nil {
		return e
	}
	path := filepath.Join(r.work, "config-"+identity.CallerID+".json")
	if e = os.WriteFile(path, raw, 0600); e != nil {
		return e
	}
	launch := operatorcaller.LaunchConfig{BridgePath: r.bridge, BridgeSHA256: r.report.BinarySHA256, LoadPath: load.path, LoadSHA256: load.sha256, ConfigPath: path, ConfigSHA256: hash(raw), MailboxPath: filepath.Join(r.work, "mailbox"), WorkRoot: r.work, Architecture: "x86_64", RuntimeDeadline: deadline, CPUAffinity: strings.ReplaceAll(CPUList(r.report.CPU.Layout.Caller), ",", " ")}
	r.launcher, e = operatorcaller.NewFixedLauncher(map[operatorcaller.Identity]operatorcaller.LaunchConfig{identity: launch}, callerExecutor{r}, r.box, fence)
	if e != nil {
		return e
	}
	r.units = append(r.units, identity)
	return nil
}
func (r *rehearsal) startCaller(ctx context.Context, g operator.Gate, seconds int, id string, end, gateEnd time.Duration) error {
	if err := r.newCaller(ctx, g, seconds, id, gateEnd); err != nil {
		return err
	}
	err := operatorcaller.PrepareCallers(ctx, r.launcher, r.active, nil, r.topology.Secrets["SignalToken"], r.wall(end), func(context.Context) error { return nil })
	if err == nil {
		err = r.affinity(ctx)
	}
	if err != nil {
		r.callerDiagnostics(ctx, r.active.Manifest.Identity)
	}
	return err
}
func (r *rehearsal) affinity(ctx context.Context) error {
	mask, e := r.command(ctx, "caller-affinity", "taskset", "-pc", strconv.Itoa(r.active.CallerPID))
	if e != nil {
		return e
	}
	_, value, ok := strings.Cut(strings.TrimSpace(mask), ": ")
	if !ok {
		return errors.New("caller-affinity-unavailable")
	}
	cpus, e := ParseCPUList(value)
	if e != nil || CPUList(cpus) != CPUList(r.report.CPU.Layout.Caller) {
		return errors.New("caller-affinity-differs")
	}
	r.report.CPU.CallerAffinities = append(r.report.CPU.CallerAffinities, CPUList(cpus))
	return nil
}

const calibrationPreparation = 2 * time.Minute

// Keep the caller's phased first interval (up to 1.25s) below the judge's 1% media budget.
const calibrationMediaDuration = 180 * time.Second

func (r *rehearsal) calibrate(ctx context.Context) (err error) {
	stage := "calibration-caller-preparation-failed"
	defer func() { r.recordCalibration(stage, err) }()
	if e := r.startCaller(ctx, operator.Rollout, int(calibrationMediaDuration/time.Second), "1", r.clock.Elapsed()+calibrationPreparation, r.clock.Elapsed()+calibrationPreparation+calibrationMediaDuration+time.Minute); e != nil {
		return e
	}
	stage = "calibration-caller-evidence-failed"
	raw, e := r.active.Collect(ctx, r.wall(r.clock.Elapsed()+calibrationMediaDuration+2*time.Minute))
	if e != nil {
		r.callerDiagnostics(ctx, r.active.Manifest.Identity)
		return e
	}
	stage = "calibration-evidence-rejected"
	r.report.CPU.Calibration, e = Calibrate(ctx, r.judge.pinned, raw)
	if e != nil || !r.report.CPU.Calibration.Passed {
		r.callerDiagnostics(ctx, r.active.Manifest.Identity)
	}
	if !r.stop(ctx, r.clock.Elapsed()+time.Minute) {
		stage = "caller-stop-unconfirmed"
		return errors.New("caller-stop-unconfirmed")
	}
	return e
}
func (r *rehearsal) stop(ctx context.Context, end time.Duration) bool {
	if r.active == nil {
		return true
	}
	if r.launcher.NeverStarted(r.active.Manifest.Identity) {
		id := r.active.Manifest.Identity
		r.units = slices.DeleteFunc(r.units, func(unit operatorcaller.Identity) bool { return unit == id })
		r.active = nil
		return true
	}
	stop := r.launcher.Stop(ctx, r.active.Manifest.Identity, r.wall(end))
	if stop.Inactive && stop.Certainty == operator.Succeeded {
		r.active = nil
		return true
	}
	r.callerDiagnostics(ctx, r.active.Manifest.Identity)
	return false
}
func (r *rehearsal) callerDiagnostics(ctx context.Context, id operatorcaller.Identity) {
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	script := "systemctl show " + quote(id.Unit()) + " -p Id -p ActiveState -p SubState -p MainPID -p Result -p ExecMainCode -p ExecMainStatus -p User -p Group -p ProtectHome -p PrivateTmp -p RootDirectory -p WorkingDirectory -p CPUAffinity -p RuntimeMaxUSec\njournalctl -u " + quote(id.Unit()) + " --no-pager -o cat -n 60\n"
	out := r.runner.Run(bounded, Command{Label: "caller-diagnostics", Args: []string{"sh", "-s"}, Input: []byte(script)})
	_, _ = fmt.Fprintf(r.diagnostics, "caller %s\n%s", id.Unit(), r.topology.diagnosticStreamsLimit(out, commandOutputLimit("caller-diagnostics")))
}
func (r *rehearsal) close(ctx context.Context) bool {
	ok := true
	if r.topology != nil {
		for _, i := range r.units {
			if r.launcher != nil && r.launcher.NeverStarted(i) {
				continue
			}
			r.callerDiagnostics(ctx, i)
			stop, _ := operatorcaller.StopScript(i)
			result := r.runner.Run(ctx, Command{Label: "cleanup-caller", Args: []string{"sh", "-s"}, Input: stop})
			if result.Err != nil || result.Code == nil || *result.Code != 0 || result.Truncated {
				r.failure("cleanup-caller", result)
				ok = false
			}
			// systemd can collect a completed transient unit before this stop.
			// Cleanup is a separate resource owner: confirm inactivity without
			// changing the gate session's earlier stop certainty or fatal latch.
			end, _ := ctx.Deadline()
			if end.IsZero() {
				end = time.Now().Add(time.Minute)
			}
			if !operatorcaller.AwaitInactive(ctx, callerExecutor{r}, i, end) {
				ok = false
			}
		}
	}
	if r.deployment != nil {
		// Only fixed unit state, PIDs and chrony diagnostics are uploaded. No unit
		// environments, credential files, command lines or raw mailbox are collected.
		for slot, id := range r.deployment.ContainerIDs() {
			if !slices.Contains(r.topology.Slots(), slot) {
				continue
			}
			out := r.runner.Run(ctx, Command{Label: "host-diagnostics", Args: []string{"docker", "exec", id, "sh", "-c", "systemctl show 'relais-*' -p Id -p ActiveState -p SubState -p MainPID; chronyc -n tracking; chronyc -n sources"}})
			_, _ = fmt.Fprintf(r.diagnostics, "host %s\n%s", slot, r.topology.diagnosticStreams(out))
		}
		if r.deployment.Close(ctx) != nil {
			ok = false
		}
	}
	if r.store != nil {
		_ = r.store.Close()
	}
	return ok
}

func (r *rehearsal) ensureCallerBind(ctx context.Context) error {
	if r.callerBind == "" {
		route, err := r.command(ctx, "caller-route", "ip", "-j", "route", "get", r.topology.Hosts["relay"].IP)
		if err != nil {
			return err
		}
		var routes []struct {
			Source string `json:"prefsrc"`
		}
		if json.Unmarshal([]byte(route), &routes) != nil || len(routes) != 1 {
			return errors.New("caller-route-invalid")
		}
		ip, err := netip.ParseAddr(routes[0].Source)
		if err != nil || !ip.Is4() || ip.IsUnspecified() {
			return errors.New("caller-route-invalid")
		}
		r.callerBind = netip.AddrPortFrom(ip, 0).String()
		_, _ = fmt.Fprintln(r.diagnostics, "caller-bind="+r.callerBind)
	}

	return nil
}
