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
	Key      string      `json:"key,omitempty"` // warm admission has no launcher receipt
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
	mux.HandleFunc("HEAD /private/admission", func(w http.ResponseWriter, r *http.Request) {
		if p.restart == nil || !p.admissionReady(r.Context()) {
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
		if in.Wake != nil && (in.Wake.Generation == "" || in.Wake.Attempt == "") || request.Deadline.IsZero() || (in.Wake == nil) == (request.Key == "") || in.Caller == "" || len(in.Offer) == 0 || len(in.Offer) > 64<<10 {
			privateapi.Error(w, mediaworker.ErrCreateConflict, RemoteErrors)
			return
		}
		// Recover a dispatched request even when new work cannot be placed. New
		// placements still pass the lease, worker and relay checks in create.
		ctx, cancel := context.WithDeadline(r.Context(), request.Deadline)
		defer cancel()
		if ctx.Err() != nil {
			writeError(w, ErrNotReady)
			return
		}
		key := request.Key
		if in.Wake != nil {
			key = in.Wake.RequestID
		}
		answer, err := p.publicCreate(ctx, key, in)
		if err != nil {
			switch {
			case errors.Is(err, sessionstore.ErrDispatchFenced):
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				privateapi.Write(w, privateapi.Failure{Code: "retirement_pending", Message: "worker dispatch is waiting for retirement recovery"})
				return
			case errors.Is(err, mediaworker.ErrCreatePending):
				err = mediaworker.ErrCreatePending
			case errors.Is(err, ErrNotReady):
				writeError(w, ErrNotReady)
				return
			case errors.Is(err, sessionstore.ErrWakeCapacity):
				err = ErrAtCapacity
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
		privateapi.Write(w, answer)
	})
}
