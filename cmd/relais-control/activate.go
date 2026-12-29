package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/internal/httpidle"
	"github.com/relaishq/relais/internal/processrun"
)

// runActivation is a separate process with only the wake credential. The
// service manager supplies the controller's credentials to the launched unit.
func runActivation(args []string) error {
	flags := flag.NewFlagSet("relais-control activate", flag.ContinueOnError)
	var storeConfig processrun.StoreConfig
	storeConfig.ConnectionFlags(flags)
	var names workers
	flags.Var(&names, "idle-worker", "fixed local relais-worker@NAME.service to start on wake (repeat per worker)")
	var relays workers
	flags.Var(&relays, "idle-relay", "local relais-relay@NAME.service slot member to start on wake (repeat per member)")
	var relayStops workers
	flags.Var(&relayStops, "idle-relay-stop", "local relais-relay-stop@SLOT.service to start on wake; it stops the slot members at idle (repeat per slot)")
	host := flags.String("idle-host", "", "local relais-host@NAME.service that starts the media host, requested after control on wake")
	socket := flags.String("socket", "", "Unix socket in a private directory shared with relais-signal")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("activation does not accept positional arguments")
	}
	if storeConfig.Username == "" || storeConfig.Password == "" {
		return errors.New("activation requires the deployment wake-only Redis ACL credential")
	}
	ctx, cancel := processrun.Context()
	defer cancel()
	store, err := storeConfig.OpenWakeIngress(ctx)
	if err != nil {
		return errors.New("activation could not open the wake store; check the Redis address, TLS configuration and wake ACL")
	}
	defer func() { _ = store.Close() }()
	local, err := activation.NewLocalDriver(names, relays, relayStops, store.WorkerLaunchGeneration)
	if err != nil {
		return err
	}
	var driver activation.Driver = local
	if *host != "" {
		if driver, err = activation.WithHost(local, *host); err != nil {
			return err
		}
	}
	handler, stopSupervisor := activation.SupervisedHandler(ctx, store, driver)
	defer stopSupervisor()

	var lastError string
	for ctx.Err() == nil {
		err := serveActivationSocket(ctx, *socket, handler)
		if ctx.Err() != nil {
			break
		}
		if err.Error() != lastError {
			log.Printf("activation socket unavailable: %v", err)
			lastError = err.Error()
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return nil
}

func serveActivationSocket(ctx context.Context, socket string, handler http.Handler) error {
	if !filepath.IsAbs(socket) {
		return errors.New("-socket requires an absolute path")
	}
	dir, err := os.Stat(filepath.Dir(socket))
	if err != nil {
		return err
	}
	if !dir.IsDir() || dir.Mode().Perm()&0007 != 0 {
		return errors.New("activation socket directory must exclude other users")
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	if err := os.Chmod(socket, 0660); err != nil {
		return err
	}
	srv := &http.Server{Handler: handler, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: httpidle.ServerTimeout, MaxHeaderBytes: 8192}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	return srv.Serve(l)
}
