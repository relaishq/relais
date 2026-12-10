package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/relaishq/relais/internal/operatorgates"
	"github.com/relaishq/relais/internal/operatorgates/artifacts"
	"github.com/relaishq/relais/internal/operatorrehearsal"
)

var prepareReleases = operatorrehearsal.PrepareReleases
var prepareRelayLossRelease = operatorrehearsal.PrepareRelayLossRelease

func rehearse(args []string) int {
	return rehearseWithReadiness(args, operatorgates.CheckReadiness, os.Stderr)
}

func rehearseWithReadiness(args []string, check func() error, diagnostics io.Writer) int {
	flags := flag.NewFlagSet("rehearse", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	checkout := flags.String("checkout", ".", "public source checkout")
	assets := flags.String("assets", "runtime/operator-releases", "verified release directory")
	output := flags.String("output", "runtime/operator-report", "sanitized output directory")
	compiler := flags.String("go", "go", "Go 1.27.4 executable")
	redis := flags.String("redis-server", "redis-server", "Redis executable for the isolated relay-host-loss drill")
	commit := flags.String("commit", "", "full tested commit (PR merge ref when applicable)")
	head := flags.String("head-commit", "", "PR head commit, separately from tested merge commit")
	event := flags.String("event", "local", "workflow event")
	partR := flags.Bool("part-r", false, "rehearse part R alone with published v0.4.1 servers and both relay hosts")
	partW := flags.String("part-w", "", "run the worker rehearsal with orderly or abrupt zone-return shutdown")
	trace := flags.Bool("trace-workers", false, "collect bounded worker rehearsal packet headers")
	inject := flags.Bool("omit-echo", false, "non-qualifying single-echo diagnostic")
	execution := flags.String("execution", "", "workflow run ID and attempt")
	prepare := flags.Bool("prepare-only", false, "read and verify fixed releases, then exit")
	prepared := flags.Bool("prepared", false, "use releases from the separate release-read stage")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return 2
	}
	if (*trace || *inject) && *partW == "" || *inject && !*trace {
		return 2
	}
	if *partW != "" && (*partR || (*partW != "orderly" && *partW != "abrupt")) {
		return 2
	}
	if err := check(); err != nil {
		fmt.Fprintln(diagnostics, err)
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	token := os.Getenv("RELAIS_RELEASE_TOKEN")
	_ = os.Unsetenv("RELAIS_RELEASE_TOKEN")
	abs := func(s string) string {
		v, e := filepath.Abs(s)
		if e != nil {
			return ""
		}
		return v
	}
	if *prepare || !*prepared {
		prepareRelease := prepareReleases
		if *partW != "" {
			prepareRelease = operatorrehearsal.PrepareWorkerRelease
		}
		if *partR {
			prepareRelease = prepareRelayLossRelease
		}
		if e := prepareRelease(ctx, abs(*assets), token); e != nil {
			// Print and save only the public refusal code, never free-form error text.
			code := "unclassified"
			var refusal *artifacts.Refusal
			if errors.As(e, &refusal) {
				code = refusal.Code
			}
			fmt.Fprintln(diagnostics, "release-read-failed")
			fmt.Fprintln(diagnostics, "release-refusal:", operatorrehearsal.PublicCode(code))
			var saveErr error
			if *partW != "" {
				saveErr = operatorrehearsal.SaveWorkerReleaseReadFailure(abs(*output), *commit, *partW, *execution)
			} else if saveErr = os.MkdirAll(abs(*output), 0700); saveErr == nil {
				saveErr = operatorrehearsal.SaveReleaseReadFailure(filepath.Join(abs(*output), "report.json"), code)
			}
			if saveErr != nil {
				fmt.Fprintln(diagnostics, "report-save-failed")
			}
			return 1
		}
	}
	if *prepare {
		return 0
	}
	if *partW != "" {
		err := operatorrehearsal.RehearseWorkers(ctx, operatorrehearsal.RehearseConfig{TraceWorkers: *trace, InjectEcho: *inject, Checkout: abs(*checkout), Assets: abs(*assets), Output: abs(*output), Commit: *commit}, *partW, *execution)
		if err != nil {
			if errors.Is(err, operatorrehearsal.ErrReleaseLacksControlReceipts) {
				fmt.Fprintln(diagnostics, "release-lacks-control-receipts")
			} else {
				fmt.Fprintln(diagnostics, "worker-rehearsal-incomplete")
			}
			return 1
		}
		return 0
	}
	executable, e := exec.LookPath(*compiler)
	if e != nil {
		fmt.Fprintln(diagnostics, "compiler-unavailable")
		return 1
	}
	r, e := operatorrehearsal.Rehearse(ctx, operatorrehearsal.RehearseConfig{PartR: *partR, Checkout: abs(*checkout), Assets: abs(*assets), Output: abs(*output), GoExecutable: abs(executable), RedisExecutable: *redis, Commit: *commit, HeadCommit: *head, Event: *event}, diagnostics)
	if e != nil {
		fmt.Fprintln(diagnostics, "rehearsal-incomplete")
	}
	if writeErr := r.Write(os.Stdout); writeErr != nil {
		fmt.Fprintln(diagnostics, "report refused:", writeErr)
		return 1
	}
	if e != nil || r.Verdict != "passed" {
		return 1
	}
	return 0
}
