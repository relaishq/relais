package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/relaishq/relais/internal/clockprobe"
	"github.com/relaishq/relais/internal/httpidle"
	"github.com/relaishq/relais/internal/privateapi"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/controlplane"
)

const maxRequestBytes = 64 << 10
const maxStatusBytes = 4 << 20
const requestTimeout = 10 * time.Second

// Match the demo's reverse-proxy pattern, exposing signaling
// operations and routed agent Control. Do not forward client credentials or trust forwarded headers.
func newHandler(target *url.URL, token string, transport http.RoundTripper) (http.Handler, error) {
	return newHandlerWithClock(target, token, transport, time.Now)
}

// Clock injection is local test tooling; production always uses time.Now.
func newHandlerWithClock(target *url.URL, token string, transport http.RoundTripper, now func() time.Time) (http.Handler, error) {
	return signalingHandler(target, token, transport, now, nil)
}

func signalingHandler(target *url.URL, token string, transport http.RoundTripper, now func() time.Time, wake *wakeFrontend) (http.Handler, error) {
	var workerKey [32]byte
	if _, err := rand.Read(workerKey[:]); err != nil {
		return nil, err
	}
	expectedToken := sha256.Sum256([]byte(token))
	caller := fmt.Sprintf("%x", expectedToken)
	derivation := hmac.New(sha256.New, []byte(token))
	_, _ = derivation.Write([]byte("relais create-id v1"))
	bindingKey := derivation.Sum(nil)
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Header = http.Header{"Content-Type": pr.In.Header.Values("Content-Type")}
			for _, capability := range []string{"Relais-Relay-Change", "Relais-Media-Progress"} {
				if pr.In.URL.Path == "/calls" && pr.In.Header.Get(capability) == "true" {
					pr.Out.Header.Set(capability, "true")
				}
			}
			pr.Out.Trailer = nil
			pr.Out.TransferEncoding = nil
			// Build a new query from the single validated public placement parameter.
			// Do not forward client query text or add X-Forwarded headers.
			pr.Out.URL.RawQuery = ""
			pr.Out.URL.ForceQuery = false
			if pr.In.Method == http.MethodPost {
				query := url.Values{}
				if worker := pr.In.URL.Query().Get("worker"); worker != "" {
					query.Set("worker", worker)
				}
				pr.Out.URL.RawQuery = query.Encode()
				if restartPath(pr.In.URL.Path) {
					pr.Out.URL.RawQuery = pr.In.URL.Query().Encode()
				}
			}
		},
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if r.Method == http.MethodDelete && callPath(r.URL.Path) && refusedDial(err) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(hangupNotReady)
			return
		}
		http.Error(w, "signaling unavailable; operation outcome may be uncertain", http.StatusBadGateway)
	}
	proxy.ModifyResponse = func(r *http.Response) error {
		if eventPath(r.Request.URL.Path) && r.StatusCode == http.StatusOK {
			if r.Header.Get("Content-Type") != "text/event-stream" {
				return errors.New("invalid event response")
			}
			r.Header = http.Header{"Content-Type": {"text/event-stream"}, "Cache-Control": {"no-store"}}
			r.Trailer = nil
			r.ContentLength = -1
			return nil
		}
		originalBody := r.Body
		defer func() { _ = originalBody.Close() }()
		data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
		if err != nil || len(data) > maxRequestBytes {
			return errors.New("invalid signaling response")
		}
		headers := make(http.Header)
		if (controlPath(r.Request.URL.Path) || restartPath(r.Request.URL.Path)) && r.StatusCode >= 400 && r.StatusCode <= 599 {
			var failure struct {
				Code string `json:"code"`
			}
			var envelope map[string]json.RawMessage
			isEnvelope := json.Unmarshal(data, &envelope) == nil && envelope != nil
			_ = json.Unmarshal(data, &failure)
			policy, known := controlErrors[failure.Code]
			if !known || policy.class == "uncertain" {
				failure.Code = "uncertain"
				if r.StatusCode == http.StatusBadRequest && !isEnvelope {
					failure.Code = "control_invalid"
				}
				policy = controlErrors[failure.Code]
			}
			data, _ = json.Marshal(struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}{failure.Code, policy.message})
			headers.Set("Content-Type", "application/json")
		} else if progressPath(r.Request.URL.Path) && r.StatusCode >= 400 && r.StatusCode <= 599 {
			// A is never acknowledged on error; fixed bodies only.
			data = []byte("media progress not acknowledged\n")
			headers.Set("Content-Type", "text/plain; charset=utf-8")
			if r.StatusCode == http.StatusTooManyRequests {
				headers.Set("Retry-After", "1")
			}
		} else if r.Request.Method == http.MethodPost && r.Request.URL.Path == "/calls" && r.StatusCode == http.StatusServiceUnavailable && failureCode(data) == "at_capacity" {
			data, _ = json.Marshal(struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}{"at_capacity", controlErrors["at_capacity"].message})
			headers.Set("Content-Type", "application/json")
			headers.Set("Retry-After", "1")
		} else if r.Request.Method == http.MethodDelete && callPath(r.Request.URL.Path) && r.StatusCode == http.StatusServiceUnavailable && failureCode(data) == "control_not_ready" {
			data, _ = json.Marshal(hangupNotReady)
			headers.Set("Content-Type", "application/json")
			headers.Set("Retry-After", "1")
		} else if r.StatusCode >= 400 && r.StatusCode <= 599 {
			data = []byte("signaling request failed; operation outcome may be uncertain\n")
			headers.Set("Content-Type", "text/plain; charset=utf-8")
		} else if controlPath(r.Request.URL.Path) && (r.StatusCode == http.StatusAccepted || r.StatusCode == http.StatusOK) {
			var receipt agent.ControlReceipt
			if json.Unmarshal(data, &receipt) != nil || receipt.ID == "" || receipt.Sequence == 0 || receipt.EventID == "" || receipt.Checkpointed != (r.StatusCode == http.StatusOK) {
				return errors.New("invalid control receipt")
			}
			data, err = json.Marshal(receipt)
			if err != nil {
				return err
			}
			headers.Set("Content-Type", "application/json")
		} else if progressPath(r.Request.URL.Path) && r.StatusCode == http.StatusNoContent {
			data = nil
		} else if restartPath(r.Request.URL.Path) && r.StatusCode == http.StatusOK {
			if !copyRestartMetadata(headers, r.Header) {
				return errors.New("invalid restart metadata")
			}
			headers.Set("Content-Type", "application/sdp")
		} else if r.Request.Method == http.MethodPost && r.StatusCode == http.StatusCreated {
			location := r.Header.Get("Location")
			if !callPath(location) {
				return errors.New("invalid call location")
			}
			headers.Set("Location", location)
			headers.Set("Content-Type", "application/sdp")
			for _, capability := range []string{"Relais-Relay-Change", "Relais-Media-Progress"} {
				if r.Header.Get(capability) == "true" {
					headers.Set(capability, "true")
				}
			}
		} else if r.Request.Method == http.MethodDelete && r.StatusCode == http.StatusOK {
			data = nil
		} else {
			return errors.New("unexpected signaling response")
		}
		r.Header = headers
		r.Trailer = nil
		r.ContentLength = int64(len(data))
		r.Body = io.NopCloser(bytes.NewReader(data))
		return nil
	}
	client := &http.Client{Transport: transport, Timeout: requestTimeout, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadline := time.Now().Add(requestTimeout)
		received := now().UTC()
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path == "/health" && r.URL.RawPath == "" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				http.Error(w, "method refused", http.StatusMethodNotAllowed)
				return
			}
			if r.URL.RawQuery != "" || r.URL.ForceQuery {
				http.Error(w, "query refused", http.StatusBadRequest)
				return
			}
			writeHealth(w, deploymentHealth(r.Context(), client, target.String(), wake))
			return
		}
		auth := r.Header.Values("Authorization")
		presented := ""
		if len(auth) == 1 {
			scheme, value, _ := strings.Cut(auth[0], " ")
			if strings.EqualFold(scheme, "Bearer") {
				presented = value
			}
		}
		presentedToken := sha256.Sum256([]byte(presented))
		if len(auth) != 1 || subtle.ConstantTimeCompare(presentedToken[:], expectedToken[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "bearer token required", http.StatusUnauthorized)
			return
		}
		// Dispatch without ServeMux's path cleaning, redirects, or GET/HEAD alias.
		// Encoded slashes/dot segments cannot become another private API route.
		if r.URL.RawPath != "" || r.URL.EscapedPath() != r.URL.Path {
			http.NotFound(w, r)
			return
		}
		method := ""
		switch {
		case r.URL.Path == "/calls":
			method = http.MethodPost
		case controlPath(r.URL.Path):
			method = http.MethodPost
		case restartPath(r.URL.Path), progressPath(r.URL.Path):
			method = http.MethodPost
		case eventPath(r.URL.Path):
			method = http.MethodGet
		case callPath(r.URL.Path):
			method = http.MethodDelete
		case r.URL.Path == "/status" || r.URL.Path == "/clock":
			method = http.MethodGet
		default:
			http.NotFound(w, r)
			return
		}
		if r.Method != method {
			w.Header().Set("Allow", method)
			http.Error(w, "method refused", http.StatusMethodNotAllowed)
			return
		}
		if !validQuery(r, wake != nil) {
			http.Error(w, "query refused", http.StatusBadRequest)
			return
		}
		if eventPath(r.URL.Path) {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
			proxy.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		r = r.WithContext(ctx)
		wakeCreate := wake != nil && r.URL.Path == "/calls"
		var retryID string
		if r.URL.Path == "/calls" {
			var valid bool
			retryID, valid = retryIdentity(w, r.Header.Values(requestIDHeader), received)
			if !valid {
				return
			}
			if retryID != "" && wake == nil {
				writeColdFailure(w, "pending", http.StatusServiceUnavailable, retryID)
				return
			}
		}
		if wakeCreate {
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(deadline)
			defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if err != nil {
			var tooLarge *http.MaxBytesError
			code := http.StatusBadRequest
			if errors.As(err, &tooLarge) {
				code = http.StatusRequestEntityTooLarge
			}
			http.Error(w, "cannot read request", code)
			return
		}
		if r.URL.Path == "/clock" {
			writeJSON(w, clockSample{ReceivedAt: received, SentAt: now().UTC()})
			return
		}
		if r.URL.Path == "/status" {
			statusURL := *target
			statusURL.Path = "/status"
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL.String(), nil)
			if err != nil {
				http.Error(w, "status unavailable", http.StatusBadGateway)
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				http.Error(w, "status unavailable", http.StatusBadGateway)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatusBytes+1))
			var status controlplane.Status
			if err != nil || len(body) > maxStatusBytes || resp.StatusCode != http.StatusOK || json.Unmarshal(body, &status) != nil || !validStatus(status) {
				http.Error(w, "status unavailable", http.StatusBadGateway)
				return
			}
			writeJSON(w, sanitizeStatus(status, workerKey[:]))
			return
		}
		if wakeCreate {
			call, ok := validateColdCreate(w, r, data, caller, retryID, bindingKey)
			if !ok {
				return
			}
			if r.URL.Query().Has("prepare") {
				if retryID == "" && !wake.rememberPrepared(call) {
					w.Header().Del(requestIDHeader)
					w.Header().Del("Relais-Retry-Deadline")
					writeColdFailure(w, "at_capacity", http.StatusServiceUnavailable, "")
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if call.retry {
				first, busy := wake.claimPrepared(call.key)
				if busy {
					writeColdFailure(w, "pending", http.StatusServiceUnavailable, call.id)
					return
				}
				if first {
					call.retry = false
					defer func() { wake.finishPrepared(call.key, call.submitted) }()
				}
			}
			activate := wake.launcher != nil && !wake.admissionOpen(ctx)
			wake.serve(w, r, &call, activate)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		r.ContentLength = int64(len(data))
		proxy.ServeHTTP(w, r)
	}), nil
}

func controlPath(path string) bool {
	base, ok := strings.CutSuffix(path, "/agent/control")
	return ok && callPath(base)
}
func eventPath(path string) bool {
	base, ok := strings.CutSuffix(path, "/events")
	return ok && callPath(base)
}
func progressPath(path string) bool {
	base, ok := strings.CutSuffix(path, "/media-progress")
	return ok && callPath(base)
}

// copyRestartMetadata forwards ADR 0016 section 5 reply metadata only in its
// documented forms. Missing metadata comes from an older control: forward
// the answer without it, so a capable caller sees no generation.
func copyRestartMetadata(dst, src http.Header) bool {
	generation, deadline, mids, mode := src.Get("Relais-Relay-Generation"), src.Get("Relais-Relay-Deadline"), src.Get("Relais-Required-Mids"), src.Get("Relais-Relay-Confirmation")
	if generation == "" && deadline == "" && mids == "" && mode == "" {
		return true
	}
	var list []string
	g, err := strconv.ParseUint(generation, 10, 64)
	if err != nil || g == 0 || len(mids) > 1024 || json.Unmarshal([]byte(mids), &list) != nil || list == nil || mode != "decode" && mode != "delivery" {
		return false
	}
	if _, err = time.Parse(time.RFC3339Nano, deadline); err != nil {
		return false
	}
	dst.Set("Relais-Relay-Generation", generation)
	dst.Set("Relais-Relay-Deadline", deadline)
	dst.Set("Relais-Required-Mids", mids)
	dst.Set("Relais-Relay-Confirmation", mode)
	return true
}

func restartPath(path string) bool {
	base, ok := strings.CutSuffix(path, "/ice-restart")
	return ok && callPath(base)
}

func callPath(path string) bool {
	id, ok := strings.CutPrefix(path, "/calls/")
	if !ok || id == "" || len(id) > 256 {
		return false
	}
	for _, c := range id {
		if !isIDChar(c) {
			return false
		}
	}
	return true
}

func upstreamTransport() *http.Transport {
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:    3 * time.Second,
		ResponseHeaderTimeout:  requestTimeout,
		IdleConnTimeout:        httpidle.ClientTimeout,
		MaxIdleConns:           32,
		MaxIdleConnsPerHost:    32,
		MaxResponseHeaderBytes: 32 << 10,
	}
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

type clockSample = clockprobe.Sample

// Numeric worker generations stay compatible with caller polling. Other names
// become stable opaque identifiers, so an address used as a name cannot leak.
func workerID(name string, key []byte) string {
	if name == "" {
		return ""
	}
	numeric := true
	for _, c := range name {
		if c < '0' || c > '9' {
			numeric = false
			break
		}
	}
	if numeric {
		return name
	}
	hash := hmac.New(sha256.New, key)
	_, _ = hash.Write([]byte(name))
	return fmt.Sprintf("worker-%x", hash.Sum(nil)[:16])
}

// Missing status collections are unavailable state, not proof of zero calls.
// Public call IDs follow the worker's URL-safe signaling resource grammar.
func validStatus(status controlplane.Status) bool {
	if status.Workers == nil || status.Calls == nil || status.Takeovers == nil {
		return false
	}
	for _, c := range status.Calls {
		if !callPath("/calls/" + c.ID) {
			return false
		}
	}
	for _, e := range status.Takeovers {
		if !callPath("/calls/" + e.ID) {
			return false
		}
	}
	return true
}

func isIDChar(char rune) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '-' || char == '_'
}

func validQuery(r *http.Request, managed bool) bool {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false
	}
	for key, values := range query {
		if managed && r.Method == http.MethodPost && r.URL.Path == "/calls" && key == "prepare" && len(values) == 1 && values[0] == "true" {
			continue
		}
		if r.Method == http.MethodPost && restartPath(r.URL.Path) && key == "generation" && len(values) == 1 {
			g, e := strconv.ParseUint(values[0], 10, 64)
			if e != nil || g == 0 {
				return false
			}
			continue
		}
		if r.Method != http.MethodPost || r.URL.Path != "/calls" || key != "worker" || len(values) != 1 || !callPath("/calls/"+values[0]) {
			return false
		}
	}
	return true
}

// Only fixed public codes/messages may cross the trusted control boundary.
// Never reflect worker addresses, callback details or operator error strings.
type controlErrorPolicy struct {
	class   string
	message string
}

// Every private worker/control/store code has an explicit public policy. Keep
// this exhaustive: the completeness test also checks the documented classes.
var controlErrors = map[string]controlErrorPolicy{
	"startup_unavailable":        {"retryable", "control startup unavailable; retry the identical message with the same request ID"},
	"pending":                    {"retryable", "call creation may be in progress; retry the identical message with the same request ID"},
	"create_pending":             {"retryable", "call creation is pending. To check its result, retry the identical message with the same key"},
	"carrier_unavailable":        {"retryable", "call creation is pending; retry the identical message with the same request ID"},
	"create_capacity":            {"definite", "call creation is at capacity. Please back off and retry with a new create key"},
	"create_absent":              {"definite", "no result is available for this expired request"},
	"control_admission_required": {"definite", "worker requires a control reservation; create calls through control"},
	"create_conflict":            {"definite", "create key does not match the request"},
	"create_expired":             {"definite", "create key expired. The call outcome is unknown and the call may exist. Please stop automatic retries"},
	"create_failed":              {"definite", "call creation failed"},
	"carrier_checked":            {"definite", "the pending relay change has already received an authenticated check"},
	"relay_switched":             {"definite", "relay change has already switched"},
	"relay_change_rolled_back":   {"definite", "relay change rolled back"},
	"restart_mismatch":           {"definite", "ICE restart does not match the call"},
	"relay_unsupported":          {"definite", "relay change unsupported"},
	"relay_conflict":             {"definite", "relay generation changed"},
	"worker_link_unavailable":    {"retryable", "call route unavailable; retry the identical message"},
	"worker_command_not_sent":    {"retryable", "control not sent; retry the identical message"},
	"stale_tenure":               {"retryable", "call ownership changed; retry the identical message"},
	"control_invalid":            {"definite", "invalid control message"},
	"control_conflict":           {"definite", "control ID or sequence conflicts"},
	"control_order":              {"definite", "send missing sequences first"},
	"control_stale":              {"definite", "sequence durably accepted; stop retrying"},
	"control_unsupported":        {"definite", "control unsupported by this agent or its limits"},
	"control_not_ready":          {"retryable", "agent starting; retry the identical message"},
	"control_rejected":           {"retryable", "control handler refused; retry the identical message"},
	"agent_backpressure":         {"retryable", "agent backpressure; retry the identical message"},
	"agent_capacity":             {"retryable", "control capacity unavailable; retry the identical message"},
	"move_budget":                {"definite", "agent move-memory capacity exceeded; stop automatic retries"},
	"closed":                     {"retryable", "worker closed; retry the identical message on the live route"},
	"not_established":            {"retryable", "call establishing; retry the identical message"},
	"unknown_session":            {"retryable", "call route unavailable; retry the identical message"},
	"lease_lost":                 {"retryable", "call ownership changed; retry the identical message"},
	"move_in_progress":           {"retryable", "call move in progress; retry the identical message"},
	"at_capacity":                {"retryable", "worker pool full; retry the identical message with bounded backoff"},
	"no_target":                  {"retryable", "worker unavailable; retry the identical message"},
	"transient":                  {"retryable", "control temporarily unavailable; retry the identical message"},
	"deadline":                   {"retryable", "control deadline exceeded before acceptance; retry the identical message"},
	"canceled":                   {"retryable", "control canceled before acceptance; retry the identical message"},
	"session_exists":             {"retryable", "call route changing; retry the identical message"},
	"checkpoint_clock":           {"retryable", "store clock unavailable; retry the identical message"},
	"export_not_flushed":         {"retryable", "call export not ready; retry the identical message"},
	"bridge_revoked":             {"definite", "bridge generation revoked; use the replacement generation"},
	"agent_incompatible":         {"definite", "agent registration or effects incompatible; stop automatic retries"},
	"agent_save":                 {"definite", "agent Save failed; call ended"},
	"agent_restore":              {"definite", "agent Restore failed; call ended"},
	"agent_version":              {"definite", "agent state version unsupported"},
	"agent_oversize":             {"definite", "agent state exceeds its limit"},
	"unknown_call":               {"definite", "unknown call"},
	"not_found":                  {"definite", "call not found"},
	"ended":                      {"definite", "call ended"},
	"unsupported_offer":          {"definite", "call offer unsupported"},
	"sequence_budget":            {"definite", "call sequence budget exhausted"},
	"srtcp_exhausted":            {"definite", "call RTCP budget exhausted"},
	"dtls_exhausted":             {"definite", "call DTLS budget exhausted"},
	"export_incompatible":        {"definite", "call export incompatible"},
	"barrier_timeout":            {"retryable", "route barrier unavailable; retry the identical message"},
	"held":                       {"retryable", "route held; retry the identical message"},
	"hold_limit":                 {"retryable", "route hold capacity unavailable; retry the identical message"},
	"hold_expired":               {"retryable", "route hold expired; retry the identical message"},
	"buffer_disabled":            {"definite", "route buffering disabled"},
	"replay_in_progress":         {"retryable", "route replay in progress; retry the identical message"},
	"replay_not_ready":           {"retryable", "route replay not ready; retry the identical message"},
	"replay_target_changed":      {"retryable", "route replay target changed; retry the identical message"},
	"stale_move":                 {"retryable", "call route changed by a newer move; retry the identical message"},
	"uncertain":                  {"uncertain", "control outcome uncertain; retry the identical message"},
	"internal":                   {"uncertain", "control outcome uncertain; retry the identical message"},
}

func failureCode(data []byte) string {
	var failure struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(data, &failure) != nil {
		return ""
	}
	return failure.Code
}

// hangupNotReady is the public answer to a hangup that control was not ready to
// take. It does not claim that nothing happened, because control can lose its
// readiness late in a hangup. A repeat is safe.
var hangupNotReady = privateapi.Failure{Code: "control_not_ready", Message: "control starting; repeat the hangup"}
