//go:build turnspike

package controlplane

import (
	"context"
	"encoding/json"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Single-writer spike journal survives replacement of Plane in the memory
// store. Assignment, A evidence and the store-clock bound stay authoritative.
type SpikeCarrierRecord struct {
	Key                            mediaworker.SpikeCarrierID
	Generation                     uint64
	PreSwitch, Outer, ReleaseAfter time.Time
	Release                        string
}
type spikeJournal struct {
	disabled bool
	p        *Plane
	poll     func(sessionstore.RelayAssignment, sessionstore.RelayConfirmation)
}

func (j *spikeJournal) beforeEvent(ctx context.Context, id string, attempt *sessionstore.RelayAttempt, pre time.Time) error {
	if j.disabled {
		return nil
	}
	rec, e := j.p.SpikeReadCarrier(ctx, id)
	if e != nil {
		return e
	}
	if attempt.Generation <= rec.Generation {
		return nil
	}
	previous := rec
	if attempt.Slot == rec.Key.Slot.ID {
		rec.Release = "held"
		rec.ReleaseAfter = time.Time{}
	}
	rec.Generation, rec.PreSwitch, rec.Outer = attempt.Generation, pre, attempt.Outer()
	return j.p.SpikeSaveCarrier(ctx, rec, previous)
}
func (j *spikeJournal) observe(a sessionstore.RelayAssignment, r sessionstore.RelayConfirmation) {
	if j.poll != nil {
		j.poll(a, r)
	}
}
func (p *Plane) SpikeStartControl(ctx context.Context, poll func(sessionstore.RelayAssignment, sessionstore.RelayConfirmation)) error {
	if e := p.EnableRestart(); e != nil {
		return e
	}
	fatal := make(chan error, 1)
	go p.maintainControl(ctx, fatal)
	for !p.controlAuthority() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-fatal:
			return e
		case <-time.After(5 * time.Millisecond):
		}
	}
	p.restart.ready.Store(true)
	p.carrierProbe = &spikeJournal{p: p, poll: poll}
	return nil
}
func (p *Plane) SpikeSaveCarrier(ctx context.Context, r SpikeCarrierRecord, prior ...SpikeCarrierRecord) error {
	lease, e := p.controlLease()
	if e != nil {
		return e
	}
	store := p.store.(*sessionstore.Memory)
	_, at, e := store.RelayOwner(ctx, r.Key.Call)
	if e != nil {
		return e
	}
	var previous json.RawMessage
	if len(prior) > 0 {
		previous, e = json.Marshal(prior[0])
		if e != nil {
			return e
		}
	}
	next, e := json.Marshal(r)
	if e != nil {
		return e
	}
	return store.SpikeCASCarrier(ctx, lease, r.Key.Call, r.Key.Worker, r.Key.OwnerEpoch, r.Generation, at, previous, next)
}
func (p *Plane) SpikeReadCarrier(ctx context.Context, id string) (SpikeCarrierRecord, error) {
	var r SpikeCarrierRecord
	lease, e := p.controlLease()
	if e != nil {
		return r, e
	}
	rows, e := p.restart.store.ControlRecords(ctx, lease)
	if e != nil {
		return r, e
	}
	data, ok := rows["turnspike:"+id]
	if !ok {
		return r, sessionstore.ErrNotFound
	}
	e = json.Unmarshal(data, &r)
	return r, e
}
func (p *Plane) SpikeRebuild(ctx context.Context, fixed ...FixedWorker) error {
	return p.rebuild(ctx, fixed)
}

func (p *Plane) SpikeDisableCarrierJournal() { p.carrierProbe.(*spikeJournal).disabled = true }

// Re-admission uses the live worker's allocation incarnation and original
// session lease. An unavailable observation grants neither enrollment nor release.
func (p *Plane) SpikeRecoverCarrier(ctx context.Context, id string, worker *mediaworker.Worker) (SpikeCarrierRecord, error) {
	r, e := p.SpikeReadCarrier(ctx, id)
	if e != nil {
		return r, e
	}
	l, at, e := p.store.(sessionstore.RelayAssignments).RelayOwner(ctx, id)
	if e != nil {
		return r, e
	}
	observed, e := worker.SpikeCarrierID(id)
	if e != nil {
		return r, e
	}
	if observed != r.Key || l.Worker != r.Key.Worker || l.Epoch != r.Key.OwnerEpoch {
		return r, sessionstore.ErrLeaseLost
	}
	if at.Pending != "" || at.Slot == r.Key.Slot.ID {
		return r, nil
	}
	proofAt, proof, e := p.store.(sessionstore.RelayConfirmations).RelayConfirmation(ctx, id)
	if e != nil {
		return r, e
	}
	if proofAt != at {
		return r, sessionstore.ErrRelayConflict
	}
	if r.Release == "held" && proof.Mode == sessionstore.RelayConfirmDecode && proof.Attempt != nil && proof.Attempt.Generation == at.Generation && proof.Attempt.Phase == sessionstore.RelayPhaseConfirmed && proof.Confirmed(at) {
		before := r
		r.Release, r.ReleaseAfter = "release-pending", time.Now().UTC().Add(500*time.Millisecond)
		e = p.SpikeSaveCarrier(ctx, r, before)
	}
	return r, e
}
