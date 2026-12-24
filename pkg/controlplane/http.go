package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"mime"
	"net/http"

	"github.com/relaishq/relais/internal/privateapi"
	agentv2 "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// DrainResult preserves every per-call outcome even if part of a drain fails.
// Error summarizes the failures; successful moves remain available to callers.
type DrainResult struct {
	Moves []MoveResult `json:"moves"`
	Error string       `json:"error,omitempty"`
}

// RemoteErrors identifies move failures across the operator HTTP boundary.
// Common store/context causes and transport uncertainty are handled by privateapi.
var RemoteErrors = func() map[string]error {
	codes := maps.Clone(mediaworker.RemoteErrors)
	maps.Copy(codes, relay.RemoteErrors)
	maps.Copy(codes, map[string]error{
		"relay_change_rolled_back": ErrRelayRolledBack,
		"relay_conflict":           sessionstore.ErrRelayConflict,
		"unknown_call":             ErrUnknownCall, "move_in_progress": ErrMoveInProgress, "no_target": ErrNoTarget,
		"ended": sessionstore.ErrEnded, "at_capacity": ErrAtCapacity,
		"worker_link_unavailable": ErrWorkerLinkUnavailable, "worker_command_not_sent": ErrWorkerCommandNotSent,
	})
	return codes
}()

// MoveFailure retains the planned outcome alongside the request failure.
type MoveFailure struct {
	Error  string     `json:"error"`
	Codes  []string   `json:"codes"`
	Result MoveResult `json:"result"`
}

// Handler is the local WHIP-style signaling and coordination endpoint.
// Worker names are accepted as the optional worker query parameter on offers
// and the to query parameter on moves. An omitted name uses load balancing.
func (p *Plane) Handler() http.Handler {
	mux := http.NewServeMux()
	p.relayHandlers(mux)
	p.reservedCalls(mux)
	mux.HandleFunc("POST /calls", func(w http.ResponseWriter, r *http.Request) {
		ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || ct != "application/sdp" {
			http.Error(w, "Content-Type must be application/sdp", http.StatusUnsupportedMediaType)
			return
		}

		offer, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			http.Error(w, "cannot read offer", http.StatusBadRequest)
			return
		}

		id, answer, err := p.Create(r.Context(), string(offer), r.URL.Query().Get("worker"))
		if err != nil {
			writeError(w, err)
			return
		}

		// ADR 0016 sections 5 and 10: accept a capability only when the
		// topology and the selected worker support it, and persist the mode
		// before echoing it. media_progress requires relay_change.
		relayChange := r.Header.Get("Relais-Relay-Change") == "true"
		mediaProgress := relayChange && r.Header.Get("Relais-Media-Progress") == "true"
		if c, e := p.lookup(id); e == nil {
			mode, err := p.acceptCapabilities(r.Context(), c, relayChange, mediaProgress)
			if err != nil {
				// Never echo a mode that is not durable or not supported.
				c.stateMu.Lock()
				worker := c.lease.Worker.Name
				c.stateMu.Unlock()
				_ = p.End(context.WithoutCancel(r.Context()), id)
				p.failSetup("", worker, createEndReason(err)) // control ended the created call: terminal
				if errors.Is(err, mediaworker.ErrRelayUnsupported) {
					privateapi.Error(w, err, RemoteErrors)
					return
				}
				writeError(w, err)
				return
			}
			relayChange = mode == sessionstore.RelayConfirmDelivery || mode == sessionstore.RelayConfirmDecode
			mediaProgress = mode == sessionstore.RelayConfirmDecode
		}
		w.Header().Set("Content-Type", "application/sdp")
		if relayChange {
			w.Header().Set("Relais-Relay-Change", "true")
		}
		if mediaProgress {
			w.Header().Set("Relais-Media-Progress", "true")
		}
		w.Header().Set("Location", "/calls/"+id)
		w.WriteHeader(http.StatusCreated)
		p.countSetup("", true)
		_, _ = io.WriteString(w, answer)
	})
	mux.HandleFunc("DELETE /calls/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := p.End(r.Context(), r.PathValue("id")); err != nil {
			writeError(w, err)
			return
		}

		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /calls/{id}/agent/control", func(w http.ResponseWriter, r *http.Request) {
		var req agentv2.ControlMessage
		if !privateapi.Read(w, r, &req) {
			return
		}
		receipt, err := p.AgentControl(r.Context(), r.PathValue("id"), req)
		if err != nil {
			privateapi.Error(w, err, RemoteErrors)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if !receipt.Checkpointed {
			w.WriteHeader(http.StatusAccepted)
		}
		writeJSON(w, receipt)
	})
	mux.HandleFunc("POST /calls/{id}/move", func(w http.ResponseWriter, r *http.Request) {
		result, err := p.Move(r.Context(), r.PathValue("id"), r.URL.Query().Get("to"))
		if err != nil {
			// The reply's error text stays private to its caller; the journal
			// keeps the cause next to the store and worker lines of that instant.
			log.Printf("move failed id=%s from=%s to=%s codes=%v err=%s", privateapi.LogValue(r.PathValue("id")), privateapi.LogValue(result.From), privateapi.LogValue(result.To), privateapi.ErrorCodes(err, RemoteErrors), privateapi.LogValue(err.Error()))
			if result.ID != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(errorStatus(err))
				writeJSON(w, MoveFailure{Error: err.Error(), Codes: privateapi.ErrorCodes(err, RemoteErrors), Result: result})
				return
			}
			writeError(w, err)
			return
		}
		writeJSON(w, result)
	})
	mux.HandleFunc("POST /workers/{name}/drain", func(w http.ResponseWriter, r *http.Request) {
		// A worker signs the drain of its own shutdown. Any other drain, or
		// one whose signature fails, is an operator's.
		result, err := p.drain(r.Context(), r.PathValue("name"), nil, p.signedByWorker(r))
		if err != nil && len(result) == 0 {
			writeError(w, err)
			return
		}

		reply := DrainResult{Moves: result}
		if err != nil {
			reply.Error = err.Error()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMultiStatus)
		}
		writeJSON(w, reply)
	})
	mux.HandleFunc("GET /private/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, p.health(r.Context()))
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		status, err := p.Status(r.Context())
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(errorStatus(err))
			writeJSON(w, struct {
				Ready   bool           `json:"ready"`
				Rebuild *RebuildStatus `json:"rebuild,omitempty"`
				Pool    PoolSample     `json:"pool"`
				Error   string         `json:"error"`
			}{Rebuild: p.RebuildStatus(), Pool: p.PoolSnapshot(), Error: err.Error()})
			return
		}
		writeJSON(w, status)
	})
	return mux
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotReady) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, privateapi.Failure{Code: "control_not_ready", Message: err.Error()})
		return
	}
	if errors.Is(err, ErrAtCapacity) || errors.Is(err, mediaworker.ErrCreateCapacity) {
		code := "at_capacity"
		if errors.Is(err, mediaworker.ErrCreateCapacity) {
			code = "create_capacity"
		}
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, privateapi.Failure{Code: code, Message: err.Error()})
		return
	}
	http.Error(w, err.Error(), errorStatus(err))
}

func errorStatus(err error) int {
	code := http.StatusInternalServerError
	var unknown *unknownWorkerError
	switch {
	case errors.Is(err, ErrNotReady), errors.Is(err, ErrAtCapacity), errors.Is(err, mediaworker.ErrCreateCapacity):
		code = http.StatusServiceUnavailable
	case errors.As(err, &unknown):
		code = http.StatusInternalServerError
	case errors.Is(err, ErrUnknownCall), errors.Is(err, sessionstore.ErrNotFound), errors.Is(err, mediaworker.ErrUnknownSession):
		code = http.StatusNotFound
	case errors.Is(err, ErrMoveInProgress), errors.Is(err, ErrNoTarget), errors.Is(err, sessionstore.ErrLeaseLost):
		code = http.StatusConflict
	case errors.Is(err, mediaworker.ErrUnsupportedOffer):
		code = http.StatusBadRequest
	}
	return code
}
