// Package mediaworker implements the Relais media worker: a minimal WebRTC
// endpoint built from Pion's component libraries (pion/stun for ICE-lite,
// pion/dtls and pion/srtp for DTLS-SRTP, pion/rtp, pion/sdp) instead of
// Pion's PeerConnection.
//
// A media worker terminates one session per caller. A session is a single
// BUNDLEd, rtcp-muxed transport, and every session on a worker shares the
// worker's one UDP socket: its own, or a Socket shared with other workers so
// that sessions can move between them (Socket.Handover). Behind a relay
// (Config.Relay), callers reach the worker only through the relay's public
// address. For now the worker echoes the caller's media back: Opus audio and
// VP8 video, each on the worker's own outbound track with its own SSRC,
// sequence numbers and timestamps. It relays the caller's keyframe requests
// for the echoed video back to the caller's video source.
//
// The worker does not use webrtc.PeerConnection on purpose. It snapshots
// session state (ICE credentials, DTLS connection state, SRTP rollover
// counters, outbound track counters) to a fenced session store and resumes
// it on another worker after a planned move or crash takeover. A PeerConnection keeps that state private, so each
// session here keeps it in one plain value; see sessionState.
//
// # Cached video recovery
//
// Config.FrameCache is shared outside disposable workers. Only complete VP8
// frames (partition-zero start, contiguous packets, final marker) are appended,
// after releasing the session lock. An incomplete keyframe cannot replace the
// current group. Planned moves never replay. Crash resumes (SequenceMargin>0)
// default to cache plus PLI; DisableFrameCache and DisableResumePLI select each
// independently. Nil FrameCache leaves caching unconfigured. Relay-mode cache
// deletion belongs to the control plane, which knows the terminal call state;
// a stale worker's consent expiry or Close cannot erase a successor's frames.
//
// Current reads have their own configurable 150 ms timeout. Failure is a miss,
// and groups beyond either ReplayMaxDuration (1 s) or ReplayMaxBytes (256 KiB)
// are skipped whole. The 256 KiB and 1024-packet limits are hard ceilings.
// ReplayMaxBurstDuration defaults to one source frame interval (33 ms for a
// one-frame group). Admission uses half that deadline's nominal wire budget,
// including RTP/SRTP overhead, to leave headroom for timer and scheduling jitter.
// Criterion 4 depends on keyframe size: a keyframe larger than that budget is
// skipped in favour of PLI. Replay additionally allows less
// than margin minus the 5500-index staleness allowance and 65-index guard.
// Reservations must also preserve the number of remaining takeover margins.
// Missing, oversized, or unavailable cached media uses the PLI path.
//
// Before any replay ciphertext leaves, ResumeSession reserves R+1+64 indexes
// in HighestSentIndex, SeqOffset and AdvanceSinceSend and synchronously stores
// the snapshot outside the packet lock. The persisted ReplayFloor also rejects
// source packets rewriting at or below the burst. Subsequent resumes advance
// it to the snapshot high water mark, protecting live indexes too, especially
// on margin-zero moves. Reservation failure suppresses replay. Version 5 snapshots carry
// this floor and reject older versions. Encryption happens before adoption;
// a worker-tracked background task paces bytes at ReplayBitrate (10 Mbps),
// outside the session lock and shared UDP reader. Audio, other sessions and
// STUN continue. ResumeSession returns after adoption, releasing the takeover
// slot and call lock. The default deadline is one frame interval, checked at
// frame boundaries. A started frame finishes before deadline truncation, so a
// complete keyframe is never cut by the deadline. Every exit releases the gate.
// All skips and truncations are logged and counted in Worker.ReplayStats. PLI is requested both
// at adoption and after replay, since a response during replay could be gated.
// Shared-socket handovers skip replay and defer PLI until routed video arrives.
//
// The replay begins at last cached EchoTimestamp plus arrival age, clamped to
// [0,2 s], and at least one source frame interval ahead. Multi-frame groups
// supply their last source spacing; a one-frame group uses 3000 ticks (30 fps).
// Only an already-sent track applies the snapshot timestamp floor, avoiding a
// random unanchored timestamp being compared with zero. Frames are compressed
// to one RTP tick apart. The first live frame advances by the time spent sending
// replay and waiting for live media, then restores source timestamp spacing.
// This maps a paced 90 kHz source clock; a remote cache must retain wall arrival
// times and account for host clock differences.
//
// In this one-worker echo topology, cached frames were already seen by the
// caller. Replaying them restores a decodable older picture; it cannot recreate
// frames lost during the outage or make dependent live interframes decodable.
// A fresh live keyframe is still needed. The harness reports first decoded
// output and first decoded live output from the same kill instant, plus the
// one-frame-interval criterion measured from resumed media and observable
// PictureID/payload attribution. Its natural keyframe interval is normally 1 s.
// Its PLI responder rewinds an already encoded keyframe on the next 33 ms tick,
// with no encoder delay; real browser timing is measured separately by #13.
package mediaworker

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/relaytrace"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/udpbuffer"
	"github.com/relaishq/relais/internal/workerprobe"
	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"
)

const (
	defaultConnectTimeout = 30 * time.Second

	// ownershipTimeout bounds one session-owner store call.
	ownershipTimeout = 2 * time.Second
)

var (
	// ErrMoveBudget is temporary worker move-memory pressure. It is never an
	// agent Restore/identity failure and can be retried after reservations drain.
	ErrMoveBudget = errors.New("mediaworker: worker move budget unavailable")
	// ErrExportNotFlushed is a move-budget refusal that proves the source was
	// not fenced or removed by export. It also matches ErrMoveBudget.
	// A failed move can return this source to service without crash recovery.
	ErrExportNotFlushed = fmt.Errorf("%w: export has not flushed", ErrMoveBudget)
	// ErrExportIncompatible is a definitive preflight refusal: the host mailbox
	// is inconsistent, and export has neither paused nor fenced the source.
	ErrExportIncompatible = errors.New("mediaworker: export mailbox incompatible")
	// ErrUnsupportedOffer is returned when an SDP offer cannot be answered:
	// it is malformed, or it asks for something the media worker does not
	// support.
	ErrUnsupportedOffer = errors.New("mediaworker: unsupported offer")

	// ErrClosed is returned when the media worker has been closed.
	ErrClosed = errors.New("mediaworker: closed")
	// ErrDraining is a definite, retryable create refusal. No session was
	// accepted; the caller can place the offer on another worker.
	ErrDraining = errors.New("mediaworker: draining; retry placement")

	// ErrUnknownSession is returned when a session ID does not exist on this
	// media worker.
	ErrUnknownSession = errors.New("mediaworker: unknown session")

	// ErrRejoinRequired asks a returned worker to discard its old sessions
	// before acknowledging a second heartbeat. Until that acknowledgment the
	// control plane keeps it dead and excludes it from selections.
	ErrRejoinRequired = errors.New("mediaworker: rejoin requires empty sessions")
)

// Heartbeats is the worker-to-control-plane liveness boundary. The private
// worker address identifies a registration; later this can be a network call.
type Heartbeats interface{ Heartbeat(netip.AddrPort) error }

// Config configures a media worker.
type Config struct {
	// FunctionStartedAt is the invocation start for a short-lived carrier worker.
	FunctionStartedAt time.Time
	carrier           *carrierICE // default carrier for the tagged single-call fixture only
	Name              string      // configured worker name used in session leases
	// StoreProfile limits admission to dispatches reserved by managed control.
	StoreProfile bool
	// CloseIdleResources joins process-owned store maintenance before acknowledging retirement.
	CloseIdleResources func() error
	// PacketTrace optionally records ciphertext metadata after successful sends.
	// It is for fault investigations; the callback must return promptly.
	PacketTrace func(PacketTrace)
	// Agent selects per-call audio logic. Zero values keep the default echo.
	Agent AgentConfig
	// SnapshotLimits belongs to the operator, independently of registrations.
	SnapshotLimits SnapshotLimits
	splitLimits    SnapshotLimits
	// SplitCheckpoints admits new calls to the v10 store. Existing v10 calls
	// continue using it when admission is disabled.
	SplitCheckpoints bool

	// CheckpointEnvelope configures source index rates for safe crash recovery.
	CheckpointEnvelope CheckpointEnvelope
	// FrameCache lives outside workers. Share one Store across takeover targets.
	// Nil leaves caching unconfigured; the harness supplies shared memory by
	// default. Neither worker construction nor worker death owns this store.
	FrameCache framecache.Store
	// CacheReadTimeout defaults to 150 ms. Failure is a cache miss.
	CacheReadTimeout time.Duration
	// ReplayMaxDuration and ReplayMaxBytes default to 1 s and 256 KiB.
	// Groups above either limit are skipped whole; bytes cannot exceed 256 KiB.
	ReplayMaxDuration time.Duration
	ReplayMaxBytes    int
	// ReplayMaxBurstDuration limits paced wire time and live-video gating.
	// Default: one source frame interval, or 33 ms for a one-frame group.
	// Admission uses half this nominal wire-byte budget for scheduling headroom.
	// Deadline truncation occurs at a frame boundary, finishing a started frame.
	ReplayMaxBurstDuration time.Duration
	// ReplayBitrate caps the encrypted replay burst in bits/s. Default: 10 Mbps.
	ReplayBitrate int
	// DisableFrameCache disables writes and crash replay. Default: enabled.
	DisableFrameCache bool
	// DisableResumePLI disables takeover keyframe requests. Caller feedback
	// requests are still relayed normally. Default: request on takeover.
	DisableResumePLI bool

	// SnapshotInterval defaults to 100 ms. Encoding and storage run outside
	// the session lock, on a background goroutine, never on the packet path.
	SnapshotInterval time.Duration
	// HeartbeatInterval defaults to 100 ms; StartHeartbeats sets the receiver.
	HeartbeatInterval time.Duration

	// ListenAddr is the local UDP address of the worker's media socket. All
	// sessions on the worker share this one socket, so the IP must be
	// specific (not 0.0.0.0 or ::). Without a relay, its address is the
	// single host candidate advertised in every answer and must be reachable
	// by callers; browsers such as Chrome do not gather loopback candidates,
	// so they need a LAN address. Behind a relay it is a private address
	// that only the relay sends to. Defaults to "127.0.0.1:0".
	ListenAddr string

	// Relay, when set, puts the worker behind a relay: answers advertise the
	// relay's public address, and every packet goes to and from the relay
	// over the relay leg. Nil means callers reach the worker's socket
	// directly.
	Relay *RelayConfig

	// LoggerFactory is used by the worker and by the Pion components it
	// drives. Defaults to Pion's default logger factory.
	LoggerFactory logging.LoggerFactory

	// ConnectTimeout bounds ICE nomination plus the DTLS handshake for a new
	// session. For a carrier it separately bounds the wait for answer commit
	// and the handshake after nomination. Defaults to 30 seconds.
	ConnectTimeout time.Duration

	// RouteStickinessWindow keeps a caller address on its session for this
	// long after the session last authenticated an ICE check from it: until
	// then, another session's checks from that address are dropped, even
	// with valid credentials. Defaults to the consent timeout, 30 seconds. A
	// shared socket sets it from SocketConfig.RouteStickinessWindow.
	RouteStickinessWindow time.Duration

	// consentTimeout is RFC 7675's consent timeout, 30 seconds. It is not a
	// deployment setting; it is unexported so this package's tests can
	// shorten it.
	consentTimeout time.Duration

	// socket, set by Socket.NewWorker, is a media socket shared with other
	// workers; the worker attaches to it instead of listening on ListenAddr.
	socket *Socket

	// agentIdentity is reported in WorkerStatus.
	agentIdentity string
	// socketBuffers is what the worker's socket, or the shared one,
	// requested and got.
	socketBuffers udpbuffer.Result
}

// RelayConfig puts a media worker behind a relay. A worker behind a relay
// owns its UDP socket; it cannot also share a Socket.
type RelayConfig struct {
	DialOut bool

	// Addr is the relay's private relay-leg address. The worker sends every
	// packet there and accepts packets only from there.
	Addr netip.AddrPort

	// PublicAddr is the relay's public address: the single host candidate
	// in every answer.
	PublicAddr netip.AddrPort

	// Owners is the session-owner store the relay routes by. The worker
	// claims each new session, as owned by its own socket address, before it
	// returns the answer, and releases the session when it ends.
	Owners sessionstore.Store

	// StoreOutageBudget is live-call retention headroom (default 30 seconds).
	// Match the control plane and relay. It does not change checkpoint safety.
	StoreOutageBudget time.Duration
	// LeaseTTL overrides ownership lifetime, including outage headroom.
	// Zero selects 3 seconds plus StoreOutageBudget.
	LeaseTTL time.Duration
	// LeaseRenewInterval is independent of expiry. Default one second; an
	// explicit short LeaseTTL retains its historical TTL/3 cadence.
	LeaseRenewInterval time.Duration
}

// Worker is a media worker. It owns one UDP socket, or shares one with other
// workers (see Socket), and the sessions that run over it.
type Worker struct {
	commandMu    sync.RWMutex
	controlCycle atomic.Uint64
	idleTarget   *IdleWorkerTarget // guarded by commandMu
	idleExit     chan struct{}
	idleExitOnce sync.Once
	creates      createResults
	instance     string
	relaySlots   map[string]RelaySlot
	relayEpochs  map[string]uint64
	relayCutoffs map[string]uint64
	byRelayPath  map[relayPath]*session
	splitLimits  SnapshotLimits
	taskDrain    taskDrain
	moveBytes    atomic.Int64
	agents       agentCounters
	metrics      workerMetrics
	video        videoCounters
	callerVideo  []realtime.VideoFormat // what a new call's model takes as caller video (ADR 0021)
	videoSlots   chan struct{}          // worker-wide decode slots for agent video (ADR 0019)
	cfg          Config
	log          logging.LeveledLogger
	conn         packetConn // its own UDP socket, a port on a shared Socket, or the relay leg (relayConn)
	// localAddr is the UDP socket the worker reads: its own or the shared
	// Socket's. mediaAddr is where callers send: localAddr, or behind a
	// relay the relay's public address.
	linkReady        atomic.Bool
	observed         atomic.Pointer[netip.AddrPort]
	localAddr        netip.AddrPort
	mediaAddr        netip.AddrPort
	readDone         chan struct{}
	stopRenew        chan struct{}
	paused           atomic.Bool
	heartbeatStarted bool

	mu                        sync.Mutex
	sessions                  map[string]*session         // by session ID, which is also the worker's ICE ufrag
	byAddr                    map[netip.AddrPort]*session // caller addresses that passed an ICE check
	byAddrConsent             map[netip.AddrPort]time.Time
	exported                  map[string]exportedTenure // model-bridge exports by session ID (model_bridge_tenure.go)
	callLocks                 map[string]*callLock      // model-bridge adoption and export, by session ID
	sweeping                  bool                      // sweepExported runs
	closed                    bool
	draining                  bool
	running                   sync.WaitGroup // session goroutines
	replayStatsMu             sync.Mutex
	replayStats               ReplayStats
	cacheQueueMu              sync.Mutex
	cacheQueues               [cacheConsumers]chan cacheAppend
	cacheLastWarning          time.Time
	heldDropWarnedAt          atomic.Int64 // unix ns of the last held-queue overflow warning
	cacheQueueClosed          bool
	cachePending, cacheBytes  int
	cacheDropped, cacheErrors uint64

	// Test hooks, nil outside tests: afterTenureCheck runs in a model-bridge
	// ResumeSession after the exported-tenure check, afterExportCapture in
	// a model-bridge export after the capture, both under the call lock.
	afterTenureCheck   func(id string)
	afterExportCapture func(id string)
}

// New starts a media worker listening on cfg.ListenAddr.
func New(cfg Config) (*Worker, error) {
	if cfg.StoreProfile {
		if cfg.Relay == nil {
			return nil, errors.New("mediaworker: store profile requires a relay and managed create journal")
		}
		if _, ok := cfg.Relay.Owners.(createReservationReader); !ok {
			return nil, errors.New("mediaworker: store profile requires a managed create journal")
		}
	}
	if err := cfg.Agent.BridgeOutput.Validate(); err != nil {
		return nil, err
	}
	if name := cfg.Agent.Default; name != "" && cfg.Agent.Registrations[name] == nil {
		return nil, fmt.Errorf("mediaworker: default agent %q is not registered", name)
	}
	if err := validateVideoRegistrations(cfg.Agent); err != nil {
		return nil, err
	}
	if err := validateModelBridgeWorker(cfg); err != nil {
		return nil, err
	}
	// Only declared v2 registrations or split admission impose a cadence rule.
	// Opaque factory-only adapters still validate when a real session resolves.
	if len(cfg.Agent.Registrations) > 0 || cfg.SplitCheckpoints {
		if err := ValidateSnapshotProfiles(cfg); err != nil {
			return nil, err
		}
	} else if err := cfg.SnapshotLimits.defaults().validateResourceLimits(); err != nil {
		return nil, err
	}
	cfg.splitLimits = cfg.SnapshotLimits.splitDefaults()
	cfg.agentIdentity = agentIdentity(cfg) // before the defaults fill in echo
	cfg.Agent = cfg.Agent.defaults()
	cfg.SnapshotLimits = cfg.SnapshotLimits.defaults()
	cfg.CheckpointEnvelope = cfg.CheckpointEnvelope.Defaults()
	if cfg.SnapshotInterval <= 0 {
		cfg.SnapshotInterval = 100 * time.Millisecond
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 100 * time.Millisecond
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:0"
	}
	if cfg.LoggerFactory == nil {
		cfg.LoggerFactory = logging.NewDefaultLoggerFactory()
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = defaultConnectTimeout
	}
	if cfg.consentTimeout <= 0 {
		cfg.consentTimeout = defaultConsentTimeout
	}
	if cfg.RouteStickinessWindow <= 0 {
		cfg.RouteStickinessWindow = cfg.consentTimeout
	}
	if cfg.Relay != nil {
		relayCfg := *cfg.Relay
		if relayCfg.LeaseTTL <= 0 {
			relayCfg.LeaseTTL = sessionstore.WorkerLeaseTTL(relayCfg.StoreOutageBudget)
		}
		if relayCfg.LeaseRenewInterval <= 0 {
			relayCfg.LeaseRenewInterval = min(sessionstore.DefaultWorkerRenewInterval, max(relayCfg.LeaseTTL/3, time.Millisecond))
		}
		cfg.Relay = &relayCfg
	}
	if err := validateRelayConfig(cfg.Relay); err != nil {
		return nil, err
	}
	if cfg.socket != nil {
		if cfg.Relay != nil {
			return nil, errors.New("mediaworker: a worker on a shared Socket cannot also be behind a relay")
		}
		port, err := cfg.socket.attach()
		if err != nil {
			return nil, err
		}
		cfg.socketBuffers = cfg.socket.buffers

		return start(cfg, port, cfg.socket.LocalAddr()), nil
	}

	addr, err := net.ResolveUDPAddr("udp", cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("mediaworker: resolve listen address: %w", err)
	}
	if (addr.IP == nil || addr.IP.IsUnspecified()) && (cfg.Relay == nil || !cfg.Relay.DialOut) {
		return nil, fmt.Errorf("mediaworker: listen address %q must name a specific IP", cfg.ListenAddr)
	}

	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, fmt.Errorf("mediaworker: listen: %w", err)
	}
	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		_ = conn.Close()

		return nil, fmt.Errorf("mediaworker: unexpected local address %T", conn.LocalAddr())
	}
	localAddr := udpAddr.AddrPort()
	cfg.socketBuffers = udpbuffer.Apply(conn, udpbuffer.Worker)

	if cfg.Relay != nil {
		return start(cfg, newRelayConn(conn, cfg.Relay.Addr), localAddr), nil
	}

	return start(cfg, conn, localAddr), nil
}

// start runs a worker on conn.
func start(cfg Config, conn packetConn, localAddr netip.AddrPort) *Worker {
	localAddr = netip.AddrPortFrom(localAddr.Addr().Unmap(), localAddr.Port())
	mediaAddr := localAddr
	if cfg.Relay != nil {
		mediaAddr = cfg.Relay.PublicAddr
	}
	instance := rand.Text()
	if cfg.Relay != nil && cfg.Relay.DialOut {
		instance = sessionstore.DialOutInstancePrefix + instance
	}
	if cfg.FunctionStartedAt.IsZero() {
		cfg.FunctionStartedAt = time.Now()
	}
	worker := &Worker{
		callerVideo:   cfg.Agent.callerVideo(),
		videoSlots:    make(chan struct{}, cfg.Agent.Video.DecodeSlots),
		idleExit:      make(chan struct{}),
		instance:      instance,
		cfg:           cfg,
		splitLimits:   cfg.splitLimits,
		log:           cfg.LoggerFactory.NewLogger("mediaworker"),
		conn:          conn,
		localAddr:     localAddr,
		mediaAddr:     mediaAddr,
		readDone:      make(chan struct{}),
		stopRenew:     make(chan struct{}),
		sessions:      make(map[string]*session),
		byAddr:        make(map[netip.AddrPort]*session),
		byAddrConsent: make(map[netip.AddrPort]time.Time),
	}
	if cfg.SplitCheckpoints {
		worker.warnLegacyRegistrationFits()
	} else {
		if err := cfg.splitLimits.ValidateForInterval(cfg.SnapshotInterval); err != nil {
			worker.log.Warnf("bridge worker cannot adopt v10 with these split budgets: %v; change the named agent snapshot flag before receiving v10 calls", err)
		} else if minimum := 2 * splitComponentBudgets(cfg.splitLimits.MaxBytes, 8192).Total; cfg.splitLimits.BurstBytes < minimum {
			worker.log.Warnf("bridge worker cannot adopt v10: -agent-snapshot-burst-bytes=%d must be at least %d; increase -agent-snapshot-burst-bytes before receiving v10 calls", cfg.splitLimits.BurstBytes, minimum)
		}
	}
	if cfg.Relay != nil {
		workerprobe.Register(localAddr, worker.captureZombie)
		workerprobe.RegisterLifecycle(localAddr, workerprobe.Lifecycle{
			Kill: worker.kill, Pause: func(paused bool) {
				worker.paused.Store(paused)
				if !paused {
					worker.mu.Lock()
					for _, s := range worker.sessions {
						if s.unit.agent != nil && s.unit.agent.v2 != nil {
							s.wakePacer()
						}
					}
					worker.mu.Unlock()
				}
			},
			SnapshotReady: func(id string) bool {
				s := worker.session(id)
				if s == nil {
					return false
				}
				return s.unit.checkpoint.progress(checkpointProgressRequest{readiness: true}).known
			},
		})
	}
	for i := range worker.cacheQueues {
		worker.cacheQueues[i] = make(chan cacheAppend, cacheQueueFrames)
		worker.running.Add(1)
		go worker.runCacheAppends(worker.cacheQueues[i])
	}
	go worker.readLoop()
	if cfg.Relay != nil {
		worker.running.Add(1)
		go worker.renewLeases()
	}

	return worker
}

// MediaAddr returns the address callers send media to, which is the single
// host candidate in every answer: the worker's UDP socket (its own or a
// shared Socket), or, behind a relay, the relay's public address.
func (w *Worker) MediaAddr() netip.AddrPort {
	return w.mediaAddr
}

func (w *Worker) OwnerID() sessionstore.OwnerID {
	return sessionstore.OwnerID{Name: w.cfg.Name, Instance: w.instance}
}

// LocalAddr returns the observed relay endpoint after binding, or the local
// socket address before binding.
func (w *Worker) LocalAddr() netip.AddrPort {
	if addr := w.observed.Load(); addr != nil {
		return *addr
	}
	return w.localAddr
}

// SocketBuffers reports the buffer sizes requested and got on the UDP
// socket LocalAddr names.
func (w *Worker) SocketBuffers() udpbuffer.Result {
	return w.cfg.socketBuffers
}

// CreateSession answers a caller's SDP offer. It creates a session that
// starts answering the caller's ICE checks at once, and returns the session
// ID and the SDP answer. The answer advertises ICE-lite, BUNDLE, rtcp-mux and
// a single host candidate. Behind a relay, the session is claimed in the
// session-owner store before the answer is returned, so the relay can route
// the caller's first ICE check.
func (w *Worker) CreateSession(ctx context.Context, offerSDP string) (string, string, error) {
	return w.createSession(ctx, offerSDP, "", nil)
}

// CreateSessionWithLease returns the placed tenure in the same acknowledgement,
// so a control-plane store outage cannot erase its cleanup token.
func (w *Worker) CreateSessionWithLease(ctx context.Context, offerSDP string) (id, answer string, lease sessionstore.Lease, err error) {
	id, answer, err = w.createSession(ctx, offerSDP, "", func(placed sessionstore.Lease) { lease = placed })
	return
}

func (w *Worker) createSession(ctx context.Context, offerSDP, slotID string, placed func(sessionstore.Lease)) (sessionID, answerSDP string, err error) {
	if w.cfg.StoreProfile {
		return "", "", ErrControlAdmission
	}
	return w.admitSession(ctx, offerSDP, slotID, placed)
}

func (w *Worker) admitSession(ctx context.Context, offerSDP, slotID string, placed func(sessionstore.Lease)) (sessionID, answerSDP string, err error) {
	if w.cfg.Relay != nil && w.cfg.Relay.DialOut && !w.linkReady.Load() {
		return "", "", ErrNotEstablished
	}

	w.mu.Lock()
	draining := w.draining
	w.mu.Unlock()
	if draining {
		return "", "", ErrDraining
	}
	offer, err := parseOffer(offerSDP, w.callerVideo...)
	if err != nil {
		return "", "", err
	}

	carrier := w.cfg.carrier
	var candidates []carrierCandidate
	if carrier != nil {
		candidates = carrierCandidates(offer, carrier.eligible)
		if carrier.bridge != nil {
			if err := carrier.bridge.permit(ctx, candidates); err != nil {
				return "", "", &createStepError{err, "carrier"}
			}
		}
	}
	return w.admitOffer(ctx, offerSDP, slotID, placed, offer, carrier, sessionstore.ControlLease{}, candidates)
}

func (w *Worker) admitOffer(ctx context.Context, offerSDP, slotID string, placed func(sessionstore.Lease), offer *remoteOffer, carrier *carrierICE, guard sessionstore.ControlLease, candidates []carrierCandidate) (sessionID, answerSDP string, err error) {
	sess, err := newSessionWithCarrier(w, offer, carrier, guard)
	if err != nil {
		return "", "", err
	}

	path := w.initialRelay(slotID)
	if carrier != nil && carrier != w.cfg.carrier {
		path = &RelaySlot{ID: "turn:" + sess.id, Leg: carrier.leg, Public: carrier.bridge.public}
	}
	if slotID != "" && path == nil {
		sess.close()
		return "", "", ErrRelayUnsupported
	}
	if path != nil {
		sess.mu.Lock()
		sess.state.Version = relaySessionStateVersion
		if sess.unit.agentState.V2 != nil {
			sess.state.Version = agentRelayStateVersion
		}
		sess.state.ICE.Relay = path
		sess.state.RestartIdentity, err = restartIdentity(offerSDP, offer)
		sess.mu.Unlock()
		if err != nil {
			sess.close()
			return "", "", err
		}
		traceRestartOffer("worker-restart-initial", sess.id, offerSDP)
	}
	answer, err := buildAnswer(offer, sess.answerParams())
	if err != nil {
		sess.close()

		return "", "", err
	}
	if err := w.claim(ctx, sess); err != nil {
		sess.close()

		return "", "", &createStepError{err, "store"}
	}

	if sess.state.ICE.Relay != nil && (carrier == nil || sess.unit.carrierGuard.Holder == "") {
		a, ok := w.cfg.Relay.Owners.(sessionstore.RelayAssignments)
		if !ok {
			sess.close()
			w.release(sess)
			return "", "", ErrRelayUnsupported
		}
		if err := a.CASRelay(ctx, sess.unit.lease, sessionstore.RelayAssignment{}, sessionstore.RelayAssignment{Slot: sess.state.ICE.Relay.ID}); err != nil {
			sess.close()
			w.release(sess)
			return "", "", &createStepError{err, "store"}
		}
	}

	w.mu.Lock()
	if w.closed || w.draining {
		refusal := ErrClosed
		if w.draining {
			refusal = ErrDraining
		}
		w.mu.Unlock()
		sess.close()
		if refusal == ErrDraining {
			// A definite draining refusal is retry permission. A failed release
			// cannot grant that permission while the unregistered claim may remain.
			if err := w.releaseLease(sess); err != nil {
				return "", "", privateapi.Uncertain(fmt.Errorf("mediaworker: unregistered claim cleanup: %w", &createStepError{err, "store"}))
			}
		} else {
			w.release(sess)
		}

		return "", "", refusal
	}
	w.sessions[sess.id] = sess
	if placed != nil {
		placed(sess.unit.lease)
	} // before any renewal/close can inspect the registered session
	w.running.Add(3)
	w.mu.Unlock()
	go func() { defer w.running.Done(); sess.agentLoop() }()
	go func() { defer w.running.Done(); sess.unit.checkpoint.run(sess.ctx) }()

	go func() {
		defer w.running.Done()
		sess.run()
	}()

	if carrier != nil {
		sess.mu.Lock()
		// With a bridge, CreatePermission succeeded for these IPs before
		// admission. Without a bridge, the test fixture owns the permissions. A restart
		// can omit candidates without removing the allocation's permissions.
		sess.carrierPeers = make(map[netip.Addr]bool, len(candidates))
		for _, candidate := range candidates {
			sess.carrierPeers[candidate.addr.Addr()] = true
		}
		answer = carrier.answerLocked(sess, &sess.state.ICE, candidates, answer)
		if sess.nomination == nil && sess.ctx.Err() == nil {
			sess.commitTimer = time.AfterFunc(w.cfg.ConnectTimeout, sess.close)
		}
		sess.mu.Unlock()
	}
	return sess.id, answer, nil
}

// EndSession hangs up a session.
func (w *Worker) EndSession(sessionID string) error {
	sess := w.session(sessionID)
	if sess == nil {
		return ErrUnknownSession
	}
	sess.close()
	return sess.closeErr
}

// Close hangs up every session and closes the worker's socket.
func (w *Worker) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()

		return nil
	}
	if w.cfg.Relay != nil {
		workerprobe.Remove(w.localAddr)
	}
	w.closed = true
	close(w.stopRenew)
	sessions := make([]*session, 0, len(w.sessions))
	for _, sess := range w.sessions {
		sessions = append(sessions, sess)
	}
	w.mu.Unlock()

	// Sessions send close_notify, so the socket stays open until they end.
	var releaseErr error
	for _, sess := range sessions {
		sess.close()
		if sess.closeErr != nil {
			releaseErr = errors.Join(releaseErr, sess.closeErr)
		}
	}
	w.running.Wait()

	err := w.conn.Close()
	<-w.readDone

	if releaseErr != nil {
		return errors.Join(err, releaseErr)
	}
	return err
}

// readLoop reads the worker's socket. STUN goes to the ICE-lite responder;
// everything else goes to the session that owns the sender's address
// (RFC 7983 demultiplexing happens in the session). Behind a relay, the
// sender is the caller that the relay-leg header names. It times its busy
// periods for relais_worker_read_burst_drain_seconds (readBursts).
func (w *Worker) readLoop() {
	defer close(w.readDone)

	buf := make([]byte, receiveMTU)
	bursts := readBursts{drain: &w.metrics.readBurstDrain}
	for {
		n, from, err := w.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				bursts.end()
				return
			}
			w.log.Debugf("read: %v", err)

			continue
		}
		bursts.read(time.Now())
		w.receivePacket(buf[:n], from)
		bursts.processed(time.Now())
	}
}

func (w *Worker) receivePacket(pkt []byte, from netip.AddrPort) {
	if c, ok := w.conn.(*relayConn); ok {
		c.packetMu.RLock()
		defer c.packetMu.RUnlock()
		if !c.allowed(c.lastRelay) {
			return
		}
	}
	if w.paused.Load() {
		return
	}
	w.metrics.packetsIn.Add(1)
	w.metrics.bytesIn.Add(uint64(len(pkt)))
	from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())

	if stun.IsMessage(pkt) {
		w.handleSTUNVia(pkt, from, w.receivedLeg())

		return
	}
	if sess := w.sessionAtRelay(from, w.receivedLeg()); sess != nil {
		leg := w.receivedLeg()
		if relaytrace.Enabled() {
			relaytrace.Emit("worker-arrival", leg.String(), pkt)
		}
		path := relayPath{leg, from}
		if isRTPOrRTCP(pkt) {
			// Authorization and SRTP processing share the packet lock, so
			// rollback cannot revoke the path between admission and decrypt.
			sess.handleSRTPPacket(earlyPacket{data: pkt, rtcp: isRTCP(pkt), path: path})
			return
		}
		sess.mu.Lock()
		allowed := sess.acceptsRelayPath(path, false)
		sess.mu.Unlock()
		if allowed {
			if relaytrace.Enabled() {
				relaytrace.Emit("worker-input", leg.String(), pkt)
			}
			sess.handlePacket(pkt)
		} else {
			if relaytrace.Enabled() {
				relaytrace.Emit("worker-reject", leg.String(), pkt)
			}
		}
	}
}

// RequestKeyframe recovers video after a replay that became incomplete after
// resume. It uses the existing bounded SRTCP path and retries on incoming video
// if the SSRC is not known yet or the SRTCP allowance is temporarily exhausted.
func (w *Worker) RequestKeyframe(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := w.session(id)
	if s == nil {
		return ErrUnknownSession
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fenced.Load() {
		return ErrClosed
	}
	if !s.state.Video.negotiated() || w.cfg.DisableResumePLI {
		return nil
	}
	s.needsKeyframe = true
	s.requestKeyframe("relay-replay-incomplete")
	return nil
}

func (w *Worker) session(id string) *session {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.sessions[id]
}

func (w *Worker) sessionAt(addr netip.AddrPort) *session {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.byAddr[addr]
}

// mapAddr maps addr to sess, on the worker and on a shared socket, after
// sess has authenticated an ICE check from it, and reports whether it did.
// It refuses when sess has ended, or when another session authenticated a
// check from addr within the stickiness window (byAddrConsent holds when
// each address last passed one). It runs under sess.mu, before the check
// changes nomination or consent.
func (w *Worker) mapAddr(addr netip.AddrPort, sess *session) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.sessions[sess.id] != sess {
		return false
	}
	now := time.Now()
	if incumbent := w.byAddr[addr]; incumbent != nil && incumbent.id != sess.id &&
		now.Sub(w.byAddrConsent[addr]) < w.cfg.RouteStickinessWindow {
		return false
	}
	if !w.learnFlow(addr, sess.id) {
		return false
	}
	w.byAddr[addr] = sess
	w.byAddrConsent[addr] = now
	return true
}

func (w *Worker) send(pkt []byte, to netip.AddrPort) (int, error) {
	n, err := w.conn.WriteToUDPAddrPort(pkt, to)
	if err == nil {
		w.metrics.packetsOut.Add(1)
		w.metrics.bytesOut.Add(uint64(n))
	}
	return n, err
}

// forget removes a closed session and its caller addresses. Behind a relay
// it also releases the session in the session-owner store, if it was the
// session registered under that ID (a duplicate that failed to register is
// ending, not the live one). Exported sessions retain their lease for the
// control plane to transfer; a stale lease can never release a successor.
func (w *Worker) forget(sess *session) {
	w.mu.Lock()
	registered := w.sessions[sess.id] == sess
	if registered {
		delete(w.sessions, sess.id)
	}
	for path, owner := range w.byRelayPath {
		if owner == sess {
			delete(w.byRelayPath, path)
		}
	}
	for addr, owner := range w.byAddr {
		if owner == sess {
			delete(w.byAddr, addr)
			delete(w.byAddrConsent, addr)
		}
	}
	w.mu.Unlock()

	if registered && !sess.fenced.Load() {
		w.release(sess)
	}
}

// claim records the worker as a session's owner, so the relay routes the
// session's caller here. Without a relay there is nothing to claim.
func (w *Worker) claim(ctx context.Context, sess *session) error {
	if w.cfg.Relay == nil {
		return nil
	}

	// Keep Close's wait count nonzero while a claim can enqueue cleanup.
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return ErrClosed
	}
	w.running.Add(1)
	w.mu.Unlock()
	defer w.running.Done()
	ctx, cancel := context.WithTimeout(ctx, ownershipTimeout)
	defer cancel()

	var lease sessionstore.Lease
	var err error
	if c := sess.carrier; c != nil && sess.unit.carrierGuard.Holder != "" {
		store, ok := w.cfg.Relay.Owners.(sessionstore.CarrierStore)
		if !ok {
			return sessionstore.ErrCarrierUnsupported
		}
		lease, err = store.ClaimCarrier(ctx, sess.unit.carrierGuard, sess.id, w.OwnerID(), w.cfg.Relay.LeaseTTL, c.allocation)
	} else {
		lease, err = w.cfg.Relay.Owners.Claim(ctx, sess.id, w.OwnerID(), w.cfg.Relay.LeaseTTL)
	}
	if err != nil {
		var transient *sessionstore.TransientError
		if errors.As(err, &transient) && transient.Candidate != nil {
			candidate := *transient.Candidate
			w.running.Go(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), ownershipTimeout)
				defer cancel()
				// Settlement fences a delayed claim as well as finding a committed one.
				// Conditional release can never remove a successor's tenure.
				if resolver, ok := w.cfg.Relay.Owners.(sessionstore.TransitionResolver); ok {
					settled, committed, settleErr := resolver.Settle(cleanup, candidate)
					if settleErr == nil && !committed {
						return
					}
					if committed {
						candidate = settled
					}
				}
				if releaseErr := w.cfg.Relay.Owners.Release(cleanup, candidate); releaseErr != nil {
					w.log.Warnf("session %s: uncertain claim cleanup: %v", sess.id, releaseErr)
				}
			})
		}
		return fmt.Errorf("mediaworker: claim session %s: %w", sess.id, err)
	}

	sess.unit.lease = lease
	return nil
}

func (w *Worker) release(sess *session) {
	if err := w.releaseLease(sess); err != nil {
		w.log.Warnf("session %s: release lease: %v", sess.id, err)
	}
}

func (w *Worker) releaseLease(sess *session) error {
	if w.cfg.Relay == nil {
		return nil
	}
	sess.mu.Lock()
	lease := sess.unit.lease
	sess.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), ownershipTimeout)
	defer cancel()
	return w.cfg.Relay.Owners.Release(ctx, lease)
}

// renewLeases keeps live sessions owned. A lost token fences silently, so
// closing the old transport cannot end the call running on its successor.
func (w *Worker) renewLeases() {
	defer w.running.Done()

	interval := w.cfg.Relay.LeaseRenewInterval
	if interval <= 0 {
		interval = min(sessionstore.DefaultWorkerRenewInterval, max(w.cfg.Relay.LeaseTTL/3, time.Millisecond))
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-w.stopRenew:
			return
		case <-ticker.C:
			if w.paused.Load() {
				continue
			}
			w.mu.Lock()
			sessions := make([]*session, 0, len(w.sessions))
			for _, sess := range w.sessions {
				sessions = append(sessions, sess)
			}
			w.mu.Unlock()
			var renewals sync.WaitGroup
			if refresher, ok := w.cfg.Relay.Owners.(sessionstore.WorkerIndexRefresher); ok && len(sessions) > 0 {
				// Exactly one non-droppable index refresh per worker renewal tick.
				renewals.Go(func() {
					ctx, cancel := context.WithTimeout(context.Background(), ownershipTimeout)
					defer cancel()
					if err := refresher.RefreshWorkerIndex(ctx, w.OwnerID(), w.cfg.Relay.LeaseTTL); err != nil {
						w.log.Warnf("refresh worker index: %v", err)
					}
				})
			}
			// At most 32 lease renewals in flight. A slow session must not
			// serialize every other lease behind its ownership timeout.
			slots := make(chan struct{}, 32)
			for _, sess := range sessions {
				slots <- struct{}{}
				renewals.Go(func() {
					defer func() { <-slots }()
					w.renewLease(sess)
				})
			}
			renewals.Wait()
		}
	}
}

func (w *Worker) renewLease(sess *session) {
	sess.mu.Lock()
	lease, fenced := sess.unit.lease, sess.fenced.Load()
	var permitScope BridgeOutputScope
	if sess.unit.agent != nil && sess.unit.agent.v2 != nil && sess.unit.agent.v2.bridge != nil && sess.unit.agent.v2.bridge.state != nil {
		permitScope = BridgeOutputScope(sess.unit.agent.v2.bridge.state.Scope)
	}
	modelRenewal := sess.modelRenewalLocked()
	sess.mu.Unlock()
	if fenced {
		return
	}

	ctx, cancel := context.WithTimeout(sess.ctx, ownershipTimeout)
	renewalStart := time.Now()
	renewed, err := w.cfg.Relay.Owners.Renew(ctx, lease, w.cfg.Relay.LeaseTTL)
	cancel()
	sess.mu.Lock()
	if err == nil {
		sess.unit.lease = renewed
	}
	sess.cacheBridgeRenewal(permitScope, renewalStart, err == nil)
	sess.cacheModelRenewal(modelRenewal, renewalStart, err == nil)

	lost := errors.Is(err, sessionstore.ErrLeaseLost) && !sess.fenced.Load()
	if lost {
		sess.fenced.Store(true)
	}
	sess.mu.Unlock()
	if lost {
		w.log.Warnf("session %s: lease lost; fenced", sess.id)
		sess.close()
	} else if err != nil && sess.ctx.Err() == nil {
		w.log.Warnf("session %s: renew lease: %v", sess.id, err)
	}
}

func validateRelayConfig(cfg *RelayConfig) error {
	switch {
	case cfg == nil:
		return nil
	case !cfg.Addr.IsValid():
		return errors.New("mediaworker: Relay.Addr is required")
	case !cfg.PublicAddr.IsValid() || cfg.PublicAddr.Addr().IsUnspecified():
		return errors.New("mediaworker: Relay.PublicAddr must name a specific IP and port")
	case cfg.Owners == nil:
		return errors.New("mediaworker: Relay.Owners is required")
	default:
		return nil
	}
}

// StartHeartbeats connects this worker to the control plane once registered.
// Calling it twice or after Close is harmless. Closing/killing the worker
// stops heartbeats alongside lease renewal.
func (w *Worker) StartHeartbeats(receiver Heartbeats) {
	w.mu.Lock()
	if w.closed || w.heartbeatStarted {
		w.mu.Unlock()
		return
	}
	w.heartbeatStarted = true
	w.running.Add(1)
	w.mu.Unlock()
	w.heartbeat(receiver)
	go func() {
		defer w.running.Done()
		ticker := time.NewTicker(w.cfg.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-w.stopRenew:
				return
			case <-ticker.C:
				if !w.paused.Load() {
					w.heartbeat(receiver)
				}
			}
		}
	}()
}

// kill is reachable only through the internal harness probe. Close the
// snapshot writers first, then close the socket and silently discard every
// session. No export, final put,
// release or close_notify reaches the caller, as with process death.
func (w *Worker) kill() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	close(w.stopRenew)
	sessions := make([]*session, 0, len(w.sessions))
	for _, s := range w.sessions {
		sessions = append(sessions, s)
	}
	w.mu.Unlock()
	for _, s := range sessions {
		s.fenced.Store(true)
		s.cancel() // releases gates and cancels in-flight puts before socket close
	}
	// Synchronize with each writer so no put can slip past socket shutdown.
	for _, s := range sessions {
		s.unit.checkpoint.wait()
	}
	err := w.conn.Close()
	for _, s := range sessions {
		s.close()
	}
	w.running.Wait()
	<-w.readDone
	workerprobe.Remove(w.localAddr)
	return err
}

// heartbeat performs the rejoin acknowledgment before becoming selectable.
// A returning worker's old sessions may not have observed their lost leases
// yet. Fence them synchronously; a subsequent move back to this address must
// never encounter their old contexts or errSessionExists.
func (w *Worker) heartbeat(receiver Heartbeats) {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return
	}
	if !errors.Is(receiver.Heartbeat(w.LocalAddr()), ErrRejoinRequired) {
		return
	}
	w.mu.Lock()
	sessions := make([]*session, 0, len(w.sessions))
	for _, s := range w.sessions {
		sessions = append(sessions, s)
	}
	w.mu.Unlock()
	for _, s := range sessions {
		s.fenced.Store(true)
		s.cancel()
		s.close()
	}
	w.mu.Lock()
	closed = w.closed
	w.mu.Unlock()
	if !closed {
		_ = receiver.Heartbeat(w.LocalAddr())
	}
}

func (c Config) cacheEnabled() bool { return c.FrameCache != nil && !c.DisableFrameCache }
