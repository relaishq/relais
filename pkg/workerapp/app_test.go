package workerapp

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/supportbundle"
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

	// Run passes its context through: a canceled run writes no bundle.
	state := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(state, "config"), []byte("bin=/x\n"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(state, "secrets"), 0o700))
	for _, name := range []string{"sessionstore.key", "worker.credential", "signal.token"} {
		require.NoError(t, os.WriteFile(filepath.Join(state, "secrets", name), []byte("secretvalue"), 0o600))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	output := filepath.Join(state, "bundle.txt")
	err = Run(ctx, []string{"support-bundle", "-state", state, "-control", "http://127.0.0.1:1", "-o", output}, Options{})
	require.ErrorIs(t, err, context.Canceled)
	require.NoFileExists(t, output)
}

// The support bundle must know every boolean worker flag: otherwise it reads
// the next argument as the flag's value and prints the one after it, which
// may be a secret, as a flag name.
func TestSupportBundleKnowsEveryBooleanWorkerFlag(t *testing.T) {
	flags, _ := newWorkerFlags(Options{})
	flags.VisitAll(func(f *flag.Flag) {
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			require.True(t, supportbundle.IsBoolFlag(f.Name), "add -%s to supportbundle's boolean flags", f.Name)
		}
	})
}
