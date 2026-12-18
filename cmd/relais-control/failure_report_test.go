package main

import (
	"bytes"
	"flag"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/supportbundle"
	"github.com/stretchr/testify/require"
)

func TestFailureReportDestination(t *testing.T) {
	off, err := newFailureReporter("off", "")
	require.NoError(t, err)
	require.Nil(t, off)
	for _, destination := range []string{"log", "https://collector.example/reports", "http://127.0.0.1:8090/reports"} {
		r, err := newFailureReporter(destination, "")
		require.NoError(t, err, destination)
		require.NotNil(t, r, destination)
	}
	for _, destination := range []string{"", "logs", "http://collector.example/reports", "https://user@collector.example/", "https://collector.example/?token=x"} {
		_, err := newFailureReporter(destination, "")
		require.ErrorContains(t, err, "-failure-report", destination)
	}
}

// An explicit -failure-report= must not fall through to the environment.
func TestFailureReportExplicitEmptyIsSet(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	flags.String("failure-report", "", "")
	require.False(t, flagSet(flags, "failure-report"))
	require.NoError(t, flags.Parse([]string{"-failure-report="}))
	require.True(t, flagSet(flags, "failure-report"))
}

// The support bundle reads the reporter mode from control's startup line.
func TestSupportBundleReadsEveryReporterStartupLine(t *testing.T) {
	var logged bytes.Buffer
	saved := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(saved) })
	offFile := filepath.Join(t.TempDir(), "off")
	paused := filepath.Join(t.TempDir(), "paused")
	require.NoError(t, os.WriteFile(paused, nil, 0o600))
	for _, tc := range []struct{ destination, offFile, mode, state string }{
		{"off", offFile, "off", "off"},
		{"log", offFile, "log", "on"},
		{"https://collector.example/reports", offFile, "endpoint", "on"},
		{"log", paused, "log", "paused"},
		{"https://collector.example/reports", paused, "endpoint", "paused"},
	} {
		logged.Reset()
		_, err := newFailureReporter(tc.destination, tc.offFile)
		require.NoError(t, err)
		line := strings.TrimSpace(logged.String())
		mode, state, ok := supportbundle.ReporterState(line)
		require.True(t, ok, line)
		require.Equal(t, []string{tc.mode, tc.state}, []string{mode, state}, line)
		require.NotContains(t, line, "collector.example", "the startup line never names the endpoint")
	}
}

func TestSupportBundleSubcommandRunsBeforeControlFlags(t *testing.T) {
	savedArgs, savedFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = savedArgs, savedFlags })
	os.Args = []string{"relais-control", "support-bundle", "-state", t.TempDir()}
	require.ErrorContains(t, run(), "written by start.sh", "the subcommand runs before control's own flags")
}

// The support bundle must know every boolean control flag: otherwise it reads
// the next argument as the flag's value and prints the one after it, which
// may be a secret, as a flag name.
func TestSupportBundleKnowsEveryBooleanControlFlag(t *testing.T) {
	savedArgs, savedFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = savedArgs, savedFlags })
	flag.CommandLine = flag.NewFlagSet("relais-control", flag.ContinueOnError)
	os.Args = []string{"relais-control", "-version"} // declares every flag, then prints the version
	require.NoError(t, run())
	flag.CommandLine.VisitAll(func(f *flag.Flag) {
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			require.True(t, supportbundle.IsBoolFlag(f.Name), "add -%s to supportbundle's boolean flags", f.Name)
		}
	})
}
