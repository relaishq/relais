package controlplane

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/internal/relaylease"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

const relayLossAfter = 2 * time.Second
const relayRecoveryLimit = 15 * time.Second

// Each slot is observed independently: a failed store poll never adds time,
// and a slow lookup cannot stall the other slots or worker death detection.
func (p *Plane) runRelayLoss(ctx context.Context) {
	leases, ok := p.store.(sessionstore.RelayLeases)
	if !ok {
		return
	}
	tick := time.NewTicker(relaylease.DefaultPoll)
	defer tick.Stop()
	started := map[string]bool{}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !p.relayAuthority() {
				continue
			}
			p.mu.Lock()
			var ids []string
			for id := range p.relaySet {
				if !started[id] {
					ids = append(ids, id)
					started[id] = true
				}
			}
			p.mu.Unlock()
			for _, id := range ids {
				wg.Go(func() {
					var observation relaylease.Observation
					var settledEpoch uint64
					haveSettled := false
					poll := time.NewTicker(relaylease.DefaultPoll)
					defer poll.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-poll.C:
							if !p.relayAuthority() {
								continue
							}
							// Bind the decision to a tenure known before the lease read. A
							// relay that enrolls after it is not the one that is gone.
							p.mu.Lock()
							known := p.relaySet[id]
							p.mu.Unlock()
							readCtx, cancel := context.WithTimeout(ctx, relaylease.DefaultPoll)
							lease, err := leases.GetRelay(readCtx, id)
							cancel()
							epoch := lease.Epoch
							if epoch == 0 {
								epoch = max(known.epoch, known.cutoff)
							}
							if observation.Observe(lease, err, time.Now(), relayLossAfter) && epoch != 0 && (!haveSettled || epoch != settledEpoch) {
								// Cutoff acknowledgement permits admission, but journal and call
								// recovery errors must also settle before this observer can stop.
								if p.loseRelay(ctx, id, epoch) == nil {
									settledEpoch, haveSettled = epoch, true
								}
							}
						}
					}
				})
			}
		}
	}
}

func (p *Plane) loseRelay(ctx context.Context, slot string, observed uint64) error {
	p.relayPlacement.Lock()
	p.mu.Lock()
	binding := p.relaySet[slot]

	epoch := binding.epoch
	if observed != 0 {
		epoch = observed
	}
	epoch = max(epoch, binding.cutoff)
	if epoch == 0 {
		p.mu.Unlock()
		p.relayPlacement.Unlock()
		return mediaworker.ErrRelayUnsupported
	}
	if observed > 0 && observed < binding.epoch {
		p.mu.Unlock()
		p.relayPlacement.Unlock()
		return nil
	}
	if binding.lostAt.IsZero() {
		binding.lostAt = time.Now() // the decision; retries keep it
	}
	if binding.lossUnaffected == nil {
		binding.lossUnaffected = make(map[string]bool)
	}
	// Keep the retry cache bounded by calls still tracked by this plane.
	for id := range binding.lossUnaffected {
		if p.calls[id] == nil {
			delete(binding.lossUnaffected, id)
		}
	}
	binding.lost, binding.pending, binding.cutoffDone = true, true, false
	binding.pairs = map[*registration]relayPairAck{}
	p.relaySet[slot] = binding
	var workers []relayChangeWorker
	for _, w := range p.workers {
		if w.observation.canReplace(w.reserved) {
			continue // Settled death has fenced every old lease; replacement enrolls afresh.
		}
		worker, ok := w.worker.(relayChangeWorker)
		if !ok {
			p.mu.Unlock()
			p.relayPlacement.Unlock()
			return mediaworker.ErrRelayUnsupported
		}
		workers = append(workers, worker)
	}
	var calls []*call
	for _, c := range p.calls {
		calls = append(calls, c)
	}
	p.mu.Unlock()
	if epoch > binding.cutoff {
		bounded, cancel := context.WithTimeout(ctx, time.Second)
		err := p.controlRecord(bounded, "relay-cutoff:"+slot, epoch)
		cancel()
		if err != nil {
			p.relayPlacement.Unlock()
			return err
		}
	}
	p.mu.Lock()
	current := p.relaySet[slot]
	current.cutoff = max(current.cutoff, epoch)
	unreported := epoch > current.reportedLoss
	current.reportedLoss = max(current.reportedLoss, epoch)
	p.relaySet[slot] = current
	p.mu.Unlock()
	p.relayPlacement.Unlock()
	var wg, report sync.WaitGroup
	defer report.Wait()
	if unreported {
		report.Go(func() {
			// An idle stop ends this tenure on purpose, so that is no loss.
			// Without that evidence, a failed read included, it is one.
			bounded, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			stop, _ := p.relayRetirement(bounded, slot)
			if stop == nil || !slices.Contains(slices.Collect(maps.Values(stop.Targets)), epoch) {
				p.relayMetrics.losses.WithLabelValues(slot).Inc()
				p.config.Failures.Report(failurereport.RelayLost)
			}
		})
	}
	out := make(chan error, len(workers))
	for _, w := range workers {
		wg.Go(func() {
			cutCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			out <- w.ConfigureRelays(cutCtx, mediaworker.RelaySetRequest{Cutoffs: map[string]uint64{slot: epoch}})
		})
	}
	wg.Wait()
	close(out)
	var cutoffErr error
	for e := range out {
		cutoffErr = errors.Join(cutoffErr, e)
	}
	if cutoffErr != nil {
		// Unsupported calls cannot recover through another relay. Arm their
		// detection-based watchdog even while an unfenced worker blocks cut-off.
		pending := calls[:0]
		for _, c := range calls {
			c.stateMu.Lock()
			capable := c.relayCapable
			c.stateMu.Unlock()
			c.relayEpisodeMu.Lock()
			armed := c.relayEpisode != nil && c.relayEpisode.persisted && !c.relayEpisode.completed.Load()
			c.relayEpisodeMu.Unlock()
			p.mu.Lock()
			terminal := c.terminal || c.hungUp.Load()
			unaffected := binding.lossUnaffected[c.id]
			p.mu.Unlock()
			if !capable && !terminal && !armed && !unaffected {
				pending = append(pending, c)
			}
		}
		calls = pending
		if len(calls) == 0 {
			return cutoffErr
		}
	} else {
		p.mu.Lock()
		binding := p.relaySet[slot]
		binding.lossUnaffected = nil
		if binding.cutoff == epoch {
			binding.cutoffDone = true
		}
		p.relaySet[slot] = binding
		p.mu.Unlock()
	}
	// Share one journal snapshot and bound initialization I/O. Recovery drivers
	// start together only after cut-off; unsupported watchdogs need no cut-off.
	records, listErr := p.store.(sessionstore.ControlStore).ControlIntents(ctx)
	if listErr != nil {
		return errors.Join(cutoffErr, listErr)
	}
	journal := make(map[string]sessionstore.ControlIntent, len(records))
	for _, record := range records {
		journal[record.ID] = record
	}
	err := cutoffErr
	jobs := make(chan *call)
	callErrors := make(chan error, len(calls))
	for range min(len(calls), p.config.TakeoverParallelism) {
		wg.Go(func() {
			for c := range jobs {
				_, assignment, e := p.store.(sessionstore.RelayAssignments).RelayOwner(ctx, c.id)
				// NotFound can be an expired owner waiting for takeover; retry that lookup.
				if cutoffErr != nil && (errors.Is(e, sessionstore.ErrEnded) || e == nil && assignment.Slot != slot && assignment.Pending != slot) {
					// No placement or planned change can assign a call to a lost slot.
					p.mu.Lock()
					binding.lossUnaffected[c.id] = true
					p.mu.Unlock()
					continue
				}
				if errors.Is(e, sessionstore.ErrNotFound) || errors.Is(e, sessionstore.ErrEnded) {
					continue
				}
				if e == nil && (assignment.Slot == slot || assignment.Pending == slot) {
					if _, e = p.relayRecoveryEpisode(ctx, c, binding.lostAt, journal); e == nil && cutoffErr == nil {
						c.controlMu.Lock()
						if c.relayCancel != nil && (!c.relayUnplanned || c.relayTarget == slot) {
							c.relayCancel()
						}
						c.controlMu.Unlock()
						e = p.startRelayRecovery(ctx, c, false)
					}
					p.mu.Lock()
					terminal := c.terminal || c.hungUp.Load()
					p.mu.Unlock()
					if terminal {
						e = nil
					}
				}
				if e != nil {
					callErrors <- e
				}
			}
		})
	}
	for _, c := range calls {
		select {
		case jobs <- c:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	close(jobs)
	wg.Wait()
	close(callErrors)
	for e := range callErrors {
		err = errors.Join(err, e)
	}
	return err
}

func (p *Plane) endRelayFailure(c *call, lease sessionstore.Lease, reason string) bool {
	c.stateMu.Lock()
	c.relayEndReason = reason
	c.stateMu.Unlock()
	p.mu.Lock()
	if c.terminal || c.hungUp.Load() {
		p.mu.Unlock()
		return true
	}
	owner := p.leaseOwnerLocked(lease.Worker)
	p.mu.Unlock()
	if c.pendingRelayLoss == "" {
		c.pendingRelayLoss = reason
		p.lose(c, lease, false)
		p.mu.Lock()
		for _, work := range p.recovery.pending {
			if transfer := work[c.id]; transfer != nil {
				p.recovery.retainCleanupLocked(c, transfer)
			}
		}
		p.mu.Unlock()
		if owner != nil {
			_ = owner.worker.EndSession(c.id)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := p.commitTerminalLoss(ctx, c, c.lossLease, c.previousLossLease()); err != nil {
		return false
	}
	p.mu.Lock()
	c.terminal = true
	p.countLossLocked(c.pendingRelayLoss)
	p.mu.Unlock()
	// This loss settles the call, also when an earlier one still waited to retry.
	c.pendingRelayLoss, c.deferredLoss = "", nil
	return true
}
