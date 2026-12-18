package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The resilience signaling host installs only relais-signal, so it carries
// the support-bundle subcommand too.
func TestSupportBundleSubcommandReadsLocalState(t *testing.T) {
	var out strings.Builder
	require.ErrorContains(t, supportBundle([]string{"-state", t.TempDir()}, &out), "written by start.sh")
	require.ErrorContains(t, supportBundle([]string{"extra"}, &out), "positional")
}
