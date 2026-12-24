package callharness

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
)

// callerH264 is 5 s of pre-encoded H.264 (constrained baseline level 3.1,
// 320x240, 30 fps, about 160 kb/s, one slice per picture, SPS and PPS in
// band). Its only keyframe is its first picture, so within the file a
// keyframe comes only when the caller answers a PLI or FIR. It was generated
// with ffmpeg 7.1.1 and its libx264:
//
//	ffmpeg -f lavfi -i "testsrc2=size=320x240:rate=30:duration=5" \
//	  -pix_fmt yuv420p -c:v libx264 -profile:v baseline -level 3.1 \
//	  -preset veryfast -tune zerolatency -b:v 160k -maxrate 160k -bufsize 320k \
//	  -g 100000 -keyint_min 100000 -sc_threshold 0 -threads 1 \
//	  -bsf:v "filter_units=remove_types=6" \
//	  -map_metadata -1 -fflags +bitexact -flags:v +bitexact \
//	  -f h264 testdata/caller-video.h264
//
//go:embed testdata/caller-video.h264
var callerH264 []byte

const h264FrameDuration = time.Second / 30

// h264Capability is Pion's own constrained baseline entry, which the
// browser-like offer has.
var h264Capability = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
	SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"}

// sendH264 plays the H.264 fixture as sendVideo plays VP8: a keyframe request
// is answered on the next tick, by starting the file again.
func (c *Call) sendH264(ctx context.Context, end time.Time) error {
	units := realtimetest.H264Units(callerH264)
	return c.playH264(ctx, end, func() [][]byte { return units })
}

// playH264 is sendH264 for the access units clip returns on each tick. A new
// clip starts from its first unit, a keyframe.
func (c *Call) playH264(ctx context.Context, end time.Time, clip func() [][]byte) error {
	units := clip()
	ticker := time.NewTicker(h264FrameDuration)
	defer ticker.Stop()
	for next := 0; time.Now().Before(end); next++ {
		current := clip()
		if c.keyframeWanted.Swap(nil) != nil || &current[0] != &units[0] {
			units, next = current, 0
		}
		position := next % len(units)
		restarts := c.iceRestarts.Load()
		if err := c.video.WriteSample(media.Sample{Data: units[position], Duration: h264FrameDuration}); err == nil {
			c.rec.sent(kindVideo, position == 0)
		} else if !c.restartRaced(err, restarts) {
			return fmt.Errorf("callharness: send H.264: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}
