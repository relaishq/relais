package realtime

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// ErrInvalidCapabilities reports a malformed declaration that is not a codec
// mismatch, such as a missing Close command.
var ErrInvalidCapabilities = errors.New("realtime: invalid adapter capabilities")

var (
	h264Profile = regexp.MustCompile(`^[0-9a-f]{4}$`)
	h264Level   = regexp.MustCompile(`^[0-9a-f]{2}$`)
)

// ValidateCapabilities runs at worker startup, never mid-call. v1 has no codec
// plug-in: an adapter that declares PCM, G.711 or image input fails with a
// codec_unsupported *Failure, so the worker refuses the registration.
func ValidateCapabilities(c Capabilities) error {
	for _, side := range []struct {
		name string
		f    AudioFormat
	}{{"input", c.Input}, {"output", c.Output}} {
		if side.f.Encoding != EncodingOpus {
			return NewFailure(ReasonCodecUnsupported, side.name+"_not_opus")
		}
		if side.f.Framing != FramingRTP && side.f.Framing != FramingRaw {
			return fmt.Errorf("%w: %s framing", ErrInvalidCapabilities, side.name)
		}
		if side.f.Channels != 1 && side.f.Channels != 2 {
			return fmt.Errorf("%w: %s channels", ErrInvalidCapabilities, side.name)
		}
		for _, d := range side.f.Durations {
			if !validOpusDuration(d) {
				return fmt.Errorf("%w: %s packet duration", ErrInvalidCapabilities, side.name)
			}
		}
	}
	for _, v := range c.Video {
		if v.Encoding != EncodingH264 || v.PacketizationMode != 1 {
			return NewFailure(ReasonCodecUnsupported, "video_not_h264_mode1")
		}
		if len(v.Profiles) == 0 || !h264Level.MatchString(v.MaxLevel) {
			return fmt.Errorf("%w: video profile or level", ErrInvalidCapabilities)
		}
		for _, p := range v.Profiles {
			if !h264Profile.MatchString(p) {
				return fmt.Errorf("%w: video profile", ErrInvalidCapabilities)
			}
		}
	}
	if !slices.Contains(c.Commands, CommandClose) {
		return fmt.Errorf("%w: Close command is required", ErrInvalidCapabilities)
	}
	for _, k := range c.Commands {
		if k != CommandClose && k != CommandTextAppend {
			return fmt.Errorf("%w: unknown command", ErrInvalidCapabilities)
		}
	}
	if c.History.MaxItems < 0 || c.History.MaxBytes < 0 {
		return fmt.Errorf("%w: history limits", ErrInvalidCapabilities)
	}
	return nil
}

// Opus packets carry 2.5, 5, 10, 20, 40 or 60 ms frames, up to 120 ms per
// packet (RFC 6716 section 3.2.5).
func validOpusDuration(d time.Duration) bool {
	return d > 0 && d <= 120*time.Millisecond && d%(2500*time.Microsecond) == 0
}
