//go:build modellive

package gptlive

import "testing"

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
