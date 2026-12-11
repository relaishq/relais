package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"time"

	"github.com/relaishq/relais/internal/processrun"
)

func runUsage(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("relais-control usage", flag.ContinueOnError)
	var config processrun.StoreConfig
	config.ConnectionFlags(flags)
	durable := flags.Bool("durable-store", false, "assert that all acknowledged writes have survived since the deployment's usage origin")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage does not accept positional arguments")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report, err := config.UsagePeak(ctx, *durable)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}
