package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// WorkerCredential authenticates HTTP registration and dial-out for one deployment.
type WorkerCredential = workerauth.Credential

// LoadWorkerCredential reads the generated credential from the process environment.
func LoadWorkerCredential() (WorkerCredential, error) { return workerauth.Load() }

// ConfigureWorkerRegistration installs the process credential before serving.
// Dynamic workers announce their listening port; control chooses the host from
// the connection, then authenticates a fresh status observation at that address.
func (p *Plane) ConfigureWorkerRegistration(c WorkerCredential, dynamic bool) {
	p.credential, p.dynamicWorkers = c, dynamic && c.Set()
}

// HTTPWorker builds a worker client whose registration and inventory polls
// require the deployment credential, including operator-requested registrations.
func (p *Plane) HTTPWorker(name, endpoint string, client *http.Client) *RemoteWorker {
	client = p.credential.PollClient(remoteClient(client), name)
	return &RemoteWorker{URL: endpoint, Client: client}
}

var registrationName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func validRegistrationName(name string) bool { return registrationName.MatchString(name) }

func (p *Plane) authorizeWorker(w http.ResponseWriter, r *http.Request) bool {
	if !p.signedByWorker(r) {
		http.Error(w, "worker credential refused", http.StatusForbidden)
		return false
	}
	return true
}

func (p *Plane) signedByWorker(r *http.Request) bool {
	if !p.requestProof.Accepts(p.credential, r, r.PathValue("name")) {
		return false
	}
	body, err := workerauth.ReadBody(r)
	digest := sha256.Sum256(body)
	return err == nil && workerauth.BodyMatches(r, digest[:])
}

func (p *Plane) joinHTTPWorker(ctx context.Context, name, peer string, hb HeartbeatRequest) error {
	if p.fixedWorkers[name] {
		return nil
	}
	remote, err := netip.ParseAddrPort(peer)
	if err != nil || !validRegistrationName(name) || !hb.Address.IsValid() || hb.Address.Addr().Unmap() != remote.Addr().Unmap() || (!remote.Addr().IsPrivate() && !remote.Addr().IsLoopback()) || hb.Instance == "" {
		return errors.New("controlplane: invalid worker announcement")
	}
	endpoint := "http://" + netip.AddrPortFrom(remote.Addr(), hb.HTTPPort).String()
	p.mu.Lock()
	old := p.workers[name]
	same := old != nil && old.matchesHTTP(endpoint, hb.Address)
	known := same && !old.observation.livenessUnknown
	p.mu.Unlock()
	if known {
		return nil
	}
	if err := p.requireMutationReady(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	worker := p.HTTPWorker(name, endpoint, nil)
	// A heartbeat times out after 100 ms. An already-started discovery poll
	// has its own bounded private HTTP timeout and may finish after that retry.
	var verifiedChallenge string
	status, err := worker.Status(workerauth.CapturePollDigest(context.WithoutCancel(ctx), &verifiedChallenge))
	if err != nil {
		return err
	}
	if p.producerCoverage != nil {
		if err := coveredWorkerStatus(name, status); err != nil {
			return err
		}
	}
	// Serialize first admissions and endpoint changes so concurrent announcements
	// cannot overwrite each other's durable registration.
	p.joinMu.Lock()
	defer p.joinMu.Unlock()
	if p.links != nil && p.links.entry(name) != nil {
		return errors.New("controlplane: worker name uses dial-out")
	}
	if err := p.requireMutationReady(); err != nil {
		return err
	}
	if !status.InventoryKnown || status.Truncated || status.Address != hb.Address || status.Instance != hb.Instance {
		return errors.New("controlplane: worker status disagrees with announcement")
	}
	p.mu.Lock()
	old = p.workers[name]
	same = old != nil && old.matchesHTTP(endpoint, hb.Address)
	if same {
		// After a control restart, only the worker knows that it is stopping.
		old.observation.observeStatus(status, false, false)
	}
	p.mu.Unlock()
	if same {
		return nil
	}
	if old != nil {
		return p.replaceWorker(name, hb.Address, worker)
	}
	return p.registerFirstHTTPWorker(name, worker, status, verifiedChallenge)
}

func (p *Plane) registerFirstHTTPWorker(name string, worker *RemoteWorker, status mediaworker.WorkerStatus, verifiedChallenge string) error {
	if verifiedChallenge == "" {
		return errors.New("controlplane: missing verified inventory challenge")
	}
	if status.Sessions != 0 || len(status.Inventory) != 0 {
		return errors.New("controlplane: new worker must join empty")
	}
	if err := p.register(name, status.Address, worker, status.Instance, status.Agent, true); err != nil {
		return err
	}
	// The heartbeat handler has already checked its credential and body. Only
	// a new registration reaches this point, after the verified inventory poll.
	slog.Info("first-registration", "registration", name, "process", status.Instance, "address", status.Address.String(),
		"decision", "admitted", "heartbeat", "verified", "challenge", "fresh-verified", "verified_nonce_sha256", verifiedChallenge,
		"inventory", len(status.Inventory), "sessions", status.Sessions)
	return nil
}

func (w *registration) matchesHTTP(endpoint string, address netip.AddrPort) bool {
	remote, ok := w.worker.(*RemoteWorker)
	return ok && remote.URL == endpoint && w.addr == address
}

// A rejoin request can renew the grace period before its heartbeat is accepted.
func (w *registration) lastControlContact() time.Time {
	if w.lastContact.After(w.observation.lastHeartbeat) {
		return w.lastContact
	}
	return w.observation.lastHeartbeat
}

func (p *Plane) mayRetireLocked(w *registration) bool {
	o := &w.observation
	if p.workers[w.name] != w || o.idle != nil || p.fixedWorkers[w.name] || !p.settledLocked(w) {
		return false
	}
	// The checks before the fence stand for the grace, also in a retry. A worker
	// that died meanwhile must first finish its recovery.
	if w.retiring && !w.previousAddr.IsValid() && !w.rebindTarget.IsValid() && !o.recovering && (!o.dead || o.recovered) {
		return true
	}
	return o.canReplace(w.reserved) && time.Since(w.lastControlContact()) >= max(p.config.DeadAfter, p.config.RetirementGrace)
}

func (p *Plane) retireDynamicWorkers(ctx context.Context) {
	if !p.dynamicWorkers && p.launcher == nil || !p.mutationReady() {
		return
	}
	p.mu.Lock()
	var retired []*registration
	for _, w := range p.workers {
		if p.dynamicWorkerName(w.name) && p.mayRetireLocked(w) {
			retired = append(retired, w)
		}
	}
	p.mu.Unlock()
	for _, w := range retired {
		p.retireWorker(ctx, w)
	}
	p.retireUnlinkedWorkers(ctx)
	p.retireFunctions(ctx)
}

// functionIdleLocked reports a connected function worker of the launcher that
// holds nothing in this control. Only the store and the worker can say that its
// work is done.
func (p *Plane) functionIdleLocked(w *registration) bool {
	o := &w.observation
	return p.launcher != nil && p.launcher.ownsName(w.name) && p.workers[w.name] == w && p.settledLocked(w) && len(w.createKeys) == 0 &&
		!w.carrierAdmitUntil.IsZero() && o.idle == nil && o.rejoinedIdle == nil && !o.dead && !o.recovering && !o.linkDown && !w.previousAddr.IsValid() && !w.rebindTarget.IsValid()
}

// retireFunctions ends each function worker whose one request can no longer use
// it. The worker then exits on the function_gone answer to its next link. Its
// lifetime remains the last resort.
func (p *Plane) retireFunctions(ctx context.Context) {
	if p.launcher == nil || p.restart == nil {
		return
	}
	p.mu.Lock()
	var idle []*registration
	for _, w := range p.workers {
		if !w.retiring && p.functionIdleLocked(w) && !p.launcher.expected(w.name) {
			idle = append(idle, w)
		}
	}
	p.mu.Unlock()
	// Do not fence a worker that its request can still use.
	p.retireFunction(ctx, p.functionsDone(ctx, idle)...)
}

// retireFunction fences the workers against placement, which reserves a worker
// under the same lock, and then reads their work again. Work that arrived first
// keeps its worker.
func (p *Plane) retireFunction(ctx context.Context, workers ...*registration) {
	p.mu.Lock()
	var fenced []*registration
	for _, w := range workers {
		if !w.retiring && p.functionIdleLocked(w) {
			w.retiring = true
			fenced = append(fenced, w)
		}
	}
	p.mu.Unlock()
	empty := make([]bool, len(fenced))
	var wg sync.WaitGroup
	for i, w := range fenced {
		wg.Go(func() {
			bounded, cancel := context.WithTimeout(ctx, rebuildStatusTimeout)
			defer cancel()
			status, err := w.recoveryInventory(bounded)
			empty[i] = err == nil && status.Instance == p.ownerID(w).Instance && status.InventoryKnown && !status.Truncated && status.Sessions == 0 && len(status.Inventory) == 0
		})
	}
	wg.Wait()
	done := p.functionsDone(ctx, fenced)
	for i, w := range fenced {
		if empty[i] && slices.Contains(done, w) && p.retireWorker(ctx, w) {
			continue
		}
		p.mu.Lock()
		w.retiring = false
		p.mu.Unlock()
	}
}

// functionsDone returns the workers whose request is settled and for which the
// store holds no work. A request is settled when its create row has a final
// outcome, on the function or on a host, when its launch failed, or when its key
// has expired. A read that fails keeps the worker.
func (p *Plane) functionsDone(ctx context.Context, workers []*registration) []*registration {
	index, ok := p.store.(sessionstore.MembershipJournal)
	if !ok || len(workers) == 0 {
		return nil
	}
	settled, busy := map[string]bool{}, map[string]bool{}
	p.restart.mu.Lock()
	for _, local := range p.restart.creates {
		busy[local.intent.Worker] = true
	}
	p.restart.mu.Unlock()
	tenure, err := p.controlLease()
	if err != nil {
		return nil
	}
	shared, cancel := context.WithTimeout(ctx, controlRequestTimeout)
	records, err := p.restart.store.ControlRecords(shared, tenure)
	cancel()
	if err != nil {
		return nil
	}
	for key, row := range records {
		if !strings.HasPrefix(key, "create:") {
			continue
		}
		var intent createIntent
		if json.Unmarshal(row, &intent) != nil {
			return nil
		}
		if !createRowFinished(intent.Disposition) {
			busy[intent.Worker] = true
		} else if intent.Wake != nil {
			settled[p.launcher.name(*intent.Wake)] = true
		}
	}
	// Read several owners at a time. One that does not answer costs only itself:
	// the others finish, and the last read has its own time.
	owners, cancel := context.WithTimeout(ctx, controlRequestTimeout)
	free := make([]bool, len(workers))
	slots := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, w := range workers {
		p.mu.Lock()
		owner := w.ownerIDLocked()
		// The key is older than the function, so it expires first.
		started := w.carrierAdmitUntil.Add(CarrierLifetimeFloor - p.config.CarrierMaxLifetime)
		p.mu.Unlock()
		if !settled[w.name] && !p.launcher.failed(w.name) && time.Since(started) < mediaworker.CreateRetryWindow {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if leases, err := p.store.ListByWorker(owners, owner); err != nil || len(leases) != 0 {
				return
			}
			claims, err := index.CreateRecoveryClaims(owners, owner)
			free[i] = err == nil && len(claims) == 0
		})
	}
	wg.Wait()
	cancel()
	// An operation that moves a claim journals it first, so read this last.
	last, cancel := context.WithTimeout(ctx, controlRequestTimeout)
	defer cancel()
	if p.addIntentWorkers(last, busy) != nil {
		return nil
	}
	var done []*registration
	for i, w := range workers {
		if free[i] && !busy[w.name] {
			done = append(done, w)
		}
	}
	return done
}

// addIntentWorkers adds each worker that an operation in progress names.
func (p *Plane) addIntentWorkers(ctx context.Context, busy map[string]bool) error {
	intents, err := p.restart.store.ControlIntents(ctx)
	if err != nil {
		return err
	}
	for _, op := range intents {
		for _, ref := range []*sessionstore.Lease{&op.Lease, op.TransferSource, op.Candidate} {
			if ref != nil {
				busy[ref.Worker.Name] = true
			}
		}
	}
	return nil
}

// retireUnlinkedWorkers removes the saved record of a dynamic dial-out worker
// that never relinked to this tenure. Rebuild registers no such worker when
// it has no leg address, so ordinary retirement never sees it, and its record
// blocks the idle commit until it relinks. The record goes only after the
// ordinary retirement grace without a link, and only while the store holds no
// lease, index entry, intent or unfinished create row for that worker and no
// launch for it is pending. A later link joins as a new worker, as after
// ordinary retirement. A function without a saved instance gets no grace: its
// first link did not finish, so it had no work, and it cannot link again after
// its launch budget.
func (p *Plane) retireUnlinkedWorkers(ctx context.Context) {
	if p.restart == nil || p.links == nil {
		return
	}
	tenure, err := p.controlLease()
	if err != nil {
		return
	}
	records, err := p.restart.store.ControlRecords(ctx, tenure)
	if err != nil {
		return
	}
	saved := map[string]FixedWorker{}
	busy := map[string]bool{}
	for key, row := range records {
		kind, name, _ := strings.Cut(key, ":")
		switch kind {
		case "worker":
			var w FixedWorker
			if json.Unmarshal(row, &w) == nil && w.Name == name {
				saved[name] = w
			}
		case "create":
			var intent createIntent
			if json.Unmarshal(row, &intent) != nil {
				return
			}
			if !createRowFinished(intent.Disposition) {
				busy[intent.Worker] = true
			}
		}
	}
	now := time.Now()
	grace := max(p.config.DeadAfter, p.config.RetirementGrace)
	p.mu.Lock()
	p.restart.mu.Lock()
	for _, local := range p.restart.creates {
		busy[local.intent.Worker] = true
	}
	since := p.restart.unlinkedSince
	p.restart.unlinkedSince = make(map[string]time.Time)
	var due []FixedWorker
	for name, w := range saved {
		if p.workers[name] != nil || !w.Dynamic || !p.dynamicWorkerName(name) || w.URL != "dial-out" || w.Address.IsValid() || w.Instance == "" && (p.launcher == nil || !p.launcher.ownsName(name)) {
			continue
		}
		first, seen := since[name]
		if !seen {
			first = now
		}
		p.restart.unlinkedSince[name] = first
		if !busy[name] && (w.Instance == "" || now.Sub(first) >= grace) && w.PreviousAddress == nil && w.RebindTarget == nil {
			due = append(due, w)
		}
	}
	p.restart.mu.Unlock()
	p.mu.Unlock()
	if len(due) == 0 {
		return
	}
	if err := p.addIntentWorkers(ctx, busy); err != nil {
		return
	}
	// The complete index read refuses on an unreadable or recent uncommitted
	// entry, so a claim still in flight also keeps the record.
	index, ok := p.store.(sessionstore.MembershipJournal)
	if !ok {
		return
	}
	for _, w := range due {
		if busy[w.Name] || p.launcher != nil && p.launcher.expected(w.Name) {
			continue
		}
		claims, err := index.CreateRecoveryClaims(ctx, sessionstore.OwnerID{Name: w.Name, Instance: w.Instance})
		if err != nil || len(claims) != 0 {
			continue
		}
		p.retireUnlinked(ctx, tenure, w.Name)
	}
}

// Hold the link admission, as retireWorker does, so a concurrent link either
// registers first and keeps the record, or finds its entry replaced and
// retries as a new worker.
func (p *Plane) retireUnlinked(ctx context.Context, tenure sessionstore.ControlLease, name string) {
	entry := p.links.ensureEntry(name)
	select {
	case entry.admission <- struct{}{}:
		defer func() { <-entry.admission }()
	case <-ctx.Done():
		return
	}
	p.joinMu.Lock()
	defer p.joinMu.Unlock()
	p.mu.Lock()
	registered := p.workers[name] != nil
	p.mu.Unlock()
	if registered || p.links.entry(name) != entry {
		return
	}
	// A lost reply can hide that the record is gone. A record that stays gets a
	// new entry at the next try or link.
	p.links.removeEntry(name, entry)
	if err := p.restart.store.DeleteWorkerRegistration(ctx, tenure, name); err != nil {
		slog.Warn("unlinked worker record deletion failed", "worker", name, "error", err)
		return
	}
	p.restart.mu.Lock()
	delete(p.restart.unlinkedSince, name)
	p.restart.mu.Unlock()
	slog.Info("registration-retired", "registration", name, "reason", "never relinked")
}

// retireWorker reports whether the removal of w began. Its fence then stays
// until a retry ends the removal.
func (p *Plane) retireWorker(ctx context.Context, w *registration) (began bool) {
	ctx, cancel := context.WithTimeout(ctx, controlRequestTimeout)
	defer cancel()
	var entry *linkEntry
	if p.links != nil {
		entry = p.links.entry(w.name)
	}
	if entry != nil {
		select {
		case entry.admission <- struct{}{}:
			defer func() { <-entry.admission }()
		case <-ctx.Done():
			return false
		}
	}
	p.joinMu.Lock()
	defer p.joinMu.Unlock()
	w.instanceMu.Lock()
	defer w.instanceMu.Unlock()
	p.mu.Lock()
	if !p.mayRetireLocked(w) {
		p.mu.Unlock()
		return false
	}
	cycle := w.observation.deathCycle
	addresses := [...]netip.AddrPort{w.addr, w.previousAddr, w.rebindTarget}
	p.mu.Unlock()
	// Capture one tenure before observing leases. A stale or superseded
	// control cannot remove either durable record, even on a delayed reply.
	var tenure sessionstore.ControlLease
	if p.restart != nil {
		var err error
		tenure, err = p.controlLease()
		if err != nil {
			return false
		}
	}
	// Every relay endpoint of this incarnation shares one lease index.
	leases, err := p.store.ListByWorker(ctx, p.ownerID(w))
	if err != nil || len(leases) != 0 {
		return false
	}
	p.mu.Lock()
	if !p.mayRetireLocked(w) || w.observation.deathCycle != cycle {
		p.mu.Unlock()
		return false
	}
	// A lost delete reply can mean both records were already removed. Keep
	// rejoin fenced until a retry confirms deletion under the same authority.
	lastContact := w.lastControlContact() // same locked observation as the final grace check
	w.retiring = true
	p.mu.Unlock()
	w.legMu.Lock()
	defer w.legMu.Unlock()
	if w.addr.IsValid() {
		if err := p.removeOwnerRoutes(ctx, p.ownerID(w), w.addr, false); err != nil {
			slog.Warn("worker retirement route cleanup failed", "worker", w.name, "error", err)
			return true
		}
	}
	if p.restart != nil {
		if err := p.restart.store.DeleteWorkerRegistration(ctx, tenure, w.name); err != nil {
			slog.Warn("worker retirement record deletion failed", "worker", w.name, "error", err)
			return true
		}
	}
	p.mu.Lock()
	delete(p.workers, w.name)
	for _, binding := range p.relaySet {
		delete(binding.pairs, w)
	}
	p.loadVersion++
	p.observationChangedLocked()
	p.mu.Unlock()
	slog.Info("registration-retired", "registration", w.name, "process", w.instance, "address", addresses[0].String(),
		"last_control_contact", lastContact.UTC().Format(time.RFC3339Nano))
	if entry != nil {
		p.links.cancelRebind(entry)
		p.links.Drop(w.name)
		p.links.removeEntry(w.name, entry)
	}
	return true
}

func staticWorkerInstance(name string, worker Worker) (instance, agent string, err error) {
	var owner sessionstore.OwnerID
	switch w := worker.(type) {
	case interface{ OwnerID() sessionstore.OwnerID }:
		owner = w.OwnerID()
	case *RemoteWorker:
		ctx, cancel := context.WithTimeout(context.Background(), privateapi.Timeout)
		defer cancel()
		status, err := w.Status(ctx)
		if err != nil {
			return "", "", err
		}
		owner, agent = sessionstore.OwnerID{Name: name, Instance: status.Instance}, status.Agent
	default:
		return "", "", errors.New("controlplane: worker instance unavailable")
	}
	instance, err = staticInstance(name, owner)
	return instance, agent, err
}

// RegisterObservedWorker uses the same private status observation that authorized
// relay enrollment, even if the worker restarts before registration finishes.
func (p *Plane) RegisterObservedWorker(name string, worker *RemoteWorker, status mediaworker.WorkerStatus) error {
	if p.producerCoverage != nil {
		if err := coveredWorkerStatus(name, status); err != nil {
			return err
		}
	}
	instance, err := staticInstance(name, sessionstore.OwnerID{Name: name, Instance: status.Instance})
	if err != nil {
		return err
	}
	return p.register(name, status.Address, worker, instance, status.Agent, true)
}

func staticInstance(name string, owner sessionstore.OwnerID) (string, error) {
	if !owner.IsValid() || owner.Name != name || owner.DialOut() {
		return "", errors.New("controlplane: invalid static worker identity")
	}
	return owner.Instance, nil
}
