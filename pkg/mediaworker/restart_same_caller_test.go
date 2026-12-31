package mediaworker

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/relaishq/relais/internal/realtime"
)

// browserOffer reads an offer captured from a real browser on a GitHub runner,
// 2026-12-31. Between the first offer and the restart, the page applied an
// answer with only the named video codec. Candidates and local addresses are
// left out.
func browserOffer(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/browser-offers/" + name + ".sdp")
	require.NoError(t, err)
	return strings.ReplaceAll(string(raw), "\n", "\r\n")
}

// Browsers change parts of an offer that the worker does not use (#808):
// Firefox moves the answered codec first. In Safari, the SDP of createOffer has
// no H.265 and AV1 parameters, but localDescription has them. The Safari pair
// is a page that first sent the former and then the latter.
func TestRestartAcceptsBrowserOffers(t *testing.T) {
	h264 := h264ModelCaps()
	for name, caps := range map[string]*realtime.Capabilities{"safari-27.2-vp8": nil, "firefox-162-h264": &h264} {
		t.Run(name, func(t *testing.T) {
			first, again := browserOffer(t, name+"-first"), browserOffer(t, name+"-restart")
			before, err := identityOf(first)
			require.NoError(t, err)
			after, err := identityOf(again)
			require.NoError(t, err)
			require.NotEqual(t, before, after, "workers up to v0.10.0 refuse this restart")

			answer, restart := codecRestart(t, caps, first)
			reply, err := restart(again)
			require.NoError(t, err)
			require.Equal(t, answer, reply.Answer)
		})
	}
}

func TestSameCallerPinsWhatTheWorkerUses(t *testing.T) {
	base := testOffer(testOfferAttrs{audio: []string{"a=ssrc:123 cname:caller"}, video: []string{"a=ssrc:456 cname:caller"}})
	base = strings.Replace(base, "SAVPF 96\r\n", "SAVPF 96 97\r\n", 1)
	replace := func(pairs ...string) string {
		out := strings.NewReplacer(pairs...).Replace(base)
		require.NotEqual(t, base, out)
		return out
	}
	for _, tc := range []struct {
		name, offer string
		same        bool
	}{
		{"unchanged", base, true},
		{"other codec first", replace("SAVPF 96 97", "SAVPF 97 96"), true},
		{"parameters of another codec", base + "a=fmtp:97 apt=96\r\n", true},
		{"SSRC", replace("a=ssrc:123 ", "a=ssrc:124 "), true},
		{"certificate", replace("AB:", "CD:"), false},
		{"certificate hash", replace("a=fingerprint:sha-256", "a=fingerprint:sha-512"), false},
		{"payload type", replace("SAVPF 96 97", "SAVPF 98 97", ":96 ", ":98 "), false},
		{"MID", replace("a=mid:1", "a=mid:2", "BUNDLE 0 1", "BUNDLE 0 2"), false},
		{"video removed", replace("m=video 9", "m=video 0", "BUNDLE 0 1", "BUNDLE 0"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := codecWorker(t, nil)
			id, _, err := w.CreateSession(t.Context(), base)
			require.NoError(t, err)
			offer, err := parseOffer(tc.offer)
			require.NoError(t, err)
			s := w.session(id)
			s.mu.Lock()
			defer s.mu.Unlock()
			require.Equal(t, tc.same, s.state.sameCaller(offer))
		})
	}

	t.Run("video added", func(t *testing.T) {
		w := codecWorker(t, nil)
		id, _, err := w.CreateSession(t.Context(), replace("m=video 9", "m=video 0", "BUNDLE 0 1", "BUNDLE 0"))
		require.NoError(t, err)
		offer, err := parseOffer(base)
		require.NoError(t, err)
		s := w.session(id)
		s.mu.Lock()
		defer s.mu.Unlock()
		require.False(t, s.state.sameCaller(offer))
	})
}
