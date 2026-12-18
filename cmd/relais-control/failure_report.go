package main

import (
	"flag"
	"log"

	"github.com/relaishq/relais/internal/failurereport"
)

// newFailureReporter returns nil for "off". "log" keeps reports on this host,
// in control's log; a URL sends them there. Nothing is sent to the project
// until it publishes a collector and the operator names it here.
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
		config.Endpoint, where = destination, "sent to the -failure-report endpoint"
	}
	r := failurereport.New(config)
	if r.Off() {
		log.Printf("failure reporting paused: %s exists; delete it to resume (%s; versions, class, timing only)", offFile, where)
	} else {
		log.Printf("failure reporting on: %s (versions, class, timing only); create %s to stop it without a restart", where, offFile)
	}
	return r, nil
}

func flagSet(flags *flag.FlagSet, name string) bool {
	set := false
	flags.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}
