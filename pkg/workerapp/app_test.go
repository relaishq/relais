package workerapp

import (
	"context"
	"flag"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunReturnsFlagErrorsWithoutExiting(t *testing.T) {
	// Repeated calls must not register flags on the process-global FlagSet.
	for range 2 {
		require.ErrorIs(t, Run(context.Background(), []string{"-h"}, Options{}), flag.ErrHelp)
		require.ErrorContains(t, Run(context.Background(), []string{"-unknown-worker-flag"}, Options{}), "flag provided but not defined")
		require.NoError(t, Run(context.Background(), []string{"-version"}, Options{}))
	}
}

func TestRunWritesSupportBundleInsteadOfStartingWorker(t *testing.T) {
	err := Run(context.Background(), []string{"support-bundle", "-state", t.TempDir()}, Options{})
	require.ErrorContains(t, err, "written by start.sh")
	require.NoError(t, Run(context.Background(), []string{"support-bundle", "-h"}, Options{}))
}
