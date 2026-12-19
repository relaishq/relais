// model-bridge is a drop-in relais-worker whose agent is a realtime speech
// model (ADR 0021): the caller's Opus audio goes to the model and the model's
// Opus audio comes back. It needs -agent-split-checkpoints and a relay.
//
// The model key comes from RELAIS_MODEL_API_KEY. main removes it from the
// process environment before anything else runs, so no child process
// inherits it; only the adapter holds it.
//
//	RELAIS_MODEL_ADAPTER    openai-gpt-live/v1 (default) or raw-opus-ws/v1
//	RELAIS_MODEL_ENDPOINT   the vendor origin (https or wss)
//	RELAIS_MODEL_LOOPBACK_TEST=1 accepts a loopback http or ws origin and
//	                        private model-leg addresses, for the loopback fakes
package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive"
	"github.com/relaishq/relais/internal/realtime/opusws"
	"github.com/relaishq/relais/pkg/workerapp"
)

const (
	// Name is the registration name new calls use.
	Name   = "model"
	keyEnv = "RELAIS_MODEL_API_KEY"
)

func main() {
	key := realtime.NewKey(os.Getenv(keyEnv))
	_ = os.Unsetenv(keyEnv)
	if len(os.Args) > 1 && os.Args[1] == "support-bundle" {
		workerapp.Main(workerapp.Options{})
		return
	}
	adapter, err := newAdapter(key, os.Getenv("RELAIS_MODEL_ADAPTER"), os.Getenv("RELAIS_MODEL_ENDPOINT"), os.Getenv("RELAIS_MODEL_LOOPBACK_TEST") == "1")
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "model-bridge:", err)
		os.Exit(2)
	}
	workerapp.Main(workerapp.Options{DefaultAgent: Name, Agents: []workerapp.Registration{{Name: Name, Model: &workerapp.ModelBridge{Adapter: adapter}}}})
}

func newAdapter(key realtime.Key, name, origin string, loopback bool) (realtime.Adapter, error) {
	if key.Empty() {
		return nil, errors.New(keyEnv + " is required")
	}
	parse := realtime.ParseEndpoint
	if loopback {
		parse = realtime.LoopbackTestEndpoint
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	switch name {
	case "", gptlive.Name:
		endpoint, err := parse(origin)
		if err != nil {
			return nil, fmt.Errorf("RELAIS_MODEL_ENDPOINT: %w", err)
		}
		return gptlive.New(gptlive.Config{Endpoint: endpoint, Key: key, Logger: logger})
	case opusws.Name:
		endpoint, err := parse(strings.Replace(strings.Replace(origin, "https://", "wss://", 1), "http://", "ws://", 1))
		if err != nil {
			return nil, fmt.Errorf("RELAIS_MODEL_ENDPOINT: %w", err)
		}
		return opusws.New(opusws.Config{Endpoint: endpoint, Key: key, Logger: logger})
	}
	return nil, fmt.Errorf("RELAIS_MODEL_ADAPTER %q: want %s or %s", name, gptlive.Name, opusws.Name)
}
