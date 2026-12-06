package controlplane

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// ReservedCall carries the ingress deadline across the private HTTP hop.
// The deadline is per HTTP request and is independent of the durable binding.
type ReservedCall struct {
	Input    CreateInput `json:"input"`
	Deadline time.Time   `json:"deadline"`
}

// ReservedAnswer contains only the signaling response, never the private lease.
type ReservedAnswer struct {
	ID            string `json:"id"`
	Answer        string `json:"answer"`
	RelayChange   bool   `json:"relay_change,omitempty"`
	MediaProgress bool   `json:"media_progress,omitempty"`
}

func (p *Plane) reservedCalls(mux *http.ServeMux) {
	mux.HandleFunc("HEAD /private/admission", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		ready := p.restart != nil && p.readyLocked()
		p.mu.Unlock()
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /private/reserved-calls", func(w http.ResponseWriter, r *http.Request) {
		var request ReservedCall
		if !privateapi.Read(w, r, &request) {
			return
		}
		in := request.Input
		if request.Deadline.IsZero() || in.Wake == nil || in.Caller == "" || len(in.Offer) == 0 || len(in.Offer) > 64<<10 {
			privateapi.Error(w, mediaworker.ErrCreateConflict, RemoteErrors)
			return
		}
		// Recover a dispatched request even when new work cannot be placed. New
		// placements still pass the lease, worker and relay checks in CreateWithKey.
		ctx, cancel := context.WithDeadline(r.Context(), request.Deadline)
		defer cancel()
		if ctx.Err() != nil {
			writeError(w, ErrNotReady)
			return
		}
		reply, err := p.CreateWithKey(ctx, in.Wake.RequestID, in)
		if err != nil {
			switch {
			case errors.Is(err, mediaworker.ErrCreatePending):
				err = mediaworker.ErrCreatePending
			case errors.Is(err, ErrNotReady), errors.Is(err, ErrNoTarget):
				writeError(w, ErrNotReady)
				return
			case errors.Is(err, sessionstore.ErrWakeConflict):
				err = mediaworker.ErrCreateConflict
			case errors.Is(err, ErrCreateNotSent), errors.Is(err, mediaworker.ErrDraining):
				err = mediaworker.ErrCreateFailed
			case errors.Is(err, mediaworker.ErrCreateRecovered):
				err = mediaworker.ErrCreateExpired
			}
			privateapi.Error(w, err, RemoteErrors)
			return
		}
		answer := ReservedAnswer{ID: reply.ID, Answer: reply.Answer}
		if in.RelayChange {
			mode, err := p.reservedMode(ctx, in, reply.ID)
			if err != nil {
				privateapi.Error(w, err, RemoteErrors)
				return
			}
			answer.RelayChange = mode == sessionstore.RelayConfirmDelivery || mode == sessionstore.RelayConfirmDecode
			answer.MediaProgress = mode == sessionstore.RelayConfirmDecode
		}
		privateapi.Write(w, answer)
	})
}

// Replaying an answer must preserve the mode accepted on the original
// worker. A later owner may have different capabilities.
func (p *Plane) reservedMode(ctx context.Context, in CreateInput, id string) (string, error) {
	key := in.Wake.RequestID
	if !p.lockCreateKey(key) {
		return "", mediaworker.ErrCreatePending
	}
	defer p.unlockCreateKey(key)
	c, err := p.lookup(id)
	if err != nil {
		return "", mediaworker.ErrCreateExpired
	}
	mode, err := p.relayMode(ctx, c)
	if err != nil {
		return "", mediaworker.ErrCreatePending
	}
	if mode == sessionstore.RelayConfirmDelivery || mode == sessionstore.RelayConfirmDecode {
		return mode, nil
	}
	mode, err = p.acceptCapabilities(ctx, c, true, in.MediaProgress)
	if err == nil {
		return mode, nil
	}
	if errors.Is(err, mediaworker.ErrRelayUnsupported) && p.End(ctx, id) == nil {
		return "", err
	}
	return "", mediaworker.ErrCreatePending
}
