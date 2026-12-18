package main

import (
	"log"

	"github.com/relaishq/relais/internal/failurereport"
)

// newFailureReporter returns nil for "off". "log" keeps reports on this host,
// in control's log; a URL sends them there. Nothing is sent to the project
// until it publishes a collector and the operator names it here.
func newFailureReporter(destination, offFile string) (*failurereport.Reporter, error) {
	config := failurereport.Config{OffFile: offFile}
	switch destination {
	case "off":
		log.Print("failure reporting off")
		return nil, nil
	case "log":
		log.Printf("failure reporting on: one failure-report log line per failure class (versions, class, timing only); create %s to stop it without a restart", offFile)
	default:
		if err := validateEndpoint("-failure-report", destination); err != nil {
			return nil, err
		}
		config.Endpoint = destination
		log.Printf("failure reporting on: sent to the -failure-report endpoint (versions, class, timing only); create %s to stop it without a restart", offFile)
	}
	return failurereport.New(config), nil
}
