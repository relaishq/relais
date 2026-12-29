package main

import (
	"errors"
	"flag"
	"time"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/internal/processrun"
)

// runIdleHost supervises the fixed member units of a media host that can be
// off. Activation, on the ingress host, starts the host itself.
func runIdleHost(args []string) error {
	flags := flag.NewFlagSet("relais-control idle-host", flag.ContinueOnError)
	var config processrun.StoreConfig
	config.ConnectionFlags(flags)
	var names, relays, relayStops workers
	flags.Var(&names, "idle-worker", "local relais-worker@NAME.service to start for a generation (repeat per worker)")
	flags.Var(&relays, "idle-relay", "local relais-relay@NAME.service slot member to start for a generation (repeat per member)")
	flags.Var(&relayStops, "idle-relay-stop", "local relais-relay-stop@SLOT.service to start for a generation (repeat per slot)")
	linger := flags.Duration("linger", 10*time.Minute, "time without a generation before relais-poweroff.service starts")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || len(names) == 0 || len(relays) == 0 || len(relayStops) == 0 || *linger <= 0 {
		return errors.New("idle-host requires at least one -idle-relay, one -idle-relay-stop, one -idle-worker and a positive -linger")
	}
	driver, err := activation.NewLocalDriver(names, relays, relayStops, nil)
	if err != nil {
		return err
	}
	ctx, cancel := processrun.Context()
	defer cancel()
	store, err := config.OpenOwners(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	activation.SuperviseHost(ctx, store, driver, *linger)
	return nil
}
