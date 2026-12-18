package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"strconv"
	"time"

	"github.com/relaishq/relais/internal/processrun"
	"github.com/relaishq/relais/internal/relaylease"
	"github.com/relaishq/relais/internal/socketbind"
	"github.com/relaishq/relais/internal/supportbundle"
	"github.com/relaishq/relais/internal/udpbuffer"
	"github.com/relaishq/relais/pkg/buildinfo"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

func run() error {
	if len(os.Args) > 1 && os.Args[1] == "support-bundle" {
		ctx, cancel := processrun.Context()
		defer cancel()
		return supportbundle.Main(ctx, os.Args[2:], "relay", os.Stdout)
	}
	return runWithLease(acquireLease)
}

func runWithLease(acquire func(context.Context, bool, string, relaylease.Config) (commandGuard, error)) (result error) {
	var storeConfig processrun.StoreConfig
	storeConfig.ConnectionFlags(flag.CommandLine)
	public := flag.String("media", processrun.Env("RELAIS_RELAY_MEDIA", "127.0.0.1:0"), "public UDP address")
	advertise := flag.String("advertise-media", "", "caller-visible UDP address behind a static public address mapping; default is the bound media address")
	leg := flag.String("leg", processrun.Env("RELAIS_RELAY_LEG", "127.0.0.1:0"), "private worker-leg UDP address")
	httpAddr := flag.String("http", processrun.Env("RELAIS_RELAY_HTTP", "127.0.0.1:0"), "private control HTTP address")
	hold := flag.Duration("hold-timeout", 3*time.Second, "abandoned move backstop")
	restoreOff := flag.Bool("route-restore-off", false, "disable persisted-route restore for baseline measurement")
	restoreTimeout := flag.Duration("route-restore-timeout", 5*time.Second, "startup route restore budget; continue with partial results on expiry")
	maxFlows := flag.Int("max-flows", 65536, "maximum confirmed and pending caller routes")
	bufferOff := flag.Bool("buffer-off", false, "disable caller SRTP buffering and use frame-cache/PLI recovery")
	bufferWindow := flag.Duration("buffer-window", relay.DefaultBufferWindow, "caller ciphertext retention window")
	bufferSession := flag.Int("buffer-session-bytes", relay.DefaultMaxBufferedBytes, "maximum buffered bytes per session, including relay headers")
	bufferTotal := flag.Int("buffer-total-bytes", relay.DefaultMaxTotalBufferedBytes, "maximum buffered bytes across all sessions")
	bufferSSRCs := flag.Int("buffer-ssrcs", relay.DefaultMaxBufferedSSRCs, "maximum buffered caller SSRCs per session")
	runtimeSocket := flag.String("runtime-socket", "", "per-member Unix socket in the runtime-owned directory")
	generation := flag.String("runtime-generation", "", "deployment generation for this runtime member")
	idleManaged := flag.Bool("idle-managed", false, "runtime member started by local idle activation; reads the generation from the store after taking its socket")
	standby := flag.Bool("standby", false, "wait without binding any sockets, then fence and take over")
	hostID := flag.String("host-id", processrun.Env("RELAIS_HOST_ID", ""), "unique host identity; overrides machine ID discovery (required for standby when unavailable)")
	slotID := flag.String("relay-slot", "", "relay-set slot ID; must equal the relay lease key and the control -relay name")
	leaseKey := flag.String("relay-lease", "default", "same-host relay lease key; shared by active and standby")
	leaseTTL := flag.Duration("relay-lease-ttl", relaylease.DefaultTTL, "relay lease lifetime and reachable staleness interval")
	leaseRenew := flag.Duration("relay-lease-renew", relaylease.DefaultRenew, "relay lease renewal interval")
	leasePoll := flag.Duration("relay-lease-poll", relaylease.DefaultPoll, "standby claim polling interval")
	bindTimeout := flag.Duration("relay-bind-timeout", socketbind.DefaultTimeout, "shared public, worker-leg and HTTP socket bind retry budget after fencing")
	version := buildinfo.VersionFlag(flag.CommandLine)
	flag.Parse()
	if *version {
		return buildinfo.PrintVersion(os.Stdout, "relais-relay")
	}
	if *slotID != "" && *slotID != *leaseKey {
		return configuration(errors.New("relay-slot must equal relay-lease"))
	}
	if err := validateBufferBounds(*bufferWindow, *bufferSession, *bufferTotal, *bufferSSRCs); err != nil {
		return configuration(err)
	}
	var buffer *relay.BufferConfig
	if !*bufferOff {
		buffer = &relay.BufferConfig{Window: *bufferWindow, MaxSessionBytes: *bufferSession, MaxTotalBytes: *bufferTotal, MaxSSRCs: *bufferSSRCs, TakeoverParallelism: bufferTakeoverParallelism}
	}
	if err := validatePlatform(*standby); err != nil {
		return configuration(err)
	}
	if *bindTimeout <= 0 {
		return configuration(errors.New("relay bind timeout must be positive"))
	}
	advertised, err := validateAddresses(*standby, *public, *leg, *httpAddr, *advertise)
	if err != nil {
		return addressFailure(err)
	}
	if err := storeConfig.Validate(); err != nil {
		return configuration(err)
	}
	ctx, cancel := processrun.Context()
	defer cancel()
	process := sessionstore.RelayProcess{Owner: rand.Text(), PID: os.Getpid()}
	store, err := storeConfig.OpenOwners(ctx)
	if err != nil {
		return err
	}
	// finish records the joined stop and serves exact replays using this client.
	defer func() { _ = store.Close() }()
	var gate func(context.Context) (string, error)
	if *idleManaged {
		// A queued start may reach the service manager after another proposal opened.
		gate = func(ctx context.Context) (string, error) {
			ingress, err := storeConfig.OpenWakeIngress(ctx)
			if err != nil {
				return "", err
			}
			generation, err := ingress.WorkerLaunchGeneration(ctx)
			return generation, errors.Join(err, ingress.Close())
		}
	}
	member, err := newRuntimeMember(ctx, *runtimeSocket, *leaseKey, process.Owner, *generation, gate, store)
	if errors.Is(err, errLaunchGate) {
		log.Printf("relay %s: launch gate closed (no generation or idle proposal open); exiting without binding", *leaseKey)
		return nil
	}
	if err != nil {
		return err
	}
	if member != nil {
		defer func() { result = member.finish(result) }()
		ctx = member.run
	}
	// validateAddresses has already refused a non-private HTTP address. Bind
	// the listener only after the lease is won and the old relay is fenced:
	// a waiting standby never binds the slot's shared addresses.
	if *standby {
		log.Printf("STANDBY_WAIT pid=%d lease=%s", os.Getpid(), *leaseKey)
	}
	cfg := relaylease.Config{Store: store, Key: *leaseKey, Process: process, TTL: *leaseTTL, Renew: *leaseRenew, Poll: *leasePoll}
	if member != nil {
		cfg.StopObserving = member.stopObserving
	}
	guard, err := acquire(ctx, *standby, *hostID, cfg)
	if err != nil {
		return err
	}
	defer func() {
		// Later defers close both packet sockets and HTTP before dropping identity
		// evidence. Stop renewals before release, so they cannot restore the tenure.
		guard.Close()
		// The runtime releases after collecting all joined receipts.
		if errors.Is(context.Cause(ctx), errRuntimeStop) {
			return
		}
		releaseCtx, stop := context.WithTimeout(context.Background(), *leaseRenew)
		defer stop()
		if err := guard.Release(releaseCtx); err != nil {
			log.Printf("relay lease release not confirmed: %v", err)
		}
	}()
	timing := guard.Timing()
	continuity := &relay.ContinuityStatus{Epoch: guard.Lease().Epoch, ClaimAt: timing.ClaimAt, Wait: timing.Wait, Fence: timing.Fence, Activate: timing.Activate, FencingFailures: timing.FencingFailures, StoreFailures: timing.StoreFailures}
	bindAt := time.Now()
	bindCtx, stopBind := context.WithTimeout(guard.Context(), *bindTimeout)
	defer stopBind()
	bindFailed := func(err error) error {
		if lost := guard.Err(); lost != nil {
			return lost
		}
		continuity.BindFailures++
		log.Printf("relay bind_failed bind_failures=%d bind_wait_ms=%.1f; refusing forwarding: %v", continuity.BindFailures, float64(continuity.BindWait)/float64(time.Millisecond), err)
		return err
	}
	// Bind HTTP first without serving it. Relay.New starts packet loops only
	// after both UDP binds, so no forwarding starts with an incomplete set.
	listener, wait, err := socketbind.Retry(bindCtx, func() (net.Listener, error) { return processrun.ListenPrivate(*httpAddr) })
	continuity.BindWait += wait
	if err != nil {
		return bindFailed(err)
	}
	defer func() { _ = listener.Close() }()
	r, err := relay.New(relay.Config{SlotID: *slotID, InstanceID: process.Owner, ForwardingAllowed: guard.Allowed, Continuity: continuity, BindContext: bindCtx, PublicAddr: *public, AdvertiseAddr: advertised, WorkerAddr: *leg, Owners: store, Routes: store, DisableRouteRestore: *restoreOff, RouteRestoreTimeout: *restoreTimeout, MaxFlows: *maxFlows, HoldTimeout: *hold, Buffer: buffer})
	if err != nil {
		return bindFailed(err)
	}
	defer func() { result = errors.Join(result, r.Close()) }()
	guard.OnLost(r.Fence)
	if !guard.Allowed() {
		return sessionstore.ErrLeaseLost
	}
	continuity.BindRestore = time.Since(bindAt)
	publicBuffers, legBuffers := r.SocketBuffers()
	udpbuffer.Log(log.Printf, "relay media", publicBuffers)
	udpbuffer.Log(log.Printf, "relay leg", legBuffers)
	if member != nil {
		member.epoch.Store(guard.Lease().Epoch)
	}
	processrun.Ready(map[string]any{"instance": process.Owner, "epoch": guard.Lease().Epoch, "http": "http://" + listener.Addr().String(), "media": r.PublicAddr(), "leg": r.WorkerAddr()})
	err = processrun.Serve(guard.Context(), listener, r.PrivateHandler())
	if lost := guard.Err(); lost != nil {
		return lost
	}
	return err
}
func main() {
	err := run()
	if err != nil {
		log.Print(err)
	}
	os.Exit(exitCode(err))
}

// exitConfiguration is EX_CONFIG. The relay units list it in
// RestartPreventExitStatus, so a refusal that a restart cannot fix stays
// failed for the operator instead of retrying every five seconds.
const exitConfiguration = 78

var errConfiguration = errors.New("relay configuration error")

func configuration(err error) error { return fmt.Errorf("%w: %w", errConfiguration, err) }

func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errConfiguration), errors.Is(err, relaylease.ErrConfiguration):
		return exitConfiguration
	default:
		return 1
	}
}

// addressFailure marks only positively permanent address failures: a
// malformed address or a name the resolver reports as nonexistent. Any other
// resolver error, such as a timeout or an overloaded server's REFUSED
// (unflagged), stays retryable: the name may resolve once DNS recovers.
func addressFailure(err error) error {
	var dns *net.DNSError
	if errors.As(err, &dns) && !dns.IsNotFound {
		return err
	}
	return configuration(err)
}

// resolveUDP is a test seam for resolver failures.
var resolveUDP = net.ResolveUDPAddr

// Reject invalid socket configuration before a candidate can claim or signal.
// Validation itself must not bind anything, including the private HTTP socket.
func validateAddresses(standby bool, public, leg, httpAddr, advertise string) (netip.AddrPort, error) {
	for _, addr := range []string{public, leg} {
		udp, err := resolveUDP("udp", addr)
		if err != nil {
			return netip.AddrPort{}, err
		}
		if udp.IP == nil || udp.IP.IsUnspecified() {
			return netip.AddrPort{}, fmt.Errorf("relay UDP address must name a specific IP: %s", addr)
		}
		if standby && udp.Port == 0 {
			return netip.AddrPort{}, fmt.Errorf("standby requires fixed socket addresses: %s", addr)
		}
	}
	_, port, err := net.SplitHostPort(httpAddr)
	if err != nil {
		return netip.AddrPort{}, err
	}
	// Same rule as processrun.ListenPrivate: loopback, or an explicitly
	// allowed private prefix (the netns topology), checked before startup.
	if err := processrun.ValidatePrivateListener(httpAddr, os.Getenv("RELAIS_PRIVATE_NETS")); err != nil {
		return netip.AddrPort{}, err
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 || standby && n == 0 {
		return netip.AddrPort{}, fmt.Errorf("invalid relay HTTP port: %s", httpAddr)
	}
	var advertised netip.AddrPort
	if advertise != "" {
		advertised, err = netip.ParseAddrPort(advertise)
		if err != nil || advertised.Port() == 0 || advertised.Addr().IsUnspecified() || advertised.Addr().IsMulticast() {
			return netip.AddrPort{}, errors.New("invalid advertised media address")
		}
	}
	return advertised, nil
}

const (
	maxBufferTotalBytes       = 1 << 30 // bounded to 1 GiB, including on 32-bit hosts
	bufferTakeoverParallelism = 16
)

func validateBufferBounds(window time.Duration, session, total, ssrcs int) error {
	if window <= 0 || session <= 0 || total <= 0 || ssrcs <= 0 {
		return fmt.Errorf("buffer bounds must be positive")
	}
	if total > maxBufferTotalBytes {
		return fmt.Errorf("buffer total bytes must not exceed 1 GiB")
	}
	if session > total {
		return fmt.Errorf("buffer session bytes must not exceed total bytes")
	}
	// The ring and held queues each have a global cap. The derived held cap
	// must fit that same configured budget; division avoids overflow.
	if session > total/(2*bufferTakeoverParallelism) || total < bufferTakeoverParallelism*relay.DefaultMaxHeldBytes {
		return fmt.Errorf("derived replay hold bytes must not exceed buffer total bytes")
	}
	return nil
}
