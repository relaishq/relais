// Command worker-replacement-judge replays one versioned evidence document
// from standard input and writes the case and call rows to standard output.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/relaishq/relais/internal/operatorevidence/workerjudge"
	"github.com/relaishq/relais/pkg/operator"
)

func run(r io.Reader, w io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(r, operator.MaxBlobBytes+1))
	if err != nil {
		return err
	}
	in, err := workerjudge.DecodeInput(raw)
	if err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(workerjudge.Judge(in))
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
