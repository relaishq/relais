package operatorrehearsal

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Exercise the hosted output filter, substituting only the binary, sudo and
// checksum check. No privileged commands or container processes are needed.
func TestWorkerWorkflowRejectsPrivateOutput(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/operator-rehearsal.yml")
	require.NoError(t, err)
	var workflow struct {
		Jobs map[string]struct{ Steps []struct{ Run string } }
	}
	require.NoError(t, yaml.Unmarshal(raw, &workflow))
	var step string
	for _, s := range workflow.Jobs["part-w"].Steps {
		if strings.Contains(s.Run, "-prepared") {
			step = strings.NewReplacer("${{ matrix.shutdown }}", "abrupt", "${{ inputs.part_w_omit_echo }}", "false").Replace(s.Run)
		}
	}
	require.NotEmpty(t, step)
	for _, tc := range []struct {
		name, captured, status, public string
		noReport                       bool
	}{
		{"quiet pass", "", "0", "", false},
		{"allowed codes", "release-lacks-control-receipts\nworker-rehearsal-incomplete\n", "1", "control-receipts\nrelease-lacks-control-receipts\n", false},
		{"stray on pass", "private-fixture\n", "0", "unexpected-private-output\n", false},
		{"stray on refusal", "worker-rehearsal-incomplete\nprivate-fixture\n", "1", "unexpected-private-output\n", false},
		{"stray without report", "private-fixture\n", "1", "unexpected-private-output\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			report := filepath.Join(dir, "runtime", "part-w-report", "report.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(report), 0700))
			initial := workerReport{Passed: tc.status == "0", Cleanup: true, Stage: "worker-procedure"}
			if !initial.Passed {
				initial.Stage, initial.Cause = "control-receipts", "release-lacks-control-receipts"
			}
			if !tc.noReport {
				require.NoError(t, initial.save(filepath.Dir(report), nil))
			}
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", `
sha256sum() { :; }
sudo() {
  shift
  if [[ "$1" == ./bin/relais-gates ]]; then
    if [[ "$FIXTURE_STATUS" == 0 ]]; then
      printf '%s' "$FIXTURE_OUTPUT"
    else
      printf '%s' "$FIXTURE_OUTPUT" >&2
    fi
    return "$FIXTURE_STATUS"
  fi
  "$@"
}
`+step)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "FIXTURE_OUTPUT="+tc.captured, "FIXTURE_STATUS="+tc.status, "RUNNER_TEMP="+dir)
			out, err := cmd.CombinedOutput()
			require.Equal(t, tc.public, string(out))
			require.Equal(t, tc.public == "", err == nil)
			if tc.noReport {
				require.NoFileExists(t, report)
				require.NoFileExists(t, report+".tmp")
				return
			}
			saved, err := os.ReadFile(report)
			require.NoError(t, err)
			require.NotContains(t, string(saved), "private-fixture")
			var got workerReport
			require.NoError(t, json.Unmarshal(saved, &got))
			if tc.public == "unexpected-private-output\n" {
				require.False(t, got.Passed)
				require.Equal(t, "unexpected-private-output", got.OutputFailure)
			} else {
				require.Equal(t, initial.Passed, got.Passed)
				require.Empty(t, got.OutputFailure)
			}
			require.True(t, got.Cleanup)
			require.Equal(t, initial.Cause, got.Cause)
		})
	}
}
