package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSupportBundleSubcommandRunsBeforeRelayFlags(t *testing.T) {
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	os.Args = []string{"relais-relay", "support-bundle", "-state", t.TempDir()}
	require.ErrorContains(t, run(), "written by start.sh")
}
