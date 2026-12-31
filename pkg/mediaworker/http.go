package mediaworker

import (
	"errors"
	"log"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/agent"
	agentv2 "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/metrics"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// RemoteErrors identifies coordination errors across the private HTTP boundary.
var RemoteErrors = map[string]error{
	"create_absent": ErrCreateAbsent, "create_failed": ErrCreateFailed,
	"control_admission_required": ErrControlAdmission, "create_conflict": ErrCreateConflict, "create_expired": ErrCreateExpired, "create_pending": ErrCreatePending, "create_capacity": ErrCreateCapacity,
	"carrier_checked": ErrCarrierChecked, "carrier_unavailable": ErrCarrierUnavailable,
	"relay_switched":   ErrRelaySwitched,
	"relay_conflict":   sessionstore.ErrRelayConflict,
	"restart_mismatch": ErrRestartMismatch, "relay_unsupported": ErrRelayUnsupported,
	"control_invalid": agentv2.ErrControlInvalid, "control_conflict": agentv2.ErrControlConflict,
	"control_order":     agentv2.ErrControlOrder,
	"control_not_ready": agentv2.ErrControlNotReady,
	"control_rejected":  agentv2.ErrControlRejected,
	"control_stale":     agentv2.ErrControlStale, "control_unsupported": agentv2.ErrControlUnsupported,
	"stale_tenure":    ErrStaleTenure,
	"unknown_session": ErrUnknownSession, "unsupported_offer": ErrUnsupportedOffer,
	"worker_draining": ErrDraining,
	"closed":          ErrClosed, "not_established": ErrNotEstablished,
	"sequence_budget": ErrSequenceBudgetExhausted, "session_exists": errSessionExists,
	"srtcp_exhausted":     ErrSRTCPIndexExhausted,
	"dtls_exhausted":      ErrDTLSSequenceExhausted,
	"checkpoint_clock":    sessionstore.ErrUnsafeCheckpointClock,
	"agent_incompatible":  agentv2.ErrIncompatibleAgent,
	"agent_capacity":      agentv2.ErrCapacity,
	"agent_backpressure":  agentv2.ErrBackpressure,
	"uncertain":           privateapi.ErrUncertain,
	"export_incompatible": ErrExportIncompatible,
	"bridge_revoked":      ErrBridgeRevoked,
	"move_budget":         ErrMoveBudget, "export_not_flushed": ErrExportNotFlushed,
	"agent_version": agent.ErrVersion, "agent_oversize": agent.ErrStateTooLarge, "agent_save": agent.ErrSave, "agent_restore": agent.ErrRestore,
}

type CreateRequest struct {
	Carrier     *CarrierConfig            `json:"carrier,omitempty"`
	Authority   sessionstore.ControlLease `json:"control_authority,omitzero"`
	Instance    string                    `json:"instance,omitempty"`
	Target      netip.AddrPort            `json:"target,omitzero"`
	Binding     string                    `json:"binding,omitempty"`
	Offer       string                    `json:"offer"`
	RelaySlot   string                    `json:"relay_slot,omitempty"`
	Reservation string                    `json:"reservation,omitempty"`
}
type CreateReply struct {
	Lease  sessionstore.Lease `json:"lease"`
	ID     string             `json:"id"`
	Answer string             `json:"answer"`
}
type ExportReply struct {
	State []byte `json:"state"`
}

// ResumeRequest deliberately excludes Context; the server uses the request's
// deadline and the client honors ResumeOptions.Context.
type ResumeRequest struct {
	Kind                  agent.ResumeKind        `json:"resume_kind"`
	InputMayBeDuplicated  bool                    `json:"input_may_be_duplicated"`
	DuplicateWindows      []agent.DuplicateWindow `json:"duplicate_windows"`
	CallerSequenceReserve uint32                  `json:"caller_sequence_reserve"`
	SnapshotAge           time.Duration           `json:"snapshot_age"`
	CheckpointStoredAt    time.Time               `json:"checkpoint_stored_at"`
	CheckpointAge         time.Duration           `json:"checkpoint_age"`
	State                 []byte                  `json:"state"`
	Lease                 sessionstore.Lease      `json:"lease"`
	SequenceMargin        uint16                  `json:"sequence_margin"`
	SRTCPIndexMargin      uint32                  `json:"srtcp_index_margin"`
	RelayReplay           bool                    `json:"relay_replay"`
	RelayInputReplay      bool                    `json:"relay_input_replay,omitempty"`
}
type ResumeReply struct {
	ID string `json:"id"`
}

// SessionInventoryLimit bounds one private status response independently of load.
const SessionInventoryLimit = 4096

// InstalledSession is a local observation, never evidence of store ownership.
// ExpiresAt is omitted: renewals do not change an installed tenure.
type InstalledSession struct {
	Carrier *CarrierInventory    `json:"carrier,omitempty"`
	ID      string               `json:"id"`
	Owner   sessionstore.OwnerID `json:"owner"`
	Epoch   uint64               `json:"epoch"`
}

type WorkerStatus struct {
	Agent            string              `json:"agent,omitempty"` // agentIdentity; empty for echo
	CarrierWorkerAge time.Duration       `json:"carrier_worker_age_ns,omitempty"`
	CarrierCapable   bool                `json:"carrier_capable,omitempty"`
	StoreProfile     bool                `json:"store_profile,omitempty"`
	Instance         string              `json:"instance,omitempty"`
	Draining         bool                `json:"draining"`
	Inventory        []InstalledSession  `json:"inventory"`
	Truncated        bool                `json:"truncated"`
	InventoryKnown   bool                `json:"inventory_known"`
	Address          netip.AddrPort      `json:"address"`
	Sessions         int                 `json:"sessions"`
	Replay           ReplayStats         `json:"replay"`
	Agents           AgentStats          `json:"agents"`
	AgentSession     *AgentSessionStatus `json:"agent_session,omitempty"`
}

// PrivateHandler exposes the existing worker operations on trusted loopback.
// Session snapshots contain key material: this API must stay private.
func (w *Worker) PrivateHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sessions/{id}/carrier-answer", func(rw http.ResponseWriter, r *http.Request) {
		if _, err := w.CommitCarrierAnswer(r.PathValue("id")); err != nil {
			workerAPIError(rw, err)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /sessions/{id}/carrier-abort", func(rw http.ResponseWriter, r *http.Request) {
		var cmd CarrierCommand
		if !privateapi.Read(rw, r, &cmd) {
			return
		}
		if cmd.Record.CallID != r.PathValue("id") {
			workerAPIError(rw, ErrStaleTenure)
			return
		}
		if err := w.AbortCarrierRestart(r.Context(), cmd); err != nil {
			workerAPIError(rw, err)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /sessions/{id}/carrier-release", func(rw http.ResponseWriter, r *http.Request) {
		var cmd CarrierCommand
		if !privateapi.Read(rw, r, &cmd) {
			return
		}
		if cmd.Record.CallID != r.PathValue("id") {
			workerAPIError(rw, ErrStaleTenure)
			return
		}
		ack, err := w.ReleaseCarrier(r.Context(), cmd)
		if err != nil {
			workerAPIError(rw, err)
			return
		}
		privateapi.Write(rw, ack)
	})
	mux.HandleFunc("POST /idle-retirement", func(rw http.ResponseWriter, r *http.Request) {
		var cmd IdleWorkerCommand
		if !privateapi.Read(rw, r, &cmd) {
			return
		}
		if err := w.idleCommand(r.Context(), cmd); err != nil {
			workerAPIError(rw, err)
			return
		}
		privateapi.Write(rw, cmd.Target)
	})
	mux.HandleFunc("POST /relays", func(rw http.ResponseWriter, r *http.Request) {
		var req RelaySetRequest
		if !privateapi.Read(rw, r, &req) {
			return
		}
		if err := w.ConfigureRelays(r.Context(), req); err != nil {
			workerAPIError(rw, err)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /sessions/{id}/restart", func(rw http.ResponseWriter, r *http.Request) {
		var req RestartRequest
		if !privateapi.Read(rw, r, &req) {
			return
		}
		reply, err := w.RestartRelaySession(r.Context(), r.PathValue("id"), req)
		if err != nil {
			workerAPIError(rw, err)
			return
		}
		privateapi.Write(rw, reply)
	})
	mux.HandleFunc("GET /sessions/{id}/relay-delivery", func(rw http.ResponseWriter, r *http.Request) {
		generation, err := strconv.ParseUint(r.URL.Query().Get("generation"), 10, 64)
		if err != nil || generation == 0 {
			http.Error(rw, "invalid generation", http.StatusBadRequest)
			return
		}
		report, err := w.RelayDelivery(r.Context(), r.PathValue("id"), generation)
		if err != nil {
			workerAPIError(rw, err)
			return
		}
		privateapi.Write(rw, report)
	})
	mux.HandleFunc("DELETE /sessions/{id}/restart", func(rw http.ResponseWriter, r *http.Request) {
		generation, err := strconv.ParseUint(r.URL.Query().Get("generation"), 10, 64)
		if err != nil || generation == 0 {
			http.Error(rw, "invalid generation", http.StatusBadRequest)
			return
		}
		if err = w.AbortRelayRestart(r.Context(), r.PathValue("id"), generation); err != nil {
			workerAPIError(rw, err)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})

	mux.Handle("GET /metrics", metrics.ProcessHandler(w.metricSamples, append(metrics.CheckpointCollectors(), &w.metrics.readBurstDrain)...))
	mux.HandleFunc("POST /sessions", func(rw http.ResponseWriter, r *http.Request) {
		var req CreateRequest
		if !privateapi.Read(rw, r, &req) {
			return
		}
		if req.Binding != "" || IsScopedCreateKey(req.Reservation) {
			reply, err := w.CreateKeyed(r.Context(), req)
			if errors.Is(err, ErrCreateCapacity) {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusServiceUnavailable)
				privateapi.Write(rw, privateapi.Failure{Code: "create_capacity", Message: err.Error()})
				return
			}
			if err != nil {
				workerAPIError(rw, err)
				return
			}
			privateapi.Write(rw, reply)
			return
		}
		if len(req.Reservation) > 64 {
			http.Error(rw, "create reservation too long", http.StatusBadRequest)
			return
		}
		ctx := sessionstore.WithCreateReservation(r.Context(), req.Reservation)
		id, answer, lease, err := w.CreateSessionAtRelay(ctx, req.Offer, req.RelaySlot)
		if err != nil {
			workerAPIError(rw, err)
			return
		}
		privateapi.Write(rw, CreateReply{ID: id, Answer: answer, Lease: lease})
	})
	mux.HandleFunc("POST /create-result", func(rw http.ResponseWriter, r *http.Request) {
		var q CreateLookup
		if !privateapi.Read(rw, r, &q) {
			return
		}
		reply, err := w.LookupCreate(r.Context(), q)
		if err != nil {
			workerAPIError(rw, err)
			return
		}
		privateapi.Write(rw, reply)
	})
	mux.HandleFunc("DELETE /sessions/{id}", func(rw http.ResponseWriter, r *http.Request) {
		if err := w.EndSession(r.PathValue("id")); err != nil {
			workerAPIError(rw, err)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /sessions/{id}/export", func(rw http.ResponseWriter, r *http.Request) {
		source := w.session(r.PathValue("id"))
		bridge := source != nil && source.unit.agent != nil && source.unit.agent.v2 != nil && source.unit.agent.v2.bridge != nil
		state, release, err := w.exportSession(r.PathValue("id"))
		defer release()
		if err != nil {
			workerAPIError(rw, err)
			return
		}
		counted := &exportResponseWriter{ResponseWriter: rw}
		if bridge {
			_ = writeBridgeExportReply(counted, state)
		} else {
			privateapi.Write(counted, ExportReply{State: state})
		}
		for old := w.metrics.exportHTTPPeakBytes.Load(); uint64(counted.bytes) > old; old = w.metrics.exportHTTPPeakBytes.Load() {
			if w.metrics.exportHTTPPeakBytes.CompareAndSwap(old, uint64(counted.bytes)) {
				break
			}
		}
	})
	mux.HandleFunc("POST /sessions/{id}/agent/control", func(rw http.ResponseWriter, r *http.Request) {
		var req agentv2.ControlMessage
		if !privateapi.Read(rw, r, &req) {
			return
		}
		receipt, err := w.AgentControl(r.Context(), r.PathValue("id"), req)
		if err != nil {
			workerAPIError(rw, err)
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		if !receipt.Checkpointed {
			rw.WriteHeader(http.StatusAccepted)
		}
		privateapi.Write(rw, receipt)
	})
	mux.HandleFunc("POST /sessions/{id}/keyframe", func(rw http.ResponseWriter, r *http.Request) {
		if err := w.RequestKeyframe(r.Context(), r.PathValue("id")); err != nil {
			privateapi.Error(rw, err, RemoteErrors)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /resume", func(rw http.ResponseWriter, r *http.Request) {
		var req ResumeRequest
		if !privateapi.Read(rw, r, &req) {
			return
		}
		id, err := w.ResumeSession(req.State, ResumeOptions{Kind: req.Kind, InputMayBeDuplicated: req.InputMayBeDuplicated, DuplicateWindows: req.DuplicateWindows, CallerSequenceReserve: req.CallerSequenceReserve, CheckpointAge: req.CheckpointAge, SnapshotAge: req.SnapshotAge, CheckpointStoredAt: req.CheckpointStoredAt, Context: r.Context(), Lease: req.Lease, SequenceMargin: req.SequenceMargin, SRTCPIndexMargin: req.SRTCPIndexMargin, RelayReplay: req.RelayReplay, RelayInputReplay: req.RelayInputReplay})
		if err != nil {
			log.Printf("resume failed kind=%s err=%s", privateapi.LogValue(string(req.Kind)), privateapi.LogValue(err.Error()))
			workerAPIError(rw, err)
			return
		}
		privateapi.Write(rw, ResumeReply{ID: id})
	})
	mux.HandleFunc("GET /status", func(rw http.ResponseWriter, r *http.Request) {
		status := w.StatusSnapshot()
		if id := r.URL.Query().Get("agent-session"); id != "" {
			var err error
			status.AgentSession, err = w.agentSessionStatus(id)
			if err != nil {
				workerAPIError(rw, err)
				return
			}
		}
		privateapi.Write(rw, status)
	})
	return w.guardIdleCommands(mux)
}

// SessionCount is a synchronized local observation used during process drain.
func (w *Worker) SessionCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.sessions)
}

// Agent errors can wrap more than one sentinel. Choose one code explicitly;
// map iteration must not turn an unknown version into a generic restore error.
func workerAPIError(rw http.ResponseWriter, err error) {
	if errors.Is(err, errDTLSCheckpointEpoch) {
		privateapi.Error(rw, ErrNotEstablished, map[string]error{"not_established": ErrNotEstablished})
		return
	}
	if errors.Is(err, privateapi.ErrUncertain) {
		privateapi.Error(rw, err, map[string]error{"uncertain": privateapi.ErrUncertain})
		return
	}
	if errors.Is(err, ErrExportIncompatible) {
		privateapi.Error(rw, err, map[string]error{"export_incompatible": ErrExportIncompatible})
		return
	}
	if errors.Is(err, ErrBridgeRevoked) {
		privateapi.Error(rw, err, map[string]error{"bridge_revoked": ErrBridgeRevoked})
		return
	}
	if errors.Is(err, ErrExportNotFlushed) {
		privateapi.Error(rw, err, map[string]error{"export_not_flushed": ErrExportNotFlushed})
		return
	}
	if errors.Is(err, ErrMoveBudget) {
		privateapi.Error(rw, err, map[string]error{"move_budget": ErrMoveBudget})
		return
	}
	for _, code := range []string{"agent_incompatible", "agent_version", "agent_oversize", "agent_save", "agent_restore"} {
		if sentinel := RemoteErrors[code]; errors.Is(err, sentinel) {
			privateapi.Error(rw, err, map[string]error{code: sentinel})
			return
		}
	}
	privateapi.Error(rw, err, RemoteErrors)
}

// exportResponseWriter observes the response body without retaining key material.
type exportResponseWriter struct {
	http.ResponseWriter
	bytes int
}

func (w *exportResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += n
	return n, err
}

// installedSessions copies at most the cap under the registry lock, then reads
// tenures under individual session locks. No registry lock spans a session lock
// or I/O. A concurrent close/adoption can race the observation; control must
// cross-check the store and must not treat absence as ownership authority.
func (w *Worker) installedSessions() (bool, []InstalledSession, bool) {
	w.mu.Lock()
	draining, truncated := w.draining, len(w.sessions) > SessionInventoryLimit
	sessions := make([]*session, 0, min(len(w.sessions), SessionInventoryLimit))
	for _, s := range w.sessions {
		if len(sessions) == SessionInventoryLimit {
			break
		}
		sessions = append(sessions, s)
	}
	w.mu.Unlock()
	inventory := make([]InstalledSession, 0, len(sessions))
	for _, s := range sessions {
		s.mu.Lock()
		lease := s.unit.lease
		fenced := s.fenced.Load()
		carrier := s.carrierInventoryLocked()
		s.mu.Unlock()
		if !fenced {
			inventory = append(inventory, InstalledSession{Carrier: carrier, ID: s.id, Owner: lease.Worker, Epoch: lease.Epoch})
		}
	}
	return draining, inventory, truncated
}
