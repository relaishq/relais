package agent

import (
	"image"
	"math"
	"time"
)

// VideoInput delivers a decoded picture of the caller's video (ADR 0019). The
// host decodes every frame off the media path and delivers at most Rate
// pictures per second, each the newest decoded picture at dispatch time. The
// actor takes a VideoInput only when no AudioInput is waiting.
//
// Handle alone has a 20 ms deadline for VideoInput; Save and admission keep
// the full callback deadline. As for AudioInput, a Handle deadline outside
// Save is quarantined and restored, and the frame is dropped (Skipped reason
// "callback"); the call continues. A frame whose saved state admission
// refuses is restored and dropped the same way, and so is a frame with one late
// Save. Handle errors, Save failures and a second late Save in a row stay
// terminal.
//
// The host never delivers a frame twice, including across moves and
// takeovers, and persists nothing about video. Keep anything worth
// remembering in agent state. Do vision work in tasks, not in Handle.
const VideoInput EventKind = "video_input"

// Skipped-frame reasons. Each frame the host's video tap finishes is either
// delivered or counted under exactly one reason.
const (
	SkipRate        = "rate"         // decoded before the next delivery was due
	SkipReplaced    = "replaced"     // a newer picture replaced it in the mailbox
	SkipStarved     = "starved"      // replaced after waiting longer than 1/Rate
	SkipWaiting     = "waiting"      // discarded while waiting for a keyframe
	SkipBroken      = "broken"       // incomplete, or it broke frame continuity
	SkipOverload    = "overload"     // the decode queue was full
	SkipDecodeError = "decode_error" // the decoder refused it
	SkipTooLarge    = "too_large"    // above MaxPixels; skipped until a keyframe that fits
	SkipDecodePanic = "decode_panic" // the decoder panicked; video input ends for the call
	SkipReplay      = "replay"       // relay replay inside a resume duplicate window
	SkipCallback    = "callback"     // Handle or Save passed its deadline, or admission refused the state
	SkipFence       = "fence"        // still queued when an export fence or close stopped the session
	SkipDisabled    = "disabled"     // arrived after video input ended for the call
)

// VideoTrack names the track a frame came from.
type VideoTrack struct {
	Kind string // "video"
	SSRC uint32
}

// VideoFrame is one delivered picture and its identity.
type VideoFrame struct {
	Track VideoTrack
	// Index is the caller's inbound SRTP index of the frame's last packet.
	Index uint64
	// Timestamp is the source RTP timestamp (90 kHz).
	Timestamp uint32
	// Picture is an owned 4:2:0 copy of the decoded frame.
	Picture        *image.YCbCr
	Keyframe       bool
	FirstAfterWait bool      // first delivery after a keyframe wait
	ArrivedAt      time.Time // last packet authenticated, worker clock
	// Skipped counts, by reason, the frames since the previous delivery in this
	// tenure that were not delivered. The host owns it; it resets at adoption.
	Skipped map[string]uint64
}

// VideoInputConfig declares that an agent receives decoded caller video.
type VideoInputConfig struct {
	// Rate is the most pictures per second the host delivers. Zero means the
	// host default, 1. The operator's ceiling (default 5) caps it.
	Rate float64
}

// DefaultVideoRate is the delivery rate when VideoInputConfig.Rate is zero.
const DefaultVideoRate = 1.0

// Valid reports whether Rate is zero or a finite positive rate.
func (c VideoInputConfig) Valid() bool {
	return c.Rate == 0 || (c.Rate > 0 && !math.IsInf(c.Rate, 0))
}

// Effective resolves the declared rate under the operator's ceiling.
func (c VideoInputConfig) Effective(ceiling float64) float64 {
	rate := c.Rate
	if rate == 0 {
		rate = DefaultVideoRate
	}
	return min(rate, ceiling)
}
