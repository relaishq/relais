package main

import (
	"flag"
	"fmt"
	"slices"
)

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

func validateRelayReplenishFlags(flags *flag.FlagSet) error {
	return validateDrillFlags(flags, "relay-replenish", "runs", "after", "bin", "redis", "redis-server", "verbose")
}
