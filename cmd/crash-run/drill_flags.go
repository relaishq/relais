package main

import (
	"flag"
	"fmt"
	"slices"
	"time"
)

// maxReplenishAfter keeps both relay faults, about 25 s of drill before the
// observation, inside the caller's two-minute recording history. Grading also
// requires retained pre-fault media on every track.
const maxReplenishAfter = 90 * time.Second

// validateDrillFlags refuses any flag outside a standalone drill's own set.
func validateDrillFlags(flags *flag.FlagSet, mode string, allowed ...string) error {
	var err error
	flags.Visit(func(f *flag.Flag) {
		if f.Name != mode && !slices.Contains(allowed, f.Name) {
			err = fmt.Errorf("%s cannot combine with -%s", mode, f.Name)
		}
	})
	return err
}

func validateWorkerRestartFlags(flags *flag.FlagSet) error {
	return validateDrillFlags(flags, "worker-restart", "runs", "after", "bin", "redis", "redis-server")
}

func validateModelBridgeFlags(flags *flag.FlagSet) error {
	return validateDrillFlags(flags, "model-bridge", "runs", "after", "bin", "redis", "redis-server")
}

func validateRelayReplenishFlags(flags *flag.FlagSet) error {
	return validateDrillFlags(flags, "relay-replenish", "relay-units", "runs", "after", "bin", "redis", "redis-server", "verbose")
}
