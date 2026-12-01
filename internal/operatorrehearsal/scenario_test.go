package operatorrehearsal

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/internal/operatorevidence"
	"github.com/relaishq/relais/pkg/operator"
)

type scenarioBootRunner struct {
	report  *Report
	atImage string
	builds  []time.Time
}

func (r *scenarioBootRunner) Run(_ context.Context, c Command) CommandResult {
	if c.Label == "image" {
		r.atImage = r.report.ScenarioSHA256
		r.builds = append(r.builds, time.Now())
		return CommandResult{Code: code(1), Stderr: []byte("ERROR: failed to solve: failed to resolve source metadata for docker.io/library/base:tag: 429 Too Many Requests")}
	}
	return CommandResult{Code: code(0)}
}
func TestBootFailureRetainsScenarioIdentity(t *testing.T) {
	synctest.Test(t, checkBootFailureReport)
}

func checkBootFailureReport(t *testing.T) {
	dir := t.TempDir()
	runner := &scenarioBootRunner{}
	report, err := rehearse(context.Background(), RehearseConfig{Commit: strings.Repeat("a", 40), Output: filepath.Join(dir, "report")}, io.Discard, func(r *rehearsal, _ context.Context) error {
		r.topology = fixtureTopology(t)
		data := []byte("scenario archive fixture")
		archive := filepath.Join(dir, "release.tar.gz")
		if e := os.WriteFile(archive, data, 0600); e != nil {
			return e
		}
		r.topology.Config.ArchiveSHA256 = hash(data)
		r.report.TemplateSHA256 = r.topology.TemplateSHA256
		r.report.CallerSHA256 = strings.Repeat("b", 64)
		r.judge = &recordingJudge{pinned: operatorevidence.PinnedJudge{Commit: ReleaseACommit, SHA256: strings.Repeat("c", 64)}}
		r.report.JudgeSHA256 = []string{r.judge.pinned.SHA256, r.judge.pinned.SHA256}
		runner.report = r.report
		r.runner = runner
		layout, e := Layout([]int{0, 1, 2, 3}, nil)
		if e != nil {
			return e
		}
		r.deployment, e = NewDeployment(r.topology, filepath.Join(r.work, "topology"), archive, layout, runner, r.diagnostics)
		return e
	})
	if err == nil || report.Verdict != operator.Failure || !fullDigest.MatchString(report.ScenarioSHA256) || runner.atImage != report.ScenarioSHA256 {
		t.Fatal("MUTATION: scenario-before-boot", report.ScenarioSHA256, runner.atImage, err)
	}
	raw, e := os.ReadFile(filepath.Join(dir, "report/report.json"))
	if e != nil {
		t.Fatal(e)
	}
	var saved Report
	if json.Unmarshal(raw, &saved) != nil || saved.ScenarioSHA256 != report.ScenarioSHA256 {
		t.Fatal("boot failure lost scenario identity")
	}
	if len(runner.builds) != 2 || runner.builds[1].Sub(runner.builds[0]) != 30*time.Second ||
		!slices.Equal(saved.Errors, []string{"boot-failed", "registry-rate-limited"}) {
		t.Fatalf("image attempts %d, public errors %v", len(runner.builds), saved.Errors)
	}
	cmd := exec.Command("python3", "-I", "../../scripts/ci/rehearsal_flakes.py", filepath.Join(dir, "report"))
	cmd.Env = []string{}
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "signature=registry-rate-limit-flake\nreason=base-image-pull-rate-limited\n" {
		t.Fatalf("classifying saved boot failure: %s (%v)", out, err)
	}
}
