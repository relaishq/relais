package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// CreateInput is supplied by trusted signaling after authorization. Caller is
// its authenticated principal. The two flags describe the request, before
// signaling negotiates the final capabilities against the placed call.
type CreateInput struct {
	ColdCarrierOff bool `json:"cold_carrier_off,omitempty"`
	public         *publicCreateState
	failed         json.RawMessage // the exact row of this key's failed carrier attempt; only a host may replace it
	// Wake is supplied only by trusted activation, after reserving WakeRequest(key).
	Wake          *sessionstore.WakeReservation `json:"wake"`
	Caller        string                        `json:"caller"`
	Offer         string                        `json:"offer"`
	Worker        string                        `json:"worker"`
	RelayChange   bool                          `json:"relay_change"`
	MediaProgress bool                          `json:"media_progress"`
}

// WakeRequest binds an ingress-issued create key to the authenticated caller,
// exact SDP bytes, placement and requested capabilities.
func (in CreateInput) WakeRequest(key string) sessionstore.WakeRequest {
	// Hash the SDP bytes separately: JSON string encoding replaces invalid
	// UTF-8, which would otherwise give distinct offers the same binding.
	data, _ := json.Marshal(struct {
		Caller, Offer, Worker      [sha256.Size]byte
		RelayChange, MediaProgress bool
		ColdCarrierOff             bool `json:",omitempty"`
	}{sha256.Sum256([]byte(in.Caller)), sha256.Sum256([]byte(in.Offer)), sha256.Sum256([]byte(in.Worker)), in.RelayChange, in.MediaProgress, in.ColdCarrierOff})
	return sessionstore.WakeRequest{ID: key, Digest: sha256.Sum256(data)}
}

func (in CreateInput) binding() string {
	digest := in.WakeRequest("").Digest
	return hex.EncodeToString(digest[:])
}

type keyedWorker interface {
	CreateKeyed(context.Context, mediaworker.CreateRequest) (mediaworker.CreateReply, error)
	LookupCreate(context.Context, mediaworker.CreateLookup) (mediaworker.CreateReply, error)
}

// Placement and the journal write can outlast the request's initial expiry
// check. Its persisted start time also fences a later backward clock step.
func dispatchScopedCreate(ctx context.Context, worker keyedWorker, intent createIntent, req mediaworker.CreateRequest) (mediaworker.CreateReply, error) {
	expiry, err := mediaworker.CreateKeyExpiry(req.Reservation)
	if err != nil {
		return mediaworker.CreateReply{}, err
	}
	if !intent.Started.Before(expiry) || !time.Now().Before(expiry) {
		return mediaworker.CreateReply{}, mediaworker.ErrCreateExpired
	}
	return worker.CreateKeyed(ctx, req)
}

// lockCreateRequest admits a single observer or dispatcher for a live key.
// The caller holds the key until it has read or settled the outcome.
func (p *Plane) lockCreateRequest(key string, in CreateInput) error {
	if in.Caller == "" || in.Wake != nil && in.Wake.RequestID != key {
		return mediaworker.ErrCreateConflict
	}
	expiry, err := mediaworker.CreateKeyExpiry(key)
	if err != nil {
		return err
	}
	if !time.Now().Before(expiry) {
		return mediaworker.ErrCreateExpired
	}
	if p.restart == nil || !p.mutationReady() {
		return ErrNotReady
	}
	if !p.lockCreateKey(key) {
		return mediaworker.ErrCreatePending
	}
	return nil
}

// readCreateRequest binds the retained row and any replacement cold receipt
// under the same control lease. A nil intent means that a new attempt may begin.
func (p *Plane) readCreateRequest(ctx context.Context, key string, in *CreateInput) (sessionstore.ControlLease, *createIntent, error) {
	lease, err := p.controlLease()
	if err != nil {
		return lease, nil, err
	}
	store, ok := p.store.(sessionstore.PublicCreateStore)
	if !ok {
		return lease, nil, ErrNotReady
	}
	binding := in.binding()
	data, wake, err := store.CreateRecord(ctx, lease, key, binding, p.carrierOffered(*in))
	if errors.Is(err, sessionstore.ErrDispatchFenced) {
		return lease, nil, p.waitForRetirement(ctx, lease, key, *in)
	}
	if err != nil {
		return lease, nil, err
	}
	if in.Wake == nil && (in.public != nil || len(data) == 0) {
		in.Wake = wake
	}
	if len(data) == 0 {
		// Only the current store receipt can start a function. BeginWakeCreate
		// checks it again before the worker may allocate TURN.
		if p.launcher != nil && in.Wake != nil && in.Wake.Generation != "" && (wake == nil || *wake != *in.Wake) {
			return lease, nil, sessionstore.ErrWakeConflict
		}
		return lease, nil, nil
	}
	var intent createIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return lease, nil, err
	}
	if !intent.Retain || intent.Binding != binding || (intent.Public == nil) != (in.public == nil) {
		return lease, nil, mediaworker.ErrCreateConflict
	}
	if intent.carrierFailed() {
		// The failed attempt used up its reservation. The caller's next try has a
		// new one, which keeps the deployment awake while the host boots.
		if in.Wake != nil && (wake == nil || *wake != *in.Wake) {
			return lease, nil, mediaworker.ErrCreatePending
		}
		in.failed = data
		return lease, nil, nil
	}
	// A retry of a keyed request can arrive after its internally reserved wake
	// has settled. The retained request binding identifies the same receipt.
	if in.Wake == nil && intent.Wake != nil && in.public == nil {
		in.Wake = intent.Wake
	}
	expectsLocator := in.public != nil || in.Wake != nil
	if expectsLocator != (intent.Wake != nil) {
		return lease, nil, mediaworker.ErrCreateConflict
	}
	// The current attempt answers a delayed duplicate that still names an earlier one.
	if in.Wake != nil && in.Wake.Attempt != intent.Wake.Attempt {
		unsent := *in.Wake
		unsent.Dispatched = false
		if err := store.SettleWake(ctx, lease, unsent); err != nil && !errors.Is(err, sessionstore.ErrWakeExpired) {
			return lease, nil, err
		}
	}
	return lease, &intent, nil
}

// Retain the caller binding before returning a retryable outcome. Admission
// may race the final journal write even after placement found a ready worker.
func (p *Plane) waitForRetirement(ctx context.Context, guard sessionstore.ControlLease, key string, in CreateInput) error {
	expiry, err := mediaworker.CreateKeyExpiry(key)
	if err != nil {
		return err
	}
	ttl := min(10*time.Second, time.Until(expiry))
	if ttl < time.Millisecond {
		return mediaworker.ErrCreateExpired
	}
	if guard.Holder == "" {
		guard, err = p.controlLease()
		if err != nil {
			return err
		}
	}
	var prior sessionstore.WakeReservation
	if in.Wake != nil {
		prior = *in.Wake
	}
	if err := p.store.(sessionstore.PublicCreateStore).QueueRetirementWake(ctx, guard, in.WakeRequest(key), prior, ttl); err != nil {
		return err
	}
	return errors.Join(mediaworker.ErrCreatePending, sessionstore.ErrDispatchFenced)
}

func (p *Plane) observeCreateReceipt(ctx context.Context, key string, intent createIntent) (mediaworker.CreateReply, error) {
	p.mu.Lock()
	w := p.workers[intent.Worker]
	p.mu.Unlock()
	return p.observeScopedCreate(ctx, key, intent, w)
}

// Serialize a key across callers and journal reconciliation. Other keys can
// use the same worker while this request waits for its reply.
func (p *Plane) lockCreateKey(key string) bool {
	p.restart.mu.Lock()
	defer p.restart.mu.Unlock()
	if p.restart.busyKeys[key] {
		return false
	}
	if p.restart.busyKeys == nil {
		p.restart.busyKeys = make(map[string]bool)
	}
	p.restart.busyKeys[key] = true
	return true
}

func (p *Plane) unlockCreateKey(key string) {
	p.restart.mu.Lock()
	delete(p.restart.busyKeys, key)
	p.restart.mu.Unlock()
}

func createDisposition(err error) string {
	switch {
	case err == nil:
		return "created"
	case errors.Is(err, mediaworker.ErrControlAdmission), errors.Is(err, mediaworker.ErrCarrierUnavailable), errors.Is(err, ErrCreateNotSent), errors.Is(err, privateapi.ErrNotSent):
		return "not_sent"
	case errors.Is(err, privateapi.ErrUncertain), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return ""
	case errors.Is(err, mediaworker.ErrUnsupportedOffer):
		return "unsupported"
	case errors.Is(err, mediaworker.ErrRelayUnsupported):
		return "relay_unsupported"
	case errors.Is(err, mediaworker.ErrDraining):
		return "draining"
	case errors.Is(err, mediaworker.ErrCreateExpired), errors.Is(err, mediaworker.ErrCreateAbsent):
		return "expired"
	case errors.Is(err, mediaworker.ErrCreateConflict):
		return "conflict"
	case errors.Is(err, mediaworker.ErrCreateFailed):
		return "failed"
	case errors.Is(err, mediaworker.ErrCreateCapacity):
		return "capacity"
	}
	return ""
}

func (p *Plane) saveCreateDisposition(key string, intent createIntent) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx = sessionstore.WithMembershipAdmission(ctx, intent.admitted)
	lease, err := p.controlLease()
	if err == nil {
		if intent.Retain {
			err = p.putCreateIntent(ctx, lease, key, intent)
		} else {
			err = p.putControlRecord(ctx, lease, key, nil)
		}
	}
	if err != nil {
		p.restartLog("create-clear", "create journal settlement pending: %v", err)
	}
	p.restart.mu.Lock()
	local := p.restart.creates[key]
	if err == nil {
		if intent.Disposition == createNotAdmitted && p.restart.creates[key] != nil {
			p.restart.status.SettledReservations++
			p.restartOutcomeLocked("create", key, createNotAdmitted, "reservation_expired")
		}
		delete(p.restart.creates, key)
	} else if local != nil {
		local.active = false
		local.settled = true
		local.intent = intent
	}
	p.restart.mu.Unlock()
	// The stored result is final for this key, whether or not its caller comes
	// back. A create that no worker got can be the caller's own hang-up, which
	// is no failure; a late one counts only when this process saw the reply get
	// lost.
	counts := err == nil && intent.Public != nil
	switch intent.Disposition {
	case "created":
		counts = false
	case createNotAdmitted:
		counts = counts && local != nil && local.lost
	case "not_sent":
		counts = counts && !intent.Carrier && (local == nil || !local.hungUp)
	}
	if err == nil && intent.carrierFailed() {
		p.metrics.setupLog.Print("warning: cold call has no carrier and waits for the media host worker=" + privateapi.LogValue(intent.Worker))
		if p.launcher != nil {
			p.launcher.fail(intent.Worker) // its one request is done with it
		}
	}
	if counts {
		p.failSetup(key, intent.Worker, workerRefusalReason(intent.Disposition))
	}
	return err
}

// The journal row and wake mark share the deployment slot. Only an acknowledged
// begin authorizes a worker command. Finish retains the locator for HTTP retries.
func (p *Plane) putCreateIntent(ctx context.Context, lease sessionstore.ControlLease, key string, intent createIntent) error {
	if intent.Wake == nil {
		return p.putControlRecord(ctx, lease, key, intent)
	}
	wakes, ok := p.store.(sessionstore.WakeCreateStore)
	if !ok {
		return ErrNotReady
	}
	data, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	if intent.Public != nil && intent.Disposition == "created" {
		// The worker has finished. Public signaling still owns the dispatched
		// wake until negotiation and its durable final decision complete.
		return nil
	}
	if intent.Disposition == "" {
		if intent.replaces != nil {
			err = wakes.ReplaceWakeCreate(ctx, lease, *intent.Wake, intent.Binding, intent.replaces, data)
		} else {
			err = wakes.BeginWakeCreate(ctx, lease, *intent.Wake, intent.Binding, data)
		}
		if intent.Public != nil && errors.Is(err, sessionstore.ErrControlLimit) {
			return ErrAtCapacity
		}
		return err
	}
	if intent.Public != nil && intent.Wake.Generation == "" {
		// Warm calls have no wake receipt to fence a delayed worker refusal.
		// Compare the original dispatch bytes before choosing that disposition.
		prior := intent
		prior.Disposition = ""
		err := p.advancePublic(ctx, prior, intent, true, "")
		if err != nil {
			stored, _, readErr := p.store.(sessionstore.PublicCreateStore).CreateRecord(ctx, lease, key, "", false)
			if readErr == nil && bytes.Equal(stored, data) {
				return nil
			}
		}
		return err
	}
	return wakes.FinishWakeCreate(ctx, lease, *intent.Wake, data)
}

func (p *Plane) observeScopedCreate(ctx context.Context, key string, intent createIntent, w *registration) (mediaworker.CreateReply, error) {
	var empty mediaworker.CreateReply
	switch intent.Disposition {
	case "expired", createNotAdmitted:
		return empty, mediaworker.ErrCreateExpired
	case "conflict":
		return empty, mediaworker.ErrCreateConflict
	case "failed":
		return empty, mediaworker.ErrCreateFailed
	case "recovered":
		return empty, mediaworker.ErrCreateRecovered
	case "not_sent":
		return empty, ErrCreateNotSent
	case "draining":
		return empty, mediaworker.ErrDraining
	case "unsupported":
		return empty, mediaworker.ErrUnsupportedOffer
	case "relay_unsupported":
		return empty, mediaworker.ErrRelayUnsupported
	case "capacity":
		return empty, mediaworker.ErrCreateCapacity
	}
	if w == nil || intent.Instance == "" {
		return empty, mediaworker.ErrCreatePending
	}
	worker, ok := w.worker.(keyedWorker)
	if !ok {
		return empty, mediaworker.ErrCreatePending
	}
	expiry, _ := mediaworker.CreateKeyExpiry(key)
	recoverTenure := !time.Now().Before(expiry)
	reply, err := worker.LookupCreate(ctx, mediaworker.CreateLookup{RecoverTenure: recoverTenure, Instance: intent.Instance, Reservation: key, Binding: intent.Binding})
	if err != nil {
		// An existing End decision can use a receipt as positive evidence only.
		// A missing receipt cannot override that durable decision.
		if intent.Disposition == "ending" {
			return empty, errors.Join(mediaworker.ErrCreatePending, err)
		}
		if errors.Is(err, mediaworker.ErrCarrierUnavailable) {
			intent.Disposition = createDisposition(err)
			_ = p.settleObservedCreate(key, intent)
			return empty, err
		}
		// A lookup transport failure proves nothing about the original command.
		switch disposition := createDisposition(err); disposition {
		case "draining", "unsupported", "relay_unsupported", "failed", "conflict", "capacity", "expired":
			// An expired, pruned receipt can still have a live session. Account
			// for its exact claim before releasing the admission reservation.
			if disposition == "expired" || disposition == "failed" {
				if err := p.accountFinishedCreate(ctx, key, &intent); err != nil {
					return empty, errors.Join(mediaworker.ErrCreatePending, err)
				}
			}
			if disposition == "expired" && intent.Started.Before(expiry) && (!intent.Retain || !time.Now().Before(expiry)) && intent.admitted.Epoch == 0 {
				// Pruning the original receipt also removes its exact tenure.
				// Absence cannot prove that the command never installed a session.
				pending, readErr := p.pendingMembership(ctx, key)
				if readErr != nil || pending {
					if readErr == nil && errors.Is(err, mediaworker.ErrCreateAbsent) {
						return empty, errors.Join(mediaworker.ErrCreatePending, errOriginalReceiptAbsent)
					}
					return empty, errors.Join(mediaworker.ErrCreatePending, readErr)
				}
			}
			if disposition == "failed" && intent.admitted.Epoch != 0 {
				// A failed installation can leave its exact claim. Keep the
				// pending reservation until its cleanup obligation is durable.
				if err := p.retireMember(ctx, intent.admitted, nil); err != nil {
					return empty, errors.Join(mediaworker.ErrCreatePending, err)
				}
				intent.admitted = sessionstore.Lease{}
			}
			intent.Disposition = disposition
			_ = p.settleObservedCreate(key, intent)
			if errors.Is(err, mediaworker.ErrCreateAbsent) {
				return empty, mediaworker.ErrCreateExpired
			}
			return empty, err
		}
		return empty, fmt.Errorf("%w: lookup: %v", mediaworker.ErrCreatePending, err)
	}
	if reply.ID == "" || (reply.Answer == "" && !recoverTenure) || reply.Lease.SessionID != reply.ID || reply.Lease.Worker != intent.ownerID() || reply.Lease.Epoch == 0 {
		return empty, mediaworker.ErrCreatePending
	}
	if intent.Disposition == "" {
		// A retained receipt is evidence of the original create only. Adopt
		// the current tenure, since the call could already have moved or ended.
		current, err := p.store.Get(ctx, reply.ID)
		if err != nil && !errors.Is(err, sessionstore.ErrEnded) && !errors.Is(err, sessionstore.ErrNotFound) {
			return empty, errors.Join(mediaworker.ErrCreatePending, err)
		}
		intent.admitted = reply.Lease
		if err == nil {
			slot := intent.Slot
			if intent.Carrier {
				slot = "turn:" + reply.ID
			}
			p.adoptCreatedCall(current, slot)
		}
		intent.Disposition = "created"
		if recoverTenure && reply.Answer == "" {
			intent.Disposition = "expired"
		}
		if saveErr := p.settleObservedCreate(key, intent); saveErr != nil {
			return empty, errors.Join(mediaworker.ErrCreatePending, saveErr)
		}
		if (intent.Public == nil || intent.Disposition == "expired") && (err != nil || !sameTenure(reply.Lease, current)) {
			if err := p.reconcileAdmitted(ctx, reply.Lease); err != nil {
				return empty, errors.Join(mediaworker.ErrCreatePending, err)
			}
		}
		if intent.Disposition == "expired" {
			return empty, mediaworker.ErrCreateExpired
		}
	}
	return reply, nil
}

// Account for claims a completed command left in the store. Only a lease
// carrying this key can belong to the operation. Ownership recovery handles
// any subsequent move, end or orphan cleanup.
func (p *Plane) accountFinishedCreate(ctx context.Context, key string, intent *createIntent) error {
	leases, err := p.store.ListByWorker(ctx, intent.ownerID())
	if err != nil {
		return err
	}
	for _, lease := range leases {
		if lease.CreateReservation == key {
			intent.admitted = lease
			p.adoptCreatedCall(lease, intent.Slot)
		}
	}
	return nil
}

// The source claim or a persisted ownership intent proves admission even when
// the dispatcher lost its reply. Publish that tenure before transfer can erase
// the claim's key. A successor uses the durable dispatch row without relying
// on the old controller's in-memory reservation.
func (p *Plane) coverIntentCreate(ctx context.Context, op sessionstore.ControlIntent) error {
	key := op.CreateReservation
	if p.restart == nil || !mediaworker.IsScopedCreateKey(key) {
		return nil
	}
	pending, err := p.pendingMembership(ctx, key)
	if err != nil || !pending {
		return err
	}
	if !p.lockCreateKey(key) {
		return sessionstore.ErrTransient
	}
	defer p.unlockCreateKey(key)

	p.restart.mu.Lock()
	local := p.restart.creates[key]
	active := local != nil && local.active
	p.restart.mu.Unlock()
	if active {
		return sessionstore.ErrTransient
	}
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	intent, err := p.loadCreateIntent(ctx, guard, key)
	if err != nil {
		return err
	}
	if intent == nil || intent.Disposition != "" {
		// The dispatcher or receipt observer may have settled the key before
		// we acquired it. Only the consumed field proves the handoff.
		pending, err = p.pendingMembership(ctx, key)
		if err == nil && pending {
			return sessionstore.ErrTransient
		}
		return err
	}
	intent.Disposition = "recovered"
	intent.admitted = committedIntentSource(op)
	return p.settleObservedCreate(key, *intent)
}

func (p *Plane) loadCreateIntent(ctx context.Context, guard sessionstore.ControlLease, key string) (*createIntent, error) {
	var data json.RawMessage
	var err error
	if store, ok := p.store.(sessionstore.PublicCreateStore); ok {
		data, _, err = store.CreateRecord(ctx, guard, key, "", false)
	} else {
		var rows map[string]json.RawMessage
		rows, err = p.restart.store.ControlRecords(ctx, guard)
		data = rows[key]
	}
	if err != nil || len(data) == 0 {
		return nil, err
	}
	var intent createIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return nil, err
	}
	return &intent, nil
}

func (p *Plane) reconcileAdmitted(ctx context.Context, claim sessionstore.Lease) error {
	journal, ok := p.store.(sessionstore.MembershipJournal)
	if !ok {
		return ErrNotReady
	}
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	present, err := journal.HasLiveTenure(ctx, guard, claim)
	if err != nil || !present {
		return err
	}
	return p.reconcileMember(ctx, guard, journal, claim)
}

func (p *Plane) settleObservedCreate(key string, intent createIntent) error {
	p.restart.mu.Lock()
	local := p.restart.creates[key]
	reserved := local != nil && local.reserved
	// A dispatched caller with a definite reply already released its worker
	// reservation. Retrying only that journal write is ordinary housekeeping.
	reportOneShot := !intent.Retain && (reserved || local == nil || local.worker == nil)
	p.restart.mu.Unlock()
	if err := p.saveCreateDisposition(key, intent); err != nil {
		return err
	}
	if reserved {
		p.unreserveCreate(local.worker, key)
	}
	if reportOneShot && intent.Disposition != createNotAdmitted {
		p.restartOutcome("create", strings.TrimPrefix(key, "create:"), "reconciled", "interrupted")
	}
	return nil
}

func (p *Plane) adoptCreatedCall(lease sessionstore.Lease, slot string) *call {
	// Publish the observed epoch under the same registry lock that detaches a
	// retired incarnation. A reclaim racing that detach must remain reachable.
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.rebuildCallLocked(lease)
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if lease.Epoch < c.lease.Epoch {
		return c
	}
	if c.forgottenDuringCleanup && lease.Epoch > c.lease.Epoch {
		c.forgottenDuringCleanup = false
		c.hungUp.Store(false)
	}
	if lease.Epoch > c.lease.Epoch || lease.ExpiresAt.After(c.lease.ExpiresAt) {
		c.lease = lease
	}
	// Fill a missing placement hint. A later relay change or lease renewal
	// can already have updated this call while the create reply was lost.
	if c.relaySlot == "" {
		c.relaySlot = slot
	}
	return c
}

// Persist only the digest and placement. SDP and authorization data stay out of the journal.
func (p *Plane) scopedIntent(w *registration, binding, slot string, retain bool) createIntent {
	return createIntent{Worker: w.name, Address: w.addr, Started: time.Now(), Binding: binding, Slot: slot, Retain: retain, Instance: p.createWorkerInstance(w)}
}

func (p *Plane) createWorkerInstance(w *registration) string {
	if p.links != nil {
		if entry := p.links.entry(w.name); entry != nil && entry.remote == w.worker {
			entry.mu.Lock()
			instance := entry.activeInstance
			entry.mu.Unlock()
			return instance
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return w.instance
}

func (p *Plane) reconcileScopedCreate(ctx context.Context, key string, intent createIntent, w *registration, readStatus bool, proof createAbsenceScan) error {
	expiry, err := mediaworker.CreateKeyExpiry(key)
	if err != nil {
		return err
	}
	expired := !time.Now().Before(expiry)
	if !p.lockCreateKey(key) {
		return nil
	}
	defer p.unlockCreateKey(key)
	if w != nil {
		if !w.createMu.TryLock() {
			return nil
		}
		defer w.createMu.Unlock()
	}

	p.restart.mu.Lock()
	local := p.restart.creates[key]
	var record pendingCreate
	if local != nil {
		record = *local
	}
	p.restart.mu.Unlock()
	if local != nil && !record.intent.sameAttempt(intent) {
		_, err := p.dropEndedCreate(ctx, key, record, expired)
		return err // the next scan has the current attempt
	}
	if record.settled && p.settleObservedCreate(key, record.intent) == nil {
		return nil
	}
	if local != nil && !record.active && (record.settled || expired || createRowFinished(intent.Disposition)) {
		dropped, err := p.dropEndedCreate(ctx, key, record, expired)
		if err != nil || record.settled || dropped && intent.Disposition == "" {
			return err
		}
	}
	// The scan can predate the dispatcher's final write. In particular, a
	// cleared not-sent request must never regain a reservation from that scan.
	if local == nil && intent.Disposition == "" {
		guard, err := p.controlLease()
		if err != nil {
			return err
		}
		stored, err := p.loadCreateIntent(ctx, guard, key)
		if err != nil || stored == nil || !stored.sameAttempt(intent) {
			return err
		}
		intent = *stored
	}
	if intent.Disposition == "ending" {
		_, _ = p.finishPublicEnd(ctx, intent, storedEndReason(intent))
		return nil
	}
	if intent.Disposition == "answered" && intent.Carrier && !expired {
		// Recover a crash between publishing the durable answer and arming nomination.
		_ = p.commitColdAnswer(ctx, intent.Public.ID)
	}
	if intent.Disposition != "" {
		if expired && intent.carrierFailed() {
			return p.expireFailedCarrier(ctx, key, expiry)
		}
		if expired {
			return p.controlRecord(ctx, key, nil)
		}
		return nil
	}
	if w == nil {
		p.restart.mu.Lock()
		if p.restart.creates == nil {
			p.restart.creates = make(map[string]*pendingCreate)
		}
		if local == nil {
			p.restart.creates[key] = &pendingCreate{intent: intent}
		}
		p.restart.mu.Unlock()
		// Visible even while no worker can supply evidence. Without a
		// registration there is no lookup, so only the expired-key absence
		// window and index read can settle it.
		index, ok := p.store.(sessionstore.MembershipJournal)
		if !ok || time.Now().Before(expiry.Add(p.ttl+index.IndexGrace())) {
			return nil
		}
		pending, err := p.pendingMembership(ctx, key)
		if err != nil || !pending {
			return err
		}
		return p.settleUnmatchedCreate(ctx, key, intent, nil, expiry, false, false, proof)
	}
	if local == nil || local.worker == nil {
		p.mu.Lock()
		if w.createKeys == nil {
			w.createKeys = make(map[string]bool)
		}
		w.createKeys[key] = true
		w.reserved++
		p.loadVersion++
		p.mu.Unlock()
		p.restart.mu.Lock()
		if p.restart.creates == nil {
			p.restart.creates = make(map[string]*pendingCreate)
		}
		p.restart.creates[key] = &pendingCreate{worker: w, reserved: true, intent: intent}
		p.restart.mu.Unlock()
	}
	p.mu.Lock()
	knowledge := w.observation.knowledge()
	p.mu.Unlock()
	retired := knowledge.replacementReady
	var absent bool
	if !retired {
		if !readStatus || knowledge.dead {
			return nil
		}
		reply, err := p.observeScopedCreate(ctx, key, intent, w)
		if err == nil && intent.Public != nil {
			_, _ = p.finishPublicCreate(ctx, intent, reply)
		}
		absent = errors.Is(err, errOriginalReceiptAbsent)
		if !errors.Is(err, mediaworker.ErrCreatePending) {
			return nil
		}
	} else if settler, ok := p.store.(interface {
		SettleWorkerTransitions(context.Context, sessionstore.OwnerID) error
	}); ok {
		if err := settler.SettleWorkerTransitions(ctx, intent.ownerID()); err != nil {
			return err
		}
	}
	// A claim precedes installation. On a live worker, require its matching
	// installed tenure. After recovery, require absence of the old claim.
	leases, err := p.store.ListByWorker(ctx, intent.ownerID())
	if err != nil {
		return err
	}
	for _, lease := range leases {
		if lease.CreateReservation != key {
			continue
		}
		p.restart.mu.Lock()
		if local := p.restart.creates[key]; local != nil {
			local.unmatched = false
		}
		p.restart.mu.Unlock()
		if retired {
			return nil
		}
		status, err := w.recoveryInventory(ctx)
		if err != nil || status.Instance != intent.Instance || !completeRecoveryInventory(status, w) || !slices.ContainsFunc(status.Inventory, func(e mediaworker.InstalledSession) bool {
			return e.ID == lease.SessionID && e.Epoch == lease.Epoch && e.Owner == lease.Worker
		}) {
			return nil
		}
		p.adoptCreatedCall(lease, intent.Slot)
		intent.admitted = lease
		if intent.Public != nil && !expired {
			return nil // original worker receipt still needed for the public answer
		}
		intent.Disposition = "created"
		if intent.Public != nil {
			intent.Disposition = "expired"
		}
		_ = p.settleObservedCreate(key, intent)
		return nil
	}
	p.restart.mu.Lock()
	if pending := p.restart.creates[key]; pending != nil {
		pending.unmatched = true
	}
	p.restart.mu.Unlock()
	if !expired && !retired {
		return nil
	}
	pending, err := p.pendingMembership(ctx, key)
	if err != nil {
		return err
	}
	if pending {
		return p.settleUnmatchedCreate(ctx, key, intent, w, expiry, retired, absent, proof)
	}
	if retired {
		intent.Disposition = "recovered"
		_ = p.settleObservedCreate(key, intent)
	}
	return nil
}

// dropEndedCreate ends the local record of an attempt that another control
// finished or replaced while this one had lost its lease. That control can also
// have deleted the row when the key expired. If the row still has the local
// attempt without a final outcome, the record stays.
func (p *Plane) dropEndedCreate(ctx context.Context, key string, local pendingCreate, expired bool) (bool, error) {
	guard, err := p.controlLease()
	if err != nil {
		return false, err
	}
	stored, err := p.loadCreateIntent(ctx, guard, key)
	if err != nil {
		return false, err
	}
	if stored == nil && !expired || stored != nil && stored.sameAttempt(local.intent) && !createRowFinished(stored.Disposition) {
		return false, nil
	}
	p.restart.mu.Lock()
	delete(p.restart.creates, key)
	p.restart.mu.Unlock()
	if local.reserved {
		p.unreserveCreate(local.worker, key)
	}
	return true, nil
}

// expireFailedCarrier removes the row of a failed carrier attempt. A host attempt
// can still replace this row, even with a begin that arrives late. So first take
// the row, which makes it final, and then delete it.
func (p *Plane) expireFailedCarrier(ctx context.Context, key string, expiry time.Time) error {
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	store := p.store.(sessionstore.PublicCreateStore)
	prior, _, err := store.CreateRecord(ctx, guard, key, "", false)
	if err != nil || len(prior) == 0 {
		return err
	}
	var row createIntent
	if err := json.Unmarshal(prior, &row); err != nil || !row.carrierFailed() {
		return err
	}
	row.Disposition = "expired"
	final, err := json.Marshal(row)
	if err != nil {
		return err
	}
	err = store.AdvancePublicCreate(ctx, guard, sessionstore.WakeReservation{RequestID: key}, prior, final, true, "", expiry)
	if errors.Is(err, sessionstore.ErrWakeConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	return p.putControlRecord(ctx, guard, key, nil)
}

// Legacy records can settle through their original recovery rules. A pending
// membership field requires evidence of the exact claim or a definite refusal.
func (p *Plane) pendingMembership(ctx context.Context, key string) (bool, error) {
	journal, ok := p.store.(sessionstore.MembershipJournal)
	if !ok {
		return false, nil
	}
	guard, err := p.controlLease()
	if err != nil {
		return false, err
	}
	return journal.HasPendingCreate(ctx, guard, key)
}
