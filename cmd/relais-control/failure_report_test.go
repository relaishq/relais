package main

import (
	"flag"
	"testing"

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
