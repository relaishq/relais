package mediaworker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// exportedTenure is a model-bridge call's last successful export from this
// worker (ADR 0021 "Exported tenure"). The export confirmed the revocation
// of its tenure's generation, so no adoption may open that tenure here
// again: a later ResumeSession at a lower epoch is refused, and one at the
// exported epoch is accepted only with these exact bytes. That one is the
// control plane's rollback after a failed transfer
// (pkg/controlplane/move_recovery.go): it resends the export at the source's
// unchanged lease. A delayed adoption of an older snapshot at the same
// epoch would otherwise reopen the revoked generation.
//
// A record goes only on evidence that its lease is gone: the store shows a
// higher epoch or no lease, or this worker adopted the call at a higher
// epoch. Store epochs strictly advance, so a higher epoch is the only
// ownership evidence that supersedes the record.
type exportedTenure struct {
	epoch  uint64
	digest [sha256.Size]byte
}

// callLock serializes a model-bridge call's adoption with its export on this
// worker (lockCall).
type callLock struct {
	mu   sync.Mutex
	refs int
}

// lockCall takes the call's lock and returns its release. A model-bridge
// adoption holds it from the exported-tenure check through persistence and
// registration; an export holds it from capture through recording the
// export and removing the session. So an adoption either finishes before
// the export, and the export then sees its session, or it starts after the
// export and sees the new record. w.mu is held only to find the lock, never
// across store I/O.
func (w *Worker) lockCall(id string) func() {
	w.mu.Lock()
	if w.callLocks == nil {
		w.callLocks = make(map[string]*callLock)
	}
	l := w.callLocks[id]
	if l == nil {
		l = &callLock{}
		w.callLocks[id] = l
	}
	l.refs++
	w.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		w.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(w.callLocks, id)
		}
		w.mu.Unlock()
	}
}

// rememberExport records a model-bridge call's successful export at epoch,
// replacing any earlier record, then checks the other records against the
// store in the background.
func (w *Worker) rememberExport(id string, epoch uint64, state []byte) {
	w.mu.Lock()
	if w.exported == nil {
		w.exported = make(map[string]exportedTenure)
	}
	w.exported[id] = exportedTenure{epoch: epoch, digest: sha256.Sum256(state)}
	start := !w.closed && !w.sweeping
	if start {
		w.sweeping = true
		w.running.Add(1)
	}
	w.mu.Unlock()
	if start {
		go func() { defer w.running.Done(); w.sweepExported() }()
	}
}

// admitExportedTenure refuses a resume that would reopen an exported tenure.
func (w *Worker) admitExportedTenure(id string, epoch uint64, state []byte) error {
	w.mu.Lock()
	t, ok := w.exported[id]
	w.mu.Unlock()
	if !ok || epoch > t.epoch || (epoch == t.epoch && sha256.Sum256(state) == t.digest) {
		return nil
	}
	return fmt.Errorf("%w: session %s was exported from this worker at epoch %d", ErrStaleTenure, id, t.epoch)
}

// observeOwner drops the call's record when the store, or a local adoption,
// shows a higher epoch than the record's.
func (w *Worker) observeOwner(id string, epoch uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t, ok := w.exported[id]; ok && epoch > t.epoch {
		delete(w.exported, id)
	}
}

// observeOwnerErr drops the record at epoch when the store holds no lease
// for the call: no adoption at that epoch can renew it.
func (w *Worker) observeOwnerErr(id string, epoch uint64, err error) {
	if !errors.Is(err, sessionstore.ErrNotFound) && !errors.Is(err, sessionstore.ErrEnded) {
		return // the read failed: no evidence
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if t, ok := w.exported[id]; ok && t.epoch == epoch {
		delete(w.exported, id)
	}
}

// sweepExported reads the lease of every recorded call without a session
// here and drops the records whose lease is gone. A record stays while the
// store still shows its epoch or the read fails. It runs until a pass finds
// nothing newly recorded.
func (w *Worker) sweepExported() {
	for {
		w.mu.Lock()
		pending := make(map[string]uint64)
		for id, t := range w.exported {
			if w.sessions[id] == nil {
				pending[id] = t.epoch
			}
		}
		if len(pending) == 0 || w.closed {
			w.sweeping = false
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
		for id, epoch := range pending {
			ctx, cancel := context.WithTimeout(context.Background(), ownershipTimeout)
			lease, err := w.cfg.Relay.Owners.Get(ctx, id)
			cancel()
			if err != nil {
				w.observeOwnerErr(id, epoch, err)
			} else {
				w.observeOwner(id, lease.Epoch)
			}
		}
		w.mu.Lock()
		done := true
		for id, t := range w.exported {
			if e, ok := pending[id]; w.sessions[id] == nil && (!ok || e != t.epoch) {
				done = false // recorded during this pass
				break
			}
		}
		if done {
			w.sweeping = false
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
	}
}
