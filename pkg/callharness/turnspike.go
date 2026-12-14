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
