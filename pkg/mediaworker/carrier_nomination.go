package mediaworker

import (
	"context"
	"errors"
	"time"
)

const carrierNominationBudget = 4 * time.Second

// CarrierAbandon is the worker's terminal placement outcome for control.
// Wait returns it after local cutoff, allocation release and session cleanup.
type CarrierAbandon struct {
	CallID string
}

func (*CarrierAbandon) Error() string { return "cold_path_unreachable" }

// CarrierEnded identifies a carrier session closed before nomination, including
// hang-up and worker shutdown. The waiting observer's context is independent.
type CarrierEnded struct {
	CallID string
}

func (*CarrierEnded) Error() string { return "carrier_session_ended" }

// CarrierNomination records the result of the first answer commit. Multiple
// observers can wait independently, including after the worker ends the call.
type CarrierNomination struct {
	deadline time.Time
	done     chan struct{}
	err      error
}

func (n *CarrierNomination) Wait(ctx context.Context) error {
	select {
	case <-n.done:
		return n.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CommitCarrierAnswer starts the nomination budget at handoff to signaling.
// Repeating a commit for the same live session preserves its original deadline.
// If the uncommitted answer expires, a late commit returns *CarrierEnded during
// cleanup and ErrUnknownSession after removal. Control must treat both as ended.
func (w *Worker) CommitCarrierAnswer(id string) (*CarrierNomination, error) {
	return w.commitCarrierAnswer(id, carrierNominationBudget)
}

func (w *Worker) commitCarrierAnswer(id string, budget time.Duration) (*CarrierNomination, error) {
	s := w.session(id)
	if s == nil {
		return nil, ErrUnknownSession
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.carrier == nil {
		return nil, ErrRelayUnsupported
	}
	if s.nomination != nil {
		return s.nomination, nil
	}
	if s.ctx.Err() != nil || (s.commitTimer != nil && !s.commitTimer.Stop()) {
		return nil, &CarrierEnded{CallID: id}
	}
	n := &CarrierNomination{deadline: time.Now().Add(budget), done: make(chan struct{})}
	s.nomination = n
	go n.await(s)
	return n, nil
}

func (n *CarrierNomination) await(s *session) {
	defer close(n.done)
	timer := time.NewTimer(time.Until(n.deadline))
	defer timer.Stop()
	select {
	case <-s.nominated:
		return
	case <-s.ctx.Done():
	case <-timer.C:
	}
	s.mu.Lock()
	select {
	case <-s.nominated:
		s.mu.Unlock()
		return
	default:
	}
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		s.close()
		n.err = errors.Join(&CarrierEnded{CallID: s.id}, s.closeErr)
		return
	}
	s.cancel()
	s.mu.Unlock()
	s.close()
	n.err = errors.Join(&CarrierAbandon{CallID: s.id}, s.closeErr)
}
