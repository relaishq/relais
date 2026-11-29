package operatorrehearsal

import (
	"testing"

	"github.com/relaishq/relais/pkg/operator"
	"github.com/stretchr/testify/require"
)

// The two existing jobs keep their independent deployment pins and verdict
// rules when a third deployment profile is selected by the workflow.
func TestExistingRehearsalProfilesBeforeWorkerLoss(t *testing.T) {
	require.Equal(t, "d6e8e00071e081343c2593f5a5cd8b2e67aae9fc", (RehearseConfig{}).templatePin().SourceCommit)
	require.Equal(t, operator.Identity{
		SourceCommit: "f9c037c8e99bb5225e809a31340910bfb419841e",
		SHA256:       "917ef28f497788a4ad8fb87a3fd9da1b7256e937451dc9925ff478e674953543",
	}, (RehearseConfig{PartR: true}).templatePin())
	require.Equal(t, "85a6ebc154feadd1db6a9c74eafd3ad84b09aea3", relayLossPin().Commit)
	require.Equal(t, "d3b5fc74af1f1d5d470d824c996e55970894f96bec06e372562d565069f4a4c4", relayLossPin().ArchiveSHA256)
	for _, report := range []Report{passingReport(), passingPartRReport()} {
		report.Evaluate()
		require.Equal(t, operator.Passed, report.Verdict)
		report.Cleanup = false
		report.Evaluate()
		require.Equal(t, operator.Failure, report.Verdict)
	}
}
