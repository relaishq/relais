package realtime

import (
	"regexp"
	"strings"
)

// H264Params are the negotiated parameters of an H.264 fmtp value.
type H264Params struct {
	Mode      int    // packetization-mode; 1, or 0 for every other value
	Profile   string // profile_idc and profile_iop, e.g. "42e0"
	Level     string // level_idc, e.g. "1f"
	Asymmetry bool
}

var profileLevelID = regexp.MustCompile(`^[0-9a-f]{6}$`)

// ParseH264 reads the negotiated parameters of an H.264 fmtp value. An absent
// parameter has its RFC 6184 section 8.1 default. It reports false for a
// malformed value.
func ParseH264(fmtp string) (H264Params, bool) {
	params := map[string]string{}
	for part := range strings.SplitSeq(fmtp, ";") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		key, value, ok := strings.Cut(part, "=")
		key = strings.ToLower(key)
		if _, repeated := params[key]; !ok || repeated {
			return H264Params{}, false
		}
		params[key] = strings.ToLower(value)
	}
	id, ok := params["profile-level-id"]
	if !ok {
		id = "42000a" // Baseline, level 1
	}
	asymmetry, ok := params["level-asymmetry-allowed"]
	if !profileLevelID.MatchString(id) || ok && asymmetry != "0" && asymmetry != "1" {
		return H264Params{}, false
	}
	parsed := H264Params{Profile: id[:4], Level: id[4:], Asymmetry: asymmetry == "1"}
	if params["packetization-mode"] == "1" {
		parsed.Mode = 1
	}
	return parsed, true
}
