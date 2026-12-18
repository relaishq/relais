package main

import (
	"flag"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/supportbundle"
)

func TestSupportBundleSubcommandRunsBeforeRelayFlags(t *testing.T) {
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	os.Args = []string{"relais-relay", "support-bundle", "-state", t.TempDir()}
	require.ErrorContains(t, run(), "written by start.sh")
}

// The support bundle must know every boolean relay flag: otherwise it reads
// the next argument as the flag's value and prints the one after it, which
// may be a secret, as a flag name.
func TestSupportBundleKnowsEveryBooleanRelayFlag(t *testing.T) {
	savedArgs, savedFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = savedArgs, savedFlags })
	flag.CommandLine = flag.NewFlagSet("relais-relay", flag.ContinueOnError)
	os.Args = []string{"relais-relay", "-version"} // declares every flag, then prints the version
	require.NoError(t, runWithLease(nil))
	flag.CommandLine.VisitAll(func(f *flag.Flag) {
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			require.True(t, supportbundle.IsBoolFlag(f.Name), "add -%s to supportbundle's boolean flags", f.Name)
		}
	})
}
