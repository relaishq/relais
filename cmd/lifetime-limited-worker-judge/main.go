// Command lifetime-limited-worker-judge reads one lifetime-limited worker evidence file
// (or standard input with "-") and writes the replayed rows as JSON.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/relaishq/relais/internal/operatorevidence/lifetimejudge"
	"github.com/relaishq/relais/pkg/operator"
)

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: lifetime-limited-worker-judge <evidence.json | ->")
	}
	if args[0] != "-" {
		f, err := os.Open(args[0])
		if err != nil {
			return err
		}
		defer f.Close()
		stdin = f
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, operator.MaxBlobBytes+1))
	if err != nil {
		return err
	}
	in, err := lifetimejudge.DecodeInput(raw)
	if err != nil {
		return err
	}
	out, err := lifetimejudge.Judge(in)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(out)
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
