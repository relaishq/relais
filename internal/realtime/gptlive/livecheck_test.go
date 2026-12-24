//go:build modellive

package gptlive

import (
	"slices"
	"testing"
)

// The report names the kinds of candidate and never an address.
func TestCandidatePaths(t *testing.T) {
	got := candidatePaths("v=0\r\na=candidate:1 1 udp 2130706431 203.0.113.5 443 typ host\r\n" +
		"a=candidate:2 1 tcp 1671430143 203.0.113.5 443 typ host tcptype passive\r\n" +
		"a=candidate:3 1 udp 1 203.0.113.9 3478 typ relay raddr 203.0.113.5 rport 5\r\n" +
		"a=candidate:4 1 udp 1 203.0.113.9 3479 typ relay raddr 203.0.113.5 rport 5\r\na=candidate:zq_canary 203.0.113.77\r\n")
	want := []string{"host tcp passive port 443", "host udp port 443", "relay udp port other", "unreadable"}
	if !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

// The report names known codecs and parsed H.264 parameters. No other text of
// the vendor's answer reaches it.
func TestVideoAnswer(t *testing.T) {
	const head = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"
	for sdp, want := range map[string]string{
		head + "m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n":                              "no video section",
		head + "m=video 0 UDP/TLS/RTP/SAVPF 102\r\n":                              "video section rejected",
		head + "m=video 9 UDP/TLS/RTP/SAVPF 102\r\na=inactive\r\na=zq_canary\r\n": "inactive; other codec",
		head + "m=video 9 UDP/TLS/RTP/SAVPF 102 103 104\r\na=recvonly\r\na=rtpmap:102 h264/90000\r\na=fmtp:102 packetization-mode=1;profile-level-id=640c1f;zq_canary=1\r\n" +
			"a=rtpmap:103 zq_canary/90000\r\na=fmtp:103 zq_canary\r\na=rtpmap:104 rtx/90000\r\n": "recvonly; H264 mode 1 profile 640c level 1f; other codec; rtx",
		"zq_canary": "answer does not parse",
	} {
		if got := videoAnswer(sdp); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
