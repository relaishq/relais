package operatorrehearsal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/internal/operatorgates/artifacts"
	"github.com/relaishq/relais/internal/operatorgates/workerloss"
	"github.com/relaishq/relais/internal/releasecompat"
	"github.com/relaishq/relais/pkg/buildinfo"
)

// The operator and template have separate provenance. Change the release
// profile as one unit when a published release supplies the required receipts.
const workerTemplateCommit = "f7f385470e32c0230e5084e1c3c3cde27260cfb5"
const workerTemplateSHA = "6bcc6e8ebe1f58307bca6bbe996ba204ad6b7e963363d7360646c0c3a1834724"
const workerRehearsalBudget = 72 * time.Minute

var workerRelease = struct {
	Version, Commit, AMD64, ARM64 string
}{
	Version: "0.4.4", Commit: "46b9ad83d8add5af2407613ad9c248785942eaad",
	AMD64: "cc59f5abca378c0627b0caec0ee754917c9a6120a182fb738545017526308baa",
	ARM64: "f35f28b5a51bdbad0e18c18b5ad1113b333a0952f547aa56d46445ca49a929aa",
}

var workerExecution = regexp.MustCompile(`^[1-9][0-9]{0,19}-[1-9][0-9]{0,4}$`)

var ErrReleaseLacksControlReceipts = errors.New("release-lacks-control-receipts")

func checkWorkerRelease(raw []byte) error {
	var manifest releasecompat.Manifest
	if err := releasecompat.Decode(raw, &manifest); err != nil {
		return err
	}
	// Contract 16 first exposes relay-pair epochs and planned move starts.
	if manifest.HTTPContract < 16 {
		return ErrReleaseLacksControlReceipts
	}
	return nil
}

func PrepareWorkerRelease(ctx context.Context, dir, token string) error {
	reader := &archiveReader{Reader: artifacts.NewPublicReader(nil, token), archives: map[string][]byte{}}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	for _, p := range []struct{ arch, sha string }{{"arm64", workerRelease.ARM64}, {"x86_64", workerRelease.AMD64}} {
		pin, err := artifacts.PlanSingle(ctx, reader, artifacts.PinRequest{Version: workerRelease.Version, ArchiveSHA256: p.sha}, p.arch)
		if err != nil {
			return err
		}
		if pin.Commit != workerRelease.Commit {
			return errors.New("release-commit-differs")
		}
		if p.arch == "x86_64" {
			if err = os.WriteFile(filepath.Join(dir, pin.Archive), reader.archives[pin.Archive], 0600); err != nil {
				return err
			}
		}
		delete(reader.archives, pin.Archive)
	}
	return nil
}

type workerReport struct {
	Version        int      `json:"version"`
	Execution      string   `json:"execution"`
	Operator       string   `json:"operatorCommit"`
	Template       string   `json:"templateBootCommit"`
	Release        string   `json:"releaseCommit"`
	ReleaseVersion string   `json:"releaseVersion"`
	AMD64          string   `json:"linuxAmd64Sha256"`
	ARM64          string   `json:"linuxArm64Sha256"`
	Builds         j.Builds `json:"builds"`
	Mode           string   `json:"zoneReturnShutdown"`
	ProviderEvents string   `json:"providerEvents"`
	BootControls   bool     `json:"bootControlsPassed"`
	Cleanup        bool     `json:"cleanupConfirmed"`
	Passed         bool     `json:"passed"`
	Cause          string   `json:"cause,omitempty"`
	OutputFailure  string   `json:"outputFailure,omitempty"` // set by the workflow after checking captured output
	Stage          string   `json:"stage"`
	Result         j.Result `json:"result"`

	Omission      *omissionReceipt                `json:"diagnosticOmission,omitempty"`
	Trace         *traceCoverage                  `json:"trace,omitempty"`
	TraceSHA256   string                          `json:"traceSha256,omitempty"`
	HandoffRelays map[string]*workerHandoffRelays `json:"handoffRelays,omitempty"`
}

// Slots are in deployment order, preview then preview-two.
// Counters are cumulative within the relay epoch.
type workerRelayCounters struct {
	Epoch           uint64 `json:"epoch"`
	PlannedReleases uint64 `json:"plannedReleases"`
	Replays         uint64 `json:"replays"`
	FlowPromotions  uint64 `json:"flowPromotions"`
}

type workerHandoffRelays struct {
	AssignedSlot int                     `json:"assignedSlot,omitempty"` // 1 or 2 at the completed owner transition
	Before       [2]workerRelayCounters  `json:"before"`
	After        *[2]workerRelayCounters `json:"after,omitempty"`
}

func workerRunPassed(r j.Result, mode string) bool {
	if r.Latched || len(r.Cases) != 2 {
		return false
	}
	for i, c := range r.Cases {
		if c.Outcome != "pass" || c.Procedure != "complete" || c.Cleanup != "confirmed" || len(c.Calls) != 3-i {
			return false
		}
		for _, row := range c.Calls {
			if row.Outcome != "pass" || len(row.Causes) != 0 {
				return false
			}
		}
	}
	if mode == "orderly" {
		return r.Cases[1].Moves == 1
	}
	return mode == "abrupt" && r.Cases[1].HealthyOwnerTakeover == "pass"
}

func newWorkerReport(commit, mode, execution string) (workerReport, workerloss.Plan, error) {
	if mode != "orderly" && mode != "abrupt" {
		return workerReport{}, workerloss.Plan{}, errors.New("invalid-worker-mode")
	}
	if !fullCommit.MatchString(commit) || !workerExecution.MatchString(execution) {
		return workerReport{}, workerloss.Plan{}, errors.New("invalid-worker-execution")
	}
	r := workerReport{Version: 1, Execution: execution, Operator: commit, Template: workerTemplateCommit, Release: workerRelease.Commit, ReleaseVersion: workerRelease.Version, AMD64: workerRelease.AMD64, ARM64: workerRelease.ARM64, Mode: mode, ProviderEvents: "simulated-local-group", Stage: "provenance"}
	run := "sim-w-" + mode + "-" + execution
	plan := workerloss.Plan{Run: run, Group: run, Zones: [2]string{simZoneOne, simZoneTwo}, Generations: [2]string{run + "-a", run + "-b"}}
	return r, plan, nil
}

func (r workerReport) save(output string, private []string) error {
	if err := os.MkdirAll(output, 0700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	for _, value := range private {
		if value != "" && bytes.Contains(raw, []byte(value)) {
			return errors.New("private-worker-report")
		}
	}
	return os.WriteFile(filepath.Join(output, "report.json"), append(raw, '\n'), 0600)
}

// SaveWorkerReleaseReadFailure records both unstarted cases even if an asset is unavailable.
func SaveWorkerReleaseReadFailure(output, commit, mode, execution string) error {
	r, plan, err := newWorkerReport(commit, mode, execution)
	if err != nil {
		return err
	}
	r.Cause = "release-read-failed"
	r.Stage = "release-read"
	r.Result = j.Judge(workerloss.PlannedInput(plan))
	return r.save(output, nil)
}

// RehearseWorkers runs one full A/B pair. The workflow runs both B shutdown
// modes on independent groups. The public report projects the judge result and numeric relay diagnostics.
func RehearseWorkers(ctx context.Context, c RehearseConfig, mode, execution string) error {
	return rehearseWorkersWithin(ctx, c, mode, execution, workerRehearsalBudget)
}

func rehearseWorkersWithin(parent context.Context, c RehearseConfig, mode, execution string, budget time.Duration) (err error) {
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	r, plan, err := newWorkerReport(c.Commit, mode, execution)
	if err != nil {
		return err
	}
	run := plan.Run
	// Even a setup refusal keeps the planned rows for both cases.
	in := workerloss.PlannedInput(plan)
	var private []string
	var traceResult *traceManifest
	if c.InjectEcho {
		plan.StopAfterCaseA = true
		r.Omission = &omissionReceipt{}
	}
	defer func() {
		in.A.Cleanup, in.B.Cleanup = "failed", "failed"
		if r.Cleanup {
			in.A.Cleanup, in.B.Cleanup = "confirmed", "confirmed"
		}
		r.Result = j.Judge(in)
		err = r.finishResult(c.Output, traceResult, err)
		// A stopped subprocess can report its own failure after its context expires.
		if err != nil && ctx.Err() == context.DeadlineExceeded {
			err = errors.Join(err, context.DeadlineExceeded)
		}
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			r.Cause = "worker-rehearsal-deadline"
		case errors.Is(err, ErrReleaseLacksControlReceipts):
			r.Cause = ErrReleaseLacksControlReceipts.Error()
		case err != nil && r.Cause == "":
			r.Cause = "worker-rehearsal-incomplete"
		}
		for _, admission := range []j.Admission{in.A.Admission, in.B.Admission} {
			private = append(private, admission.SentChallenge, admission.AnsweredChallenge)
		}
		err = errors.Join(err, r.save(c.Output, private))
	}()
	head, e := exec.CommandContext(ctx, "git", "-C", c.Checkout, "rev-parse", "HEAD").Output()
	if e != nil || strings.TrimSpace(string(head)) != c.Commit || buildinfo.Commit != c.Commit {
		r.Cause = "operator-pin-differs"
		return errors.New("operator-pin-differs")
	}
	cfg := Config{Name: run, Version: workerRelease.Version, Architecture: "x86_64", ArchiveSHA256: workerRelease.AMD64, ExpectedTemplateSHA256: workerTemplateSHA, RelayTwo: true, WorkerLoss: true, StorePort: 16453}
	topology, err := loadTemplateAt(ctx, c.Checkout, workerTemplateCommit, cfg)
	if err != nil {
		return err
	}
	for _, secret := range topology.Secrets {
		private = append(private, secret)
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	digest, err := fileHash(executable)
	if err != nil {
		return err
	}
	boot, err := json.Marshal(topology.Common)
	if err != nil {
		return err
	}
	// Caller, judge and operator are linked into this exact executable.
	archive := filepath.Join(c.Assets, "relais_"+workerRelease.Version+"_linux_amd64.tar.gz")
	archiveBytes, err := os.ReadFile(archive)
	if err != nil {
		return err
	}
	if hash(archiveBytes) != workerRelease.AMD64 {
		return errors.New("release-digest-differs")
	}
	manifest, err := artifacts.ArchiveManifest(archiveBytes, "relais_"+workerRelease.Version+"_linux_amd64")
	if err != nil {
		return err
	}
	plan.Builds = j.Builds{Operator: digest, Caller: digest, Judge: digest, Server: hash(manifest), Template: workerTemplateSHA, Boot: hash(boot)}
	r.Builds = plan.Builds
	in = workerloss.PlannedInput(plan)
	layout, err := DetectLayout(nil)
	if err != nil {
		return err
	}
	if err = exec.CommandContext(ctx, "taskset", "-apc", CPUList(layout.Caller), strconv.Itoa(os.Getpid())).Run(); err != nil {
		return err
	}
	runtime.GOMAXPROCS(len(layout.Caller))
	work, err := os.MkdirTemp("", "relais-worker-rehearsal-")
	if err != nil {
		return err
	}
	defer func() {
		e := os.RemoveAll(work)
		r.Cleanup = r.Cleanup && e == nil
		err = errors.Join(err, e)
	}()
	d, err := NewDeployment(topology, filepath.Join(work, "group"), archive, layout, LocalRunner{}, nil)
	if err != nil {
		return err
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		e := d.Close(clean)
		if e == nil {
			e = d.confirmWorkerCleanup(clean)
		}
		r.Cleanup = e == nil && (d.trace == nil || d.trace.drop == nil || d.trace.drop.table == "")
		err = errors.Join(err, e)
	}()
	if c.TraceWorkers || c.InjectEcho {
		d.trace = newWorkerTrace(c.InjectEcho)
		defer func() {
			omitErr := d.finishOmission()
			m, traceErr := d.trace.finish(c.Output)
			m.ArtifactFailure = traceErr != nil
			traceResult = &m
			if c.InjectEcho {
				r.Omission = &d.trace.drop.receipt
			}
			err = errors.Join(err, omitErr)
		}()
	}
	r.Stage = "initial-boot"
	if err = d.Boot(ctx); err != nil {
		return err
	}
	r.Stage = "boot-controls"
	if err = d.workerBootControls(ctx); err != nil {
		return err
	}
	r.BootControls = true
	r.Stage = "control-receipts"
	if err = checkWorkerRelease(manifest); err != nil {
		return err
	}
	g, err := newSimulatedGroup(ctx, d, mode)
	if err != nil {
		return err
	}
	defer func() {
		if g.presence != nil {
			g.presence.cancel()
			<-g.presence.done
		}
	}()
	ready, cancelReady := context.WithTimeout(ctx, 2*time.Minute)
	err = pollWorker(ready, time.Second, func() (bool, error) {
		view, e := g.Read(ready, j.Binding{Run: run}, g.name)
		return e == nil && view.ControlReady && view.Settled && len(view.Owners) == 0, e
	})
	cancelReady()
	if err != nil {
		return err
	}
	if d.trace != nil {
		r.Stage = "trace-readiness"
		if err = d.armInitialTraces(ctx); err != nil {
			return err
		}
	}
	r.Stage = "caller"
	p, err := newWorkerCaller(g)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, p.close()) }()
	r.Stage = "worker-procedure"
	in, err = workerloss.Run(ctx, plan, workerloss.Ports{Membership: g, Control: g, Placement: p})
	r.HandoffRelays = g.handoffRelays
	return err
}

// finishResult records diagnostics against the final judge rows. Only the
// omission experiment requires complete, matching trace evidence to succeed.
func (r *workerReport) finishResult(output string, trace *traceManifest, runErr error) error {
	if trace != nil {
		trace.Version = 1
		trace.CountsMatch = trace.matchesCounts(r.Result)
		if err := trace.save(output); err != nil {
			trace.ArtifactFailure = true
		}
		r.Trace = &trace.traceCoverage
		r.TraceSHA256 = trace.SHA256
	}
	ready := runErr == nil && r.BootControls && r.Cleanup
	if r.Omission != nil {
		r.Passed = false
		r.Omission.Verified = ready && trace != nil && !trace.ArtifactFailure && trace.CountsMatch && r.Omission.verified(*trace, r.Result)
		if runErr == nil && !r.Omission.Verified {
			return errors.New("echo-omission-unproven")
		}
	} else {
		r.Passed = ready && workerRunPassed(r.Result, r.Mode)
		if runErr == nil && !r.Passed {
			return errors.New("worker-judge-refused")
		}
	}
	return runErr
}

func (d *Deployment) confirmWorkerCleanup(ctx context.Context) error {
	r, e := d.command(ctx, "verify-no-members", []string{"docker", "ps", "-aq", "--no-trunc", "--filter", "label=" + containerOwnerKey + "=" + d.owner}, nil)
	if e != nil || strings.TrimSpace(string(r.Stdout)) != "" {
		return errors.New("worker-cleanup-unconfirmed")
	}
	r, e = d.command(ctx, "verify-no-network", []string{"docker", "network", "ls", "--no-trunc", "-q", "--filter", "name=^" + d.Topology.Config.Name + "$"}, nil)
	if e != nil || strings.TrimSpace(string(r.Stdout)) != "" {
		return errors.New("network-cleanup-unconfirmed")
	}
	// The job owns only its labeled tag. Leave the shared base image alone.
	tag := d.Topology.Config.Name + "-host:latest"
	list := []string{"docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference=" + tag, "--filter", "label=" + d.workerImageLabel()}
	r, e = d.command(ctx, "list-worker-image", list, nil)
	if e != nil {
		return e
	}
	if name := strings.TrimSpace(string(r.Stdout)); name != "" {
		if name != tag {
			return errors.New("unexpected-cleanup-image")
		}
		if _, e = d.command(ctx, "remove-worker-image", []string{"docker", "image", "rm", tag}, nil); e != nil {
			return e
		}
		r, e = d.command(ctx, "verify-no-worker-image", list, nil)
		if e != nil || strings.TrimSpace(string(r.Stdout)) != "" {
			return errors.New("image-cleanup-unconfirmed")
		}
	}
	return nil
}

func (d *Deployment) workerImageLabel() string {
	return "relais.rehearsal.image-owner=" + hash([]byte("image:"+d.owner))
}
