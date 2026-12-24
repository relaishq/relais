package operatorrehearsal

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestWorkflowUsesPublicRunnerAndNarrowArtifacts(t *testing.T) {
	raw, e := os.ReadFile("../../.github/workflows/operator-rehearsal.yml")
	if e != nil {
		t.Fatal(e)
	}
	var w struct {
		On          map[string]any    `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			RunsOn         string `yaml:"runs-on"`
			TimeoutMinutes int    `yaml:"timeout-minutes"`
			Steps          []struct {
				Name, Run, Uses string
				TimeoutMinutes  int    `yaml:"timeout-minutes"`
				If              string `yaml:"if"`
				ContinueOnError bool   `yaml:"continue-on-error"`
				Env             map[string]string
				With            map[string]any
			}
		}
	}
	if e = yaml.Unmarshal(raw, &w); e != nil {
		t.Fatal(e)
	}
	if len(w.Permissions) != 1 || w.Permissions["contents"] != "read" {
		t.Fatal(w.Permissions)
	}
	for _, trigger := range []string{"pull_request", "push", "schedule", "workflow_dispatch"} {
		if _, ok := w.On[trigger]; !ok {
			t.Fatal("missing trigger", trigger)
		}
	}
	schedule := w.On["schedule"].([]any)[0].(map[string]any)["cron"].(string)
	if strings.Fields(schedule)[1] == "8" {
		t.Fatal("nightly clashes with existing CI")
	}
	// Every job here boots the topology, so each loads the cached images first.
	for name, job := range w.Jobs {
		loaded := false
		for _, step := range job.Steps {
			loaded = loaded || step.Uses == "./.github/actions/rehearsal-images" && step.TimeoutMinutes == 5 && step.ContinueOnError
			if !loaded && (strings.Contains(step.Run, "^TestContainer") || strings.Contains(step.Run, "-prepared")) {
				t.Fatal("job boots without the cached images", name)
			}
		}
		if !loaded {
			t.Fatal("job lacks the cached images", name)
		}
	}
	boot := w.Jobs["template-boot"]
	if boot.RunsOn != "ubuntu-24.04" || boot.TimeoutMinutes != 25 {
		t.Fatal("missing bounded Linux container proof job")
	}
	proof, headArchive := false, false
	for _, step := range boot.Steps {
		if strings.Contains(step.Run, "scripts/ci/build-rehearsal-archive.sh") {
			headArchive = step.TimeoutMinutes == 5
		}
		if strings.Contains(step.Run, "-prepare-only") {
			t.Fatal("template boot must test the head-built servers")
		}
		if strings.Contains(step.Run, "-run '^TestContainerTemplateBoot$'") {
			proof = step.TimeoutMinutes == 14 && step.Env["RELAIS_REHEARSAL_CONTAINERS"] == "1" && strings.Contains(step.Run, "RELAIS_REHEARSAL_ARCHIVE=") && strings.Contains(step.Run, "RELAIS_REHEARSAL_SHA256=") && step.Env["RELAIS_REHEARSAL_RELAY_TWO"] == "1" && strings.Contains(step.Run, "sha256sum") && strings.Contains(step.Run, "-timeout 12m") && !step.ContinueOnError
		}
	}
	if !proof || !headArchive {
		t.Fatal("container proof can silently skip or fail open")
	}
	rJob := w.Jobs["part-r"]
	if rJob.RunsOn != "ubuntu-24.04" || rJob.TimeoutMinutes != 80 {
		t.Fatal("part R requires its own bounded hosted job")
	}
	preparedR, ranR, uploadedR, summaryR := false, false, false, false
	for _, step := range rJob.Steps {
		if strings.Contains(step.Run, "-prepare-only") {
			preparedR = strings.Contains(step.Run, "-part-r") && step.Env["RELAIS_RELEASE_TOKEN"] == "${{ github.token }}"
		}
		if strings.Contains(step.Run, "-part-r -prepared") {
			ranR = step.TimeoutMinutes == 60 && preparedR && strings.Contains(step.Run, "sha256sum --strict --check") && strings.Contains(step.Run, `-go="$(go env GOROOT)/bin/go"`)
		}
		if strings.Contains(step.Run, "rehearsal_summary.py runtime/part-r-report") {
			summaryR = step.If == "always()" && step.ContinueOnError
		}
		if strings.HasPrefix(step.Uses, "actions/upload-artifact@") {
			uploadedR = slices.Equal(strings.Fields(step.With["path"].(string)), []string{"runtime/part-r-report/report.json", "runtime/part-r-report/host-diagnostics.log"}) && step.If == "always()"
		}
	}
	if !preparedR || !ranR || !uploadedR || !summaryR {
		t.Fatal("part R dispatch path or sanitized evidence missing", preparedR, ranR, uploadedR, summaryR)
	}
	job := w.Jobs["rehearsal"]
	if job.RunsOn != "ubuntu-24.04" {
		t.Fatal(job.RunsOn)
	}
	if job.TimeoutMinutes != 180 || time.Duration(job.TimeoutMinutes)*time.Minute != rehearsalHelperMaximum {
		t.Fatal("hosted job and clock helper deadlines differ", job.TimeoutMinutes, rehearsalHelperMaximum)
	}
	tokens, uploads, execute := 0, 0, false
	chowned, summaries := false, 0
	// One step builds and records the binaries before release-read; rehearsal checks
	// those hashes and runs without a rebuild (#476).
	builds, recorded, released := 0, false, false
	for _, step := range job.Steps {
		if strings.Contains(step.Run, "make operator-rehearsal") && !strings.Contains(step.Run, "make operator-rehearsal-run ") {
			builds++
			recorded = !released && strings.Contains(step.Run, "make operator-rehearsal-reproducible") && strings.Contains(step.Run, `sha256sum bin/relais-gates bin/relais-load bin/crash-run bin/relais-relay bin/relais-worker bin/relais-control | tee "$RUNNER_TEMP/operator-binaries.sha256"`)
		}
		released = released || strings.Contains(step.Run, "-prepare-only")
		chowned = chowned || strings.Contains(step.Run, "chown -R") && strings.Contains(step.Run, "runtime/operator-report")
		if strings.Contains(step.Run, "scripts/ci/rehearsal_summary.py") {
			summaries++
			// The summary reads the chowned report on every outcome and never changes the job result.
			if !chowned || step.If != "always()" || !step.ContinueOnError || !strings.Contains(step.Run, `>> "$GITHUB_STEP_SUMMARY"`) {
				t.Fatal("summary step must follow chown, run always and not change the job result", step.Name)
			}
		}
		for key, value := range step.Env {
			if strings.Contains(value, "github.token") {
				tokens++
				if step.Name != "Read and verify published releases" || key != "RELAIS_RELEASE_TOKEN" || !strings.Contains(step.Run, "-prepare-only") {
					t.Fatal("token outside release-read stage", step.Name)
				}
			}
		}
		if strings.HasPrefix(step.Uses, "actions/upload-artifact@") {
			uploads++
			paths := strings.Fields(step.With["path"].(string))
			if len(paths) != 8 || paths[0] != "runtime/operator-report/report.json" || paths[1] != "runtime/operator-report/host-diagnostics.log" || paths[2] != "runtime/operator-report/media-evidence.json" || paths[3] != "runtime/operator-report/"+HeadCallerEvidence || paths[4] != "runtime/operator-report/clock-admission-evidence.json" || paths[5] != "runtime/operator-report/clock-selection-policy.json" || paths[6] != "runtime/operator-report/clock-selection.json" || paths[7] != "runtime/operator-report/clock-selection-status.json" {
				t.Fatal(paths)
			}
		}
		check := strings.Index(step.Run, `sha256sum --strict --check "$RUNNER_TEMP/operator-binaries.sha256"`)
		run := strings.Index(step.Run, "make operator-rehearsal-run OPERATOR_REHEARSAL_RUNNER=")
		execute = execute || released && check >= 0 && run > check && strings.Contains(step.Run, "-prepared") && strings.Contains(step.Run, "-redis-server=$RUNNER_TEMP/relay-loss-tools/redis-7.0.11/src/redis-server")
	}
	if tokens != 1 || uploads != 1 || !execute || summaries != 1 || builds != 1 || !recorded || strings.Contains(string(raw), "secrets.") {
		t.Fatal(tokens, uploads, execute, summaries, builds, recorded)
	}
	paths := w.On["pull_request"].(map[string]any)["paths"].([]any)
	for _, expected := range []string{"internal/clusterprocess/**", "internal/relaylease/**", "internal/processrun/**", "pkg/workerapp/**", "scripts/ci/rehearsal_summary.py", "cmd/crash-run/**", "cmd/relais-relay/**", "cmd/relais-control/**", "cmd/relais-worker/**", "internal/nettopology/**", "internal/relayloss/**", "internal/operator*/**", "deploy/aws/**", "cmd/relais-gates/**", "pkg/operator/**", "scripts/ci/gate-mutation/**", ".github/actions/rehearsal-images/**", ".github/workflows/operator-rehearsal.yml"} {
		found := false
		for _, p := range paths {
			found = found || p == expected
		}
		if !found {
			t.Fatal("missing PR path", expected)
		}
	}
}
