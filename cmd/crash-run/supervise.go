//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
)

// unitRestartDelay matches RestartSec=5s in the preview worker and relay units.
const unitRestartDelay = 5 * time.Second

type unitAttempt struct {
	child *clusterprocess.Child
	err   error
}

// superviseUnit models a unit with Restart=on-failure. It observes only child
// exit. It never calls control or waits for takeover. A zero exit or supervisor
// cancellation stops it permanently.
func superviseUnit(ctx context.Context, manager *clusterprocess.Manager, dir, name string, env []string, delay time.Duration, args ...string) <-chan unitAttempt {
	attempts := make(chan unitAttempt)
	go func() {
		defer close(attempts)
		for generation := 1; ; generation++ {
			if ctx.Err() != nil {
				return
			}
			child, err := manager.Start(dir, fmt.Sprintf("%s-%d", name, generation), env, args...)
			select {
			case attempts <- unitAttempt{child, err}:
			case <-ctx.Done():
				if child != nil {
					child.Stop()
				}
				return
			}
			if err != nil {
				return
			}
			select {
			case <-ctx.Done():
				child.Stop()
				return
			case <-child.Done():
				child.Stop() // Close the reaped child's log.
			}
			if child.Err() == nil {
				return
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return attempts
}

func nextUnitAttempt(ctx context.Context, attempts <-chan unitAttempt) (*clusterprocess.Child, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case attempt, ok := <-attempts:
		if !ok {
			return nil, errors.New("unit supervisor stopped")
		}
		return attempt.child, attempt.err
	}
}
