package mediaworker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// IdleWorkerTarget identifies one registration in one advisory idle proposal.
type IdleWorkerTarget struct {
	Generation   string         `json:"generation"`
	Sequence     uint64         `json:"sequence"`
	Name         string         `json:"name"`
	Instance     string         `json:"instance"`
	Address      netip.AddrPort `json:"address"`
	LinkSequence uint64         `json:"link_sequence,omitempty"`
	DeathCycle   uint64         `json:"death_cycle"`
}

// IdleWorkerRecord retains the intake fence across a controller restart.
type IdleWorkerRecord struct {
	Target    IdleWorkerTarget `json:"target"`
	Confirmed bool             `json:"confirmed"`
}

func (r IdleWorkerRecord) Bytes() json.RawMessage { b, _ := json.Marshal(r); return b }

type IdleWorkerCommand struct {
	Target    IdleWorkerTarget          `json:"target"`
	Authority sessionstore.ControlLease `json:"authority"`
	Close     bool                      `json:"close,omitempty"`
}

// IdleExit closes when control acknowledges the receipt or the reply window expires.
func (w *Worker) IdleExit() <-chan struct{} { return w.idleExit }

// ObserveControlCycle records the cycle returned by the authenticated heartbeat.
func (w *Worker) ObserveControlCycle(cycle uint64) { w.controlCycle.Store(cycle) }

func (w *Worker) idleCommand(ctx context.Context, cmd IdleWorkerCommand) error {
	w.commandMu.Lock()
	defer w.commandMu.Unlock()
	target := cmd.Target
	if !w.cfg.StoreProfile || target.Instance != w.instance || target.Address != w.LocalAddr() || target.Name == "" || target.Generation == "" || target.Sequence == 0 {
		return ErrStaleTenure
	}
	if w.idleTarget != nil {
		if *w.idleTarget != target {
			return ErrStaleTenure
		}
		if cmd.Close {
			w.idleExitOnce.Do(func() { close(w.idleExit) })
		}
		return nil
	}
	if cmd.Close || w.controlCycle.Load() != target.DeathCycle {
		return ErrStaleTenure
	}
	gate, ok := w.cfg.Relay.Owners.(sessionstore.WorkerIdleStore)
	if !ok {
		return ErrControlAdmission
	}
	obs := sessionstore.IdleObservation{Generation: target.Generation, Sequence: target.Sequence, Proposed: true}
	record := IdleWorkerRecord{Target: target}.Bytes()
	if err := gate.SwapWorkerIdle(ctx, cmd.Authority, obs, target.Name, record, record); err != nil {
		return err
	}
	// Every command that entered before this writer has returned, including
	// create handlers that settle their store operation after a client timeout.
	w.mu.Lock()
	if len(w.sessions) != 0 || w.closed {
		w.mu.Unlock()
		return errors.New("mediaworker: idle retirement requires an empty running worker")
	}
	w.draining = true
	w.mu.Unlock()
	err := w.Close()
	if closeResources := w.cfg.CloseIdleResources; closeResources != nil {
		err = errors.Join(err, closeResources())
	}
	if err != nil {
		w.idleExitOnce.Do(func() { close(w.idleExit) })
		return err
	}
	w.idleTarget = &target
	// A lost reply cannot keep a quiesced process reconnecting indefinitely.
	time.AfterFunc(privateapi.Timeout, func() { w.idleExitOnce.Do(func() { close(w.idleExit) }) })
	return nil
}

func (w *Worker) guardIdleCommands(next http.Handler) http.Handler {
	if !w.cfg.StoreProfile {
		return next
	}
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/idle-retirement" {
			w.commandMu.RLock()
			defer w.commandMu.RUnlock()
			if w.idleTarget != nil && r.Method != http.MethodGet {
				workerAPIError(rw, ErrDraining)
				return
			}
		}
		next.ServeHTTP(rw, r)
	})
}
