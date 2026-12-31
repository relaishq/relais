package workerapp

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/agentbridge"
	"github.com/relaishq/relais/internal/processrun"
	"github.com/relaishq/relais/internal/supportbundle"
	"github.com/relaishq/relais/internal/udpbuffer"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/internal/workerprobe"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/buildinfo"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/mediaworker"
)

// Options registers agents and selects the default for new calls. Restore uses
// the persisted name; every worker in a pool must use the same registrations.
type Options struct {
	Agents       []Registration
	DefaultAgent string
}

// Main runs the worker with os.Args[1:], handles interrupt and SIGTERM signals,
// and drains within -drain-timeout before closing. It reports errors and exits
// with status 1 for startup/runtime errors or 2 for invalid flags. Help and
// version requests exit successfully.
func Main(options Options) {
	ctx, cancel := processrun.Context()
	defer cancel()
	if err := Run(ctx, os.Args[1:], options); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		var parseErr *flagError
		if errors.As(err, &parseErr) {
			os.Exit(2) // FlagSet has already reported the error and usage.
		}
		log.Fatal(err)
	}
}

type flagError struct{ error }

func (e *flagError) Unwrap() error { return e.error }

// Run runs the worker with args (excluding the program name). It does not
// install signal handlers or call os.Exit. Canceling ctx starts the same bounded
// drain as SIGTERM in Main. Run returns flag.ErrHelp after printing help.
// A first argument of support-bundle writes this host's redacted support
// bundle instead of starting the worker.
func Run(ctx context.Context, args []string, options Options) error {
	if len(args) > 0 && args[0] == "support-bundle" {
		return supportbundle.Main(ctx, args[1:], "worker", os.Stdout)
	}
	started := time.Now()
	flags, f := newWorkerFlags(options)
	name, leg, public, control, httpAddr, agentName := f.name, f.leg, f.public, f.control, f.httpAddr, f.agentName
	cacheOff, split, version := f.cacheOff, f.split, f.version
	drainTimeout, taskBudget, moveReserve := f.drainTimeout, f.taskBudget, f.moveReserve
	if err := flags.Parse(args); err != nil {
		return &flagError{err}
	}
	if *f.functionStartedAt != "" {
		when, err := time.Parse(time.RFC3339Nano, *f.functionStartedAt)
		if err != nil || when.After(started) {
			return fmt.Errorf("-function-started-at must be an RFC3339 invocation start in the past")
		}
		started = started.Add(when.Sub(started))
	}
	if *f.functionLifetime != 0 {
		if *f.functionLifetime <= 0 || *f.connect != "dial-out" {
			return errors.New("function profile requires a positive lifetime and dial-out")
		}
		// The bridge's runner and bot dial this worker at a fixed loopback address.
		if *f.bridgeURL != "" {
			return errors.New("function profile does not support -bridge-url")
		}
		for _, r := range options.Agents {
			// A silent model gives the relay change no media to confirm.
			if r.Name == *agentName && r.Model != nil {
				return errors.New("function profile does not support a model bridge agent")
			}
			// A carrier call keeps part of it free. Below this, calls could be answered
			// only to fail, so refuse here and let the caller wait for the media host.
			if n := r.Limits.MaxPendingBytes; r.Name == *agentName && n > 0 && n < 1024 {
				return errors.New("function profile requires an agent limit MaxPendingBytes of at least 1024")
			}
		}
		var endFunction context.CancelFunc
		ctx, endFunction = context.WithDeadline(ctx, started.Add(*f.functionLifetime))
		defer endFunction()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	storeConfig, limits := f.storeConfig, f.limits
	if *f.connect != "inbound" && *f.connect != "dial-out" {
		return fmt.Errorf("-connect must be inbound or dial-out")
	}
	if *version {
		return buildinfo.PrintVersion(os.Stdout, "relais-worker")
	}
	if err := f.bridgeOutput.Validate(); err != nil {
		return err
	}
	if *drainTimeout <= 0 {
		return fmt.Errorf("-drain-timeout must be greater than 0")
	}
	reserveSet := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "agent-drain-move-reserve" {
			reserveSet = true
		}
	})
	if *taskBudget < 0 || *taskBudget > 2*time.Second {
		return fmt.Errorf("-agent-drain-task-budget must be between 0 and 2s")
	}
	if reserveSet && (*moveReserve <= 0 || *moveReserve >= *drainTimeout) {
		return fmt.Errorf("-agent-drain-move-reserve must be greater than 0 and less than -drain-timeout (%s)", *drainTimeout)
	}
	var bridge *agentbridge.Bridge
	if *f.bridgeURL == "" && *f.bridgeToken != "" {
		return fmt.Errorf("-bridge-dev-token requires -bridge-url")
	}
	if *f.bridgeURL != "" {
		if *agentName != "bridge" || !*split {
			return fmt.Errorf("development bridge requires -agent=bridge and -agent-split-checkpoints")
		}
		var err error
		bridge, err = agentbridge.New(agentbridge.Config{URL: *f.bridgeURL, Token: f.bridgeDevelopmentToken()})
		if err != nil {
			return err
		}
		r := bridge.Registration()
		options.Agents = append(options.Agents, Registration{Name: r.Name, Factory: r.Factory, Tasks: r.Tasks, Limits: agent.Limits(r.Bounds), SkipDrainWait: r.SkipDrainWait})
	}
	agentConfig, err := registeredAgents(options, *agentName, limits, *split)
	if err != nil {
		return err
	}
	agentConfig.CallbackTimeout = workerprobe.CallbackTimeout() // zero outside tests: the default applies
	legAddr, err := netip.ParseAddrPort(*leg)
	if err != nil {
		return err
	}
	mediaAddr, err := netip.ParseAddrPort(*public)
	if err != nil {
		return err
	}
	if *name == "" || *control == "" {
		return &configError{}
	}
	httpExplicit := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "http" {
			httpExplicit = true
		}
	})
	if *f.idleManaged {
		// A queued start may reach systemd after another retirement. The prior
		// unit has exited at this point. Recheck before binding either socket.
		udp, err := netip.ParseAddrPort(*f.listen)
		if !*f.storeProfile || err != nil || udp.Port() == 0 || udp.Addr().IsUnspecified() {
			return errors.New("-idle-managed requires -scale-to-zero-store and a retained -media address")
		}
		if *f.connect == "inbound" || httpExplicit {
			addr, err := netip.ParseAddrPort(*httpAddr)
			if err != nil || addr.Port() == 0 || addr.Addr().IsUnspecified() {
				return errors.New("-idle-managed worker listener requires a retained -http address")
			}
		}
		gate, err := storeConfig.OpenWakeIngress(ctx)
		if err != nil {
			return err
		}
		generation, readErr := gate.WorkerLaunchGeneration(ctx)
		err = errors.Join(readErr, gate.Close())
		if err != nil {
			return err
		}
		if generation == "" {
			log.Printf("worker %s: launch gate closed (no generation or idle proposal open); exiting without binding", *name)
			return nil
		}
	}
	var listener net.Listener
	if *f.connect == "inbound" {
		listener, err = processrun.ListenPrivate(*httpAddr)
	} else {
		// Dial-out opens no listener unless an operator explicitly asks for loopback metrics.
		if httpExplicit {
			host, _, splitErr := net.SplitHostPort(*httpAddr)
			ip := net.ParseIP(host)
			if splitErr != nil || ip == nil || !ip.IsLoopback() {
				return fmt.Errorf("dial-out -http must be loopback")
			}
			listener, err = processrun.ListenPrivate(*httpAddr)
		}
	}
	if err != nil {
		return err
	}
	if listener != nil {
		defer func() { _ = listener.Close() }()
	}
	credential, err := workerauth.Load()
	if err != nil {
		return err
	}
	store, err := storeConfig.Open(ctx)
	if err != nil {
		return err
	}
	closeStore := sync.OnceValue(store.Close)
	defer func() { _ = closeStore() }()
	closeResources := closeStore
	var frames framecache.Store
	if !*cacheOff {
		client, err := storeConfig.OpenFrames(ctx)
		if err != nil {
			return err
		}
		closeFrames := sync.OnceValue(client.Close)
		defer func() { _ = closeFrames() }()
		closeResources = func() error { return errors.Join(closeFrames(), closeStore()) }
		frames = client
	}
	cfg := f.mediaConfig(agentConfig, frames, &mediaworker.RelayConfig{DialOut: *f.connect == "dial-out", Addr: legAddr, PublicAddr: mediaAddr, Owners: store, StoreOutageBudget: storeConfig.OutageBudget})
	cfg.FunctionStartedAt = started
	cfg.Name = *name
	cfg.StoreProfile = *f.storeProfile
	cfg.CloseIdleResources = closeResources
	worker, err := mediaworker.New(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = worker.Close() }()
	if bridge != nil {
		bridge.SetWorker(worker)
	}
	udpbuffer.Log(log.Printf, "worker "+*name+" media", worker.SocketBuffers())
	serving, stopHTTP := context.WithCancel(context.Background())
	defer stopHTTP()
	var running sync.WaitGroup
	defer running.Wait()
	defer stopHTTP()
	done := make(chan error, 3)
	if bridge != nil {
		bridgeListener, err := bridge.Listen()
		if err != nil {
			return err
		}
		defer func() { _ = bridgeListener.Close() }()
		running.Go(func() { done <- processrun.Serve(serving, bridgeListener, bridge) })
	}
	if listener != nil {
		handler := agentHandler(worker, *agentName, *f.clockProber)
		if *f.connect == "dial-out" {
			mux := http.NewServeMux()
			mux.Handle("GET /metrics", handler)
			if *f.clockProber {
				mux.Handle("GET /clock", handler)
			}
			handler = mux
		}
		running.Go(func() { done <- processrun.Serve(serving, listener, credential.StatusHandler(*name, handler)) })
	}
	ready := map[string]any{"media": worker.LocalAddr(), "name": *name, "connect": *f.connect}
	if listener != nil {
		ready["http"] = "http://" + listener.Addr().String()
	}
	if *f.connect == "dial-out" {
		d := &controlplane.DialOut{Credential: credential, URL: *control, Name: *name, Worker: worker, Handler: agentHandler(worker, *agentName, *f.clockProber), Ready: make(chan struct{})}
		running.Go(func() { done <- d.Run(serving) })
		running.Go(func() { worker.KeepRelayBinding(serving) })
		select {
		case <-d.Ready:
			ready["media"] = worker.LocalAddr()
		case <-ctx.Done():
			return nil
		case err := <-done:
			return err
		}
	} else {
		worker.StartHeartbeats(&controlplane.RemoteHeartbeats{Credential: credential, HTTPPort: listener.Addr().(*net.TCPAddr).AddrPort().Port(), URL: *control, Name: *name, Instance: worker.StatusSnapshot().Instance, ObserveCycle: worker.ObserveControlCycle})
	}
	processrun.Ready(ready)
	select {
	case <-worker.IdleExit():
		return nil
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	remainingDrain := *drainTimeout
	if *f.functionLifetime > 0 {
		remainingDrain = min(remainingDrain, time.Until(started.Add(*f.functionLifetime)))
		if remainingDrain <= 0 {
			return nil
		}
	}
	drainCtx, stopDrain := context.WithTimeout(context.Background(), remainingDrain)
	drainClient := credential.WorkerClient(&http.Client{}, *name)
	quiesceWorker(drainCtx, *control, *name, drainClient, worker, *taskBudget, *moveReserve)
	if err := drainWorker(drainCtx, *control, *name, drainClient, worker.BeginDrain, worker.SessionCount); err != nil {
		log.Printf("worker %s: drain failed; closing remaining sessions: %v", *name, err)
	}
	stopDrain()
	stopHTTP()
	running.Wait()
	return nil
}

type configError struct{}

func (*configError) Error() string { return "worker requires -name and -control" }

// mediaConfig carries raw limits so each restored session selects its own profile.
func (f *workerFlags) mediaConfig(agentConfig mediaworker.AgentConfig, frames framecache.Store, relayConfig *mediaworker.RelayConfig) mediaworker.Config {
	agentConfig.BridgeOutput = f.bridgeOutput
	cfg := mediaworker.Config{SplitCheckpoints: *f.split, Agent: agentConfig, SnapshotLimits: f.limits, ListenAddr: *f.listen, FrameCache: frames, DisableFrameCache: *f.cacheOff, Relay: relayConfig}
	if *f.cryptoTrace {
		cfg.PacketTrace = func(packet mediaworker.PacketTrace) {
			data, err := json.Marshal(packet)
			if err == nil {
				log.Printf("SRTP_EGRESS %s", data)
			}
		}
	}
	return cfg
}
