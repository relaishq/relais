//go:build turnspike

package controlplane

import (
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
	p.turnTrialBounds = turnTrialBounds{noCheck, outer, checked}
	return nil
}
