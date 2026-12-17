//go:build turnspike

package sessionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"time"
)

// Local prototype only. Compare the control epoch, worker tenure, assignment
// and previous carrier row in one memory-store critical section.
func (m *Memory) SpikeCASCarrier(ctx context.Context, guard ControlLease, id string, owner netip.AddrPort, epoch, generation uint64, at RelayAssignment, previous, next json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lease := m.leases[id]
	if !m.holdsControl(guard) || lease.Worker != owner || lease.Epoch != epoch || !time.Now().Before(lease.ExpiresAt) {
		return ErrLeaseLost
	}
	key := "turnspike:" + id
	if m.relayAssignments[id] != at || (generation != at.Generation && (at.Pending == "" || generation != at.Generation+1)) || !bytes.Equal(previous, m.controlRecords[key]) {
		return ErrRelayConflict
	}
	if !recordValid(key, next, maxControlKeyBytes) || m.controlRecords[key] == nil && len(m.controlRecords) >= MaxControlRecords {
		return ErrControlLimit
	}
	if m.controlRecords == nil {
		m.controlRecords = map[string]json.RawMessage{}
	}
	m.controlRecords[key] = bytes.Clone(next)
	return nil
}
