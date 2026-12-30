package controlplane

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// Only request options and the final response metadata enter the restart scan.
// The answer bytes live in a separately protected record until key expiry.
type publicCreateState struct {
	RelayChange   bool                `json:"relay_change,omitempty"`
	MediaProgress bool                `json:"media_progress,omitempty"`
	ID            string              `json:"id,omitempty"`
	Mode          string              `json:"mode,omitempty"`
	Lease         *sessionstore.Lease `json:"lease,omitempty"`
	Failure       string              `json:"failure,omitempty"`
}

func (s publicCreateState) answer(sdp string) ReservedAnswer {
	return ReservedAnswer{ID: s.ID, Answer: sdp, RelayChange: s.Mode == sessionstore.RelayConfirmDelivery || s.Mode == sessionstore.RelayConfirmDecode, MediaProgress: s.Mode == sessionstore.RelayConfirmDecode}
}

// publicCreate counts an answer when the caller really gets one: after any
// carrier handoff commits, on first execution or on the replay completing it.
func (p *Plane) publicCreate(ctx context.Context, key string, in CreateInput) (ReservedAnswer, error) {
	answer, err := p.runPublicCreate(ctx, key, in)
	if err == nil {
		p.countSetup(key, true)
	}
	return answer, err
}

func (p *Plane) runPublicCreate(ctx context.Context, key string, in CreateInput) (ReservedAnswer, error) {
	var empty ReservedAnswer
	in.public = &publicCreateState{RelayChange: in.RelayChange, MediaProgress: in.MediaProgress}
	if err := p.lockCreateRequest(key, in); err != nil {
		return empty, err
	}
	defer p.unlockCreateKey(key)
	lease, prior, err := p.readCreateRequest(ctx, key, &in)
	if err != nil {
		return empty, err
	}
	store := p.store.(sessionstore.PublicCreateStore)
	if prior != nil && prior.carrierFailed() {
		in.hostOnly, prior = true, nil
	}
	if prior != nil {
		intent := *prior
		// An earlier control process counted the failures that it stored.
		startedHere := intent.Started.After(p.metrics.started)
		switch intent.Disposition {
		case "answered":
			sdp, err := store.PublicCreateAnswer(ctx, lease, key)
			if err != nil {
				return empty, err
			}
			if intent.Carrier {
				if err := p.commitColdAnswer(ctx, intent.Public.ID); err != nil {
					return empty, mediaworker.ErrCreatePending
				}
			}
			return intent.Public.answer(sdp), nil
		case "ending":
			return p.finishPublicEnd(ctx, intent, storedEndReason(intent))
		case "ended":
			if startedHere {
				p.failSetup(key, intent.Worker, storedEndReason(intent))
			}
			return empty, RemoteErrors[intent.Public.Failure]
		}
		reply, err := p.observeCreateReceipt(ctx, key, intent)
		if err != nil {
			if intent.Disposition != "" {
				if startedHere && createDisposition(err) == intent.Disposition {
					p.failSetup(key, intent.Worker, workerRefusalReason(intent.Disposition)) // the stored worker refusal
				}
				return empty, err
			}
			return empty, p.publicWorkerError(ctx, lease, key, err)
		}
		return p.finishPublicCreate(ctx, intent, reply)
	}
	if in.Wake == nil {
		// A key without a cold receipt begins directly in the create journal.
		in.Wake = &sessionstore.WakeReservation{RequestID: key}
	}
	reply, err := p.create(ctx, in, key, lease)
	if err != nil {
		// A cold no-target or not-ready result is still waiting for placement.
		// A capacity refusal ends this attempt before dispatch.
		if errors.Is(err, ErrAtCapacity) && in.Wake.Generation != "" {
			unsent := *in.Wake
			unsent.Dispatched = false
			if settleErr := store.SettleWake(ctx, lease, unsent); settleErr != nil && !errors.Is(settleErr, sessionstore.ErrWakeExpired) {
				return empty, mediaworker.ErrCreatePending
			}
		}
		return empty, p.publicWorkerError(ctx, lease, key, err)
	}
	data, _, err := store.CreateRecord(ctx, lease, key, "", false)
	if err != nil {
		return empty, err
	}
	var intent createIntent
	if err = json.Unmarshal(data, &intent); err != nil {
		return empty, err
	}
	return p.finishPublicCreate(ctx, intent, reply)
}

// The private create path can return a definite worker refusal while it is
// still retrying the journal write. Publish that refusal only once retained.
func (p *Plane) publicWorkerError(ctx context.Context, lease sessionstore.ControlLease, key string, cause error) error {
	disposition := createDisposition(cause)
	if disposition == "" {
		return cause
	}
	data, _, err := p.store.(sessionstore.PublicCreateStore).CreateRecord(ctx, lease, key, "", false)
	var intent createIntent
	if err != nil || json.Unmarshal(data, &intent) != nil || intent.Disposition != disposition {
		return mediaworker.ErrCreatePending
	}
	if intent.carrierFailed() {
		return mediaworker.ErrCreatePending // the caller's next try waits for a host
	}
	p.failSetup(key, intent.Worker, workerRefusalReason(disposition)) // stored as the call's outcome
	return cause
}

// Only the exact dispatched journal row can choose success or the end path.
// A lost acknowledgment leaves the same decision visible to a successor.
func (p *Plane) advancePublic(ctx context.Context, prior, next createIntent, final bool, answer string) error {
	guard, err := p.controlLease()
	if err != nil {
		return errors.Join(mediaworker.ErrCreatePending, err)
	}
	expiry, err := mediaworker.CreateKeyExpiry(prior.Wake.RequestID)
	if err != nil {
		return err
	}
	before, err := json.Marshal(prior)
	if err != nil {
		return err
	}
	after, err := json.Marshal(next)
	if err != nil {
		return err
	}
	err = p.store.(sessionstore.PublicCreateStore).AdvancePublicCreate(ctx, guard, *prior.Wake, before, after, final, answer, expiry)
	if err != nil {
		return errors.Join(mediaworker.ErrCreatePending, err)
	}
	return nil
}

func (p *Plane) finishPublicCreate(ctx context.Context, intent createIntent, reply mediaworker.CreateReply) (ReservedAnswer, error) {
	var empty ReservedAnswer
	var err error
	state := *intent.Public
	state.ID = reply.ID
	state.Lease = &reply.Lease
	next := intent
	next.Public = &state
	current, readErr := p.store.Get(ctx, reply.ID)
	if readErr == nil && !sameTenure(current, reply.Lease) {
		err = mediaworker.ErrCreateFailed
	} else if readErr != nil && !errors.Is(readErr, sessionstore.ErrNotFound) {
		return empty, mediaworker.ErrCreatePending
	} else {
		state.Mode, err = p.reservedMode(ctx, CreateInput{RelayChange: state.RelayChange, MediaProgress: state.MediaProgress}, reply.ID)
	}
	if errors.Is(err, mediaworker.ErrCreatePending) {
		return empty, err
	}
	if err != nil || reply.Answer == "" || len(reply.Answer) > sessionstore.MaxPublicAnswerBytes {
		if ctx.Err() != nil {
			return empty, mediaworker.ErrCreatePending
		}
		next.Disposition = "ending"
		state.Failure = "create_failed"
		if errors.Is(err, mediaworker.ErrRelayUnsupported) {
			state.Failure = "relay_unsupported"
		}
		reason := createEndReason(err)
		if err := p.advancePublic(sessionstore.WithMembershipAdmission(ctx, reply.Lease), intent, next, false, ""); err != nil {
			return empty, err
		}
		return p.finishPublicEnd(ctx, next, reason)
	}
	next.Disposition = "answered"
	if err := p.advancePublic(sessionstore.WithMembershipAdmission(ctx, reply.Lease), intent, next, true, reply.Answer); err != nil {
		return empty, err
	}
	if intent.Carrier {
		if err := p.commitColdAnswer(ctx, reply.ID); err != nil {
			return empty, mediaworker.ErrCreatePending
		}
	}
	return state.answer(reply.Answer), nil
}

func (p *Plane) finishPublicEnd(ctx context.Context, intent createIntent, reason string) (ReservedAnswer, error) {
	var empty ReservedAnswer
	id := intent.Public.ID
	expected := intent.Public.Lease
	if expected == nil {
		// Older End decisions contain the ID alone. Resolve the same keyed
		// receipt before sending any command to the current worker.
		if intent.Wake == nil {
			return empty, mediaworker.ErrCreatePending
		}
		reply, err := p.observeCreateReceipt(ctx, intent.Wake.RequestID, intent)
		if err != nil || reply.ID != id {
			return empty, mediaworker.ErrCreatePending
		}
		expected = &reply.Lease
	}
	// A crash can separate the End effect from its acknowledgment.
	lease, err := p.store.Get(ctx, id)
	if err == nil && sameTenure(lease, *expected) {
		p.adoptCreatedCall(lease, intent.Slot)
		if err := p.requireMutationReady(); err != nil {
			return empty, mediaworker.ErrCreatePending
		}
		if err := p.end(ctx, id, expected); err != nil {
			return empty, mediaworker.ErrCreatePending
		}
	} else if err != nil && !errors.Is(err, sessionstore.ErrEnded) && !errors.Is(err, sessionstore.ErrNotFound) {
		return empty, mediaworker.ErrCreatePending
	} else {
		if err := p.retireMember(ctx, *expected, nil); err != nil {
			return empty, mediaworker.ErrCreatePending
		}
	}
	next := intent
	next.Disposition = "ended"
	if err := p.advancePublic(ctx, intent, next, true, ""); err != nil {
		return empty, err
	}
	if intent.Wake != nil {
		p.failSetup(intent.Wake.RequestID, intent.Worker, reason)
	}
	return empty, RemoteErrors[intent.Public.Failure]
}

// A successor may already have a durable mode from the previous term.
// Preserve it before consulting the current owner's capabilities.
func (p *Plane) reservedMode(ctx context.Context, in CreateInput, id string) (string, error) {
	_, err := p.store.Get(ctx, id)
	if errors.Is(err, sessionstore.ErrEnded) || errors.Is(err, sessionstore.ErrNotFound) {
		return "", mediaworker.ErrCreateFailed
	}
	if err != nil {
		return "", mediaworker.ErrCreatePending
	}
	c, err := p.lookup(id)
	if err != nil {
		return "", mediaworker.ErrCreatePending
	}
	if in.RelayChange {
		mode, err := p.relayMode(ctx, c)
		if err != nil {
			return "", mediaworker.ErrCreatePending
		}
		if mode == sessionstore.RelayConfirmDelivery || mode == sessionstore.RelayConfirmDecode {
			return mode, nil
		}
	}
	return p.acceptCapabilities(ctx, c, in.RelayChange, in.MediaProgress)
}
