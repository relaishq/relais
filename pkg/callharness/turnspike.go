//go:build turnspike

package callharness

import (
	"context"

	"github.com/pion/webrtc/v4"
)

// SpikeDialCold measures the only offered remote path. There is no competing
// direct candidate for Pion to wait for before nominating the carrier.
func (h *Harness) SpikeDialCold(ctx context.Context, opts CallOptions) (*Call, error) {
	return h.dial(ctx, opts, func(s *webrtc.SettingEngine) { s.SetRelayAcceptanceMinWait(0) })
}

// SpikeSelectedRelay waits at the same caller boundary used to start media
// confirmation: the answer is applied and ICE has selected its candidate.
func (c *Call) SpikeSelectedRelay(generation uint64, candidate string) bool {
	c.relayRestartMu.Lock()
	defer c.relayRestartMu.Unlock()
	return c.relayGeneration == generation && c.selectedRemoteAddr() == candidate
}
