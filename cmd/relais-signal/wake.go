package main

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net"
	"net/http"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

const requestIDHeader = "Relais-Request-ID"

type coldCreate struct {
	key   string
	retry bool
	input controlplane.CreateInput
}
type coldCreateContextKey struct{}

// The warm path may fall back only if the connection was refused while dialing.
// Losing an unkeyed create reply cannot authorize a second create.
func refusedDial(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" && errors.Is(op.Err, syscall.ECONNREFUSED)
}

type wakeFrontend struct {
	launcher *http.Client
	control  *http.Client
	target   string
	slots    chan struct{}
}

func newWakeFrontend(socket, target string, transport http.RoundTripper) *wakeFrontend {
	t := upstreamTransport()
	t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &wakeFrontend{
		launcher: &http.Client{Transport: t, CheckRedirect: noRedirect},
		control:  &http.Client{Transport: transport, CheckRedirect: noRedirect},
		target:   target,
		slots:    make(chan struct{}, sessionstore.MaxWakeReservations),
	}
}

// Probe without sending an offer. A process may have bound its listener and
// still be blocked on store startup or rebuilding its inventory.
func (f *wakeFrontend) admissionOpen(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, f.target+"/private/admission", nil)
	if err != nil {
		return false
	}
	resp, err := f.control.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == http.StatusNoContent
}

func validateColdCreate(w http.ResponseWriter, r *http.Request, offer []byte, caller, retryID string) (coldCreate, bool) {
	var call coldCreate
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Content-Type")) != 1 || err != nil || ct != "application/sdp" {
		http.Error(w, "expected application/sdp", http.StatusUnsupportedMediaType)
		return call, false
	}
	if !utf8.Valid(offer) || mediaworker.ValidateOffer(string(offer)) != nil {
		http.Error(w, "unsupported offer", http.StatusBadRequest)
		return call, false
	}
	call.input = controlplane.CreateInput{Caller: caller, Offer: string(offer), Worker: r.URL.Query().Get("worker"), RelayChange: r.Header.Get("Relais-Relay-Change") == "true", MediaProgress: r.Header.Get("Relais-Media-Progress") == "true"}
	call.key, call.retry = retryID, retryID != ""
	if !call.retry {
		call.key = mediaworker.NewCreateKey()
	}
	return call, true
}

func retryIdentity(w http.ResponseWriter, ids []string) (string, bool) {
	if len(ids) == 0 {
		return "", true
	}
	if len(ids) == 1 {
		expiry, err := mediaworker.CreateKeyExpiry(ids[0])
		if err == nil {
			if time.Now().Before(expiry) {
				return ids[0], true
			}
			writeColdFailure(w, "create_expired", http.StatusConflict, ids[0])
			return "", false
		}
	}
	writeColdFailure(w, "create_conflict", http.StatusBadRequest, "")
	return "", false
}

func writeColdFailure(w http.ResponseWriter, code string, status int, key string) {
	w.Header().Set("Content-Type", "application/json")
	if code == "at_capacity" || code == "create_capacity" {
		w.Header().Set("Retry-After", "1")
	}
	if key != "" {
		w.Header().Set(requestIDHeader, key)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(privateapi.Failure{Code: code, Message: controlErrors[code].message})
}

var reservedErrors = map[string]error{
	"control_not_ready": controlplane.ErrNotReady,
	"create_conflict":   mediaworker.ErrCreateConflict,
	"create_pending":    mediaworker.ErrCreatePending,
	"create_capacity":   mediaworker.ErrCreateCapacity,
	"create_failed":     mediaworker.ErrCreateFailed,
	"create_absent":     mediaworker.ErrCreateAbsent,
	"create_expired":    mediaworker.ErrCreateExpired,
	"at_capacity":       controlplane.ErrAtCapacity,
	"unsupported_offer": mediaworker.ErrUnsupportedOffer,
	"relay_unsupported": mediaworker.ErrRelayUnsupported,
}

func (f *wakeFrontend) serve(w http.ResponseWriter, r *http.Request, call coldCreate) {
	select {
	case f.slots <- struct{}{}:
		defer func() { <-f.slots }()
	default:
		writeColdFailure(w, "at_capacity", http.StatusServiceUnavailable, call.key)
		return
	}
	ctx := r.Context()
	if ctx.Err() != nil && !call.retry {
		writeColdFailure(w, "startup_unavailable", http.StatusServiceUnavailable, call.key)
		return
	}
	deadline, _ := ctx.Deadline()
	req := activation.Request{Request: call.input.WakeRequest(call.key), Deadline: deadline}
	var res sessionstore.WakeReservation
	err := privateapi.Do(ctx, f.launcher, "http://activation", "POST", "/private/wake", req, &res, reservedErrors)
	if err != nil {
		// The launcher can only reserve and start. It cannot send a worker command.
		code := "startup_unavailable"
		if call.retry {
			code = "pending"
		}
		switch {
		case errors.Is(err, mediaworker.ErrCreateConflict):
			code = "create_conflict"
		case errors.Is(err, mediaworker.ErrCreateExpired):
			code = "create_expired"
		case errors.Is(err, controlplane.ErrAtCapacity) && !call.retry:
			code = "at_capacity"
		}
		status := http.StatusServiceUnavailable
		if code == "create_expired" || code == "create_conflict" {
			status = http.StatusConflict
		}
		writeColdFailure(w, code, status, call.key)
		return
	}
	if res.RequestID != call.key || res.Generation == "" || res.Attempt == "" {
		writeColdFailure(w, "pending", http.StatusServiceUnavailable, call.key)
		return
	}
	call.input.Wake = &res
	// Only an initial, undispatched reservation can attest that startup failed
	// without a create. A fresh receipt on retry may have a retained journal row.
	stalled := "startup_unavailable"
	if call.retry || res.Dispatched {
		stalled = "pending"
	}
	reserved := controlplane.ReservedCall{Input: call.input, Deadline: deadline}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		var answer controlplane.ReservedAnswer
		err = privateapi.Do(ctx, f.control, f.target, "POST", "/private/reserved-calls", reserved, &answer, reservedErrors)
		if err == nil && callPath("/calls/"+answer.ID) && answer.Answer != "" && len(answer.Answer) <= maxRequestBytes {
			w.Header().Set(requestIDHeader, call.key)
			w.Header().Set("Location", "/calls/"+answer.ID)
			w.Header().Set("Content-Type", "application/sdp")
			if answer.RelayChange {
				w.Header().Set("Relais-Relay-Change", "true")
			}
			if answer.MediaProgress {
				w.Header().Set("Relais-Media-Progress", "true")
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(answer.Answer))
			return
		}
		if !refusedDial(err) && !errors.Is(err, controlplane.ErrNotReady) {
			for code, cause := range reservedErrors {
				if errors.Is(err, cause) && code != "create_pending" {
					status := http.StatusConflict
					switch code {
					case "unsupported_offer", "relay_unsupported":
						status = http.StatusBadRequest
					case "at_capacity", "create_capacity":
						status = http.StatusServiceUnavailable
					}
					writeColdFailure(w, code, status, call.key)
					return
				}
			}
			writeColdFailure(w, "pending", http.StatusServiceUnavailable, call.key)
			return
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	writeColdFailure(w, stalled, http.StatusServiceUnavailable, call.key)
}
