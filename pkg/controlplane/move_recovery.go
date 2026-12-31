package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/relaishq/relais/internal/failurereport"
	"github.com/relaishq/relais/internal/movediag"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/agent"
	agentv2 "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/metrics"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// moveRecovery owns the planned-move sequence and retained recovery for each call.
// The plane supplies existing placement, authority, observation and cleanup logic.
// Transfer facts never leave this module; callers use scheduling snapshots only.
type moveRecovery struct {
	plane   *Plane
	pending map[*registration]map[string]*moveTransfer // membership under Plane.mu
	// Tests control observation time/wakeup without scheduler-sized sleeps.
	targetNow      func() time.Time
	targetWait     func(context.Context, <-chan struct{}, time.Duration) error
	beforeTransfer func() // deterministic observation boundary before the atomic decision
}

// Snapshot provenance controls counter margins; route knowledge controls repair.
type recoverySnapshot uint8

const (
	recoveryCheckpoint recoverySnapshot = iota
	recoveryExact
)

type moveRoute uint8

const (
	routeAtSource moveRoute = iota
	routeAttempted
)

type recoveryScope uint8

const (
	recoveryAll recoveryScope = iota
	recoveryPlanned
)

// Scheduling queries require Plane.mu and never perform I/O.
func (m *moveRecovery) pendingLocked(id string) bool {
	for _, entries := range m.pending {
		if entries[id] != nil {
			return true
		}
	}
	return false
}

// A retained handoff still owns its hold or replay gate between retries.
func (m *moveRecovery) pendingHandoff(id string) bool {
	m.plane.mu.Lock()
	defer m.plane.mu.Unlock()
	return len(m.plane.relaySet) > 0 && m.pendingLocked(id)
}

// hasWorkLocked checks membership without allocating scheduling tokens. The
// all-work check is constant-time; planned work stops at the first match.
func (m *moveRecovery) hasWorkLocked(source *registration, scope recoveryScope) bool {
	entries := m.pending[source]
	if scope == recoveryAll {
		return len(entries) > 0
	}
	for _, pending := range entries {
		if pending.planned || pending.held {
			return true
		}
	}
	return false
}

func (m *moveRecovery) workLocked(source *registration, scope recoveryScope) []sessionstore.Lease {
	entries := m.pending[source]
	leases := make([]sessionstore.Lease, 0, len(entries))
	for _, pending := range entries {
		if scope == recoveryAll || pending.planned || pending.held {
			leases = append(leases, pending.lease)
		}
	}
	return leases
}

// moveAfterExport keeps the existing route call when the capability is absent.
// A retry whose previous route call failed no longer knows the routed source,
// so it cannot drain that source's output: it uses the existing route repair.
func moveAfterExport(r Relay, id string, from, to netip.AddrPort, epoch uint64) error {
	if mover, ok := r.(ExportMoveRelay); ok && from.IsValid() {
		return mover.MoveSessionAfterExport(id, from, to, epoch)
	}
	return moveAtEpoch(r, id, from, to, epoch)
}

// moveAtEpoch carries the store lease epoch the move acted on, so the relay
// refuses an older control's late move (relay.ErrStaleMove). Relays without
// the capability keep the address-only move.
func moveAtEpoch(r Relay, id string, from, to netip.AddrPort, epoch uint64) error {
	if tenure, ok := r.(TenureRelay); ok {
		return tenure.MoveSessionAtEpoch(id, from, to, epoch)
	}
	return r.MoveSession(id, from, to)
}

// releaseHold releases with the export's consumed input when both it and the
// relay capability are available, and otherwise exactly as before.
func releaseHold(r Relay, id string, to netip.AddrPort, input map[uint32]relay.ConsumedInput, result *mediaworker.HandoverResult) error {
	if exporter, ok := r.(ExportReleaseRelay); ok && input != nil {
		reply, err := exporter.ReleaseAfterExport(id, to, input)
		result.HeldPackets, result.RecoveredPackets, result.ReleaseLockHeld = reply.Packets, reply.Recovered, reply.LockHeld
		return err
	}
	held, err := r.ReleaseSession(id, to)
	result.HeldPackets = held
	return err
}

// moveLocked requires the call lock and an incoming target reservation. It owns
// the rollback slot, relay hold and all transfer facts through final accounting.
// Definite export refusals leave the source live; uncertainty retains recovery.
// Store and transport work use the existing bounds without holding registry locks.
func (m *moveRecovery) moveLocked(ctx context.Context, c *call, lease sessionstore.Lease, target *registration) (res MoveResult, err error) {
	p := m.plane
	if store, ok := p.store.(sessionstore.CarrierStore); ok && sessionstore.IsCarrierCall(c.id) {
		rec, _, e := store.Carrier(ctx, c.id)
		if e != nil && !errors.Is(e, sessionstore.ErrNotFound) {
			return res, e
		}
		if e == nil && (rec.Release != sessionstore.CarrierReleased || rec.End != "") {
			return res, mediaworker.ErrRelayUnsupported
		}
	}
	if p.links != nil {
		if !p.links.startMove() {
			return res, ErrNotReady
		}
		defer p.links.jobs.Done()
	}
	moved, recoveryMetrics := false, false
	defer func() {
		if recoveryMetrics {
			return // Pending recovery owns the eventual metric outcome.
		}
		if err != nil {
			p.metrics.moveErrors.Add(1)
			p.config.Failures.Report(failurereport.MoveFailed)
		} else if moved {
			p.metrics.moves.Add(1)
		}
	}()
	p.mu.Lock()
	source := p.leaseOwnerLocked(lease.Worker)
	if source != nil {
		source.outgoingMoves++
		defer func() { p.mu.Lock(); source.outgoingMoves--; p.mu.Unlock() }()
	}
	// Keep a slot for synchronous rollback after Transfer releases the source
	// lease. Otherwise a concurrent create could fill it before rollback.
	rollbackReserved := source != nil && p.config.WorkerCallCap > 0
	if rollbackReserved {
		source.rollbackSlots++
		p.loadVersion++
	}
	p.mu.Unlock()
	if rollbackReserved {
		defer func() {
			p.mu.Lock()
			source.rollbackSlots--
			p.loadVersion++
			p.mu.Unlock()
		}()
	}
	if source == nil {
		return res, ErrUnknownCall
	}

	if m.pendingHandoff(c.id) {
		return res, ErrMoveInProgress
	}
	if err = p.beginIntent(ctx, c, "move", lease); err != nil {
		return res, err
	}
	defer p.finishIntent(c)
	r, err := p.handoffRelay(ctx, c, lease, false)
	if err != nil {
		return res, err
	}
	targetOwner := p.ownerID(target)
	r = handoffOwners(r, lease.Worker, targetOwner)
	move := &moveTransfer{call: c, source: source, target: target, relay: r, lease: lease, snapshot: recoveryExact, routed: source.addr, routedLease: lease}
	prepared, err := m.prepareTransfer(movediag.Phase(ctx, "prepare"), lease, targetOwner)
	if err != nil {
		// The move has not started, but the reply still names the call.
		return MoveResult{Kind: "move", ID: c.id, From: source.name, To: target.name, Error: err.Error()}, err
	}
	defer func() {
		if prepared != nil {
			p.store.(sessionstore.TransferPreparer).AbandonTransfer(*prepared)
		}
	}()
	start := time.Now()
	move.plannedStart = &start
	res = MoveResult{Kind: "move", ID: c.id, From: source.name, To: target.name, Start: start, Result: mediaworker.HandoverResult{SessionID: c.id}}
	defer func() {
		res.End = time.Now()
		res.Result.Duration = res.End.Sub(res.Start)
		if err != nil {
			res.Error = err.Error()
		}
	}()
	move.outageStarted = res.Start
	started := time.Now()
	// Missing acknowledgement aborts before export; the relay replays to A.
	if err = diagnosticRelay(r, movediag.Phase(ctx, "barrier")).HoldSession(movediag.Phase(ctx, "barrier"), c.id, source.addr); err != nil {
		if errors.Is(err, privateapi.ErrUncertain) {
			_, _ = handoffOwners(r, lease.Worker, lease.Worker).ReleaseSession(c.id, source.addr)
		}
		return res, err
	}

	res.Result.Drain = time.Since(started)
	// Successful/rolled-back resume releases to its owner. An uncertain final
	// export retains the hold until adoption, bounded by the relay backstop.
	// exported is set only while the releasing owner resumed from the exact,
	// margin-zero export: the hold then also replays input it never consumed.
	releaseAddr, releaseOwner := source.addr, lease.Worker
	move.released = false
	move.exported = nil
	defer func() {
		if move.released {
			return
		}
		p.mu.Lock()
		pending := m.pending[source][c.id]
		retained := pending != nil
		forgotten, terminal := p.calls[c.id] != c, c.terminal
		p.mu.Unlock()
		if forgotten {
			// The hold goes with the route cleanup, or at the relay's hold limit.
			// Only a lost call is terminal. It can also have ended, or a successor
			// can own it.
			res.Lost = res.Lost || terminal
			return
		}
		if retained {
			return
		}
		releaseRelay := handoffOwners(r, sessionstore.OwnerID{}, releaseOwner)
		releaseErr := releaseHold(diagnosticRelay(releaseRelay, movediag.Phase(ctx, "release")), c.id, releaseAddr, move.exported, &res.Result)
		if errors.Is(releaseErr, relay.ErrHoldExpired) {
			res.Result.HoldExpired = true
			if err == nil {
				// Resume completed; expiry affected packet holding, not ownership.
				// The relay already counted it in HoldTimeouts. Do not invite a retry.
				return
			}
		}
		if releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("controlplane: release caller hold: %w", releaseErr))
		}
	}()
	started = time.Now()
	state, err := diagnosticWorker(source.worker, movediag.Phase(ctx, "export")).ExportSession(c.id)
	res.Result.Export = time.Since(started)
	if err != nil {
		// A generic/transport error cannot prove export did not flush A.
		// Bump its epoch either way and recover the latest store snapshot.
		if uncertainExport(err) {
			recoveryMetrics = true
			p.mu.Lock()
			if m.pending[source] == nil {
				m.pending[source] = make(map[string]*moveTransfer)
			}
			m.pending[source][c.id] = &moveTransfer{call: c, relay: r, lease: lease, routed: source.addr, routedLease: lease,
				excluded: map[netip.AddrPort]bool{source.addr: true}, attemptLimit: maxResumeAttempts, held: true, moveInitiated: true, outageStarted: res.Start}
			p.mu.Unlock()
			recovery, cancel := context.WithTimeout(context.Background(), takeoverBudget)
			defer cancel()
			outcome := m.continueLocked(recovery, source, c, lease, res.Start)
			p.mu.Lock()
			pending := m.pending[source][c.id]
			p.mu.Unlock()
			if outcome != nil {
				res = *outcome
				if !res.Lost {
					releaseAddr, releaseOwner = target.addr, targetOwner
					err = nil
				} else {
					err = errors.New(res.Error)
				}
			}
			if pending != nil {
				return res, fmt.Errorf("controlplane: export uncertain; recovery pending: %w", err)
			}
			if outcome == nil {
				// A concurrent transfer ended recovery without a terminal outcome.
				// Let move's defer count the failed coordination attempt.
				recoveryMetrics = false
			}
			move.released = true
			return res, err
		}
		if errors.Is(err, mediaworker.ErrUnknownSession) {
			// A hard-killed source has no memory but can still own a live
			// lease and snapshot. Preserve that record for crash recovery.
			current, getErr := p.store.Get(ctx, c.id)
			if errors.Is(getErr, sessionstore.ErrEnded) {
				c.hungUp.Store(true)
				p.forget(c)
				p.retireForgotten(lease)
			} else if errors.Is(getErr, sessionstore.ErrNotFound) {
				c.rememberLease(lease)
				p.expiredLocked(ctx, c)
				p.mu.Lock()
				counted := c.terminal
				p.mu.Unlock()
				if counted { // else the ownership check still has to count it
					res.Lost, res.LossCause = true, "ownership_expired"
				}
			} else if getErr == nil &&
				(current.Worker != lease.Worker || current.Epoch != lease.Epoch) {
				p.forget(c)
			}
		}

		return res, err
	}

	move.plannedState = state
	res.Result.StateBytes = len(state)
	// A malformed copy keeps the plain release; resume would reject it anyway.
	move.exported, _ = mediaworker.SnapshotConsumedInput(state)
	var transferred sessionstore.Lease
	if candidate := prepared; candidate != nil {
		prepared = nil // the store settles it from here
		transferred, err = m.transferPrepared(movediag.Phase(ctx, "transfer"), lease, *candidate)
	} else {
		transferred, err = m.transfer(movediag.Phase(ctx, "transfer"), lease, targetOwner)
	}
	if err != nil {
		if m.retainUncertainMove(move, err) {
			return res, err
		}
		err = m.rollback(move, &res.Result, err)
		return res, err
	}

	move.lease, move.transferred, move.route = transferred, true, routeAttempted
	if err = moveAfterExport(diagnosticRelay(r, movediag.Phase(ctx, "transfer")), c.id, source.addr, target.addr, transferred.Epoch); err != nil {
		if errors.Is(err, relay.ErrStaleMove) {
			// A definite refusal: the route still names the source.
			move.route = routeAtSource
		}
		err = m.rollback(move, &res.Result, err)
		return res, err
	}

	started = time.Now()
	opts := mediaworker.ResumeOptions{Kind: agent.PlannedMove, Lease: transferred}
	if movediag.ID(ctx) != "" {
		opts.Context = movediag.Copy(context.Background(), movediag.Phase(ctx, "resume"))
	}
	_, err = target.worker.ResumeSession(state, opts)
	res.Result.Resume = time.Since(started)
	if err != nil {
		// Explicit transport uncertainty can hide a committed adoption, even
		// with an agent cause. Otherwise typed callback failures are definitive.
		agentFailure := errors.Is(err, agentv2.ErrIncompatibleAgent) || errors.Is(err, agent.ErrRestore) || errors.Is(err, agent.ErrVersion) || errors.Is(err, agent.ErrStateTooLarge) || errors.Is(err, agent.ErrSave)
		uncertainResume := errors.Is(err, privateapi.ErrUncertain) || (!agentFailure && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)))
		if uncertainResume {
			move.snapshot = recoveryCheckpoint
			p.metrics.uncertainMoveResumes.Add(1)
			// The source resumes from a store checkpoint with crash margins.
			// That copy may predate the export, so keep the plain release.
			move.exported = nil
		} else if p.carrierWorkerName(lease.Worker.Name) {
			others := slices.DeleteFunc(slices.Clone(c.carrierRefusedBy), func(o sessionstore.OwnerID) bool { return o == targetOwner })
			c.carrierRefusedBy = append(others, targetOwner)
		}
		err = m.rollback(move, &res.Result, err)
		return res, err
	}

	releaseAddr, releaseOwner = target.addr, targetOwner
	now := time.Now()
	c.stateMu.Lock()
	c.lastMove = &now
	c.lastMoveStart = move.plannedStart
	c.moveCount++
	c.lastMoveKind = "move"
	c.stateMu.Unlock()
	moved = true
	return res, nil
}

func (m *moveRecovery) rollback(move *moveTransfer, result *mediaworker.HandoverResult, cause error) error {
	p := m.plane
	c, source, target, r := move.call, move.source, move.target, move.relay
	state, lease, moveStarted := move.plannedState, move.lease, move.outageStarted
	transferred, rerouted := move.transferred, move.route == routeAttempted
	uncertainResume := move.snapshot == recoveryCheckpoint
	// Recovery uses a fresh context after the request has flushed its source.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res := MoveResult{Kind: "move", ID: c.id, From: source.name, To: target.name, Start: moveStarted}
	var err error
	checkpointOutside := false
	if transferred {
		from := lease
		lease, err = m.transfer(ctx, lease, move.routedLease.Worker)
		routed := source.addr
		if rerouted {
			routed = netip.AddrPort{}
		}
		move.lease, move.routed = from, routed
		if m.retainUncertainMove(move, err) {
			return err
		}
	}
	var routeErr error
	if err == nil && rerouted {
		reverse := handoffOwners(r, move.lease.Worker, lease.Worker)
		routeErr = moveAtEpoch(reverse, c.id, target.addr, source.addr, lease.Epoch)
	}
	// A failed reverse notification must not prevent A from running again.
	// B never resumed, and the next authenticated consent check follows A's
	// restored store ownership even if the relay itself needs to recover.
	if err == nil {
		resumeCtx := ctx
		if uncertainResume {
			var resumeCancel context.CancelFunc
			resumeCtx, resumeCancel = context.WithTimeout(ctx, takeoverBudget)
			defer resumeCancel()
		}
		opts := mediaworker.ResumeOptions{Kind: agent.PlannedMove, Lease: lease, Context: resumeCtx}
		if uncertainResume {
			// B may already have emitted media and persisted adjusted counters.
			// Its fenced store state, rather than the final export from A, is now
			// the only valid checkpoint for a rollback that needs crash margins.
			var tupleMetadata *sessionstore.Checkpoint
			state, tupleMetadata, err = mediaworker.ReadRecoverySnapshot(ctx, p.store, c.id)
			if err == nil {
				var decision checkpointDecision
				decision, err = m.checkpointDecision(resumeCtx, c.id, state, checkpointOutageBudget(resumeCtx, moveStarted), tupleMetadata)
				res.CheckpointAge, res.SnapshotAge, res.CheckpointStoredAt = decision.age, decision.snapshotAge, decision.storedAt
				res.Checkpoint, res.SequenceMargin, res.SRTCPIndexMargin = decision.info, decision.margin, decision.rtcpMargin
				checkpointOutside = decision.outside
				opts.Kind = agent.Takeover
				opts.SequenceMargin, opts.SRTCPIndexMargin = decision.margin, decision.rtcpMargin
				opts.CallerSequenceReserve = decision.reserve
				opts.CheckpointAge, opts.SnapshotAge, opts.CheckpointStoredAt = decision.age, decision.snapshotAge, decision.storedAt
			}
		}
		if err == nil {
			_, err = source.worker.ResumeSession(state, opts)
		}
	}
	if errors.Is(err, mediaworker.ErrMoveBudget) && !errors.Is(err, privateapi.ErrUncertain) {
		// Both targets refused before adoption. Keep the exact export and hold;
		// the bounded recovery loop can retry either live worker or an alternate.
		p.mu.Lock()
		if m.pending[source] == nil {
			m.pending[source] = make(map[string]*moveTransfer)
		}
		excluded := make(map[netip.AddrPort]bool)
		if source.observation.knowledge().dead {
			excluded[source.addr] = true
		}
		m.pending[source][c.id] = &moveTransfer{call: c, relay: r, lease: lease, routed: source.addr, routedLease: lease,
			planned: true, plannedStart: move.plannedStart, plannedState: state, snapshot: move.snapshot, held: true, excluded: excluded,
			attemptLimit: maxResumeAttempts, outageStarted: moveStarted, budgetRollback: true, budgetStarted: time.Now(),
			budgetExcluded: map[netip.AddrPort]bool{source.addr: true, target.addr: true}}
		p.mu.Unlock()
		return fmt.Errorf("controlplane: rollback awaiting move budget: %w", err)
	}
	if checkpointOutside && (err == nil || checkpointEnvelopeLoss(err)) {
		res.CheckpointPolicy = "scaled"
		if err != nil {
			res.CheckpointPolicy = "definitive-loss"
		}
		metrics.CheckpointEnvelopeEvents.WithLabelValues(res.CheckpointPolicy).Inc()
	}
	if err != nil {
		loss := fmt.Errorf("controlplane: call lost: move failed (%v), rollback failed: %w", cause, err)
		if !m.complete(source, c, lease, &res, true, loss) {
			return sessionstore.ErrTransient
		}
		return loss
	}

	result.RolledBack = true
	if errors.Is(routeErr, relay.ErrStaleMove) {
		// Only the stale-move sentinel is wrapped; the route error stays text,
		// so nothing joined to it (uncertainty) can reclassify the rollback.
		return fmt.Errorf("controlplane: rolled back on source; relay restore failed (%v): %w: %w", routeErr, relay.ErrStaleMove, cause)
	}
	if routeErr != nil {
		return fmt.Errorf("controlplane: rolled back on source; relay restore failed (%v): %w", routeErr, cause)
	}

	return fmt.Errorf("controlplane: move failed, rolled back: %w", cause)
}

// transitionContext links a transfer to the call's durable intent and saves
// what a successor needs before a candidate can replace the session's token.
func (m *moveRecovery) transitionContext(ctx context.Context, from sessionstore.Lease) (context.Context, error) {
	p := m.plane
	if p.restart != nil {
		if !p.controlAuthority() {
			return ctx, ErrNotReady
		}
		c, e := p.lookup(from.SessionID)
		if e != nil {
			return ctx, e
		}
		if c.intent == nil {
			return ctx, errors.New("controlplane: transfer missing durable intent")
		}
		if err := p.coverIntentCreate(ctx, *c.intent); err != nil {
			return ctx, &sessionstore.TransientError{Op: "publish create before transfer", Err: err}
		}
		if !sameTenure(from, c.intent.Lease) {
			// A rollback or second target has a different source. Record it
			// before this candidate can replace the previous session-slot token.
			next := *c.intent
			next.TransferSource = &from
			if err := p.restart.store.PutControlIntent(ctx, next); err != nil {
				return ctx, err
			}
			c.intent = &next
		}
		ctx = sessionstore.WithTransitionIntent(ctx, c.id, c.intent.Token)
	}
	return ctx, nil
}

// prepareTransfer does the store work of a planned transfer that grants
// nothing, while the caller still flows. Each such write waits for the disk on
// a durable store. It returns nil when the store cannot prepare.
func (m *moveRecovery) prepareTransfer(ctx context.Context, from sessionstore.Lease, to sessionstore.OwnerID) (*sessionstore.Lease, error) {
	store, ok := m.plane.store.(sessionstore.TransferPreparer)
	if !ok {
		return nil, nil
	}
	ctx, err := m.transitionContext(ctx, from)
	if err != nil {
		return nil, err
	}
	candidate, err := store.PrepareTransfer(ctx, from, to, m.plane.ttl)
	if err != nil {
		return nil, err
	}
	return &candidate, nil
}

func (m *moveRecovery) transfer(ctx context.Context, from sessionstore.Lease, to sessionstore.OwnerID) (sessionstore.Lease, error) {
	ctx, err := m.transitionContext(ctx, from)
	if err != nil {
		return sessionstore.Lease{}, err
	}
	return m.commitTransfer(ctx, from, to)
}

// transferPrepared commits a candidate from prepareTransfer. The call lock has
// been held since then, so its intent and create coverage are unchanged.
func (m *moveRecovery) transferPrepared(ctx context.Context, from, candidate sessionstore.Lease) (sessionstore.Lease, error) {
	p := m.plane
	if p.restart != nil {
		refuse := func(err error) (sessionstore.Lease, error) {
			p.store.(sessionstore.TransferPreparer).AbandonTransfer(candidate)
			return sessionstore.Lease{}, err
		}
		if !p.controlAuthority() {
			return refuse(ErrNotReady)
		}
		c, err := p.lookup(from.SessionID)
		if err != nil {
			return refuse(err)
		}
		if c.intent == nil {
			return refuse(errors.New("controlplane: transfer missing durable intent"))
		}
		ctx = sessionstore.WithTransitionIntent(ctx, c.id, c.intent.Token)
	}
	return m.commitTransfer(sessionstore.WithPreparedTransfer(ctx, candidate), from, candidate.Worker)
}

// commitTransfer adopts an exact candidate after uncertainty. Only settlement
// can prove a negative; a failed Get must never trigger rollback of a committed
// move.
func (m *moveRecovery) commitTransfer(ctx context.Context, from sessionstore.Lease, to sessionstore.OwnerID) (sessionstore.Lease, error) {
	p := m.plane
	p.mu.Lock()
	source := p.leaseOwnerLocked(from.Worker)
	if source != nil {
		source.transfers++
		if source.observation.dead {
			source.observation.deathTransferIssued = true
		}
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		if source != nil {
			source.transfers--
		}
		p.mu.Unlock()
	}()
	lease, err := p.store.Transfer(ctx, from, to, p.ttl)
	var transient *sessionstore.TransientError
	if errors.As(err, &transient) && transient.Candidate != nil {
		lease, err = m.resolveCandidate(ctx, *transient.Candidate, err)
	}
	if err == nil {
		if c, e := p.lookup(from.SessionID); e == nil {
			c.rememberLease(lease)
		}
		if err := p.publishTransferred(ctx, from, lease); err != nil {
			return sessionstore.Lease{}, &sessionstore.TransientError{Op: "publish transferred membership", Err: err, Candidate: &lease}
		}
	}
	return lease, err
}

func (m *moveRecovery) resolveCandidate(ctx context.Context, candidate sessionstore.Lease, cause error) (sessionstore.Lease, error) {
	p := m.plane
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	current, err := p.store.Get(ctx, candidate.SessionID)
	if err == nil && current.Worker == candidate.Worker && current.Epoch == candidate.Epoch {
		return current, nil
	}
	if resolver, ok := p.store.(sessionstore.TransitionResolver); ok {
		settled, committed, settleErr := resolver.Settle(ctx, candidate)
		if settleErr == nil {
			if committed {
				return settled, nil
			}
			return sessionstore.Lease{}, &sessionstore.TransientError{Op: "settled transfer", Err: cause}
		}
	}
	return sessionstore.Lease{}, &sessionstore.TransientError{Op: "uncertain transfer", Err: cause, Candidate: &candidate}
}

// Retain the final export and candidate if the store is still unavailable.
// Run retries these calls without declaring a healthy source worker dead or
// exporting it again. The relay hold waits for adoption or its bounded
// backstop; adopted retries explicitly release to the confirmed owner.
func (m *moveRecovery) retainUncertainMove(move *moveTransfer, cause error) bool {
	p := m.plane
	var transient *sessionstore.TransientError
	if !errors.As(cause, &transient) || transient.Candidate == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	source, from := move.source, move.lease
	if m.pending[source] == nil {
		m.pending[source] = make(map[string]*moveTransfer)
	}
	excluded := map[netip.AddrPort]bool{source.addr: true}
	if transient.Candidate.Worker == source.ownerIDLocked() {
		if previous := p.leaseOwnerLocked(from.Worker); previous != nil {
			excluded = map[netip.AddrPort]bool{previous.addr: true}
		}
	}
	move.candidate, move.routedLease, move.excluded = transient.Candidate, from, excluded
	move.attemptLimit, move.planned = maxResumeAttempts, true
	m.pending[source][move.call.id] = move
	return true
}

// Only typed errors proving no flush and no discarded input are definitive.
// A successful scratch admission may already have consumed or dropped input;
// subsequent callback, encoding and transport errors require crash recovery.
func uncertainExport(err error) bool {
	if errors.Is(err, privateapi.ErrUncertain) {
		return true
	}
	for _, known := range []error{privateapi.ErrNotSent, mediaworker.ErrStaleTenure, mediaworker.ErrUnknownSession, mediaworker.ErrClosed, mediaworker.ErrNotEstablished, mediaworker.ErrExportNotFlushed, mediaworker.ErrExportIncompatible, mediaworker.ErrBridgeRevoked,
		sessionstore.ErrNotFound, sessionstore.ErrLeaseLost, sessionstore.ErrTransient, agentv2.ErrCapacity} {
		if errors.Is(err, known) {
			return false
		}
	}
	return true
}
