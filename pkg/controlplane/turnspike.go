//go:build turnspike

package controlplane

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

const turnSpike = true

type turnTrialBounds struct {
	noCheck, outer time.Duration
	checked        func(string, uint64) bool
}

type turnTrialAttempt struct {
	noCheckBy time.Time
	checked   func(string, uint64) bool
}

func (b turnTrialBounds) planTurnTrial(opt *relayAttemptOptions, mode string) {
	if b.checked != nil && strings.HasPrefix(opt.from, "turn:") && mode == sessionstore.RelayConfirmDecode {
		start := time.Now()
		opt.turnTrialAttempt = turnTrialAttempt{start.Add(b.noCheck), b.checked}
		opt.outer = start.Add(b.outer)
	}
}

func (a turnTrialAttempt) firstCheckDeadline(normal time.Time) time.Time {
	if a.checked == nil {
		return normal
	}
	return a.noCheckBy
}

func (a turnTrialAttempt) waitForNomination(deadline, outer time.Time, id string, generation uint64) bool {
	return a.checked != nil && deadline.Before(outer) && a.checked(id, generation)
}

func (p *Plane) SpikeTurnBounds(noCheck, outer time.Duration, checked func(string, uint64) bool) error {
	if noCheck <= 0 || outer < noCheck || checked == nil {
		return errors.New("invalid TURN-origin bounds")
	}
	p.config.CarrierPreSwitch, p.config.CarrierOuter = noCheck, outer
	p.turnTrialBounds = turnTrialBounds{noCheck, outer, checked}
	return nil
}

// SpikeCarrierControl starts the fixture with one isolated controller tenure.
// The caller drives the same reconciliation step as managed discovery.
func (p *Plane) SpikeCarrierControl(ctx context.Context) (sessionstore.ControlLease, error) {
	if err := p.EnableRestart(); err != nil {
		return sessionstore.ControlLease{}, err
	}
	fatal := make(chan error, 1)
	go p.maintainControl(ctx, fatal)
	select {
	case err := <-fatal:
		return sessionstore.ControlLease{}, err
	case <-ctx.Done():
		return sessionstore.ControlLease{}, ctx.Err()
	case <-p.AuthorityChanges():
	}
	guard, err := p.controlLease()
	if err != nil {
		return guard, err
	}
	p.restart.ready.Store(true)
	p.relayControlEpoch = guard.Epoch
	return guard, nil
}
func (p *Plane) SpikeAdoptCarrier(ctx context.Context, lease sessionstore.Lease) error {
	c := p.adoptCreatedCall(lease, "turn:"+lease.SessionID)
	_, err := p.relayMode(ctx, c)
	return err
}
func (p *Plane) SpikeReconcileCarrier(ctx context.Context, id string) error {
	return p.reconcileCarrier(ctx, id)
}

func (p *Plane) SpikeMoveReleasedCarrier(ctx context.Context, id string) error {
	return p.moveReleasedCarrier(ctx, id)
}
