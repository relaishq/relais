//go:build turnspike

// Command turn-provider-check measures a bounded, operator-run carrier trial.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
)

func run(args []string, w io.Writer) error {
	flags := flag.NewFlagSet("turn-provider-check", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	keyFile := flags.String("provider-env", "", "provider key file")
	out := flags.String("out", "", "new private JSON report path")
	base := flags.String("provider-base", cloudflare, "provider origin (loopback HTTP for a local fixture)")
	chrome := flags.String("chrome", "", "optional Chrome/Chromium executable")
	const allParts = "cold,change,expiry,revoke,chrome,ipv6"
	only := flags.String("only", allParts, "comma-separated probes to run")
	expiryTTL := flags.Int("expiry-ttl", 120, "requested expiry probe TTL in seconds (1–300)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(w)
			flags.PrintDefaults()
			return nil
		}
		return errors.New("invalid flags: specify -provider-env and -out")
	}
	validParts := strings.Split(allParts, ",")
	parts := strings.Split(*only, ",")
	if *expiryTTL < 1 || *expiryTTL > 300 {
		return errors.New("-expiry-ttl must be between 1 and 300 seconds")
	}
	for i, part := range parts {
		if !slices.Contains(validParts, part) || slices.Contains(parts[:i], part) {
			return errors.New("-only requires distinct names from " + allParts)
		}
	}
	if *keyFile == "" || *out == "" || flags.NArg() != 0 {
		return errors.New("-provider-env and -out are required")
	}
	if _, ci := os.LookupEnv("CI"); ci && *base == cloudflare {
		return errors.New("real-provider runs require an operator shell outside CI")
	}
	p, err := loadProvider(*base, *keyFile)
	if err != nil {
		return err
	}
	dir := filepath.Dir(*out)
	if os.MkdirAll(dir, 0700) != nil {
		return errors.New("cannot create state directory")
	}
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("cannot create a new report file")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	r := measure(ctx, p, dir, *chrome, parts, *expiryTTL)
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	writeErr := enc.Encode(r)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		return errors.New("cannot write report")
	}
	return r.summary(w, ctx.Err())
}

func (r report) summary(w io.Writer, interrupted error) error {
	parts := r.Selected
	fmt.Fprintf(w, "source: %s\n", r.Source)
	complete := true
	for _, key := range []string{"allocate", "allocate_challenge_rtt", "allocate_authenticated_rtt", "create_permission", "answer_to_first_check", "answer_to_nomination", "answer_to_returned_audio"} {
		s := r.Timings[key]
		if slices.Contains(parts, "cold") && s.N != runs {
			complete = false
		}
		if s.N == 0 {
			if len(r.Trials) > 0 {
				fmt.Fprintf(w, "%s: no samples\n", key)
			}
			continue
		}
		fmt.Fprintf(w, "%s: n=%d p50=%.2f ms max=%.2f ms\n", key, s.N, s.P50, s.Max)
	}
	if slices.Contains(parts, "change") {
		fmt.Fprintf(w, "change: %s\n", r.Change)
	}
	if slices.Contains(parts, "chrome") {
		fmt.Fprintf(w, "Chrome: %s\n", r.Chrome)
	}
	for _, item := range []struct {
		name  string
		probe lifecycle
	}{{"expiry", r.Expiry}, {"revoke", r.Revoke}} {
		if !slices.Contains(parts, item.name) {
			continue
		}
		audio := "unobserved"
		if v := item.probe.Audio; v != nil {
			audio = fmt.Sprintf("%d matched frames in %.0f ms", v.Matched, v.DurationMS)
		}
		fmt.Fprintf(w, "%s: live=%s permission=%q fresh=%q http=%d error=%q\n", item.name, audio, item.probe.Permission, item.probe.Fresh, item.probe.HTTP, item.probe.Error)
	}
	if slices.Contains(parts, "ipv6") {
		fmt.Fprintf(w, "IPv6: status=%q control=%q relay=%q error=%q\n", r.IPv6.Status, r.IPv6.Control, r.IPv6.Relayed, r.IPv6.Error)
	}
	for _, m := range r.Diagnostics.Mints {
		if m.HTTP >= 400 {
			fmt.Fprintf(w, "%s mint: HTTP %d TTL %ds code=%q message=%q\n", m.Probe, m.HTTP, m.TTL, m.ProviderCode, m.ProviderMessage)
		}
	}
	if !complete || interrupted != nil || slices.Contains(parts, "chrome") && r.Chrome != chromeOK || r.IPv6.Error != "" {
		return errors.New("partial measurements recorded")
	}
	for _, t := range r.Trials {
		if t.Error != "" {
			return errors.New("partial measurements recorded")
		}
	}
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
