package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/metrics"
)

type HeartbeatRequest struct {
	HTTPPort uint16         `json:"http_port,omitempty"`
	Instance string         `json:"instance,omitempty"`
	Address  netip.AddrPort `json:"address"`
	Token    string         `json:"token,omitempty"`
}
type HeartbeatReply struct {
	DeathCycle uint64 `json:"death_cycle,omitempty"`
	Token      string `json:"rejoin_token,omitempty"`
}

// remoteHeartbeat never accepts an ordinary heartbeat as a rejoin ACK.
// A token belongs to one registration and one death/recovery cycle. Recovery
// must settle first, then the worker must fence/drop before echoing the token.
func (p *Plane) remoteHeartbeat(ctx context.Context, name string, req HeartbeatRequest) (HeartbeatReply, error) {
	p.mu.Lock()
	worker := p.workers[name]
	waking := worker != nil && worker.observation.idle != nil
	link := worker != nil && p.workerUsesLink(name, worker.worker)
	if waking && !worker.observation.idle.Confirmed && worker.observation.idle.Target.Instance == req.Instance && worker.processInstanceLocked() == req.Instance && worker.addr == req.Address {
		// Retirement fences intake, not independent evidence of liveness.
		worker.observation.recordHeartbeat(time.Now())
	}
	if link && worker.retiring && !worker.observation.dead && worker.processInstanceLocked() == req.Instance {
		worker.observation.recordHeartbeat(time.Now()) // likewise for a function worker
	}
	p.mu.Unlock()
	if waking {
		return p.wakeHeartbeat(ctx, worker, req)
	}
	if !link {
		if err := p.observeHTTPInstance(ctx, name, req.Address, req.Instance, req.Token); err != nil {
			return HeartbeatReply{}, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.workers[name]
	coldLink := link && w == worker && !w.addr.IsValid() && req.Instance == w.processInstanceLocked()
	if w == nil || w.retiring || w.observation.idle != nil || !coldLink && w.addr != req.Address && w.previousAddr != req.Address {
		return HeartbeatReply{}, errors.New("controlplane: unknown worker heartbeat")
	}
	if link && (worker != w || req.Instance != "" && w.processInstanceLocked() != req.Instance) {
		return HeartbeatReply{}, ErrNotReady
	}
	if p.producerCoverage != nil && req.Instance == "" && (p.config.IdleQuietInterval > 0 || !p.workerUsesLink(name, w.worker)) {
		return HeartbeatReply{}, fmt.Errorf("%w: worker %q heartbeat requires instance identity", errProducerCoverage, name)
	}
	if w.observation.dead {
		w.lastContact = time.Now()
	}
	before := w.observation.knowledge()
	returned := w.observation.deathReturned
	reply, changed, err := w.observation.heartbeat(workerHeartbeat{remote: true, restart: p.restart != nil, token: req.Token}, time.Time{})
	reply.DeathCycle = w.observation.deathCycle
	if changed {
		p.loadVersion++
	}
	if after := w.observation.knowledge(); before.eligible != after.eligible || before.recoveryTarget != after.recoveryTarget || !returned && w.observation.deathReturned {
		p.observationChangedLocked()
	}
	return reply, err
}

// ProcessHandler serves WHIP and the private heartbeat API. Bind it only on
// a trusted network. Process workers authenticate before reporting liveness.
func (p *Plane) ProcessHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.ProcessHandler(p.metricSamples, append(metrics.CheckpointCollectors(), p.relayMetrics.collectors()...)...))
	mux.Handle("/", p.Handler())
	mux.HandleFunc("POST /private/workers/{name}/mark-draining", func(w http.ResponseWriter, r *http.Request) {
		if !p.authorizeWorker(w, r) {
			return
		}
		err := p.requireMutationReady()
		if err == nil {
			_, err = p.markDraining(r.PathValue("name"), true)
		}
		if err != nil {
			if errors.Is(err, ErrNotReady) {
				writeError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			privateapi.Write(w, privateapi.Failure{Code: "not_found", Message: err.Error()})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// Reset only draining on the settled dead registration. Keeping it dead
	// preserves the remote rejoin token handshake and fencing of old sessions.
	mux.HandleFunc("POST /private/workers/{name}/replace", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		p.mu.Lock()
		exists := p.workers[name] != nil
		p.mu.Unlock()
		if !exists {
			http.Error(w, "unknown worker", http.StatusNotFound)
			return
		}
		if err := p.resetRecoveredDrain(name); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		privateapi.Write(w, struct{}{})
	})
	mux.HandleFunc("POST /private/workers/{name}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if !p.authorizeWorker(w, r) {
			return
		}
		var req HeartbeatRequest
		if !privateapi.Read(w, r, &req) {
			return
		}
		name := r.PathValue("name")
		if p.dynamicWorkers && req.HTTPPort != 0 {
			if err := p.joinHTTPWorker(r.Context(), name, r.RemoteAddr, req); err != nil {
				privateapi.Error(w, err, nil)
				return
			}
		}
		reply, err := p.remoteHeartbeat(r.Context(), name, req)
		if err != nil {
			privateapi.Error(w, err, nil)
			return
		}
		privateapi.Write(w, reply)
	})
	return mux
}
