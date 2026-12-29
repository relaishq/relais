package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/relayruntime"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Only a completed rebuild can start this loop. Keep the quiet observation
// local to this run so a new tenure never inherits an unfinished scan.
func (p *Plane) runIdleProposals(ctx context.Context, fixed []FixedWorker) {
	var quiet idleWindow
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := p.checkIdle(ctx, fixed, &quiet); err != nil {
				quiet.reset()
				p.restartLog("idle", "idle observation unavailable: %v", err)
			}
			timer.Reset(p.config.IdleQuietInterval)
		}
	}
}

type idleWindow struct {
	start    time.Time
	sequence uint64
	version  uint64
	// The open proposal, its confirmed workers and the last progress on it.
	stopSequence  uint64
	stopConfirmed int
	stopSince     time.Time
}

// reset forgets the quiet observation, and no progress of an open proposal.
func (w *idleWindow) reset() {
	w.start, w.sequence, w.version = time.Time{}, 0, 0
}

// stalled reports a stop without progress for the limit: no further worker
// confirmed, and the relay slots are still not released.
func (w *idleWindow) stalled(sequence uint64, confirmed int, limit time.Duration) bool {
	if w.stopSequence != sequence || w.stopConfirmed != confirmed {
		w.stopSequence, w.stopConfirmed, w.stopSince = sequence, confirmed, time.Now()
	}
	return time.Since(w.stopSince) >= limit
}

// idleStopLimit bounds one stage of the stop. The longest is an attempt at a
// relay slot, and a few checks can pass before control sees its result.
func (p *Plane) idleStopLimit() time.Duration {
	return 5*p.config.IdleQuietInterval + relayruntime.StopLimit
}

func (p *Plane) checkIdle(ctx context.Context, fixed []FixedWorker, quiet *idleWindow) error {
	guard := p.restart.guard.Load()
	if guard == nil || !p.mutationReady() {
		return ErrNotReady
	}
	gate := p.store.(sessionstore.IdleStore)
	obs, err := gate.ObserveIdle(ctx, guard.lease)
	if err != nil {
		return err
	}
	received := time.Now()
	blocked := func(cause error) error {
		quiet.reset()
		if obs.Proposed {
			return errors.Join(cause, gate.WithdrawIdle(ctx, guard.lease, obs))
		}
		return cause
	}
	if obs.Busy {
		return blocked(nil)
	}
	p.mu.Lock()
	relays := make([]RelayBinding, 0, max(1, len(p.relaySet)))
	for _, b := range p.relaySet {
		relays = append(relays, b)
	}
	if len(relays) == 0 {
		relays = append(relays, RelayBinding{Relay: p.relay})
	}
	p.mu.Unlock()
	// A relay in a frozen slot of this proposal is stopping; its status and
	// lease are covered by its stored receipts instead.
	if err := p.refreshIdleRelays(ctx, obs, relays); err != nil {
		return blocked(err)
	}
	p.mu.Lock()
	version := p.loadVersion
	workers := make(map[string]idleWorker, len(p.workers))
	for _, w := range p.workers {
		workers[w.name] = idleWorker{w, w.processInstanceLocked(), w.observation.idle}
	}
	running := make([]RelayBinding, 0, len(relays))
	for _, b := range relays {
		if !p.idleRelays.frozen[b.Relay] {
			running = append(running, b)
		}
	}
	clear := p.idleLocalClearLocked(fixed)
	p.mu.Unlock()
	if clear {
		clear, err = p.idleInventoriesClear(ctx, guard.lease, workers, running)
	}
	if err != nil || !clear {
		return blocked(err)
	}
	p.mu.Lock()
	clear = version == p.loadVersion && p.idleLocalClearLocked(fixed)
	p.mu.Unlock()
	if !clear {
		return blocked(nil)
	}
	if obs.Proposed {
		quiet.reset()
		var failures error
		for _, worker := range workers {
			err := p.retireIdleWorker(ctx, guard.lease, obs, worker, p.idleRetryAfter())
			if errors.Is(err, errIdleReceipt) && ctx.Err() == nil {
				// Release the registration lock between attempts so a dial-out
				// peer can finish its authenticated reconnect.
				if waitErr := p.waitWorkerLink(ctx, worker.addr); waitErr == nil {
					err = p.retireIdleWorker(ctx, guard.lease, obs, worker, privateapi.Timeout)
				}
			}
			failures = errors.Join(failures, err)
		}
		p.mu.Lock()
		forwarders, ready := p.idleCommitReadyLocked(relays)
		confirmed := 0
		for _, worker := range workers {
			if record := worker.observation.idle; record != nil && record.Confirmed {
				confirmed++
			}
		}
		p.mu.Unlock()
		if failures != nil || !ready {
			if quiet.stalled(obs.Sequence, confirmed, p.idleStopLimit()) {
				// A participant that died before its receipt returns only after
				// a withdrawal. Without a call, this generation would never end.
				return blocked(errors.Join(errors.New("idle stop made no progress; proposal withdrawn"), failures))
			}
			return failures
		}
		if obs.Proposer != guard.lease.Epoch {
			// An inherited proposal is advisory. Adopt it only after this
			// tenure's own complete check; the commit rechecks the evidence.
			cutoff, err := p.idleCutoff(guard, obs, received)
			if err != nil {
				return err
			}
			_, err = gate.ProposeIdle(ctx, guard.lease, obs, cutoff)
			return err
		}
		select {
		case p.restart.retire <- idleRetirement{obs: obs, forwarders: forwarders}:
		default:
		}
		return nil
	}
	for _, worker := range workers {
		if worker.idle != nil {
			return blocked(nil)
		}
	}
	if quiet.start.IsZero() || quiet.sequence != obs.Sequence || quiet.version != version {
		quiet.start, quiet.sequence, quiet.version = time.Now(), obs.Sequence, version
		return nil
	}
	if time.Since(quiet.start) < p.config.IdleQuietInterval {
		return nil
	}
	cutoff, err := p.idleCutoff(guard, obs, received)
	if err != nil {
		return err
	}
	_, err = gate.ProposeIdle(ctx, guard.lease, obs, cutoff)
	quiet.reset()
	return err
}

// idleCutoff bounds a proposal on the primary clock by the same tenure's
// current local authority.
func (p *Plane) idleCutoff(guard *controlGuard, obs sessionstore.IdleObservation, received time.Time) (time.Time, error) {
	current := p.restart.guard.Load()
	if !p.mutationReady() || current == nil || current.lease.Holder != guard.lease.Holder || current.lease.Epoch != guard.lease.Epoch || !time.Now().Before(current.deadline) {
		return time.Time{}, ErrNotReady
	}
	// The primary sampled StoreTime before we received the reply. This
	// cutoff still fences a delayed command after a same-tenure renewal.
	return obs.StoreTime.Add(current.deadline.Sub(received)), nil
}

func (p *Plane) idleLocalClearLocked(fixed []FixedWorker) bool {
	frozen := p.idleRelays.frozen
	if len(p.calls)+len(p.pendingWorkers)+len(p.recovery.pending)+len(p.restart.cleanups) != 0 || len(p.relaySet) == 0 && !p.relayReady && !frozen[p.relay] {
		return false
	}
	for _, f := range fixed {
		if p.workers[f.Name] == nil {
			return false
		}
	}
	for _, b := range p.relaySet {
		if !frozen[b.Relay] && (b.pending || b.lost || b.drainActive || b.instance == "") {
			return false
		}
	}
	for _, w := range p.workers {
		// Only fixed names have a retained launch configuration. Let ordinary
		// dynamic retirement remove an ephemeral worker before proposing idle.
		if p.dynamicWorkerName(w.name) {
			return false
		}
		// A completed operator drain can leave a healthy, empty worker.
		o := &w.observation
		if o.idle == nil && (o.dead || o.recovering || o.livenessUnknown || o.relayPending || o.linkDown) {
			return false
		}
		if w.retryingMoves || w.reserved != 0 || len(w.createKeys) != 0 || w.rollbackSlots != 0 || w.outgoingMoves != 0 || w.transfers != 0 || len(w.preservedIntents) != 0 ||
			w.retiring || w.previousAddr.IsValid() || w.rebindTarget.IsValid() {
			return false
		}
	}
	p.restart.mu.Lock()
	defer p.restart.mu.Unlock()
	return len(p.restart.creates)+len(p.restart.busyKeys) == 0
}

type idleWorker struct {
	*registration
	instance string
	idle     *mediaworker.IdleWorkerRecord
}

func (p *Plane) idleInventoriesClear(ctx context.Context, guard sessionstore.ControlLease, workers map[string]idleWorker, relays []RelayBinding) (bool, error) {
	index := p.store.(sessionstore.MembershipJournal)
	for _, w := range workers {
		if w.idle == nil {
			bounded, cancel := context.WithTimeout(ctx, rebuildStatusTimeout)
			status, err := w.recoveryInventory(bounded)
			cancel()
			if err != nil || !completeRecoveryInventory(status, w.registration) || !status.StoreProfile || status.Instance == "" || status.Instance != w.instance || status.Sessions != 0 || len(status.Inventory) != 0 {
				return false, err
			}
		}
		claims, err := index.CreateRecoveryClaims(ctx, sessionstore.OwnerID{Name: w.name, Instance: w.instance})
		if err != nil || len(claims) != 0 {
			return false, err
		}
	}
	for _, b := range relays {
		reader, ok := b.Relay.(interface {
			Status(context.Context) (relay.RelayStatus, error)
		})
		if !ok {
			return false, nil
		}
		bounded, cancel := context.WithTimeout(ctx, rebuildStatusTimeout)
		s, err := reader.Status(bounded)
		cancel()
		if err != nil || s.Instance == "" || s.Stats.Flows != 0 || s.Stats.PendingFlows != 0 || s.Stats.Holds != 0 || s.Stats.BufferedSessions != 0 {
			return false, err
		}
		p.rememberIdleForwarder(b.Relay, s.Instance)
		if b.Slot.ID != "" {
			leases, ok := p.store.(sessionstore.RelayLeases)
			if !ok || s.Instance != b.instance || s.Continuity == nil || s.Continuity.Epoch != b.epoch {
				return false, nil
			}
			l, err := leases.GetRelay(ctx, b.Slot.ID)
			if err != nil || l.Expired || l.Epoch != b.epoch || l.Holder.Owner != b.instance || l.Forwarder != l.Holder {
				return false, err
			}
		}
	}
	routes, err := p.store.(sessionstore.Routes).LoadRoutes(ctx, relay.DefaultMaxFlows)
	if err != nil || len(routes) != 0 {
		return false, err
	}
	intents, err := p.restart.store.ControlIntents(ctx)
	if err != nil || len(intents) != 0 {
		return false, err
	}
	records, err := p.restart.store.ControlRecords(ctx, guard)
	if err != nil {
		return false, err
	}
	for key, row := range records {
		kind, name, ok := strings.Cut(key, ":")
		if !ok {
			return false, nil
		}
		switch kind {
		case "idle-worker":
			var record mediaworker.IdleWorkerRecord
			w, ok := workers[name]
			if !ok || w.idle == nil || json.Unmarshal(row, &record) != nil || record.Target != w.idle.Target || w.instance != record.Target.Instance || w.addr != record.Target.Address || w.idle.Confirmed && !record.Confirmed {
				return false, nil
			}
			// The write may have committed even when both its reply and the
			// immediate readback were lost. Adopt only this exact receipt.
			if record.Confirmed && !w.idle.Confirmed {
				p.mu.Lock()
				if p.workers[name] == w.registration && w.observation.idle == w.idle {
					w.observation.idle = &record
				}
				p.mu.Unlock()
			}
		case "worker":
			var saved FixedWorker
			if err := json.Unmarshal(row, &saved); err != nil {
				return false, err
			}
			w, known := workers[name]
			if !known || saved.Name != name || saved.Address != w.addr || saved.Instance != w.instance || saved.PreviousAddress != nil || saved.RebindTarget != nil {
				return false, nil
			}
		case "create":
			var intent createIntent
			if err := json.Unmarshal(row, &intent); err != nil {
				return false, err
			}
			if !createRowFinished(intent.Disposition) {
				return false, nil
			}
		case "drain", "relay-cutoff", "relay-joined":
			// These markers can outlive the worker or relay operation.
		default:
			return false, nil
		}
	}
	return true, nil
}

// createRowFinished reports a create journal row with a final outcome. A
// completed receipt can outlive the call.
func createRowFinished(disposition string) bool {
	switch disposition {
	case "answered", "ended", "expired", createNotAdmitted, "conflict", "failed", "recovered", "not_sent", "draining", "unsupported", "relay_unsupported", "capacity", "created":
		return true
	}
	return false
}
