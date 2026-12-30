package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/processrun"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Each local invocation runs an independent worker. Its lifetime bounds the
// child across request cancellation. Wait reaps the process when it exits.
type processInvoker struct {
	path      string
	args, env []string
	slots     chan struct{}
}

func newProcessInvoker(path, control string, store processrun.StoreConfig, profile bool, workerArgs, envNames []string) (*processInvoker, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("-cold-carrier-process requires an absolute executable path")
	}
	addr, err := netip.ParseAddrPort(control)
	if err != nil {
		return nil, err
	}
	if addr.Addr().IsUnspecified() {
		addr = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), addr.Port())
	}
	for _, arg := range workerArgs {
		if !strings.HasPrefix(arg, "-") || strings.Trim(arg, "-") == "" {
			return nil, errors.New("-cold-carrier-arg must be one worker flag, such as -cold-carrier-arg=-agent=demo")
		}
	}
	// The last value of a flag counts, so an operator cannot replace these.
	args := append(slices.Clone(workerArgs),
		"-connect=dial-out", "-control=http://"+addr.String(),
		"-redis="+store.Address, "-redis-prefix="+store.Prefix,
		"-store-outage-budget="+store.OutageBudget.String(),
		"-scale-to-zero-store="+strconv.FormatBool(profile),
	)
	for _, key := range []string{"RELAIS_RELAY_LEG", "RELAIS_RELAY_MEDIA"} {
		ep, err := netip.ParseAddrPort(os.Getenv(key))
		if err != nil || ep.Port() == 0 {
			return nil, errors.New("local function requires the deployment UDP endpoints in RELAIS_RELAY_LEG and RELAIS_RELAY_MEDIA")
		}
	}
	for i, key := range envNames {
		// Name the entry by its place: its text can be a secret by mistake.
		if key == "" || strings.Contains(key, "=") {
			return nil, fmt.Errorf("-cold-carrier-env %d must be the name of a variable, without its value", i+1)
		}
		if slices.Contains([]string{"RELAIS_TURN_SHARED_SECRET", "CF_TURN_KEY_ID", "CF_TURN_API_TOKEN"}, key) {
			return nil, fmt.Errorf("-cold-carrier-env must not give the function %s, which only control uses", key)
		}
		if _, ok := os.LookupEnv(key); !ok {
			return nil, fmt.Errorf("-cold-carrier-env %d names a variable that control's environment does not have", i+1)
		}
	}
	// Never give the function control's TURN minting keys or provider token.
	var env []string
	for _, key := range append([]string{
		"RELAIS_RELAY_LEG", "RELAIS_RELAY_MEDIA", "RELAIS_WORKER_MEDIA", "RELAIS_WORKER_CREDENTIAL",
		"RELAIS_SESSIONSTORE_KEY", "RELAIS_SESSIONSTORE_KEY_ID", "RELAIS_SESSIONSTORE_OLD_KEYS",
		"RELAIS_REDIS_USERNAME", "RELAIS_REDIS_PASSWORD", "RELAIS_REDIS_TLS",
		"RELAIS_REDIS_TLS_CA_FILE", "RELAIS_REDIS_TLS_SERVER_NAME", "RELAIS_REDIS_TLS_CERT_FILE", "RELAIS_REDIS_TLS_KEY_FILE",
	}, envNames...) {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return &processInvoker{path: path, args: args, env: env, slots: make(chan struct{}, sessionstore.MaxWakeReservations)}, nil
}

func (p *processInvoker) Invoke(ctx context.Context, in controlplane.FunctionInvocation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case p.slots <- struct{}{}:
	default:
		return controlplane.ErrAtCapacity
	}
	life, cancel := context.WithDeadline(context.Background(), in.StartedAt.Add(in.Lifetime))
	args := append(slices.Clone(p.args), "-name="+in.Name,
		"-function-started-at="+in.StartedAt.UTC().Format(time.RFC3339Nano),
		"-function-lifetime="+in.Lifetime.String())
	cmd := exec.CommandContext(life, p.path, args...)
	cmd.Env, cmd.Stderr = p.env, os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		<-p.slots
		return err
	}
	go func() {
		_ = cmd.Wait()
		cancel()
		<-p.slots
	}()
	return nil
}
