package main

import (
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/internal/processrun"
)

// runActivation is a separate process with only the wake credential. The
// supervisor supplies the controller's credentials to the launched unit.
func runActivation(args []string) error {
	flags := flag.NewFlagSet("relais-control activate", flag.ContinueOnError)
	var storeConfig processrun.StoreConfig
	storeConfig.ConnectionFlags(flags)
	socket := flags.String("socket", "", "Unix socket in a private directory shared with relais-signal")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("activation does not accept positional arguments")
	}
	if !filepath.IsAbs(*socket) {
		return errors.New("-socket requires an absolute path")
	}
	if storeConfig.Username == "" || storeConfig.Password == "" {
		return errors.New("activation requires the deployment wake-only Redis ACL credential")
	}
	dir, err := os.Stat(filepath.Dir(*socket))
	if err != nil {
		return err
	}
	if !dir.IsDir() || dir.Mode().Perm()&0007 != 0 {
		return errors.New("activation socket directory must exclude other users")
	}
	ctx, cancel := processrun.Context()
	defer cancel()
	store, err := storeConfig.OpenWakeIngress(ctx)
	if err != nil {
		return errors.New("activation could not open the wake store; check the Redis address, TLS configuration and wake ACL")
	}
	defer func() { _ = store.Close() }()
	l, err := net.Listen("unix", *socket)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	if err := os.Chmod(*socket, 0660); err != nil {
		return err
	}
	srv := &http.Server{Handler: activation.Handler(store, activation.LocalDriver{}), ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 8192}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	err = srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
