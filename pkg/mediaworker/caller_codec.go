package mediaworker

import (
	"regexp"
	"slices"
	"strings"

	"github.com/relaishq/relais/internal/realtime"
)

// The caller-leg codec policy of a model bridge (ADR 0021 "Caller-leg codec
// policy"). A realtime model can see the caller's video only as H.264, and
// the worker never transcodes, so a call whose adapter declares H.264 answers
// the caller's H.264 when it is usable. Every other call answers VP8.

// modelVideoPolicy versions the selection rules in this file. Together with
// the adapter's name it is the policy identity saved with a selection.
const modelVideoPolicy = 1

// modelVideo is a call's H.264 selection, fixed when the call is created and
// saved in bridge state. A bridge call without one answers VP8 or no video.
// The value is immutable: copies of the bridge state share it.
type modelVideo struct {
	Policy      int    `json:"v"`
	PayloadType uint8  `json:"t"`
	Mode        int    `json:"m"` // packetization-mode
	Profile     string `json:"p"` // profile_idc and profile_iop, e.g. "42e0"
	Level       string `json:"l"` // the answered level_idc, e.g. "1f"
	Asymmetry   bool   `json:"a,omitempty"`
}

// reasonVideoCodecUnavailable is the bridge warning for a caller whose video
// has no usable H.264: the call keeps VP8 and the model gets no video.
const reasonVideoCodecUnavailable = "video_codec_unavailable"

// nackPLI is the feedback keyframe recovery needs.
const nackPLI = "nack pli"

// callerVideo is what a new call's model can take as caller video, from the
// Default registration. Nil answers VP8.
func (c AgentConfig) callerVideo() []realtime.VideoFormat {
	if c.Default == "" {
		return nil // new calls use Factory, whatever Registrations holds
	}
	if adapter := modelAdapters(c)[c.Default]; adapter != nil {
		return adapter.Registration.Model.Adapter.Capabilities().Video
	}
	return nil
}

// h264Codec matches the H.264 payloads that formats can take.
func h264Codec(formats []realtime.VideoFormat) codecSpec {
	return codecSpec{name: "H264", clockRate: 90000, feedback: supportedCodecs[mediaVideo].feedback,
		pick: func(c *codec) bool { return selectH264(c, formats) }}
}

// selectH264 decides whether an offered H.264 payload is usable: packetization
// mode 1, a profile in formats, and nack pli. It then fixes the selection and
// replaces the offered fmtp with the answer's. With level asymmetry allowed by
// the caller the answer states the level the model can receive; otherwise the
// answer cannot exceed the offered level (RFC 6184 section 8.2.2).
func selectH264(c *codec, formats []realtime.VideoFormat) bool {
	offered, ok := parseH264(c.fmtp)
	if !ok || offered.Mode != 1 || !slices.Contains(c.rtcpFeedback, nackPLI) {
		return false
	}
	i := slices.IndexFunc(formats, func(f realtime.VideoFormat) bool { return slices.Contains(f.Profiles, offered.Profile) })
	if i < 0 {
		return false
	}
	c.fmtp = ""
	level := formats[i].MaxLevel
	if offered.Asymmetry {
		c.fmtp = "level-asymmetry-allowed=1;"
	} else {
		level = min(level, offered.Level) // two lower-case hex digits
	}
	c.fmtp += "packetization-mode=1;profile-level-id=" + offered.Profile + level
	offered.Policy, offered.PayloadType, offered.Level = modelVideoPolicy, c.payloadType, level
	c.h264 = &offered
	return true
}

var profileLevelID = regexp.MustCompile(`^[0-9a-f]{6}$`)

// parseH264 reads the negotiated parameters of an H.264 fmtp value. An absent
// parameter has its RFC 6184 section 8.1 default. It reports false for a
// malformed value.
func parseH264(fmtp string) (modelVideo, bool) {
	params := map[string]string{}
	for part := range strings.SplitSeq(fmtp, ";") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		key, value, ok := strings.Cut(part, "=")
		key = strings.ToLower(key)
		if _, repeated := params[key]; !ok || repeated {
			return modelVideo{}, false
		}
		params[key] = strings.ToLower(value)
	}
	id, ok := params["profile-level-id"]
	if !ok {
		id = "42000a" // Baseline, level 1
	}
	asymmetry, ok := params["level-asymmetry-allowed"]
	if !profileLevelID.MatchString(id) || ok && asymmetry != "0" && asymmetry != "1" {
		return modelVideo{}, false
	}
	video := modelVideo{Profile: id[:4], Level: id[4:], Asymmetry: asymmetry == "1"}
	if params["packetization-mode"] == "1" {
		video.Mode = 1
	}
	return video, true
}

// h264 is the offer's H.264 selection, nil when its video answers VP8 or
// nothing.
func (o *remoteOffer) h264() *modelVideo {
	if video := o.accepted(mediaVideo); video != nil {
		return video.codec.h264
	}
	return nil
}

// fixCallerVideo saves a new call's selection in the bridge state, before
// anything answers the caller or can receive its media.
func (m *modelHost) fixCallerVideo(offer *remoteOffer) {
	m.state.Video = offer.h264()
	offersVideo := slices.ContainsFunc(offer.media, func(o *offeredMedia) bool {
		return o.kind == mediaVideo && o.desc.MediaName.Port.Value != 0
	})
	if len(m.caps.Video) > 0 && m.state.Video == nil && offersVideo {
		m.warning = reasonVideoCodecUnavailable
	}
}

// declared reports whether formats can have led to a restored selection under
// this policy version. Another policy identity cannot repeat the answer at an
// ICE restart, so its call is refused.
func (v *modelVideo) declared(formats []realtime.VideoFormat) bool {
	return v.Policy == modelVideoPolicy && slices.ContainsFunc(formats, func(f realtime.VideoFormat) bool {
		return v.Mode == f.PacketizationMode && slices.Contains(f.Profiles, v.Profile) &&
			(v.Level == f.MaxLevel || !v.Asymmetry && v.Level < f.MaxLevel)
	})
}

// h264Locked is the call's H.264 selection, nil for a VP8 call. The worker
// sends nothing on an H.264 call's video track, and none of its packets may
// reach a VP8 parser: no echo, no frame cache, no video tap. Callers hold mu.
func (s *session) h264Locked() *modelVideo {
	if m := s.modelHostLocked(); m != nil {
		return m.state.Video
	}
	return nil
}

// restartVideo is the saved selection an ICE restart must repeat, with the
// formats that produced it. A VP8 call restarts as VP8 even if the new offer
// makes H.264 usable.
func (s *session) restartVideo() (*modelVideo, []realtime.VideoFormat) {
	s.mu.Lock()
	defer s.mu.Unlock()
	saved := s.h264Locked()
	if saved == nil {
		return nil, nil
	}
	return saved, s.modelHostLocked().caps.Video
}
