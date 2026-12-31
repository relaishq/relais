package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/internal/processrun"
	"github.com/relaishq/relais/internal/supportbundle"
	"github.com/relaishq/relais/pkg/buildinfo"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/sessionstore"
)

type workers []string

func (w *workers) String() string     { return strings.Join(*w, ",") }
func (w *workers) Set(s string) error { *w = append(*w, s); return nil }
func run() error {
	if len(os.Args) > 1 && os.Args[1] == "activate" {
		return runActivation(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "stop-relay-slot" {
		return runRelayStop(os.Args[2:], os.Stdin, os.Stdout)
	}
	if len(os.Args) > 1 && os.Args[1] == "idle-relay-stop" {
		return runIdleRelayStop(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "idle-host" {
		return runIdleHost(os.Args[2:])
	}
	if len(os.Args) > 1 && os.Args[1] == "usage" {
		return runUsage(os.Args[2:], os.Stdout)
	}
	if len(os.Args) > 1 && os.Args[1] == "support-bundle" {
		ctx, cancel := processrun.Context()
		defer cancel()
		return supportbundle.Main(ctx, os.Args[2:], "control", os.Stdout)
	}
	var storeConfig processrun.StoreConfig
	storeConfig.Flags(flag.CommandLine)
	var relayURLs workers
	flag.Var(&relayURLs, "relay", "relay control HTTP URL, or name=URL repeated for several relay slots")
	httpAddr := flag.String("http", processrun.Env("RELAIS_CONTROL_HTTP", "127.0.0.1:0"), "WHIP and private heartbeat HTTP address")
	usageWindow := flag.Duration("usage-window", sessionstore.DefaultUsageWindow, "fixed UTC reporting interval with -scale-to-zero-store")
	sink := flag.String("usage-sink", "", "destination for retained usage while managed control is awake (HTTPS required outside loopback)")
	durable := flag.Bool("durable-store", false, "assert that all acknowledged writes have survived since the deployment's usage origin")
	profile := flag.Bool("scale-to-zero-store", false, "require all producers to use managed membership and exact cleanup")
	idleQuiet := flag.Duration("idle-quiet-interval", 0, "propose idle and retire empty workers after this quiet interval with -scale-to-zero-store (0 disables)")
	generation := flag.String("generation", "", "desired generation this control runs; required with -idle-quiet-interval; set to the activation unit instance (%i)")
	idleMargin := flag.Duration("idle-clock-margin", controlplane.DefaultIdleClockMargin, "authority withheld from the idle commit for a store clock step back on failover (minimum 1s)")
	demoRegister := flag.Bool("demo-register", false, "enable loopback demo replacement registration")
	clockProber := flag.Bool("clock-prober", false, "enable private GET /clock for recorded frontend probes")
	var testWorkers testWorkerAllowlist
	flag.Var(&testWorkers, "test-register-worker", "enable private test registration for IP=HTTP-first-last,UDP-first-last (repeat per host)")
	var registered workers
	flag.Var(&registered, "worker", "name=http://worker-address or name=dial-out (repeat for each worker)")
	dynamic := flag.Bool("worker-registration", false, "accept authenticated workers by name without fixed addresses")
	retirementGrace := flag.Duration("worker-retirement-grace", 0, "time to retain a recovered dynamic worker after last contact (0 uses 2m)")
	carrierWorker := flag.String("cold-carrier-worker", "", "dial-out worker reserved for cold TURN admission")
	functionProcess := flag.String("cold-carrier-process", "", "local relais-worker executable to invoke per reservation (-cold-carrier-worker is the name prefix)")
	var functionArgs, functionEnv workers
	flag.Var(&functionArgs, "cold-carrier-arg", "relais-worker flag for each -cold-carrier-process, such as -cold-carrier-arg=-agent=demo (repeat for each flag; use the media host's agent settings; other users of the host can read it, so give a secret with -cold-carrier-env)")
	flag.Var(&functionEnv, "cold-carrier-env", "name of a variable in control's environment that each -cold-carrier-process also gets, such as a model key (repeat for each name; never the value)")
	functionUnitPrefix := flag.String("cold-carrier-unit", "", "prefix of a local systemd template unit to start per reservation instead of -cold-carrier-process, such as relais-function@ (the unit owns the worker's settings)")
	carrierProvider := flag.String("cold-carrier-provider", "static", "TURN credential provider: static or cloudflare")
	carrierPreSwitch := flag.Duration("cold-carrier-pre-switch", 3*time.Second, "time to wait for an authenticated R1 check")
	carrierOuter := flag.Duration("cold-carrier-change-limit", 5*time.Second, "outer bound for a TURN-origin R1 attempt")
	carrierGrace := flag.Duration("cold-carrier-release-grace", 500*time.Millisecond, "grace after R1 commit and decoded confirmation")
	carrierMaxLifetime := flag.Duration("cold-carrier-max-lifetime", 0, "worker function lifetime (set to the platform limit; static TURN defaults to 15m)")
	carrierMaxCalls := flag.Int("cold-carrier-max-calls", sessionstore.MaxWakeReservations, "cold calls at once with -cold-carrier-process or -cold-carrier-unit; a call over the limit waits for the media host")
	carrierServer := flag.String("cold-carrier-server", "", "IPv4 UDP TURN server using RELAIS_TURN_SHARED_SECRET")
	workerCallCap := flag.Int("worker-call-cap", 0, "hard calls plus incoming reservations per worker (0 = unlimited)")
	// No environment value as the default: usage output would print an endpoint.
	failureReport := flag.String("failure-report", "", "failure reports (versions, failure class, timing, a random number per start): log, off, or an HTTPS endpoint for a copy; RELAIS_FAILURE_REPORT when unset; this build's default: "+defaultFailureReport())
	failureReportOff := flag.String("failure-report-off-file", processrun.Env("RELAIS_FAILURE_REPORT_OFF_FILE", failurereport.DefaultOffFile), "failure reporting pauses while this file exists, without a restart")
	version := buildinfo.VersionFlag(flag.CommandLine)
	flag.Parse()
	if *version {
		return buildinfo.PrintVersion(os.Stdout, "relais-control")
	}
	if flag.NArg() != 0 { // the flags after it, such as -failure-report=off, would be ignored
		return errors.New("unexpected argument after the flags: write a boolean flag as -flag=true, and -flag=value without a space")
	}
	if !*profile && *usageWindow != sessionstore.DefaultUsageWindow {
		return errors.New("a non-default -usage-window requires -scale-to-zero-store")
	}
	if *durable && !*profile {
		return errors.New("-durable-store requires -scale-to-zero-store")
	}
	// Only the profile can stop a media host, and its status read gives control the host's agent.
	if *carrierWorker != "" && !*profile {
		return errors.New("-cold-carrier-worker requires -scale-to-zero-store")
	}
	if err := validateUsageSink(*sink, *profile); err != nil {
		return err
	}
	if len(relayURLs) == 0 {
		if endpoint := processrun.Env("RELAIS_RELAY_URL", ""); endpoint != "" {
			relayURLs = append(relayURLs, endpoint)
		}
	}
	if len(relayURLs) == 0 || len(registered) < 1 && !*dynamic {
		return errors.New("control requires -relay and either -worker or -worker-registration")
	}
	if *profile && (*demoRegister || len(testWorkers) > 0) {
		return errors.New("-scale-to-zero-store excludes -demo-register and -test-register-worker")
	}
	if *idleQuiet < 0 || (*idleQuiet > 0 && !*profile) {
		return errors.New("-idle-quiet-interval must be nonnegative and requires -scale-to-zero-store when enabled")
	}
	if (*generation != "") != (*idleQuiet > 0) {
		return errors.New("-idle-quiet-interval and -generation (the activation unit instance, %i) must be set together")
	}
	if *idleMargin < controlplane.DefaultIdleClockMargin || *idleMargin >= controlplane.RetirementLeaseTTL {
		return fmt.Errorf("-idle-clock-margin must be at least %v and below the %v retirement lease", controlplane.DefaultIdleClockMargin, controlplane.RetirementLeaseTTL)
	}
	if *carrierMaxCalls < 1 || *carrierMaxCalls > sessionstore.MaxWakeReservations {
		return fmt.Errorf("-cold-carrier-max-calls must be 1 to %d", sessionstore.MaxWakeReservations)
	}
	if *functionProcess == "" && len(functionArgs)+len(functionEnv) > 0 {
		return errors.New("-cold-carrier-arg and -cold-carrier-env require -cold-carrier-process")
	}
	if *functionUnitPrefix != "" && (*functionProcess != "" || !functionUnit.MatchString(*functionUnitPrefix)) {
		return errors.New("-cold-carrier-unit must be a template unit name up to its @, such as relais-function@, and excludes -cold-carrier-process")
	}
	if *workerCallCap < 0 {
		return errors.New("worker-call-cap must be nonnegative")
	}
	if *retirementGrace < 0 {
		return errors.New("worker-retirement-grace must be nonnegative")
	}
	// Only an unset flag reads the environment; an explicit empty value is refused.
	if !flagSet(flag.CommandLine, "failure-report") {
		*failureReport = processrun.Env("RELAIS_FAILURE_REPORT", defaultFailureReport())
	}
	failures, err := newFailureReporter(*failureReport, *failureReportOff)
	if err != nil {
		return err
	}
	fixed, err := parseWorkers(registered)
	if err != nil {
		return err
	}
	relays, err := parseRelays(relayURLs)
	if err != nil {
		return err
	}
	ctx, cancel := processrun.Context()
	defer cancel()
	if failures != nil {
		reported := make(chan struct{})
		go func() { defer close(reported); failures.Run(ctx) }()
		defer func() {
			cancel()
			// A sender stuck on a stalled log or endpoint must not hold exit.
			select {
			case <-reported:
			case <-time.After(time.Second):
			}
		}()
	}
	var listener net.Listener
	listen := func() (err error) {
		listener, err = processrun.ListenPrivate(*httpAddr)
		return err
	}
	defer func() {
		if listener != nil {
			_ = listener.Close()
		}
	}()
	// A -generation control binds only after the store check below.
	if *generation == "" {
		if err := listen(); err != nil {
			return err
		}
	}
	credential, err := controlplane.LoadWorkerCredential()
	if err != nil {
		return err
	}
	store, err := storeConfig.Open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if *generation != "" {
		// A unit restarted for a generation that an idle commit retired, or
		// that a later reservation replaced, exits before it binds. A create
		// sent to the address meanwhile is refused, so the signal frontend
		// keeps waiting for the current generation's control instead of
		// answering pending after a reset. The rebuild rechecks under the lease.
		retired, err := store.IdleCommitted(ctx, *generation)
		if err != nil {
			return err
		}
		if retired {
			log.Print("control stopped: desired generation retired by an idle commit")
			return nil
		}
		if err := listen(); err != nil {
			return err
		}
	}
	requirements := store.Requirements(ctx)
	log.Printf("store guarantee level=%s eviction=%s (%s) primary-role=%s (%s) durability=%s (%s)", requirements.Level,
		requirements.Eviction.State, requirements.Eviction.Detail, requirements.PrimaryRole.State, requirements.PrimaryRole.Detail,
		requirements.Durability.State, requirements.Durability.Detail)
	if requirements.Eviction.State == sessionstore.RequirementNotMet {
		return fmt.Errorf("the store evicts state (%s); set maxmemory-policy=noeviction", requirements.Eviction.Detail)
	}
	r := relays[0].remote
	frames, err := storeConfig.OpenFrames(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = frames.Close() }()
	provider, err := coldCarrierCredentials(*carrierProvider, *carrierWorker, *carrierServer, *carrierMaxLifetime)
	if err != nil {
		return err
	}
	if provider != nil && (*carrierPreSwitch <= 0 || *carrierOuter < *carrierPreSwitch || *carrierGrace <= 0) {
		return errors.New("invalid cold carrier deadlines")
	}
	if provider != nil && !store.SupportsCarriers() {
		return sessionstore.ErrCarrierUnsupported
	}
	plane := controlplane.NewWithConfig(r, store, controlplane.Config{
		CarrierPreSwitch: *carrierPreSwitch, CarrierOuter: *carrierOuter, CarrierReleaseGrace: *carrierGrace, CarrierMaxLifetime: *carrierMaxLifetime, CarrierMaxCalls: *carrierMaxCalls, CarrierCredentials: provider, CarrierWorker: *carrierWorker, UsageWindow: *usageWindow, FrameCache: frames, StoreOutageBudget: storeConfig.OutageBudget,
		IdleQuietInterval: *idleQuiet, IdleClockMargin: *idleMargin, Generation: *generation, WorkerCallCap: *workerCallCap, RetirementGrace: *retirementGrace,
		Failures: failures, StoreRequirements: &requirements,
	})
	if provider != nil && (len(relays) != 1 || relays[0].id == "") {
		return errors.New("cold carrier handover requires one named -relay matching the deployment relay slot")
	}
	if err := configureRelaySet(ctx, plane, relays, provider != nil); err != nil {
		return err
	}
	names := make([]string, 0, len(fixed))
	for _, entry := range fixed {
		names = append(names, entry.name)
	}
	plane.BeginBootstrap(names)
	if err := plane.EnableRestart(); err != nil {
		return err
	}
	// Serve heartbeats during registration. A slow later worker must not make
	// an earlier healthy registration age past DeadAfter before Run starts.
	var dialOut []string
	for _, entry := range fixed {
		if entry.endpoint == "dial-out" {
			dialOut = append(dialOut, entry.name)
		}
	}
	plane.ConfigureWorkerRegistration(credential, *dynamic)
	links := plane.ConfigureDialOut(dialOut, r)
	if *functionProcess != "" {
		invoke, err := newProcessInvoker(*functionProcess, listener.Addr().String(), storeConfig, functionArgs, functionEnv)
		if err != nil {
			return err
		}
		if err := plane.ConfigureFunctionLauncher(invoke); err != nil {
			return err
		}
	}
	if *functionUnitPrefix != "" {
		if err := plane.ConfigureFunctionLauncher(unitInvoker(*functionUnitPrefix)); err != nil {
			return err
		}
	}
	var coverage <-chan struct{}
	if *profile {
		coverage, err = plane.EnableStoreProfile(ctx)
		if err != nil {
			return err
		}
	}
	handler := links.Handler(controlHandler(plane, r, *demoRegister, testWorkers, testWorkerClient(), *clockProber))
	var handlers sync.WaitGroup
	tracked := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		handler.ServeHTTP(w, request)
	})
	managed := make([]controlplane.FixedWorker, 0, len(fixed))
	for _, worker := range fixed {
		managed = append(managed, controlplane.FixedWorker{Name: worker.name, URL: worker.endpoint})
	}
	done := make(chan struct{})
	managedErr := make(chan error, 1)
	managedCtx, stopManaged := context.WithCancel(context.WithoutCancel(ctx))
	go func() { defer close(done); managedErr <- plane.RunManaged(managedCtx, managed) }()
	defer func() {
		stopManaged()
		<-done
		releaseCtx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		_ = plane.ReleaseControl(releaseCtx)
	}()
	if coverage != nil {
		select {
		case <-coverage:
		case <-done:
			if err := <-managedErr; !errors.Is(err, controlplane.ErrIdleCommitted) {
				return err
			}
			log.Print("control stopped: desired generation retired by an idle commit")
			return nil
		case <-ctx.Done():
			return nil
		}
	}
	served := make(chan struct{})
	serveErr := make(chan error, 1)
	// Keep command links and heartbeats available while BeginShutdown joins
	// applied moves. The signal requests shutdown; it must not close their IO.
	serveCtx, stopServe := context.WithCancel(context.WithoutCancel(ctx))

	go func() { defer close(served); serveErr <- processrun.Serve(serveCtx, listener, tracked) }()
	defer func() {
		plane.BeginShutdown()
		stopServe()
		cancel()
		<-served
		handlers.Wait()
	}()
	if *sink != "" {
		client := newUsageClient()
		exportDone := make(chan struct{})
		go func() {
			defer close(exportDone)
			runUsageOnWake(ctx, plane.AdmissionReady, func(ctx context.Context) (bool, error) {
				return exportUsage(ctx, store, *sink, *durable, client)
			})
		}()
		defer func() { cancel(); <-exportDone }()
	}
	firstRelay := make(chan struct{})
	registrationDone := make(chan struct{})
	go func() {
		defer close(registrationDone)
		var registrations sync.WaitGroup
		for _, entry := range relays {
			var first chan<- struct{}
			if entry.remote == r {
				first = firstRelay
			}
			registrations.Go(func() { registerRestartedRelay(ctx, plane, entry.id, entry.remote, first) })
		}
		registrations.Wait()
	}()
	defer func() { cancel(); <-registrationDone }()
	select {
	case <-firstRelay:
	case <-ctx.Done():
	}
	// Listening is available even when another control holds the lease or a
	// dependency is down. GET /status is authoritative for mutation readiness.
	startup := time.NewTimer(1200 * time.Millisecond)
	defer startup.Stop()
awaitReady:
	for {
		if state, statusErr := plane.Status(ctx); statusErr == nil && state.Ready {
			break
		}
		select {
		case <-ctx.Done():
			break awaitReady
		case <-startup.C:
			break awaitReady
		case <-time.After(10 * time.Millisecond):
		}
	}
	processrun.Ready(map[string]any{"http": "http://" + listener.Addr().String()})
	select {
	case <-ctx.Done():
	case err = <-serveErr:
	case err = <-managedErr:
	}
	plane.BeginShutdown()
	stopServe()
	cancel()
	<-served
	handlers.Wait()
	stopManaged()
	<-done
	if errors.Is(err, controlplane.ErrIdleCommitted) {
		// The commit released this tenure. Exit cleanly so the service
		// manager does not restart the retired generation.
		log.Print("control stopped: idle committed")
		return nil
	}
	return err
}
func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// A new relay process loses its private-leg registry. Re-register live workers
// on each tick, including late registrations and rejoins in the same instance.
func registerRestartedRelay(ctx context.Context, plane *controlplane.Plane, slot string, r *controlplane.RemoteRelay, first chan<- struct{}) {
	registerRelayLoop(ctx, plane, slot, r, first, plane.AuthorityChanges())
}

func registerRelayLoop(ctx context.Context, plane *controlplane.Plane, slot string, r *controlplane.RemoteRelay, first chan<- struct{}, authority <-chan struct{}) {
	registry := controlplane.RelayWorkerRegistry{Slot: slot}
	healthy := false
	lastInstance, lastRegistered := "", 0
	for attempt, delay := 1, 100*time.Millisecond; ; attempt++ {
		if ctx.Err() != nil {
			return
		}
		bounded, cancel := context.WithTimeout(ctx, time.Second)
		err := registry.Sync(bounded, plane, r)
		cancel()
		instance, registered := registry.Instance(), registry.Registered()
		if err != nil || !healthy || instance != lastInstance || registered != lastRegistered {
			log.Printf("relay bootstrap attempt=%d instance=%s workers=%d result=%s", attempt, instance, registered, bootstrapResult(err))
		}
		healthy, lastInstance, lastRegistered = err == nil, instance, registered
		if attempt == 1 && first != nil {
			close(first)
		}
		if err != nil && !errors.Is(err, controlplane.ErrNotReady) {
			delay = min(delay*2, 5*time.Second)
		} else {
			delay = 100 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-authority:
			timer.Stop()
			delay = 100 * time.Millisecond
		case <-timer.C:
		}
	}
}

func coldCarrierCredentials(kind, worker, server string, maxLifetime time.Duration) (controlplane.CarrierCredentials, error) {
	if maxLifetime != 0 && maxLifetime <= controlplane.CarrierLifetimeFloor {
		return nil, fmt.Errorf("-cold-carrier-max-lifetime must exceed %s: a shorter worker can never take a cold call", controlplane.CarrierLifetimeFloor)
	}
	switch kind {
	case "static":
		if server == "" && worker == "" {
			return nil, nil
		}
		endpoint, err := netip.ParseAddrPort(server)
		secret := os.Getenv("RELAIS_TURN_SHARED_SECRET")
		if err != nil || !endpoint.Addr().Is4() || endpoint.Port() == 0 || secret == "" || worker == "" {
			return nil, errors.New("cold carrier requires an IPv4 TURN endpoint, a worker name and RELAIS_TURN_SHARED_SECRET")
		}
		return controlplane.StaticCarrierCredentials{Server: endpoint, Secret: []byte(secret)}, nil
	case "cloudflare":
		if worker == "" || server != "" {
			return nil, errors.New("cold carrier with Cloudflare TURN requires -cold-carrier-worker and obtains its endpoint from the credential service")
		}
		provider, err := controlplane.NewCloudflareCarrierCredentials(os.Getenv("CF_TURN_KEY_ID"), os.Getenv("CF_TURN_API_TOKEN"), maxLifetime)
		if err != nil {
			return nil, err
		}
		return provider, nil
	default:
		return nil, errors.New("unknown cold carrier credential provider")
	}
}
