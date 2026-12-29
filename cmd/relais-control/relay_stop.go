package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"

	"github.com/relaishq/relais/internal/processrun"
	"github.com/relaishq/relais/internal/relayruntime"
)

// The runtime supplies the inventory separately from the retirement request.
// A caller cannot narrow the configured roster in a request or retry.
func runRelayStop(args []string, in io.Reader, out io.Writer) error {
	flags := flag.NewFlagSet("relais-control stop-relay-slot", flag.ContinueOnError)
	var config processrun.StoreConfig
	config.ConnectionFlags(flags)
	inventory := flags.String("inventory", "", "runtime-owned JSON array of all configured members of this slot")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *inventory == "" {
		return errors.New("stop-relay-slot requires -inventory and a stop plan on stdin")
	}
	var plan relayruntime.Slot
	if err := readStopJSON(in, &plan); err != nil {
		return err
	}
	f, err := os.Open(*inventory)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := readStopJSON(f, &plan.Members); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), relayruntime.StopLimit)
	defer cancel()
	s, err := config.OpenOwners(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	receipts, err := relayruntime.StopSlot(ctx, s, plan)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(receipts)
}

// runIdleRelayStop is the relay host's fixed stop unit. It runs beside the slot
// members, with their user and no snapshot key, while a generation is desired.
func runIdleRelayStop(args []string) error {
	flags := flag.NewFlagSet("relais-control idle-relay-stop", flag.ContinueOnError)
	var config processrun.StoreConfig
	config.ConnectionFlags(flags)
	slot := flags.String("slot", "default", "relay lease key shared by the slot members")
	var members workers
	flags.Var(&members, "member", "absolute runtime socket path of a configured slot member (repeat for every member)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *slot == "" || len(members) == 0 {
		return errors.New("idle-relay-stop requires -slot and a -member for every configured slot member")
	}
	ctx, cancel := processrun.Context()
	defer cancel()
	s, err := config.OpenOwners(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	relayruntime.Retire(ctx, s, *slot, members)
	return nil
}

func readStopJSON(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("expected a single relay runtime document")
	}
	return nil
}
