package mediaworker

import (
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

// exportedTenure is a model-bridge call's last successful export from this
// worker (ADR 0021 "Cross-epoch replacement"). The export confirmed the
// revocation of its tenure's generation, so no adoption may open that
// tenure here again: a later ResumeSession at a lower epoch is refused, and
// one at the exported epoch is accepted only with these exact bytes. That
// one is the control plane's rollback after a failed transfer
// (pkg/controlplane/move_recovery.go): it resends the export at the source's
// unchanged lease. A delayed adoption of an older snapshot at the same
// epoch would otherwise reopen the revoked generation.
type exportedTenure struct {
	epoch  uint64
	digest [sha256.Size]byte
	at     time.Time
}

// rememberExport records sess's successful export. Each new export of the
// call replaces the record. Records whose call has no session here and
// whose lease has certainly expired since are dropped.
func (w *Worker) rememberExport(sess *session, state []byte) {
	sess.mu.Lock()
	model := sess.modelHostLocked() != nil
	epoch := sess.unit.lease.Epoch
	sess.mu.Unlock()
	if !model || w.cfg.Relay == nil {
		return
	}
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.exported == nil {
		w.exported = make(map[string]exportedTenure)
	}
	for id, t := range w.exported {
		if w.sessions[id] == nil && now.Sub(t.at) > w.exportedTenureRetention() {
			delete(w.exported, id)
		}
	}
	w.exported[sess.id] = exportedTenure{epoch: epoch, digest: sha256.Sum256(state), at: now}
}

// exportedTenureRetention: after a successful export nothing on this worker
// renews the exported lease, so by then it has expired (lease loss), even
// with a renewal that was still in flight at the export.
func (w *Worker) exportedTenureRetention() time.Duration {
	return 2*w.cfg.Relay.LeaseTTL + 2*ownershipTimeout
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

// observeOwner drops the export record once the store shows that its lease
// is gone: another owner or a higher epoch.
func (w *Worker) observeOwner(current sessionstore.Lease) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t, ok := w.exported[current.SessionID]; ok && (current.Worker != w.OwnerID() || current.Epoch > t.epoch) {
		delete(w.exported, current.SessionID)
	}
}
