package controlplane

import (
	"context"
	"errors"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
)

// ModelUnavailableEvent is the data of a model_unavailable event: the call's
// realtime model is gone for good, and the caller stays connected (ADR 0021).
// The field is not named reason: a caller that reads only the data takes a
// reason as the end of the call.
type ModelUnavailableEvent struct {
	FailureClass string `json:"failure_class"`
}

type modelBridgeWorker interface {
	ModelBridgeStatus(id string) (mediaworker.ModelBridgeStatus, error)
}

const modelGoneInterval = time.Second

// watchModelGone sends the failure class once the call's owner reports it. The
// owner reports only a class that its checkpoint holds, so a later owner
// reports the same one, and control keeps no copy. It runs beside the event
// stream: a slow worker must not delay a relay-change event.
func (p *Plane) watchModelGone(ctx context.Context, id string, gone chan<- string) {
	tick := time.NewTicker(modelGoneInterval)
	defer tick.Stop()
	for {
		class, err := p.modelGone(ctx, id)
		if class != "" {
			gone <- class
			return
		}
		if errors.Is(err, mediaworker.ErrNoModelBridge) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (p *Plane) modelGone(ctx context.Context, id string) (string, error) {
	lease, err := p.store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	owner := p.leaseOwnerLocked(lease.Worker)
	p.mu.Unlock()
	if owner == nil {
		return "", ErrNoTarget
	}
	worker, ok := owner.worker.(modelBridgeWorker)
	if !ok {
		return "", mediaworker.ErrNoModelBridge
	}
	status, err := worker.ModelBridgeStatus(id)
	return status.Unavailable, err
}
