package operatorrehearsal

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/pkg/callharness"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestWorkerBootControlsRequireSpecificRefusal(t *testing.T) {
	for _, mode := range []string{"both-refused", "dependency-started", "credential-started", "unrelated-error"} {
		t.Run(mode, func(t *testing.T) {
			c := fixtureConfig()
			c.WorkerLoss, c.RelayTwo = true, true
			top, err := loadTemplateAt(t.Context(), "../..", workerTemplateCommit, c)
			require.NoError(t, err)
			dir := t.TempDir()
			require.NoError(t, writeFiles(dir, map[string][]byte{"tls/store/ca.crt": []byte("test ca")}))
			active := ""
			var denied []string
			runner := commandRunner(func(_ context.Context, c Command) CommandResult {
				result := CommandResult{Code: code(0)}
				switch {
				case strings.HasPrefix(c.Label, "host-"):
					active = strings.TrimPrefix(c.Label, "host-no-")
					result.Stdout = []byte(hash([]byte(active)))
				case c.Label == "systemd":
					result.Stdout = []byte("running")
				case c.Label == "withheld-boot":
					secret := filepath.Join(dir, "hosts", "no-"+active, "secrets", "WorkerCredential")
					_, err := os.Stat(secret)
					if active == "dependency" {
						require.NoError(t, err)
					} else {
						require.ErrorIs(t, err, os.ErrNotExist)
					}
					denied = append(denied, active)
					require.Contains(t, c.Args, "/rehearsal/user-data.sh")
					if mode != active+"-started" {
						result.Code = code(1)
						result.Stderr = []byte(map[string]string{"dependency": "curl: command not found", "credential": "secret preparation failed; start refused"}[active])
						if mode == "unrelated-error" {
							result.Stderr = []byte("other failure")
						}
					}
				case c.Label == "cold-no-"+active:
					require.Contains(t, string(c.Input), "test ! -e /run/relais")
				}
				return result
			})
			d := &Deployment{Topology: top, Runner: runner, Work: dir, Archive: "/verified/worker.tar.gz", Diagnostics: io.Discard, containerIDs: map[string]string{}}
			err = d.workerBootControls(t.Context())
			if mode == "both-refused" {
				require.NoError(t, err)
				require.Equal(t, []string{"dependency", "credential"}, denied)
				require.Empty(t, d.containerIDs)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestWorkerProfileAndClosedCreationSignal(t *testing.T) {
	cfg := fixtureConfig()
	cfg.RelayTwo, cfg.WorkerLoss = true, true
	cfg.Version = workerRelease.Version
	cfg.ExpectedTemplateSHA256 = workerTemplateSHA
	top, err := loadTemplateAt(t.Context(), "../..", workerTemplateCommit, cfg)
	require.NoError(t, err)
	require.Len(t, top.Slots(), 5)
	for _, slot := range []string{"w1", "w2"} {
		h := top.Hosts[slot]
		require.Equal(t, "WorkerPool", h.Resource)
		require.Contains(t, h.UserData, "StackResourceDetail.ResourceStatus")
		require.Contains(t, h.Metadata.Files["/etc/relais/node.env"].Content, "NODE_PRIVATE=auto")
		script, err := top.verifyBoot(slot, true)
		require.NoError(t, err)
		require.Contains(t, script, "test -f /var/lib/rehearsal/closed-signal-refused")
		require.Contains(t, script, "test -f /var/lib/rehearsal/group-state-read")
		require.Contains(t, script, "systemctl is-active --quiet 'relais-worker.service'")
		require.Contains(t, script, "test -x '/opt/relais/bin/relais-worker'")
		require.Contains(t, script, "test -x /opt/relais/bin/relais-compat")
	}
}

func TestWorkerReleaseUsesArchiveHTTPContract(t *testing.T) {
	for _, manifest := range []string{`{"private_http_contract":15}`, `{}`} {
		require.ErrorIs(t, checkWorkerRelease([]byte(manifest)), ErrReleaseLacksControlReceipts)
	}
	for _, manifest := range []string{`{"private_http_contract":16}`, `{"private_http_contract":17}`} {
		require.NoError(t, checkWorkerRelease([]byte(manifest)))
	}
	err := checkWorkerRelease([]byte(`{"private_http_contract":16`))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrReleaseLacksControlReceipts)
}

func TestWorkerCredentialDeliveryFromPinnedBoot(t *testing.T) {
	top, err := loadTemplateAt(t.Context(), "../..", workerTemplateCommit, fixtureConfig())
	require.NoError(t, err)
	files, err := top.Bundle("w1")
	require.NoError(t, err)
	dir := t.TempDir()
	files["aws"] = files["template-read"]
	files["prepare.py"] = []byte(top.Common.Files["/opt/relais/boot/prepare.py"].Content)
	files["node.json"] = []byte(top.Hosts["w1"].Metadata.Files["/etc/relais/node.json"].Content)
	require.NoError(t, writeFiles(dir, files))
	require.NoError(t, os.Chmod(filepath.Join(dir, "aws"), 0700))
	for _, available := range []bool{true, false} {
		if !available {
			require.NoError(t, os.Remove(filepath.Join(dir, "secrets", "WorkerCredential")))
		}
		cmd := exec.CommandContext(t.Context(), "python3", "prepare.py", "node.json", "run")
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
		raw, runErr := cmd.CombinedOutput()
		_, statErr := os.Stat(filepath.Join(dir, "run", "worker.env"))
		message := "role secrets prepared\n"
		if available {
			require.NoError(t, runErr)
			require.NoError(t, statErr)
		} else {
			require.Error(t, runErr)
			require.ErrorIs(t, statErr, os.ErrNotExist)
			message = "secret preparation failed; start refused\n"
		}
		if string(raw) != message {
			t.Fatal("credential preparation emitted unexpected output")
		}
	}
}

func TestWorkerReleaseReadFailurePreservesPlannedRows(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, SaveWorkerReleaseReadFailure(dir, workerTemplateCommit, "orderly", "123-1"))
	raw, err := os.ReadFile(filepath.Join(dir, "report.json"))
	require.NoError(t, err)
	var report workerReport
	require.NoError(t, json.Unmarshal(raw, &report))
	require.False(t, report.Passed)
	require.Equal(t, "release-read-failed", report.Cause)
	require.Len(t, report.Result.Cases, 2)
	for i, c := range report.Result.Cases {
		require.Len(t, c.Calls, 3-i)
		for _, call := range c.Calls {
			// Release preparation failed before all six build digests were known.
			require.Equal(t, "inconclusive", call.Outcome)
		}
	}
}

func TestWorkerRehearsalDeadlineSavesRefusal(t *testing.T) {
	for _, scope := range []string{"rehearsal budget", "earlier caller deadline"} {
		t.Run(scope, func(t *testing.T) {
			cfg := RehearseConfig{Checkout: t.TempDir(), Output: t.TempDir(), Commit: workerTemplateCommit}
			var err error
			if scope == "rehearsal budget" {
				err = rehearseWorkersWithin(context.Background(), cfg, "orderly", "123-1", 0)
			} else {
				ctx, cancel := context.WithTimeout(t.Context(), 0)
				defer cancel()
				err = RehearseWorkers(ctx, cfg, "orderly", "123-1")
			}
			require.ErrorIs(t, err, context.DeadlineExceeded)
			raw, err := os.ReadFile(filepath.Join(cfg.Output, "report.json"))
			require.NoError(t, err)
			var report workerReport
			require.NoError(t, json.Unmarshal(raw, &report))
			require.Equal(t, "worker-rehearsal-deadline", report.Cause)
			require.False(t, report.Passed)
			require.Len(t, report.Result.Cases, 2)
		})
	}
}

func TestWorkerWorkflowAndPublicReport(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/operator-rehearsal.yml")
	require.NoError(t, err)
	var wf struct {
		Jobs map[string]struct {
			Runner   string `yaml:"runs-on"`
			Timeout  int    `yaml:"timeout-minutes"`
			Strategy struct{ Matrix struct{ Shutdown string } }
			Steps    []struct {
				Uses, Run string
				Timeout   int `yaml:"timeout-minutes"`
				With      map[string]string
				Env       map[string]string
			}
		}
	}
	// Read only the W job, since other jobs use non-string action inputs.
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	require.NoError(t, doc.Decode(&wf))
	job := wf.Jobs["part-w"]
	require.Equal(t, "ubuntu-24.04", job.Runner)
	require.Equal(t, `${{ fromJSON(inputs.part_w_omit_echo && '["orderly"]' || '["orderly","abrupt"]') }}`, job.Strategy.Matrix.Shutdown)
	var artifacts []string
	limits := map[string]int{}
	for _, step := range job.Steps {
		switch {
		case step.Uses == "./.github/actions/ubuntu-packages":
			limits["packages"] = step.Timeout
		case strings.Contains(step.Run, "go build"):
			limits["build"] = step.Timeout
		case strings.Contains(step.Run, "-prepare-only"):
			limits["prepare"] = step.Timeout
		case strings.Contains(step.Run, "-prepared"):
			limits["rehearse"] = step.Timeout
		}
		if strings.HasPrefix(step.Uses, "actions/upload-artifact@") {
			artifacts = append(artifacts, strings.Fields(step.With["path"])...)
		}
		if len(step.Env) > 0 {
			require.Contains(t, step.Run, "-prepare-only")
		}
	}
	require.Equal(t, map[string]int{"packages": 10, "build": 10, "prepare": 5, "rehearse": 80}, limits)
	require.Equal(t, 72*time.Minute, workerRehearsalBudget)
	require.Greater(t, time.Duration(limits["rehearse"])*time.Minute, workerRehearsalBudget+3*time.Minute)
	require.Greater(t, job.Timeout, limits["packages"]+limits["build"]+limits["prepare"]+limits["rehearse"])
	require.Equal(t, []string{"runtime/part-w-report/report.json", "runtime/part-w-report/trace.json.gz", "runtime/part-w-report/trace-manifest.json"}, artifacts)
	sentinel := "private-proof-fixture"
	input := j.Input{Run: sentinel}
	input.A.Binding.Generation = sentinel
	input.A.Expected = []j.CallID{{Session: sentinel, Peer: sentinel}}
	input.A.Admission.AnsweredChallenge = sentinel
	encoded, err := json.Marshal(workerReport{ProviderEvents: "simulated-local-group", Result: j.Judge(input)})
	require.NoError(t, err)
	require.False(t, bytes.Contains(encoded, []byte(sentinel)))
	require.False(t, workerRunPassed(j.Judge(input), "abrupt"))
	require.False(t, slices.Contains(artifacts, "runtime/part-w-report"))
}

func TestWorkerReportRefusesLiveCredentialAndChallenge(t *testing.T) {
	for _, sensitive := range []string{"private-deployment-credential", "private-challenge-digest"} {
		dir := t.TempDir()
		report := workerReport{Cause: sensitive}
		err := report.save(dir, []string{"private-deployment-credential", "private-challenge-digest"})
		require.EqualError(t, err, "private-worker-report")
		_, err = os.Stat(filepath.Join(dir, "report.json"))
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestWorkerConsentExportsUnansweredWrites(t *testing.T) {
	const offset = 5 * time.Second
	h := callharness.MediaHistory{FirstConsent: time.Second, LastConsent: 9 * time.Second, Requests: 6, Answers: 5, Unanswered: []callharness.ConsentSend{{Start: 3 * time.Second, End: 3*time.Second + 1}}}
	require.Equal(t, &j.Consent{First: 6 * time.Second, Last: 14 * time.Second, Requests: 6, Answers: 5, Unanswered: []j.ConsentSend{{Start: 8 * time.Second, End: 8*time.Second + 1}}}, workerConsent(h, offset))

	h.UnansweredIncomplete = true
	require.True(t, workerConsent(h, offset).Incomplete, "recorder loss")
	h.UnansweredIncomplete = false
	h.Unanswered = make([]callharness.ConsentSend, j.MaxUnanswered+1)
	c := workerConsent(h, offset)
	require.True(t, c.Incomplete)
	require.Len(t, c.Unanswered, j.MaxUnanswered)
	h.Unanswered = h.Unanswered[:j.MaxUnanswered]
	require.False(t, workerConsent(h, offset).Incomplete)
}
