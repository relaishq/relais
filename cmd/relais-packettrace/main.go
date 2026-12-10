// relais-packettrace analyzes a worker rehearsal trace offline.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/relaishq/relais/internal/packettrace"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "packet-trace-command-failed")
		os.Exit(1)
	}
}
func run(args []string, out io.Writer) error {
	if len(args) != 2 || args[0] != "analyze" {
		return errors.New("expected analyze <trace.json.gz>")
	}
	f, err := os.Open(args[1])
	if err != nil {
		return err
	}
	defer f.Close()
	a, err := packettrace.Read(f)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(packettrace.Analyze(a))
}
