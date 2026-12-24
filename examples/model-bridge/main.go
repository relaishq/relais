// model-bridge is a drop-in relais-worker whose agent is a realtime speech
// model (ADR 0021): the caller's Opus audio goes to the model and the model's
// Opus audio comes back. It needs -agent-split-checkpoints and a relay.
//
// The model key comes from RELAIS_MODEL_API_KEY, and the username and
// credential of an optional TURN server from RELAIS_MODEL_TURN_USERNAME and
// RELAIS_MODEL_TURN_CREDENTIAL. main removes all three from the process
// environment before the worker starts, so no child process inherits them;
// only the adapter holds them. -version and -help need no key.
// The support-bundle subcommand keeps the variables: the bundle reads their
// values only to remove them from what it collects, and starts its own commands
// without any secret-named variable.
//
//	RELAIS_MODEL_ADAPTER    openai-gpt-live/v1 (default) or raw-opus-ws/v1
//	RELAIS_MODEL_ENDPOINT   the vendor origin (https or wss)
//	RELAIS_MODEL_LOOPBACK_TEST=1 accepts a loopback http or ws origin and
//	                        private model-leg addresses, for the loopback fakes
//
// The media of openai-gpt-live/v1 is WebRTC, over UDP by default. For a worker
// that may open only TCP 443 there are two settings, of which it takes one;
// raw-opus-ws/v1 needs neither and refuses both. ICE over TCP needs no server,
// and a live check used it with the real vendor:
//
//	RELAIS_MODEL_ICE_TCP=1       also try the TCP candidates of the vendor
//
// With these three set, all model media goes through that TURN server over TLS:
//
//	RELAIS_MODEL_TURN_URL        turns:turn.example.com:443?transport=tcp
//	RELAIS_MODEL_TURN_USERNAME   read once at startup, with the credential, so
//	RELAIS_MODEL_TURN_CREDENTIAL they must not expire while the worker runs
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
	"github.com/relaishq/relais/internal/redisendpoint"
	"github.com/relaishq/relais/pkg/workerapp"
)

const (
	// Name is the registration name new calls use.
	Name      = "model"
	keyEnv    = "RELAIS_MODEL_API_KEY"
	iceTCPEnv = "RELAIS_MODEL_ICE_TCP"
	turnEnv   = "RELAIS_MODEL_TURN_" // URL, USERNAME and CREDENTIAL
	// The service manager does not retry this exit: a restart changes no setting.
	exitConfiguration = 78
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
	iceTCP, iceErr := redisendpoint.EnvSwitch(iceTCPEnv)
	adapter, err := newAdapter(key, turn, iceTCP, os.Getenv("RELAIS_MODEL_ADAPTER"), os.Getenv("RELAIS_MODEL_ENDPOINT"), loopback)
	if err = errors.Join(turnErr, iceErr, err); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "model-bridge:", err)
		os.Exit(exitConfiguration)
	}
	workerapp.Main(workerapp.Options{DefaultAgent: Name, Agents: []workerapp.Registration{{Name: Name, Model: &workerapp.ModelBridge{Adapter: adapter}}}})
}

// turnFromEnv reads the TURN settings and removes the username and the
// credential from the environment. Without any of them there is no TURN server.
func turnFromEnv(loopback bool) (realtime.TURN, error) {
	url, username, credential := os.Getenv(turnEnv+"URL"), os.Getenv(turnEnv+"USERNAME"), os.Getenv(turnEnv+"CREDENTIAL")
	_ = os.Unsetenv(turnEnv + "USERNAME")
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

func newAdapter(key realtime.Key, turn realtime.TURN, iceTCP bool, name, origin string, loopback bool) (realtime.Adapter, error) {
	if key.Empty() {
		return nil, errors.New(keyEnv + " is required")
	}
	if turn.Enabled() && iceTCP {
		return nil, fmt.Errorf("%s and %sURL: want one of them", iceTCPEnv, turnEnv)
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
		return gptlive.New(gptlive.Config{Endpoint: endpoint, Key: key, TURN: turn, ICETCP: iceTCP, Logger: logger})
	case opusws.Name:
		if turn.Enabled() {
			return nil, fmt.Errorf("%sURL: %s needs no TURN server", turnEnv, opusws.Name)
		}
		if iceTCP {
			return nil, fmt.Errorf("%s: %s does not use ICE", iceTCPEnv, opusws.Name)
		}
		endpoint, err := parse(strings.Replace(strings.Replace(origin, "https://", "wss://", 1), "http://", "ws://", 1))
		if err != nil {
			return nil, fmt.Errorf("RELAIS_MODEL_ENDPOINT: %w", err)
		}
		return opusws.New(opusws.Config{Endpoint: endpoint, Key: key, Logger: logger})
	}
	return nil, fmt.Errorf("RELAIS_MODEL_ADAPTER: want %s or %s", gptlive.Name, opusws.Name)
}
