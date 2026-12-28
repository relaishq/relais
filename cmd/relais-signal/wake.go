package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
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
	key       string
	id        string
	retry     bool
	provided  bool
	submitted bool
	expiry    time.Time
	input     controlplane.CreateInput
}

// A refused dial proves control received no request on that connection.
func refusedDial(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" && errors.Is(op.Err, syscall.ECONNREFUSED)
}

type preparedAttempt struct {
	expiry time.Time
	busy   bool
}

type wakeFrontend struct {
	preparedMu  sync.Mutex
	prepared    map[string]preparedAttempt
	launcher    *http.Client
	control     *http.Client
	target      string
	slots       chan struct{}
	statusSlots chan struct{}
	// Unauthenticated probes share activation's socket and store connections
	// with wakes, so only one probe at a time dials activation.
	healthSlot chan struct{}
}

func newWakeFrontend(socket, target string, transport http.RoundTripper) *wakeFrontend {
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	f := &wakeFrontend{
		control: &http.Client{Transport: transport, CheckRedirect: noRedirect}, target: target,
		slots:       make(chan struct{}, sessionstore.MaxWakeReservations),
		statusSlots: make(chan struct{}, sessionstore.MaxWakeReservations),
		healthSlot:  make(chan struct{}, 1),
	}
	if socket != "" {
		t := upstreamTransport()
		t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}
		f.launcher = &http.Client{Transport: t, CheckRedirect: noRedirect}
	}
	return f
}

// Preparation itself sends nothing. Retain only unsubmitted IDs so a refused
// first attempt can report a definite outcome even when control is offline.
func (f *wakeFrontend) rememberPrepared(call coldCreate) bool {
	f.preparedMu.Lock()
	defer f.preparedMu.Unlock()
	if f.prepared == nil {
		f.prepared = make(map[string]preparedAttempt)
	}
	if len(f.prepared) >= sessionstore.MaxCreateRecords {
		now := time.Now()
		for key, entry := range f.prepared {
			if !now.Before(entry.expiry) {
				delete(f.prepared, key)
			}
		}
		if len(f.prepared) >= sessionstore.MaxCreateRecords {
			return false
		}
	}
	f.prepared[call.key] = preparedAttempt{expiry: call.expiry}
	return true
}

func (f *wakeFrontend) claimPrepared(key string) (first, busy bool) {
	f.preparedMu.Lock()
	defer f.preparedMu.Unlock()
	entry, ok := f.prepared[key]
	if !ok || entry.busy {
		return false, entry.busy
	}
	entry.busy = true
	f.prepared[key] = entry
	return true, false
}

func (f *wakeFrontend) finishPrepared(key string, submitted bool) {
	f.preparedMu.Lock()
	defer f.preparedMu.Unlock()
	entry, ok := f.prepared[key]
	if !ok {
		return
	}
	if submitted {
		delete(f.prepared, key)
		return
	}
	entry.busy = false
	f.prepared[key] = entry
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

func validateColdCreate(w http.ResponseWriter, r *http.Request, offer []byte, caller, retryID string, bindingKey []byte) (coldCreate, bool) {
	var call coldCreate
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Content-Type")) != 1 || err != nil || ct != "application/sdp" {
		http.Error(w, "expected application/sdp", http.StatusUnsupportedMediaType)
		return call, false
	}
	call.input = controlplane.CreateInput{ColdCarrierOff: r.Header.Get("Relais-Cold-Carrier") == "off", Caller: caller, Offer: string(offer), Worker: r.URL.Query().Get("worker"), RelayChange: r.Header.Get("Relais-Relay-Change") == "true", MediaProgress: r.Header.Get("Relais-Media-Progress") == "true"}
	call.key, call.retry = retryID, retryID != ""
	call.provided = call.retry
	if !call.retry {
		call.key = mediaworker.NewCreateKey()
	} else {
		call.key, _, _ = strings.Cut(retryID, "~")
	}
	mac := hmac.New(sha256.New, bindingKey)
	digest := call.input.WakeRequest(call.key).Digest
	_, _ = mac.Write([]byte(call.key))
	_, _ = mac.Write(digest[:])
	call.id = call.key + "~" + hex.EncodeToString(mac.Sum(nil))
	if call.retry && !hmac.Equal([]byte(call.id), []byte(retryID)) {
		writeColdFailure(w, "create_conflict", http.StatusConflict, "")
		return call, false
	}
	if !utf8.Valid(offer) || mediaworker.ValidateOffer(string(offer)) != nil {
		http.Error(w, "unsupported offer", http.StatusBadRequest)
		return call, false
	}
	expiry, _ := mediaworker.CreateKeyExpiry(call.key)
	call.expiry = expiry
	w.Header().Set(requestIDHeader, call.id)
	w.Header().Set("Relais-Retry-Deadline", expiry.UTC().Format(time.RFC3339Nano))
	return call, true
}

func retryIdentity(w http.ResponseWriter, ids []string, now time.Time) (string, bool) {
	if len(ids) == 0 {
		return "", true
	}
	if len(ids) == 1 && len(ids[0]) <= 160 {
		key, _, _ := strings.Cut(ids[0], "~")
		expiry, err := mediaworker.CreateKeyExpiry(key)
		if err == nil {
			if now.Before(expiry) {
				return ids[0], true
			}
			w.Header().Set("Relais-Retry-Deadline", expiry.UTC().Format(time.RFC3339Nano))
			writeColdFailure(w, "create_expired", http.StatusConflict, ids[0])
			return "", false
		}
	}
	writeColdFailure(w, "create_conflict", http.StatusBadRequest, "")
	return "", false
}

func writeColdFailure(w http.ResponseWriter, code string, status int, key string) {
	w.Header().Set("Content-Type", "application/json")
	if code == "at_capacity" || code == "create_capacity" || code == "startup_unavailable" {
		w.Header().Set("Retry-After", "1")
	}
	if key != "" {
		w.Header().Set(requestIDHeader, key)
	}
	w.WriteHeader(status)
	message := controlErrors[code].message
	if code == "relay_unsupported" {
		message = "unsupported relay configuration for this call"
	}
	_ = json.NewEncoder(w).Encode(privateapi.Failure{Code: code, Message: message})
}

var reservedErrors = map[string]error{
	"retirement_pending": sessionstore.ErrDispatchFenced,
	"control_not_ready":  controlplane.ErrNotReady,
	"create_conflict":    mediaworker.ErrCreateConflict,
	"create_pending":     mediaworker.ErrCreatePending,
	"create_capacity":    mediaworker.ErrCreateCapacity,
	"create_failed":      mediaworker.ErrCreateFailed,
	"create_absent":      mediaworker.ErrCreateAbsent,
	"create_expired":     mediaworker.ErrCreateExpired,
	"at_capacity":        controlplane.ErrAtCapacity,
	"no_target":          controlplane.ErrNoTarget,
	"unsupported_offer":  mediaworker.ErrUnsupportedOffer,
	"relay_unsupported":  mediaworker.ErrRelayUnsupported,
}

func (f *wakeFrontend) serve(w http.ResponseWriter, r *http.Request, call *coldCreate, activate bool) {
	ctx := r.Context()
	deadline, _ := ctx.Deadline()
	if !activate {
		if f.submit(w, r, call, controlplane.ReservedCall{Input: call.input, Key: call.key, Deadline: deadline}) {
			return
		}
		if f.launcher == nil {
			code := "startup_unavailable"
			if call.retry {
				code = "pending"
			}
			writeColdFailure(w, code, http.StatusServiceUnavailable, call.id)
			return
		}
	}
	if call.provided && ctx.Err() == nil {
		if recorded := f.recorded(ctx, call.key); recorded != nil {
			call.retry, call.submitted = *recorded, *recorded
		}
	}
	select {
	case f.slots <- struct{}{}:
		defer func() { <-f.slots }()
	default:
		code := "at_capacity"
		if call.retry {
			code = "pending"
		}
		writeColdFailure(w, code, http.StatusServiceUnavailable, call.id)
		return
	}
	if ctx.Err() != nil && !call.retry {
		writeColdFailure(w, "startup_unavailable", http.StatusServiceUnavailable, call.id)
		return
	}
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
		case errors.Is(err, mediaworker.ErrCreatePending):
			code = "pending"
			call.submitted = true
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
		writeColdFailure(w, code, status, call.id)
		return
	}
	if res.RequestID != call.key || res.Generation == "" || res.Attempt == "" {
		writeColdFailure(w, "pending", http.StatusServiceUnavailable, call.id)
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
		if f.submit(w, r, call, reserved) {
			return
		}

		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	writeColdFailure(w, stalled, http.StatusServiceUnavailable, call.id)
}

// Cold retries may reach a replacement signal while every launch slot is in
// use. Bound status reads separately. Missing evidence preserves uncertainty.
func (f *wakeFrontend) recorded(ctx context.Context, key string) *bool {
	select {
	case f.statusSlots <- struct{}{}:
		defer func() { <-f.statusSlots }()
	default:
		return nil
	}
	var status activation.RecordStatus
	if err := privateapi.Do(ctx, f.launcher, "http://activation", "POST", "/private/wake-status", activation.RecordQuery{Key: key}, &status, reservedErrors); err != nil {
		return nil
	}
	return status.Recorded
}

// A refused dial or closed admission can wait for activation. With a launcher,
// an empty placement also waits on the same cold receipt and deadline.
func (f *wakeFrontend) submit(w http.ResponseWriter, r *http.Request, call *coldCreate, reserved controlplane.ReservedCall) bool {
	var answer controlplane.ReservedAnswer
	err := privateapi.Do(r.Context(), f.control, f.target, "POST", "/private/reserved-calls", reserved, &answer, reservedErrors)
	if err == nil && (!callPath("/calls/"+answer.ID) || answer.Answer == "" || len(answer.Answer) > maxRequestBytes) {
		call.submitted = true
		writeColdFailure(w, "pending", http.StatusBadGateway, call.id)
		return true
	}
	if err == nil {
		call.submitted = true
		w.Header().Set(requestIDHeader, call.id)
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
		return true
	}
	if errors.Is(err, sessionstore.ErrDispatchFenced) {
		// Control retained this key before any worker dispatch. The same
		// reservation can wait for its unit to return within this request.
		if f.launcher != nil {
			return false
		}
		writeColdFailure(w, "pending", http.StatusServiceUnavailable, call.id)
		return true
	}
	if refusedDial(err) || errors.Is(err, controlplane.ErrNotReady) {
		return false
	}
	if errors.Is(err, controlplane.ErrNoTarget) {
		if f.launcher != nil {
			return false
		}
		writeColdFailure(w, "startup_unavailable", http.StatusServiceUnavailable, call.id)
		return true
	}
	call.submitted = !errors.Is(err, controlplane.ErrAtCapacity)
	for code, cause := range reservedErrors {
		if errors.Is(err, cause) && code != "create_pending" {
			status := http.StatusConflict
			switch code {
			case "unsupported_offer", "relay_unsupported":
				status = http.StatusBadRequest
			case "at_capacity", "create_capacity":
				status = http.StatusServiceUnavailable
			}
			writeColdFailure(w, code, status, call.id)
			return true
		}
	}
	writeColdFailure(w, "pending", http.StatusServiceUnavailable, call.id)
	return true
}
