package workerprobe

import (
	"errors"
	"net/netip"
)

// VideoFaults turn off parts of the agent video tap for negative controls
// (ADR 0019). A tap reads them when its tenure starts.
type VideoFaults struct {
	NoAgentWait  bool // never send agent-wait keyframe requests
	NoContinuity bool // ignore RTP sequence and PictureID gaps between frames
	// NoDuplicateWindows delivers video inside the resume notice's duplicate
	// windows, which the tap otherwise ignores.
	NoDuplicateWindows bool
}

// SetVideoFaults sets a registered worker's video faults. It is an opt-in
// test seam only.
func SetVideoFaults(addr netip.AddrPort, faults VideoFaults) error {
	registry.Lock()
	defer registry.Unlock()
	w := registry.workers[addr]
	if w == nil {
		return errors.New("workerprobe: no video fault probe")
	}
	w.videoFaults = faults
	return nil
}

// VideoFaultsFor returns a worker's video faults; none outside a test scope.
func VideoFaultsFor(addr netip.AddrPort) VideoFaults {
	if !enabled.Load() {
		return VideoFaults{}
	}
	registry.Lock()
	defer registry.Unlock()
	if w := registry.workers[addr]; w != nil {
		return w.videoFaults
	}
	return VideoFaults{}
}
