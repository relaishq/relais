package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Read the persisted intake fence before publishing a new registration. An
// unknown outcome at either end of a stop survives control or link restart.
func (p *Plane) workerIdleRecord(ctx context.Context, name string) (*mediaworker.IdleWorkerRecord, error) {
	if p.producerCoverage == nil {
		return nil, nil
	}
	rows, err := p.linkRecords(ctx)
	if err != nil {
		return nil, err
	}
	raw := rows["idle-worker:"+name]
	if len(raw) == 0 {
		return nil, nil
	}
	if _, ok := p.store.(sessionstore.IdleStore); !ok {
		return nil, errors.New("controlplane: persisted retirement requires an idle admission gate")
	}
	if _, ok := p.store.(sessionstore.WorkerIdleStore); !ok {
		return nil, errors.New("controlplane: persisted retirement requires worker retirement records")
	}
	var record mediaworker.IdleWorkerRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, err
	}
	if record.Target.Name != name || record.Target.Instance == "" || record.Target.Generation == "" || record.Target.Sequence == 0 || !record.Target.Address.IsValid() {
		return nil, errors.New("controlplane: invalid worker retirement record")
	}
	return &record, nil
}

var errIdleReceipt = errors.New("controlplane: worker retirement receipt unavailable")

// Leave time for a retry before worker exit or independent heartbeat expiry.
func (p *Plane) idleRetryAfter() time.Duration {
	return min(privateapi.Timeout, p.config.DeadAfter) / 2
}

func (p *Plane) retireIdleWorker(ctx context.Context, guard sessionstore.ControlLease, obs sessionstore.IdleObservation, worker idleWorker, receiptTimeout time.Duration) error {
	w := worker.registration
	w.instanceMu.Lock()
	defer w.instanceMu.Unlock()
	p.mu.Lock()
	if p.workers[w.name] != w || worker.instance != w.processInstanceLocked() || !p.idleLocalClearLocked(nil) || !p.mutationReady() {
		p.mu.Unlock()
		return ErrNotReady
	}
	record := w.observation.idle
	if record == nil {
		record = &mediaworker.IdleWorkerRecord{Target: mediaworker.IdleWorkerTarget{
			Name: w.name, Instance: worker.instance, Address: w.addr,
			LinkSequence: w.linkSequence, DeathCycle: w.observation.deathCycle,
			Generation: obs.Generation, Sequence: obs.Sequence,
		}}
		w.observation.idle = record
		p.loadVersion++
		p.observationChangedLocked()
	}
	target := record.Target
	currentTarget := target.Address == w.addr && target.Instance == w.processInstanceLocked() && target.DeathCycle == w.observation.deathCycle
	p.mu.Unlock()
	if !currentTarget {
		return ErrNotReady
	}
	if target.Generation != obs.Generation || target.Sequence != obs.Sequence {
		return ErrNotReady
	}
	if record.Confirmed {
		return nil
	}
	journal := p.store.(sessionstore.WorkerIdleStore)
	// A timed out first write may already have installed the identical fence.
	pending := record.Bytes()
	if err := journal.SwapWorkerIdle(ctx, guard, obs, w.name, nil, pending); err != nil {
		if !errors.Is(err, sessionstore.ErrWakeConflict) {
			return err
		}
		if err := journal.SwapWorkerIdle(ctx, guard, obs, w.name, pending, pending); err != nil {
			return err
		}
	}
	remote, ok := w.worker.(*RemoteWorker)
	if !ok {
		return ErrWorkerLinkUnavailable
	}
	cmd := mediaworker.IdleWorkerCommand{Target: target, Authority: guard}
	send := func(ctx context.Context) error {
		var got mediaworker.IdleWorkerTarget
		if err := privateapi.Do(ctx, remoteClient(remote.Client), remote.URL, http.MethodPost, "/idle-retirement", cmd, &got, mediaworker.RemoteErrors); err != nil {
			return err
		}
		if got != target {
			return errors.New("controlplane: worker retirement receipt mismatch")
		}
		return nil
	}
	attempt, cancel := context.WithTimeout(ctx, receiptTimeout)
	err := send(attempt)
	cancel()
	if err != nil {
		return errors.Join(errIdleReceipt, err)
	}
	attempt, cancel = context.WithTimeout(ctx, p.idleRetryAfter())
	err = p.revokeIdleLegs(attempt, w, target, true)
	cancel()
	if err != nil {
		// The worker may already have exited. Retry the conditional revoke
		// using the receipt we hold, without asking it to quiesce again.
		if err := p.revokeIdleLegs(ctx, w, target, true); err != nil {
			return err
		}
	}
	confirmed := *record
	confirmed.Confirmed = true
	p.mu.Lock()
	current := p.workers[w.name] == w && w.processInstanceLocked() == target.Instance && w.observation.deathCycle == target.DeathCycle
	p.mu.Unlock()
	if !current {
		return ErrNotReady
	}
	if err := journal.SwapWorkerIdle(ctx, guard, obs, w.name, pending, confirmed.Bytes()); err != nil {
		if check := journal.SwapWorkerIdle(ctx, guard, obs, w.name, confirmed.Bytes(), confirmed.Bytes()); check != nil {
			return err
		}
	}
	p.mu.Lock()
	w.observation.idle = &confirmed
	p.mu.Unlock()
	// The retirement receipt is durable. Closing the stream can race with
	// this last reply. The worker also has a bounded exit timer.
	cmd.Close = true
	if err := send(ctx); err != nil && !errors.Is(err, privateapi.ErrUncertain) {
		p.restartLog("idle-close:"+w.name, "idle worker %s retired; close acknowledgement unavailable: %v", w.name, err)
	}
	return nil
}

// Removal is conditional at the relay. Even a delayed removal cannot
// revoke a new process that enrolled the same address.
func (p *Plane) revokeIdleLegs(ctx context.Context, w *registration, target mediaworker.IdleWorkerTarget, requireAck bool) error {
	w.legMu.Lock()
	defer w.legMu.Unlock()
	return p.removeOwnerRoutes(ctx, sessionstore.OwnerID{Name: w.name, Instance: target.Instance}, target.Address, requireAck)
}

// The inventory challenge and enrollment must finish under the same generation.
type workerRejoin struct {
	record *mediaworker.IdleWorkerRecord
	gate   sessionstore.IdleObservation
}

type workerWakeChallenge struct {
	generation, instance, token string
	address                     netip.AddrPort
	cycle, linkSequence         uint64
}

// wakeHeartbeat executes only for a fenced registration. A fresh challenge is
// bound to the verified process and active generation. It is safe to issue it
// only after observing a complete empty inventory (the ACK drops sessions).
func (p *Plane) wakeHeartbeat(ctx context.Context, w *registration, req HeartbeatRequest) (HeartbeatReply, error) {
	// Keep the hello, leg token and command peer fixed through the status
	// challenge and publication. Link admissions use this same lock order.
	entry := p.workerEntry(w.name, w.worker)
	link := entry != nil
	if link {
		select {
		case entry.admission <- struct{}{}:
			defer func() { <-entry.admission }()
		case <-ctx.Done():
			return HeartbeatReply{}, ctx.Err()
		}
	}
	w.instanceMu.Lock()
	defer w.instanceMu.Unlock()
	p.mu.Lock()
	record := w.observation.idle
	cycle, sequence := w.observation.deathCycle, w.linkSequence
	current := p.workers[w.name] == w && record != nil && req.Instance != "" && req.Address.IsValid()
	if current && record.Confirmed && req.Instance == record.Target.Instance {
		current = false
	}
	linkReady := !link || !w.observation.linkDown && w.processInstanceLocked() == req.Instance && w.addr == req.Address
	settled := !w.observation.recovering && (!w.observation.dead || w.observation.recovered)
	owner := p.owner(req.Address)
	valid := current && linkReady && settled && (owner == nil || owner == w)
	p.mu.Unlock()
	if !valid {
		return HeartbeatReply{}, ErrNotReady
	}
	guard, err := p.controlLease()
	if err != nil {
		return HeartbeatReply{}, err
	}
	obs, err := p.store.(sessionstore.IdleStore).ObserveIdle(ctx, guard)
	if err != nil {
		return HeartbeatReply{}, err
	}
	if obs.Proposed || obs.Generation == record.Target.Generation && obs.Sequence == record.Target.Sequence {
		return HeartbeatReply{}, ErrNotReady
	}
	if link && req.Instance == record.Target.Instance && sequence <= record.Target.LinkSequence {
		// The reservation may have beaten a stop on the original process. Its
		// old peer cannot prove fresh enrollment. Retry through a new hello.
		p.links.Drop(w.name)
		return HeartbeatReply{}, ErrWorkerLinkUnavailable
	}
	s, err := w.recoveryInventory(ctx)
	if err != nil {
		return HeartbeatReply{}, err
	}
	if !s.InventoryKnown || s.Truncated || !s.StoreProfile || s.Instance != req.Instance || s.Address != req.Address || s.Draining || len(s.Inventory) != 0 || s.Sessions != 0 {
		return HeartbeatReply{}, ErrNotReady
	}
	ch := w.wakeChallenge
	if ch.instance != req.Instance || ch.generation != obs.Generation || ch.address != req.Address || ch.cycle != cycle || ch.linkSequence != sequence {
		ch = workerWakeChallenge{generation: obs.Generation, instance: req.Instance, address: req.Address, cycle: cycle, linkSequence: sequence, token: randomToken()}
		w.wakeChallenge = ch
	}
	if req.Token != ch.token {
		return HeartbeatReply{Token: ch.token, DeathCycle: cycle}, nil
	}
	instances := []string{record.Target.Instance}
	if req.Instance != record.Target.Instance {
		instances = append(instances, req.Instance)
	}
	for _, instance := range instances {
		claims, err := p.store.(sessionstore.MembershipJournal).CreateRecoveryClaims(ctx, sessionstore.OwnerID{Name: w.name, Instance: instance})
		if err != nil {
			return HeartbeatReply{}, err
		}
		if len(claims) != 0 {
			return HeartbeatReply{}, ErrNotReady
		}
	}
	if err := p.configureWorkerRelays(ctx, w.worker); err != nil {
		return HeartbeatReply{}, err
	}
	if !record.Confirmed && (!link || req.Instance != record.Target.Instance) {
		// A replacement can journal the predecessor's exact route deletion.
		// The same incarnation must finish its own deletion before reenrolling.
		if err := p.revokeIdleLegs(ctx, w, record.Target, req.Instance == record.Target.Instance); err != nil {
			return HeartbeatReply{}, err
		}
	}
	if !link {
		if err := p.saveRegistration(ctx, w.name, req.Address, w.worker, req.Instance, s.Agent); err != nil {
			return HeartbeatReply{}, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workers[w.name] != w {
		return HeartbeatReply{}, ErrNotReady
	}
	// Even a reused address needs a new registration. Relay enrollment and
	// in-flight poll receipts belong to a specific registration.
	observation := newWorkerObservation(time.Now(), !link && len(p.relaySet) == 0)
	observation.linkDown = w.observation.linkDown
	observation.deathCycle = cycle
	observation.acceptedToken = req.Token
	observation.heartbeatObserved = true
	observation.draining = w.operatorDraining
	observation.rejoinedIdle = &workerRejoin{record: record, gate: obs}
	next := &registration{name: w.name, addr: req.Address, instance: req.Instance, agent: s.Agent, linkSequence: sequence, worker: w.worker, observation: observation, operatorDraining: w.operatorDraining}
	if link {
		next.instance = w.instance // relay pairing identity
		next.linkInstance = req.Instance
	}
	p.workers[w.name] = next
	p.loadVersion++
	p.observationChangedLocked()
	return HeartbeatReply{DeathCycle: cycle}, nil
}

// finishWorkerWake consumes the durable worker fence only after inventory,
// challenge and leg enrollment agree. A lost reply is retried on the next sync.
func (p *Plane) finishWorkerWake(ctx context.Context, w *registration) error {
	p.mu.Lock()
	rejoin := w.observation.rejoinedIdle
	if rejoin == nil || p.workers[w.name] != w || !w.observation.knowledge().relayEligible || !p.workerRelayReadyLocked(w) {
		p.mu.Unlock()
		return nil
	}
	replacement := w.processInstanceLocked() != rejoin.record.Target.Instance
	p.mu.Unlock()
	guard, err := p.controlLease()
	if err != nil {
		return err
	}
	journal := p.store.(sessionstore.WorkerIdleStore)
	err = journal.SwapWorkerIdle(ctx, guard, rejoin.gate, w.name, rejoin.record.Bytes(), nil)
	if errors.Is(err, sessionstore.ErrWakeConflict) && replacement && !rejoin.record.Confirmed {
		// Both the confirm reply and its readback may have been lost. A fresh
		// incarnation can consume the confirmed form of this exact target.
		confirmed := *rejoin.record
		confirmed.Confirmed = true
		err = journal.SwapWorkerIdle(ctx, guard, rejoin.gate, w.name, confirmed.Bytes(), nil)
	}
	if err != nil {
		// A lost clear reply (or a reservation that beat the initial fence write)
		// can leave only the local latch. Confirm absence under this same gate.
		if check := journal.SwapWorkerIdle(ctx, guard, rejoin.gate, w.name, nil, nil); check != nil {
			return err
		}
	}

	p.mu.Lock()
	if p.workers[w.name] == w && w.observation.rejoinedIdle == rejoin {
		w.observation.rejoinedIdle = nil
		p.loadVersion++
		p.observationChangedLocked()
	}
	p.mu.Unlock()
	return nil
}
