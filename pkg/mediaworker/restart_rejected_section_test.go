package mediaworker

import (
	"net"
	"strings"
	"testing"

	"github.com/pion/sdp/v3"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// identityOf is the identity of an offer as a worker without H.264 stores it.
func identityOf(raw string) (string, error) {
	offer, err := parseOffer(raw)
	if err != nil {
		return "", ErrRestartMismatch
	}
	return restartIdentity(raw, offer)
}

// dataChannelOffers are the first offer and the ICE restart offer of a caller
// that also opens a data channel. The changes between them (port 0, no MID in
// BUNDLE) were captured from the Chrome relay-change test, 2026-12.
func dataChannelOffers() (first, restart string) {
	first = strings.Replace(testOffer(testOfferAttrs{audio: []string{"a=ssrc:123 cname:caller"}, video: []string{"a=ssrc:456 cname:caller"}}), "BUNDLE 0 1", "BUNDLE 0 1 2", 1) +
		strings.Join(append([]string{"m=application 9 UDP/DTLS/SCTP webrtc-datachannel"}, testMediaTransport("2")...), "\r\n") +
		"\r\na=sctp-port:5000\r\na=max-message-size:262144\r\n"
	restart = strings.NewReplacer("BUNDLE 0 1 2", "BUNDLE 0 1", "m=application 9", "m=application 0",
		testCallerUfrag, "newufrag", testCallerPwd, "newpasswordnewpasswordnewpassword").Replace(first)
	return first, restart
}

func TestRestartIdentityCoversOnlyAcceptedSections(t *testing.T) {
	first, restart := dataChannelOffers()
	h264 := func(raw string) string { return strings.ReplaceAll(raw, "VP8/90000", "H264/90000") }
	for _, tc := range []struct {
		name, first, restart string
		accepted             bool
	}{
		{"data channel rejected again", first, restart, true},
		{"data channel offered again", first, first, true},
		{"video codec rejected", h264(first), strings.NewReplacer("BUNDLE 0 1", "BUNDLE 0", "m=video 9", "m=video 0").Replace(h264(restart)), true},
		{"accepted audio removed", first, strings.NewReplacer("BUNDLE 0 1", "BUNDLE 1", "m=audio 9", "m=audio 0").Replace(restart), false},
		{"accepted video removed", first, strings.NewReplacer("BUNDLE 0 1", "BUNDLE 0", "m=video 9", "m=video 0").Replace(restart), false},
		{"rejected video becomes usable", h264(first), restart, false},
		{"accepted video changes", first, strings.ReplaceAll(restart, "a=ssrc:456", "a=ssrc:457"), false},
		{"rejected section in its own group", strings.Replace(first, "BUNDLE 0 1 2", "BUNDLE 0 1\r\na=group:BUNDLE 2", 1), restart, true},
		{"accepted order changes", first, strings.ReplaceAll(restart, "BUNDLE 0 1", "BUNDLE 1 0"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := identityOf(tc.first)
			require.NoError(t, err)
			got, err := identityOf(tc.restart)
			require.NoError(t, err)
			require.Equal(t, tc.accepted, want == got)
		})
	}
}

func TestRestartSessionWithDataChannelOffer(t *testing.T) {
	first, restart := dataChannelOffers()
	for _, tc := range []struct {
		name     string
		restart  string
		v070     bool // the call was admitted by a worker up to v0.7.0
		accepted bool
	}{
		{"chrome", restart, false, true},
		{"accepted section removed", strings.NewReplacer("BUNDLE 0 1", "BUNDLE 0", "m=video 9", "m=video 0").Replace(restart), false, false},
		{"v0.7.0 call repeats its offer", first, true, true},
		{"v0.7.0 call changes media", strings.ReplaceAll(first, "a=ssrc:123", "a=ssrc:124"), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, store := t.Context(), sessionstore.NewMemory()
			var slots []RelaySlot
			for _, id := range []string{"r1", "r2"} {
				addr := listenTestUDP(t).LocalAddr().(*net.UDPAddr).AddrPort()
				slots = append(slots, RelaySlot{ID: id, Leg: addr, Public: addr})
			}
			w, err := New(Config{Name: "worker", Relay: &RelayConfig{Owners: store, Addr: slots[0].Leg, PublicAddr: slots[0].Public}})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, w.Close()) })
			require.NoError(t, w.ConfigureRelays(ctx, relayEnrollment(slots, 1)))
			id, _, err := w.CreateSession(ctx, first)
			require.NoError(t, err)
			if tc.v070 {
				s := w.session(id)
				s.mu.Lock()
				s.state.RestartIdentity, err = restartIdentity(first, nil)
				s.mu.Unlock()
				require.NoError(t, err)
			}
			lease, from, err := store.RelayOwner(ctx, id)
			require.NoError(t, err)
			pending := from
			pending.Pending = "r2"
			require.NoError(t, store.CASRelay(ctx, lease, from, pending))

			answer, err := w.RestartSession(ctx, id, RestartRequest{Offer: tc.restart, Generation: 1, Slot: "r2"})
			if !tc.accepted {
				require.ErrorIs(t, err, ErrRestartMismatch)
				return
			}
			require.NoError(t, err)
			require.Equal(t, map[string]bool{"audio": true, "video": true, "application": false}, acceptedMedia(t, answer))
			var desc sdp.SessionDescription
			require.NoError(t, desc.UnmarshalString(answer))
			group, _ := desc.Attribute(sdp.AttrKeyGroup)
			require.Equal(t, "BUNDLE 0 1", group)

			// A retry gets the same answer. One with another section does not:
			// the answer would lack a section.
			again, err := w.RestartSession(ctx, id, RestartRequest{Offer: tc.restart, Generation: 1, Slot: "r2"})
			require.NoError(t, err)
			require.Equal(t, answer, again)
			more := tc.restart + "m=application 0 UDP/DTLS/SCTP webrtc-datachannel\r\nc=IN IP4 0.0.0.0\r\na=mid:3\r\n"
			_, err = w.RestartSession(ctx, id, RestartRequest{Offer: more, Generation: 1, Slot: "r2"})
			require.ErrorIs(t, err, ErrRestartMismatch)
		})
	}
}
