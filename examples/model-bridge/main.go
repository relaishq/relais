// model-bridge is a drop-in relais-worker whose agent is a realtime speech
// model (ADR 0021): the caller's Opus audio goes to the model and the model's
// Opus audio comes back. It needs -agent-split-checkpoints and a relay.
//
// The model key comes from RELAIS_MODEL_API_KEY, and the credential of an
// optional TURN server from RELAIS_MODEL_TURN_CREDENTIAL. main removes both
// from the process environment before the worker starts, so no child process
// inherits them; only the adapter holds them. -version and -help need no key.
// The support-bundle subcommand keeps the variables: the bundle reads their
// values only to remove them from what it collects, and starts its own commands
// without any secret-named variable.
//
//	RELAIS_MODEL_ADAPTER    openai-gpt-live/v1 (default) or raw-opus-ws/v1
//	RELAIS_MODEL_ENDPOINT   the vendor origin (https or wss)
//	RELAIS_MODEL_LOOPBACK_TEST=1 accepts a loopback http or ws origin and
//	                        private model-leg addresses, for the loopback fakes
//
// A worker that may open only TCP 443 needs a TURN server for openai-gpt-live/v1,
// whose media is WebRTC; raw-opus-ws/v1 needs none. With these three set, all
// model media goes through that server over TLS, and nothing else changes:
//
//	RELAIS_MODEL_TURN_URL        turns:turn.example.com:443?transport=tcp
//	RELAIS_MODEL_TURN_USERNAME
//	RELAIS_MODEL_TURN_CREDENTIAL read once at startup, so it must not expire
//	                             while the worker runs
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
	Name    = "model"
	keyEnv  = "RELAIS_MODEL_API_KEY"
	turnEnv = "RELAIS_MODEL_TURN_" // URL, USERNAME and CREDENTIAL
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "support-bundle" {
		workerapp.Main(workerapp.Options{})
		return
	}
	key := realtime.NewKey(os.Getenv(keyEnv))
	_ = os.Unsetenv(keyEnv)
	loopback := os.Getenv("RELAIS_MODEL_LOOPBACK_TEST") == "1"
	turn, turnErr := turnFromEnv(loopback)
	if workerapp.InfoOnly(args) {
		workerapp.Main(workerapp.Options{DefaultAgent: Name})
		return
	}
	adapter, err := newAdapter(key, turn, os.Getenv("RELAIS_MODEL_ADAPTER"), os.Getenv("RELAIS_MODEL_ENDPOINT"), loopback)
	if err = errors.Join(turnErr, err); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "model-bridge:", err)
		os.Exit(2)
	}
	workerapp.Main(workerapp.Options{DefaultAgent: Name, Agents: []workerapp.Registration{{Name: Name, Model: &workerapp.ModelBridge{Adapter: adapter}}}})
}

// turnFromEnv reads the TURN settings and removes the credential from the
// environment. Without any of them there is no TURN server.
func turnFromEnv(loopback bool) (realtime.TURN, error) {
	url, username, credential := os.Getenv(turnEnv+"URL"), os.Getenv(turnEnv+"USERNAME"), os.Getenv(turnEnv+"CREDENTIAL")
	_ = os.Unsetenv(turnEnv + "CREDENTIAL")
	if url == "" && username == "" && credential == "" {
		return realtime.TURN{}, nil
	}
	var turn realtime.TURN
	var err error
	if loopback {
		turn, err = realtime.LoopbackTestTURN(url, username, credential, nil)
	} else {
		turn, err = realtime.ParseTURN(url, username, credential)
	}
	if err != nil {
		return turn, fmt.Errorf("%sURL, %[1]sUSERNAME, %[1]sCREDENTIAL: %w", turnEnv, err)
	}
	return turn, nil
}

func newAdapter(key realtime.Key, turn realtime.TURN, name, origin string, loopback bool) (realtime.Adapter, error) {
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
		return gptlive.New(gptlive.Config{Endpoint: endpoint, Key: key, TURN: turn, Logger: logger})
	case opusws.Name:
		if turn.Enabled() {
			return nil, fmt.Errorf("%sURL: %s needs no TURN server", turnEnv, opusws.Name)
		}
		endpoint, err := parse(strings.Replace(strings.Replace(origin, "https://", "wss://", 1), "http://", "ws://", 1))
		if err != nil {
			return nil, fmt.Errorf("RELAIS_MODEL_ENDPOINT: %w", err)
		}
		return opusws.New(opusws.Config{Endpoint: endpoint, Key: key, Logger: logger})
	}
	return nil, fmt.Errorf("RELAIS_MODEL_ADAPTER %q: want %s or %s", name, gptlive.Name, opusws.Name)
}
