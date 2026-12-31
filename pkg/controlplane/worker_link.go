package controlplane

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/internal/workerlink"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// ErrWorkerLinkUnavailable is a retryable command-path failure, never evidence of death.
var ErrWorkerLinkUnavailable = workerlink.ErrUnavailable

// ErrWorkerCommandNotSent proves a worker command was rejected before handler dispatch.
var ErrWorkerCommandNotSent = privateapi.ErrNotSent

// LinkHello replaces the initial status dial. Sequence increases per attempt
// within one process instance, so a delayed old stream cannot replace a new one.
type LinkHello struct {
	Instance   string                   `json:"instance"`
	Sequence   uint64                   `json:"sequence"`
	Release    string                   `json:"release"`
	Contract   int                      `json:"contract"`
	DeathCycle uint64                   `json:"death_cycle"`
	Status     mediaworker.WorkerStatus `json:"status"`
}
type LinkWelcome struct {
	FunctionGone bool   `json:"function_gone,omitempty"`
	Token        string `json:"token"`
	DeathCycle   uint64 `json:"death_cycle"`
}
type LinkAddress struct {
	Address netip.AddrPort `json:"address"`
}

type linkEntry struct {
	legRelay       *RemoteRelay // guarded by admission
	legToken       string
	drain          *legDrain // guarded by WorkerLinks.jobsMu
	mu             sync.Mutex
	admission      chan struct{}
	peer           *workerlink.Peer
	instance       string
	activeInstance string
	restoring      bool
	sequence       uint64
	remote         *RemoteWorker
}

// WorkerLinks owns only command availability. It never calls detect, Transfer
// or heartbeat. New names can be admitted when authenticated registration is enabled.
type WorkerLinks struct {
	ctx       context.Context
	cancel    context.CancelFunc
	jobsMu    sync.Mutex
	jobs      sync.WaitGroup
	closeOnce sync.Once
	plane     *Plane
	relay     *RemoteRelay
	entriesMu sync.RWMutex
	entries   map[string]*linkEntry
	stopping  atomic.Bool
}

func (p *Plane) ConfigureDialOut(names []string, r *RemoteRelay) *WorkerLinks {
	ctx, cancel := context.WithCancel(context.Background())
	links := &WorkerLinks{plane: p, relay: r, ctx: ctx, cancel: cancel, entries: make(map[string]*linkEntry)}
	for _, name := range names {
		links.ensureEntry(name)
	}
	p.links = links
	return links
}

func (l *WorkerLinks) entry(name string) *linkEntry {
	l.entriesMu.RLock()
	defer l.entriesMu.RUnlock()
	return l.entries[name]
}
func (l *WorkerLinks) ensureEntry(name string) *linkEntry {
	l.entriesMu.Lock()
	defer l.entriesMu.Unlock()
	if e := l.entries[name]; e != nil {
		return e
	}
	entry := &linkEntry{admission: make(chan struct{}, 1)}
	entry.remote = &RemoteWorker{URL: "http://dial-out", Client: &http.Client{Timeout: privateapi.Timeout, Transport: &linkTransport{links: l, name: name, entry: entry}}}
	l.entries[name] = entry
	return entry
}
func (l *WorkerLinks) Handler(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /private/workers/{name}/link", l.serve)
	mux.HandleFunc("GET /private/workers/{name}/status", func(w http.ResponseWriter, r *http.Request) {
		if !l.plane.authorizeWorker(w, r) {
			return
		}
		e := l.entry(r.PathValue("name"))
		if e == nil {
			http.NotFound(w, r)
			return
		}
		status, err := e.remote.Status(r.Context())
		if err != nil {
			privateapi.Error(w, err, RemoteErrors)
			return
		}
		privateapi.Write(w, status)
	})
	mux.HandleFunc("GET /private/workers/{name}/metrics", func(w http.ResponseWriter, r *http.Request) {
		e := l.entry(r.PathValue("name"))
		if e == nil {
			http.NotFound(w, r)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, e.remote.URL+"/metrics", nil)
		if err != nil {
			privateapi.Error(w, err, RemoteErrors)
			return
		}
		reply, err := e.remote.Client.Do(req)
		if err != nil {
			privateapi.Error(w, err, RemoteErrors)
			return
		}
		defer func() { _ = reply.Body.Close() }()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		w.WriteHeader(reply.StatusCode)
		_, _ = io.Copy(w, reply.Body)
	})
	mux.Handle("/", next)
	return mux
}
func (l *WorkerLinks) setAvailable(name string, entry *linkEntry, peer *workerlink.Peer, up bool) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.peer != peer {
		return
	}
	p := l.plane
	p.mu.Lock()
	defer p.mu.Unlock()
	if w := p.workers[name]; w != nil && w.worker == entry.remote {
		o := &w.observation
		if up {
			if o.linkSeen {
				o.linkReconnects++
			}
			o.linkSeen = true
			if !o.linkDownSince.IsZero() {
				o.linkDownTotal += time.Since(o.linkDownSince)
				o.linkDownSince = time.Time{}
			}
		} else if o.linkDownSince.IsZero() {
			o.linkDownSince = time.Now()
		}
		if o.linkDown == up {
			o.linkDown = !up
			p.loadVersion++
			p.observationChangedLocked()
		}
	}

}
func (l *WorkerLinks) serve(rw http.ResponseWriter, req *http.Request) {
	if !l.plane.requestProof.Accepts(l.plane.credential, req, req.PathValue("name")) {
		http.Error(rw, "worker credential refused", http.StatusForbidden)
		return
	}
	name := req.PathValue("name")
	entry := l.entry(name)
	if entry == nil && (!l.plane.dynamicWorkerName(name) || !validRegistrationName(name)) {
		http.Error(rw, "worker not configured for dial-out", http.StatusForbidden)
		return
	}
	if req.ProtoMajor != 2 {
		http.Error(rw, "HTTP/2 required", http.StatusHTTPVersionNotSupported)
		return
	}
	if l.stopping.Load() || !l.plane.controlAuthority() {
		http.Error(rw, "control not ready", http.StatusServiceUnavailable)
		return
	}
	rc := http.NewResponseController(rw)
	_ = rc.SetReadDeadline(time.Now().Add(privateapi.Timeout))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
	observedHello := time.Now()
	var hello LinkHello
	digest := sha256.New()
	if err := workerlink.ReadValue(io.TeeReader(req.Body, digest), "hello", &hello); err != nil || !workerauth.BodyMatches(req, digest.Sum(nil)) {
		http.Error(rw, "invalid signed link hello", http.StatusForbidden)
		return
	}
	owner := sessionstore.OwnerID{Name: name, Instance: hello.Instance}
	if !owner.DialOut() || hello.Instance != hello.Status.Instance || hello.Sequence == 0 || hello.Contract != workerlink.ContractVersion || !hello.Status.InventoryKnown || hello.Status.Truncated {
		http.Error(rw, "invalid link hello", http.StatusConflict)
		return
	}
	if l.plane.producerCoverage != nil {
		if err := coveredWorkerStatus(name, hello.Status); err != nil || hello.Status.Instance != hello.Instance {
			http.Error(rw, "scale-to-zero store profile requires a covered worker and matching instance", http.StatusConflict)
			return
		}
	}
	if entry == nil {
		p := l.plane
		p.joinMu.Lock()
		p.mu.Lock()
		occupied := p.workers[name] != nil
		p.mu.Unlock()
		if !occupied {
			entry = l.ensureEntry(name)
		} else {
			entry = l.entry(name)
		}
		p.joinMu.Unlock()
		if entry == nil {
			http.Error(rw, "worker name uses a different command path", http.StatusConflict)
			return
		}
	}
	// Serialize admission separately from command access. Waiting admissions
	// honor cancellation; network/store work never holds the command mutex.
	select {
	case entry.admission <- struct{}{}:
	case <-req.Context().Done():
		// An already canceled first request may have created the only entry.
		select {
		case entry.admission <- struct{}{}:
			l.discardUnregistered(name, entry)
			<-entry.admission
		default:
		}
		return
	}
	admitting := true
	defer func() {
		if admitting {
			// A tentative name must not reserve the command path after refusal.
			l.discardUnregistered(name, entry)
			<-entry.admission
		}
	}()
	if l.entry(name) != entry {
		http.Error(rw, "registration changed", http.StatusConflict)
		return
	}
	if err := l.restoreIdentity(req.Context(), name, entry); err != nil {
		http.Error(rw, "worker identity unavailable", http.StatusServiceUnavailable)
		return
	}
	p := l.plane
	entry.mu.Lock()
	p.mu.Lock()
	old := p.workers[name]
	if old != nil && (old.retiring || old.observation.idle != nil && old.observation.idle.Confirmed && old.observation.idle.Target.Instance == hello.Instance) {
		p.mu.Unlock()
		entry.mu.Unlock()
		http.Error(rw, "worker retirement in progress", http.StatusServiceUnavailable)
		return
	}
	canReplace := old != nil && old.observation.canReplaceInstance(old.reserved)
	cycle := uint64(0)
	if old != nil {
		cycle = old.observation.deathCycle
	}
	p.mu.Unlock()
	if old == nil && (!entry.restoring || entry.instance != hello.Instance) && p.dynamicWorkerName(name) && (hello.Status.Sessions != 0 || len(hello.Status.Inventory) != 0) {
		entry.mu.Unlock()
		http.Error(rw, "new worker must join empty", http.StatusConflict)
		return
	}
	if old != nil && old.worker != entry.remote {
		entry.mu.Unlock()
		http.Error(rw, "worker name uses a different command path", http.StatusConflict)
		return
	}
	carrier := p.carrierWorkerName(name)
	if carrier && p.launcher != nil && (!hello.Status.CarrierCapable || entry.instance != "" && entry.instance != hello.Instance || entry.instance == "" && !p.launcher.expected(name)) {
		entry.mu.Unlock()
		rw.Header().Set("Content-Type", "application/octet-stream")
		_ = workerlink.WriteValue(rw, "welcome", LinkWelcome{FunctionGone: true})
		return
	}
	if entry.instance != "" && (entry.instance != hello.Instance && (old == nil || !canReplace) || entry.instance == hello.Instance && hello.Sequence <= entry.sequence) {
		entry.mu.Unlock()
		http.Error(rw, "stale worker instance or link", http.StatusConflict)
		return
	}
	// On a fresh control, the durable instance authenticates the worker's
	// known cycle. It cannot grant any lease; rebuild still validates epochs.
	restoring := entry.restoring && entry.instance == hello.Instance
	if restoring {
		cycle = max(cycle, hello.DeathCycle)
	}
	if hello.DeathCycle > cycle && old != nil && entry.activeInstance != "" {
		entry.mu.Unlock()
		http.Error(rw, "stale control death cycle", http.StatusConflict)
		return
	}
	instanceChanged := entry.activeInstance != "" && entry.activeInstance != hello.Instance
	entry.mu.Unlock()
	target := l.relay
	if entry.legRelay != nil {
		target = entry.legRelay
	}
	// A cold carrier worker can precede its deployment relay, whose host may be
	// off and answer nothing. Its first leg is bound later on the command stream,
	// so the hello never spends its handshake time on that relay.
	p.mu.Lock()
	relays := len(p.relaySet)
	cold := relays == 1 && p.config.CarrierCredentials != nil && hello.Status.CarrierCapable && carrier && (old == nil || !old.addr.IsValid())
	p.mu.Unlock()
	token := ""
	if target != nil && !cold {
		candidate := randomToken()
		pinned, err := target.pinRoute(req.Context(), p, nil)
		if err == nil {
			target = pinned
			err = target.ExpectWorker(req.Context(), candidate, owner)
		}
		if err == nil {
			token = candidate
		} else if old != nil && old.addr.IsValid() {
			http.Error(rw, "relay unavailable", http.StatusServiceUnavailable)
			return
		}
	}

	rw.Header().Set("Content-Type", "application/octet-stream")
	rw.WriteHeader(http.StatusOK)
	if err := workerlink.WriteValue(rw, "welcome", LinkWelcome{Token: token, DeathCycle: cycle}); err != nil {
		return
	}
	var address LinkAddress
	if err := workerlink.ReadValue(req.Body, "address", &address); err != nil {
		return
	}
	if address.Address.IsValid() != (token != "") {
		return
	}
	p.mu.Lock()
	old = p.workers[name]
	duplicate := p.owner(address.Address)
	canReplace = old != nil && old.observation.canReplaceInstance(old.reserved)
	flapBack := old != nil && old.addr == address.Address && old.rebindTarget.IsValid() && !old.previousAddr.IsValid() && !instanceChanged
	p.mu.Unlock()
	if address.Address.IsValid() && duplicate != nil && duplicate != old || !p.controlAuthority() {
		return
	}
	readyAddress := address.Address
	rebinding := old != nil && old.addr.IsValid() && old.addr != address.Address && !instanceChanged && !canReplace
	if rebinding {
		// A fresh token is bound to the new endpoint, but it may carry drain
		// barriers only until all old-address leases have been moved.
		if err := target.prepareRebind(req.Context(), old.addr, address.Address, token, owner); err != nil {
			return
		}
		p.mu.Lock()
		// Complete pending activation first, retaining its original cleanup
		// address even if NAT changes again during this handshake.
		drained := old.observation.draining && old.reserved == 0 && !old.previousAddr.IsValid()
		p.mu.Unlock()
		if drained && hello.Status.Sessions == 0 && len(hello.Status.Inventory) == 0 {
			if err := p.readdress(req.Context(), name, old, address.Address); err != nil {
				return
			}
			if err := target.enrollInstance(req.Context(), address.Address, token, owner); err != nil {
				return
			}

		} else {
			// Admission must also work during rebuild: fence placement now,
			// then perform planned moves only once control is mutation-ready.
			if err := p.beginRebind(req.Context(), old, address.Address); err != nil {
				return
			}
			readyAddress = old.addr
		}
	} else {
		if old != nil && (old.addr.IsValid() && old.addr != address.Address || instanceChanged) && !canReplace {
			return
		}
		if token != "" {
			if canReplace && old.addr.IsValid() && p.ownerID(old) != owner {
				var err error
				target, err = l.removeReplacedLeg(req.Context(), old, target)
				if err != nil {
					return
				}
			}
			if err := target.enrollInstance(req.Context(), address.Address, token, owner); err != nil {
				return
			}
		}
		if flapBack {
			l.cancelRebind(entry)
			if err := p.clearRebind(req.Context(), old, false); err != nil {
				return
			}
		}
		if old == nil {
			if relays > 1 {
				return // a dial-out worker has one leg, so it cannot join a relay set
			}
			// The command stream starts after this, so the relay loop enrolls the worker.
			if err := p.register(name, address.Address, entry.remote, hello.Instance, hello.Status.Agent, false); err != nil {
				return
			}
		} else if !old.addr.IsValid() && address.Address.IsValid() && !instanceChanged {
			if err := p.installFirstLeg(req.Context(), old, address.Address); err != nil {
				return
			}
		} else if old.addr != address.Address || old.worker != entry.remote || instanceChanged {
			if !canReplace || p.replaceWorker(name, address.Address, entry.remote) != nil {
				return
			}
		}
	}
	// Registration has changed. Publish its accepted identity before any further
	// store or response write can fail; admission is still serialized.
	entry.mu.Lock()
	entry.instance, entry.activeInstance, entry.sequence = hello.Instance, hello.Instance, hello.Sequence
	entry.restoring = false
	p.mu.Lock()
	w := p.workers[name]
	agentChanged := w.agent != hello.Status.Agent
	w.agent = hello.Status.Agent
	w.carrierCapable = hello.Status.CarrierCapable
	w.carrierAdmitUntil = time.Time{}
	if age := hello.Status.CarrierWorkerAge; w.carrierCapable && age > 0 {
		w.carrierAdmitUntil = observedHello.Add(p.config.CarrierMaxLifetime - CarrierLifetimeFloor - age)
	}
	w.linkInstance, w.linkSequence = hello.Instance, hello.Sequence
	w.lastContact = time.Now()
	w.observation.deathCycle = max(w.observation.deathCycle, cycle)
	if hello.Status.Draining {
		w.observation.markStopping(hello.Instance)
	}
	if token != "" {
		w.observation.relayRegistered()
		entry.legRelay, entry.legToken = target, token
	} else {
		w.observation.relayPending = true
	}
	p.mu.Unlock()
	entry.mu.Unlock()
	p.mu.Lock()
	activation := p.workers[name].previousAddr.IsValid()
	p.mu.Unlock()
	p.mu.Lock()
	registered := p.workers[name]
	previous := registered.previousAddr
	p.mu.Unlock()
	if instanceChanged {
		l.cancelRebind(entry)
		if err := p.saveRebindTarget(req.Context(), name, netip.AddrPort{}); err != nil {
			return
		}
	}
	if err := p.saveLinkRecord(req.Context(), name, registered.addr, previous, &hello, cycle); err != nil {
		return
	}
	if agentChanged { // a cold call compares with the record
		p.mu.Lock()
		p.loadVersion++
		p.mu.Unlock()
	}
	if err := workerlink.WriteValue(rw, "ready", LinkReady{Address: readyAddress, Activate: activation}); err != nil {
		return
	}
	var peer *workerlink.Peer
	peer = workerlink.New(req.Body, rw, func() { _ = rc.SetWriteDeadline(time.Now()); _ = req.Body.Close() }, l.legHandler(name, entry, &peer))
	entry.mu.Lock()
	if l.stopping.Load() {
		entry.mu.Unlock()
		peer.Close()
		return
	}
	previousPeer := entry.peer
	entry.peer = peer
	entry.mu.Unlock()
	if previousPeer != nil {
		previousPeer.Close()
	}
	<-entry.admission
	admitting = false
	l.setAvailable(name, entry, peer, true)
	defer l.setAvailable(name, entry, peer, false)
	_ = rc.SetReadDeadline(time.Time{})
	_ = peer.Run(req.Context())
}

// The caller owns entry.admission. A waiter on a discarded entry retries
// against the current entry before touching the registry.
func (l *WorkerLinks) discardUnregistered(name string, entry *linkEntry) {
	p := l.plane
	if !p.dynamicWorkerName(name) {
		return
	}
	p.joinMu.Lock()
	defer p.joinMu.Unlock()
	p.mu.Lock()
	registered := p.workers[name]
	unregistered := registered == nil || registered.worker != entry.remote
	p.mu.Unlock()
	if unregistered {
		l.removeEntry(name, entry)
	}
}

// discardIdleEntry removes the entry of a name without a registration. A link in
// progress holds the admission and removes its own entry if it fails.
func (l *WorkerLinks) discardIdleEntry(name string) {
	entry := l.entry(name)
	if entry == nil {
		return
	}
	select {
	case entry.admission <- struct{}{}:
		l.discardUnregistered(name, entry)
		<-entry.admission
	default:
	}
}

func (l *WorkerLinks) removeEntry(name string, entry *linkEntry) {
	l.entriesMu.Lock()
	defer l.entriesMu.Unlock()
	if l.entries[name] == entry {
		delete(l.entries, name)
	}
}

// Close stops new work, lets already applied moves settle, then releases the
// streams before HTTP shutdown. The wait is bounded even if a dependency stalls.
func (l *WorkerLinks) Close() {
	l.closeOnce.Do(func() {
		l.jobsMu.Lock()
		l.stopping.Store(true)
		l.jobsMu.Unlock()
		settled := make(chan struct{})
		go func() { l.jobs.Wait(); close(settled) }()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-settled:
		case <-timer.C:
		}
		// Started drain moves keep their context until they finish or the join
		// expires. Cancelling earlier would roll an applied export back.
		l.cancel()
		l.entriesMu.RLock()
		names := slices.Collect(maps.Keys(l.entries))
		l.entriesMu.RUnlock()
		for _, name := range names {
			l.Drop(name)
		}
	})
}

func (l *WorkerLinks) startMove() bool {
	l.jobsMu.Lock()
	defer l.jobsMu.Unlock()
	if l.stopping.Load() {
		return false
	}
	l.jobs.Add(1)
	return true
}

// Drop closes only the command stream. Separate heartbeats and calls continue.
func (l *WorkerLinks) Drop(name string) {
	if e := l.entry(name); e != nil {
		e.mu.Lock()
		peer := e.peer
		e.mu.Unlock()
		if peer != nil {
			peer.Close()
		}
	}
}

type linkTransport struct {
	links *WorkerLinks
	name  string
	entry *linkEntry
}

func (t *linkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.entry.mu.Lock()
	peer := t.entry.peer
	t.entry.mu.Unlock()
	if peer == nil {
		return nil, errors.Join(ErrCreateNotSent, workerlink.ErrNotSent, workerlink.ErrUnavailable)
	}
	p := t.links.plane
	p.mu.Lock()
	w := p.workers[t.name]
	blocked := w == nil || w.observation.dead || w.observation.recovering || w.observation.linkDown
	p.mu.Unlock()
	if blocked && req.URL.Path != "/status" {
		return nil, errors.Join(ErrCreateNotSent, workerlink.ErrNotSent, workerlink.ErrUnavailable)
	}
	if strings.HasPrefix(req.URL.Path, "/sessions/") {
		id := strings.Split(strings.TrimPrefix(req.URL.Path, "/sessions/"), "/")[0]
		lease, err := p.store.Get(req.Context(), id)
		if err != nil {
			return nil, errors.Join(workerlink.ErrNotSent, err)
		}
		if lease.Worker != p.ownerID(w) {
			return nil, errors.Join(workerlink.ErrNotSent, mediaworker.ErrStaleTenure)
		}
		req = req.Clone(req.Context())
		req.Header.Set("X-Relais-Epoch", strconv.FormatUint(lease.Epoch, 10))
	}
	resp, err := peer.RoundTrip(req)
	if errors.Is(err, workerlink.ErrNotSent) {
		err = errors.Join(ErrCreateNotSent, err)
	}
	return resp, err
}

func (r *RemoteRelay) ExpectWorker(ctx context.Context, token string, owner sessionstore.OwnerID) error {
	return r.workerRoute(ctx, http.MethodPost, "/workers/expect", relay.WorkerRouteRequest{Owner: owner, Token: token})
}

// WaitWorkerLink bounds planned source operations before any relay hold.
func (p *Plane) waitWorkerLink(ctx context.Context, address netip.AddrPort) error {
	ctx, cancel := context.WithTimeout(ctx, privateapi.Timeout)
	defer cancel()
	for {
		p.mu.Lock()
		w := p.owner(address)
		down := w != nil && w.observation.linkDown
		changed := p.workerChanged
		p.mu.Unlock()
		if !down {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(workerlink.ErrUnavailable, ctx.Err())
		case <-changed:
		}
	}
}

// WorkerLinkStatus is private command-path diagnostics, separate from liveness.
type WorkerLinkStatus struct {
	Connected   bool    `json:"connected"`
	Reconnects  uint64  `json:"reconnects"`
	DownSeconds float64 `json:"down_seconds"`
}

func (p *Plane) linkStatusLocked(w *registration) *WorkerLinkStatus {
	if p.links == nil || !p.workerUsesLink(w.name, w.worker) {
		return nil
	}
	o := &w.observation
	duration := o.linkDownTotal
	if !o.linkDownSince.IsZero() {
		duration += time.Since(o.linkDownSince)
	}
	return &WorkerLinkStatus{Connected: !o.linkDown, Reconnects: o.linkReconnects, DownSeconds: duration.Seconds()}
}

// processInstanceLocked is the authenticated command target. Relay pairing
// has its own identity and survives a dial-out reconnect or readdress.
func (w *registration) processInstanceLocked() string {
	if w.linkSequence != 0 {
		return w.linkInstance
	}
	return w.instance
}

func (p *Plane) workerUsesLink(name string, worker Worker) bool {
	return p.workerEntry(name, worker) != nil
}

// workerEntry returns the link entry that serves worker, or nil. Retirement can
// remove the entry at any time, so use this one result and do not look it up
// again.
func (p *Plane) workerEntry(name string, worker Worker) *linkEntry {
	if p.links == nil {
		return nil
	}
	if entry := p.links.entry(name); entry != nil && entry.remote == worker {
		return entry
	}
	return nil
}
