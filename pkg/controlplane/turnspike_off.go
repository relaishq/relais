//go:build !turnspike

package controlplane

import "time"

const turnSpike = false

type turnTrialBounds struct{}
type turnTrialAttempt struct{}

func (turnTrialBounds) planTurnTrial(*relayAttemptOptions, string)                   {}
func (turnTrialAttempt) firstCheckDeadline(normal time.Time) time.Time               { return normal }
func (turnTrialAttempt) waitForNomination(time.Time, time.Time, string, uint64) bool { return false }
