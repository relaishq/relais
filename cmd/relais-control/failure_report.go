package main

import (
	"flag"
	"log"

	"github.com/relaishq/relais/internal/failurereport"
)

// defaultFailureReport is the project collector in a release build, and this
// host's log in every other build.
func defaultFailureReport() string {
	if failurereport.Project != "" {
		return failurereport.Project
	}
	return "log"
}

// newFailureReporter returns nil for "off". "log" keeps reports on this host,
// in control's log; a URL gets a copy of each one.
func newFailureReporter(destination, offFile string) (*failurereport.Reporter, error) {
	config := failurereport.Config{OffFile: offFile}
	where := "one failure-report log line per failure class"
	switch destination {
	case "off":
		log.Print("failure reporting off")
		return nil, nil
	case "log":
	default:
		if err := validateEndpoint("-failure-report", destination); err != nil {
			return nil, err
		}
		config.Endpoint = destination
		if destination == failurereport.Project {
			where += ", also sent to the Relais project at " + destination
		} else {
			where += ", also sent to the -failure-report endpoint"
		}
	}
	r := failurereport.New(config)
	if r.Off() {
		log.Printf("failure reporting paused: %s exists; delete it to resume (%s; versions, class, timing and a random number per start only)", offFile, where)
	} else {
		log.Printf("failure reporting on: %s (versions, class, timing and a random number per start only); create %s to stop it without a restart", where, offFile)
	}
	return r, nil
}

func flagSet(flags *flag.FlagSet, name string) bool {
	set := false
	flags.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}
