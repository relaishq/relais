package main

import (
	"bytes"
	"flag"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/failurereport"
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

func setProject(t *testing.T, address string) {
	t.Helper()
	saved := failurereport.Project
	failurereport.Project = address
	t.Cleanup(func() { failurereport.Project = saved })
}

// Only a release build has a project address, so only it sends by default.
func TestFailureReportDefault(t *testing.T) {
	require.Equal(t, "log", defaultFailureReport(), "a build from source keeps its reports")
	setProject(t, "https://project.example/v1")
	require.Equal(t, "https://project.example/v1", defaultFailureReport())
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
	const project = "https://project.example/v1"
	setProject(t, project)
	for _, tc := range []struct{ destination, offFile, mode, state string }{
		{"off", offFile, "off", "off"},
		{"log", offFile, "log", "on"},
		{"https://collector.example/reports", offFile, "log+endpoint", "on"},
		{project, offFile, "log+project", "on"},
		{"log", paused, "log", "paused"},
		{"https://collector.example/reports", paused, "log+endpoint", "paused"},
		{project, paused, "log+project", "paused"},
	} {
		logged.Reset()
		_, err := newFailureReporter(tc.destination, tc.offFile)
		require.NoError(t, err)
		line := strings.TrimSpace(logged.String())
		mode, state, ok := supportbundle.ReporterState(line)
		require.True(t, ok, line)
		require.Equal(t, []string{tc.mode, tc.state}, []string{mode, state}, line)
		require.NotContains(t, line, "collector.example", "the startup line never names the operator's endpoint")
		require.Equal(t, tc.destination == project, strings.Contains(line, project), "it names the project's: %s", line)
	}
}

func TestSupportBundleSubcommandRunsBeforeControlFlags(t *testing.T) {
	savedArgs, savedFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = savedArgs, savedFlags })
	os.Args = []string{"relais-control", "support-bundle", "-state", t.TempDir()}
	require.ErrorContains(t, run(), "written by start.sh", "the subcommand runs before control's own flags")
}

// The documented support-bundle entrypoint keeps exact-value redaction for a
// key in its environment, and the programs it runs never see that key.
func TestSupportBundleRedactsAndWithholdsEnvironmentSecrets(t *testing.T) {
	const key = "sk-canary-control-bundle-4d81e2"
	savedArgs, savedFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = savedArgs, savedFlags })
	t.Setenv("RELAIS_MODEL_API_KEY", key)
	state := t.TempDir()
	for _, dir := range []string{"logs", "secrets", "bin"} {
		require.NoError(t, os.Mkdir(filepath.Join(state, dir), 0o700))
	}
	for name, value := range map[string]string{"sessionstore.key": "store-secret", "worker.credential": "worker-secret", "signal.token": "signal-secret"} {
		require.NoError(t, os.WriteFile(filepath.Join(state, "secrets", name), []byte(value), 0o600))
	}
	// An unlabeled key: only its exact value identifies it.
	require.NoError(t, os.WriteFile(filepath.Join(state, "logs", "control.log"), []byte("vendor said "+key+" during setup\n"), 0o600))
	probeEnv := filepath.Join(state, "probe.env")
	require.NoError(t, os.WriteFile(filepath.Join(state, "bin", "relais-relay"), []byte("#!/bin/sh\nenv > '"+probeEnv+"'\necho relais-relay version=probe\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(state, "config"), []byte("port_base=25700\nbin="+filepath.Join(state, "bin")+"\n"), 0o600))
	out := filepath.Join(state, "bundle.txt")
	os.Args = []string{"relais-control", "support-bundle", "-state", state, "-control", "http://127.0.0.1:9", "-o", out}
	require.NoError(t, run())
	bundle, err := os.ReadFile(out)
	require.NoError(t, err)
	require.True(t, strings.Contains(string(bundle), "vendor said"), "precondition: the bundle holds the log")
	require.True(t, strings.Contains(string(bundle), "relais-relay version=probe"), "precondition: the bundle ran the probe")
	require.False(t, strings.Contains(string(bundle), key), "the key's value is removed from the bundle")
	env, err := os.ReadFile(probeEnv)
	require.NoError(t, err)
	require.False(t, strings.Contains(string(env), key), "the bundle's child never sees the key")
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
