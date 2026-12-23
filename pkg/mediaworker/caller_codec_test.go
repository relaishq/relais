package mediaworker

// ADR 0021 slice 3: the caller-leg codec policy. The golden VP8 answers and
// the VP8 restart rule were recorded on the code before this slice, where
// every call answered VP8.

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/componentcodec"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/relaytrace"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

// h264ModelCaps is a model adapter that takes constrained baseline up to
// level 3.1.
func h264ModelCaps() realtime.Capabilities {
	caps := opusModelCaps()
	caps.Video = []realtime.VideoFormat{{Encoding: realtime.EncodingH264, PacketizationMode: 1, Profiles: []string{"42e0"}, MaxLevel: "1f"}}
	return caps
}

// chromeVideoOffer is testOffer with a Chrome-shaped video m-line: VP8, then
// H.264 variants with their fmtp and feedback, each with RTX, then VP9.
func chromeVideoOffer() string {
	video := []string{"a=rtcp-fb:96 goog-remb", "a=rtcp-fb:96 transport-cc", "a=rtcp-fb:96 ccm fir", "a=rtcp-fb:96 nack", "a=rtpmap:97 rtx/90000", "a=fmtp:97 apt=96"}
	h264 := func(pt, rtx, mode, profile string) {
		video = append(video, "a=rtpmap:"+pt+" H264/90000", "a=rtcp-fb:"+pt+" goog-remb", "a=rtcp-fb:"+pt+" transport-cc", "a=rtcp-fb:"+pt+" ccm fir", "a=rtcp-fb:"+pt+" nack", "a=rtcp-fb:"+pt+" nack pli",
			"a=fmtp:"+pt+" level-asymmetry-allowed=1;packetization-mode="+mode+";profile-level-id="+profile, "a=rtpmap:"+rtx+" rtx/90000", "a=fmtp:"+rtx+" apt="+pt)
	}
	h264("103", "104", "1", "42001f")
	h264("107", "108", "0", "42001f")
	h264("109", "114", "1", "42e01f")
	h264("115", "116", "0", "42e01f")
	h264("117", "118", "1", "4d001f")
	video = append(video, "a=rtpmap:98 VP9/90000", "a=rtcp-fb:98 nack pli", "a=fmtp:98 profile-id=0")
	offer := testOffer(testOfferAttrs{audio: []string{"a=rtcp-fb:111 transport-cc", "a=fmtp:111 minptime=10;useinbandfec=1"}, video: video})
	return strings.Replace(offer, "SAVPF 96\r\n", "SAVPF 96 97 103 104 107 108 109 114 115 116 117 118 98\r\n", 1)
}

// answerSecrets are the parts of an answer that are random per session.
var answerSecrets = regexp.MustCompile(`(?m)^(o=- )\d+ \d+|(a=ice-ufrag:|a=ice-pwd:|a=fingerprint:sha-256 |a=ssrc:)[^\s]+`)

func normalAnswer(answer string) string {
	return strings.ReplaceAll(answerSecrets.ReplaceAllString(answer, "$1$2*"), "\r\n", "\n")
}

const goldenAudioAnswer = `m=audio 9 UDP/TLS/RTP/SAVPF 111
c=IN IP4 127.0.0.1
a=mid:0
a=ice-ufrag:*
a=ice-pwd:*
a=fingerprint:sha-256 *
a=setup:passive
a=rtcp-mux
a=sendrecv
a=rtpmap:111 opus/48000/2
a=fmtp:111 minptime=10;useinbandfec=1
a=msid:relais-echo audio
a=ssrc:* cname:relais-echo
a=ssrc:* msid:relais-echo audio
a=candidate:1 1 udp 2130706431 127.0.0.1 9 typ host
a=end-of-candidates
`

func goldenVideoAnswer(pt, codec string) string {
	return `m=video 9 UDP/TLS/RTP/SAVPF ` + pt + `
c=IN IP4 127.0.0.1
a=mid:1
a=ice-ufrag:*
a=ice-pwd:*
a=fingerprint:sha-256 *
a=setup:passive
a=rtcp-mux
a=sendrecv
` + codec + `a=msid:relais-echo video
a=ssrc:* cname:relais-echo
a=ssrc:* msid:relais-echo video
`
}

func goldenAnswer(bundle, video string) string {
	return "v=0\no=- * IN IP4 0.0.0.0\ns=-\nt=0 0\na=ice-lite\na=group:BUNDLE " + bundle + "\n" + goldenAudioAnswer + video
}

var goldenVP8Answer = goldenAnswer("0 1", goldenVideoAnswer("96", "a=rtpmap:96 VP8/90000\na=rtcp-fb:96 nack pli\na=rtcp-fb:96 ccm fir\n"))

// codecWorker runs a relayed worker whose new calls use a model bridge with
// caps; nil caps is a worker without a model bridge. The registration also
// declares a video tap, which workerapp refuses, so that tests can see H.264
// stay away from it.
func codecWorker(t *testing.T, caps *realtime.Capabilities) *Worker {
	t.Helper()
	cfg := modelWorkerConfig(AgentConfig{})
	cfg.Name = "worker"
	if caps != nil {
		f := agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Video: &agent.VideoInputConfig{Rate: 1}, Model: &agenthost.ModelBridge{Adapter: newScriptAdapter(*caps)}})
		cfg.Agent = AgentConfig{Default: "model/v1", Registrations: map[string]legacy.Factory{"model/v1": f}}
	}
	w, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	return w
}

// The VP8 answer is unchanged, byte for byte: for every worker without a
// model bridge, for a model bridge whose adapter takes no video, and for one
// whose adapter takes H.264 when the caller's H.264 is not usable.
func TestVP8GoldenAnswers(t *testing.T) {
	audioOnly, h264 := opusModelCaps(), h264ModelCaps()
	chrome := chromeVideoOffer()
	replace := func(pairs ...string) string {
		out := chrome
		for i := 0; i < len(pairs); i += 2 {
			next := strings.ReplaceAll(out, pairs[i], pairs[i+1])
			require.NotEqual(t, out, next, "the mutation must change the offer")
			out = next
		}
		return out
	}
	noVideo := goldenAnswer("0", "m=video 0 UDP/TLS/RTP/SAVPF 97\nc=IN IP4 0.0.0.0\na=mid:1\na=inactive\n")
	for _, tc := range []struct {
		name  string
		caps  *realtime.Capabilities
		offer string
		want  string
	}{
		{"echo", nil, chrome, goldenVP8Answer},
		{"echo without VP8", nil, replace("SAVPF 96 97", "SAVPF 97"), noVideo},
		{"bridge without video", &audioOnly, chrome, goldenVP8Answer},
		{"bridge without video or VP8", &audioOnly, replace("SAVPF 96 97", "SAVPF 97"), noVideo},
		{"no nack pli", &h264, replace("a=rtcp-fb:109 nack pli\r\n", ""), goldenVP8Answer},
		{"no packetization mode 1", &h264, replace("packetization-mode=1", "packetization-mode=0"), goldenVP8Answer},
		{"no listed profile", &h264, replace("42e01f", "64001f"), goldenVP8Answer},
		{"malformed fmtp", &h264, replace("42e01f", "42e0"), goldenVP8Answer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, answer, err := codecWorker(t, tc.caps).CreateSession(context.Background(), tc.offer)
			require.NoError(t, err)
			require.Equal(t, tc.want, normalAnswer(answer))
		})
	}
}

// codecRestart creates a call on a two-relay worker and returns a function
// that restarts ICE with another offer.
func codecRestart(t *testing.T, caps *realtime.Capabilities, offer string) (answer string, restart func(string) (RestartReply, error)) {
	t.Helper()
	ctx := context.Background()
	w := codecWorker(t, caps)
	first := RelaySlot{ID: "r1", Leg: w.cfg.Relay.Addr, Public: w.cfg.Relay.PublicAddr}
	second := RelaySlot{ID: "r2", Leg: listenTestUDP(t).LocalAddr().(*net.UDPAddr).AddrPort(), Public: netip.MustParseAddrPort("127.0.0.1:9")}
	require.NoError(t, w.ConfigureRelays(ctx, relayEnrollment([]RelaySlot{first, second}, 1)))
	id, answer, err := w.CreateSession(ctx, offer)
	require.NoError(t, err)
	store := w.cfg.Relay.Owners.(sessionstore.RelayAssignments)
	lease, from, err := store.RelayOwner(ctx, id)
	require.NoError(t, err)
	pending := from
	pending.Pending = second.ID
	require.NoError(t, store.CASRelay(ctx, lease, from, pending))
	return normalAnswer(answer), func(offer string) (RestartReply, error) {
		reply, err := w.RestartRelaySession(ctx, id, RestartRequest{Offer: offer, Generation: 1, Slot: second.ID})
		reply.Answer = normalAnswer(reply.Answer)
		return reply, err
	}
}

// A VP8 call's ICE restart repeats its answer. The restart identity strips
// rtcp-fb, so an offer that lost its feedback is accepted and answered
// without it.
func TestVP8RestartAnswers(t *testing.T) {
	audioOnly := opusModelCaps()
	for name, caps := range map[string]*realtime.Capabilities{"echo": nil, "bridge": &audioOnly} {
		t.Run(name, func(t *testing.T) {
			answer, restart := codecRestart(t, caps, chromeVideoOffer())
			require.Equal(t, goldenVP8Answer, answer)
			reply, err := restart(chromeVideoOffer())
			require.NoError(t, err)
			require.Equal(t, answer, reply.Answer)
		})
		t.Run(name+" without feedback", func(t *testing.T) {
			answer, restart := codecRestart(t, caps, chromeVideoOffer())
			reply, err := restart(strings.ReplaceAll(chromeVideoOffer(), "a=rtcp-fb:96 nack pli\r\n", ""))
			require.NoError(t, err)
			require.Equal(t, strings.ReplaceAll(answer, "a=rtcp-fb:96 nack pli\n", ""), reply.Answer)
		})
	}
}

// adoptionStore reports each component commit of one worker before it
// reaches the store.
type adoptionStore struct {
	*hostRecordingStore
	worker   atomic.Pointer[Worker]
	onCommit func(*Worker, sessionstore.Lease, v2Envelope)
}

func (s *adoptionStore) CommitComponents(ctx context.Context, lease sessionstore.Lease, c sessionstore.ComponentCommit) (sessionstore.ComponentTuple, error) {
	if w := s.worker.Load(); w != nil && w.OwnerID() == lease.Worker {
		value, _, err := componentcodec.UnmarshalTransport(c.Components.Transport)
		if err != nil {
			return sessionstore.ComponentTuple{}, err
		}
		var host v2Envelope
		if err := json.Unmarshal(value.Host, &host); err != nil {
			return sessionstore.ComponentTuple{}, err
		}
		s.onCommit(w, lease, host)
	}
	return s.hostRecordingStore.CommitComponents(ctx, lease, c)
}

// noReadCache fails the test on a cached replay's read: an H.264 call has no
// cached group, and a takeover would wait for the lookup.
type noReadCache struct {
	*framecache.Memory
	t *testing.T
}

func (c noReadCache) Current(ctx context.Context, session string, track framecache.Track) ([]framecache.Frame, error) {
	c.t.Error("the resumed H.264 call read the frame cache")
	return c.Memory.Current(ctx, session, track)
}

// resumeCodecRig moves or takes over the rig's call and returns the target
// and what its first commit, the last blocking step before adoption, saw:
// whether the session was registered (only a registered session gets
// packets) and the live bridge state that commit projected.
func resumeCodecRig(t *testing.T, o moveRigOptions, takeover bool) (rig *modelMoveRig, target *session, registered bool, state modelBridgeState) {
	t.Helper()
	store := &adoptionStore{}
	var once sync.Once
	store.onCommit = func(w *Worker, lease sessionstore.Lease, host v2Envelope) {
		once.Do(func() { registered, state = w.session(lease.SessionID) != nil, *host.Model })
	}
	o.wrap = func(inner *hostRecordingStore) sessionstore.Store {
		store.hostRecordingStore = inner
		return store
	}
	rig = startMoveRig(t, o)
	liveModel(t, rig.adapters[0], rig.source)
	settled(t, rig.source)
	store.worker.Store(rig.workers[1])
	rig.workers[1].cfg.FrameCache = noReadCache{framecache.NewMemory(framecache.Limits{}), t}
	if takeover {
		target, _ = rig.takeover(t, 1)
	} else {
		target = rig.move(t, nil)
	}
	return rig, target, registered, state
}

// The caller codec is known before a resumed call can get a packet (ADR 0021
// "Compatibility"): the target registers the session only after its bridge
// state, selection included, is restored. H.264 that arrives as soon as the
// session exists is therefore neither parsed as VP8 nor echoed.
func TestCallerCodecRestoreOrder(t *testing.T) {
	for name, takeover := range map[string]bool{"planned move": false, "takeover": true} {
		t.Run(name, func(t *testing.T) {
			rig, target, registered, state := resumeCodecRig(t, moveRigOptions{offer: []string{chromeVideoOffer()}, prepare: takesH264}, takeover)
			require.False(t, registered, "no packet can reach the call before its bridge state is restored")
			require.Equal(t, chromeSelection, state.Video)

			connection, ok := rig.client.ConnectionState()
			require.True(t, ok)
			cfg := srtp.Config{Profile: srtp.ProtectionProfileAeadAes128Gcm}
			require.NoError(t, cfg.ExtractSessionKeysFromDTLS(&connection, true))
			caller := testContext(t, cfg.Keys.LocalMasterKey, cfg.Keys.LocalMasterSalt, cfg.Profile)
			requireNoVP8Path(t, target, caller, 109)
			saved, formats := target.restartVideo()
			require.Equal(t, chromeSelection, saved, "an ICE restart on the target repeats the selection")
			require.Equal(t, h264ModelCaps().Video, formats)
		})
	}
}

func takesH264(_ int, a *scriptAdapter) { a.caps.Video = h264ModelCaps().Video }

// chromeSelection is what h264ModelCaps selects from chromeVideoOffer.
var chromeSelection = &modelVideo{Policy: modelVideoPolicy, PayloadType: 109, Mode: 1, Profile: "42e0", Level: "1f", Asymmetry: true}

// keyframePacket is caller RTP whose payload a VP8 parser reads as a complete
// keyframe.
func keyframePacket(t *testing.T, caller *srtp.Context, payloadType uint8, seq uint16) []byte {
	t.Helper()
	raw, err := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: payloadType, SequenceNumber: seq, Timestamp: 3000 * uint32(seq), SSRC: 789, Marker: true}, Payload: []byte{0x10, 0}}).Marshal()
	require.NoError(t, err)
	encrypted, err := caller.EncryptRTP(nil, raw, nil)
	require.NoError(t, err)
	return encrypted
}

// requireNoVP8Path sends the call one video packet and requires that it
// anchored the caller's SSRC, for keyframe requests, and did nothing else.
func requireNoVP8Path(t *testing.T, s *session, caller *srtp.Context, payloadType uint8) {
	t.Helper()
	packet := keyframePacket(t, caller, payloadType, 7)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.worker.cfg.FrameCache = framecache.NewMemory(framecache.Limits{})
	frame, _, err := s.handleRTPLocked(packet, relayPath{})
	require.NoError(t, err)
	require.Nil(t, frame, "no VP8 frame for the cache")
	if s.video != nil {
		require.False(t, s.video.haveSeq, "no packet for the video tap")
	}
	require.True(t, s.state.Video.Anchored)
	require.Equal(t, uint32(789), s.state.Video.InboundSSRC)
	require.Zero(t, s.state.Video.Packets, "no echo")
	require.False(t, s.state.Video.Opened, "no echo is held for sending")
	require.Empty(t, s.held)
}

// H.264 stays away from the echo and the VP8 parsers; the same packet on a
// VP8 call reaches both.
func TestH264SkipsVP8Path(t *testing.T) {
	caps := h264ModelCaps()
	call := func(offer string) (*session, *srtp.Context) {
		w := codecWorker(t, &caps)
		id, _, err := w.CreateSession(context.Background(), offer)
		require.NoError(t, err)
		s := w.session(id)
		profile := srtp.ProtectionProfileAeadAes128Gcm
		keys := testSessionKeys(t, profile)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.srtpIn = testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
		s.srtpOut = testContext(t, keys.LocalMasterKey, keys.LocalMasterSalt, profile)
		return s, testContext(t, keys.RemoteMasterKey, keys.RemoteMasterSalt, profile)
	}
	h264, caller := call(chromeVideoOffer())
	requireNoVP8Path(t, h264, caller, 109)

	vp8, caller := call(testOffer(testOfferAttrs{}))
	packet := keyframePacket(t, caller, 96, 7)
	vp8.mu.Lock()
	defer vp8.mu.Unlock()
	vp8.worker.cfg.FrameCache = framecache.NewMemory(framecache.Limits{})
	frame, _, err := vp8.handleRTPLocked(packet, relayPath{})
	require.NoError(t, err)
	require.NotNil(t, h264.video, "both calls have a tap")
	require.True(t, vp8.video.haveSeq, "control: the tap sees the packet")
	require.NotNil(t, frame, "control: the packet is a VP8 keyframe")
	require.Len(t, vp8.held, 1, "control: the echo waits for its durable mark")
}

// A model bridge whose adapter takes H.264 answers it from Chrome's offer,
// with the selection fixed in the bridge state and in the metadata budget.
func TestH264GoldenAnswer(t *testing.T) {
	want := goldenAnswer("0 1", goldenVideoAnswer("109", "a=rtpmap:109 H264/90000\na=rtcp-fb:109 nack pli\na=rtcp-fb:109 ccm fir\na=fmtp:109 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f\n"))
	caps := h264ModelCaps()
	w := codecWorker(t, &caps)
	id, answer, err := w.CreateSession(context.Background(), chromeVideoOffer())
	require.NoError(t, err)
	require.Equal(t, want, normalAnswer(answer))
	readModel(w.session(id), func(m *modelHost) {
		require.Equal(t, chromeSelection, m.state.Video)
		require.Empty(t, m.warning)
		saved, err := json.Marshal(modelBridgeState{Video: m.state.Video})
		require.NoError(t, err)
		worst, err := json.Marshal(modelBridgeState{Video: m.worst.Video})
		require.NoError(t, err)
		require.LessOrEqual(t, len(saved), len(worst), "metadata admission reserves the selection")
	})
	require.NoError(t, ValidateOffer(chromeVideoOffer()), "signaling validates without agent context")
}

// A real WebRTC peer accepts the answer and negotiates H.264 on the selected
// payload type. No media is sent.
func TestH264AnswerNegotiatesWithPion(t *testing.T) {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pc.Close()) })
	audio, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "audio", "caller")
	require.NoError(t, err)
	_, err = pc.AddTrack(audio)
	require.NoError(t, err)
	video, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "caller")
	require.NoError(t, err)
	sender, err := pc.AddTrack(video)
	require.NoError(t, err)
	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	gathered := webrtc.GatheringCompletePromise(pc)
	require.NoError(t, pc.SetLocalDescription(offer))
	<-gathered
	caps := h264ModelCaps()
	w := codecWorker(t, &caps)
	id, answer, err := w.CreateSession(context.Background(), pc.LocalDescription().SDP)
	require.NoError(t, err)
	require.NoError(t, pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}))
	codecs := sender.GetParameters().Codecs
	require.Len(t, codecs, 1)
	require.Equal(t, webrtc.MimeTypeH264, codecs[0].MimeType)
	readModel(w.session(id), func(m *modelHost) { require.EqualValues(t, codecs[0].PayloadType, m.state.Video.PayloadType) })
}

// The bridge warns when the caller sends video the model cannot see.
func TestCallerVideoWarning(t *testing.T) {
	audioOnly, h264 := opusModelCaps(), h264ModelCaps()
	for name, tc := range map[string]struct {
		caps  realtime.Capabilities
		offer string
		want  string
	}{
		"no usable H.264":        {h264, testOffer(testOfferAttrs{}), "video_codec_unavailable"},
		"no video offered":       {h264, strings.Replace(testOffer(testOfferAttrs{}), "m=video 9", "m=video 0", 1), ""},
		"adapter takes no video": {audioOnly, testOffer(testOfferAttrs{}), ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := codecWorker(t, &tc.caps)
			id, _, err := w.CreateSession(context.Background(), tc.offer)
			require.NoError(t, err)
			status, err := w.ModelBridgeStatus(id)
			require.NoError(t, err)
			require.Equal(t, tc.want, status.Warning)
		})
	}
}

// h264Offer offers H.264 only: each value is one payload's fmtp, from payload
// type 100 up, with nack pli.
func h264Offer(fmtps ...string) string {
	var video, formats []string
	for i, fmtp := range fmtps {
		pt := strconv.Itoa(100 + i)
		formats = append(formats, pt)
		video = append(video, "a=rtpmap:"+pt+" h264/90000", "a=rtcp-fb:"+pt+" nack pli")
		if fmtp != "" {
			video = append(video, "a=fmtp:"+pt+" "+fmtp)
		}
	}
	return strings.Replace(testOffer(testOfferAttrs{video: video}), "SAVPF 96\r\n", "SAVPF "+strings.Join(formats, " ")+"\r\n", 1)
}

func TestH264Selection(t *testing.T) {
	const mode1 = "packetization-mode=1;profile-level-id="
	format := func(maxLevel string, profiles ...string) []realtime.VideoFormat {
		return []realtime.VideoFormat{{Encoding: realtime.EncodingH264, PacketizationMode: 1, Profiles: profiles, MaxLevel: maxLevel}}
	}
	baseline := format("1f", "42e0")
	noPLI := strings.Replace(h264Offer(mode1+"42e01f", mode1+"42e01e"), "a=rtcp-fb:100 nack pli\r\n", "", 1)
	for _, tc := range []struct {
		name     string
		formats  []realtime.VideoFormat
		offer    string
		pt       uint8  // 0: no H.264
		fmtp     string // the answer's
		feedback []string
	}{
		// RFC 6184 section 8.2.2: levels.
		{"asymmetry states the model's level", format("28", "42e0"), h264Offer("level-asymmetry-allowed=1;" + mode1 + "42e01f"), 100, "level-asymmetry-allowed=1;" + mode1 + "42e028", nil},
		{"asymmetry above the model's level", baseline, h264Offer("level-asymmetry-allowed=1;" + mode1 + "42e034"), 100, "level-asymmetry-allowed=1;" + mode1 + "42e01f", nil},
		{"symmetric, lower offer", format("28", "42e0"), h264Offer(mode1 + "42e01f"), 100, mode1 + "42e01f", nil},
		{"symmetric, higher offer", baseline, h264Offer("level-asymmetry-allowed=0;" + mode1 + "42e034"), 100, mode1 + "42e01f", nil},
		{"level a letter", format("1f", "42e0"), h264Offer(mode1 + "42e02a"), 100, mode1 + "42e01f", nil},
		// Which payload.
		{"first in m-line order", format("1f", "42e0", "4d00"), h264Offer(mode1+"4d001f", mode1+"42e01f"), 100, mode1 + "4d001f", nil},
		{"unlisted profile first", baseline, h264Offer(mode1+"64001f", mode1+"42e01f"), 101, mode1 + "42e01f", nil},
		{"second format", append(format("0d", "64000"), format("1f", "42e0")...), h264Offer(mode1 + "42e01f"), 100, mode1 + "42e01f", nil},
		{"profile without its constraints", baseline, h264Offer(mode1 + "42001f"), 0, "", nil},
		{"mode 0 first", baseline, h264Offer("packetization-mode=0;profile-level-id=42e01f", mode1+"42e01f"), 101, mode1 + "42e01f", nil},
		{"default mode is 0", baseline, h264Offer("profile-level-id=42e01f"), 0, "", nil},
		{"mode 2", baseline, h264Offer("packetization-mode=2;profile-level-id=42e01f"), 0, "", nil},
		{"default profile", format("1f", "4200"), h264Offer("packetization-mode=1"), 100, mode1 + "42000a", nil},
		{"no fmtp", format("1f", "4200"), h264Offer(""), 0, "", nil},
		{"spelling", baseline, h264Offer(" Profile-Level-Id=42E01F ; packetization-mode=1 ; sprop-parameter-sets=Z0LgHw==,aM4xsg==;"), 100, mode1 + "42e01f", nil},
		// Malformed fmtp is skipped.
		{"malformed profile", baseline, h264Offer(mode1+"42e01", mode1+"42e01f"), 101, mode1 + "42e01f", nil},
		{"malformed asymmetry", baseline, h264Offer("level-asymmetry-allowed=yes;"+mode1+"42e01f", mode1+"42e01f"), 101, mode1 + "42e01f", nil},
		{"empty asymmetry", baseline, h264Offer("level-asymmetry-allowed=;"+mode1+"42e01f", mode1+"42e01f"), 101, mode1 + "42e01f", nil},
		{"parameter without a value", baseline, h264Offer("packetization-mode;"+mode1+"42e01f", mode1+"42e01f"), 101, mode1 + "42e01f", nil},
		{"repeated parameter", baseline, h264Offer("packetization-mode=0;"+mode1+"42e01f", mode1+"42e01f"), 101, mode1 + "42e01f", nil},
		// Feedback is the intersection with the offer; nack pli is required.
		{"first without nack pli", baseline, noPLI, 101, mode1 + "42e01e", nil},
		{"wildcard feedback", baseline, strings.Replace(noPLI, "a=rtcp-fb:101 nack pli", "a=rtcp-fb:* nack pli\r\na=rtcp-fb:* ccm fir\r\na=rtcp-fb:* transport-cc", 1), 100, mode1 + "42e01f", []string{"nack pli", "ccm fir"}},
		{"plain nack only", baseline, strings.ReplaceAll(h264Offer(mode1+"42e01f"), "nack pli", "nack"), 0, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offer, err := parseOffer(tc.offer, tc.formats...)
			require.NoError(t, err)
			video := offer.accepted(mediaVideo)
			if tc.pt == 0 {
				require.Nil(t, video)
				return
			}
			require.NotNil(t, video)
			if tc.feedback == nil {
				tc.feedback = []string{"nack pli"}
			}
			require.Equal(t, tc.pt, video.codec.payloadType)
			require.Equal(t, tc.fmtp, video.codec.fmtp)
			require.Equal(t, tc.feedback, video.codec.rtcpFeedback)
			require.True(t, offer.h264().declared(tc.formats), "a restore accepts what this policy selects")
		})
	}
}

// An ICE restart repeats the saved selection or is refused with reason codec.
// The restart identity strips rtcp-fb, so it cannot see lost feedback.
func TestH264RestartReproducesOrRefuses(t *testing.T) {
	caps := h264ModelCaps()
	chrome := chromeVideoOffer()
	without := func(offer, line string) string {
		out := strings.ReplaceAll(offer, line+"\r\n", "")
		require.NotEqual(t, offer, out)
		return out
	}
	noVP8 := without(without(strings.Replace(chrome, "SAVPF 96 97", "SAVPF 97", 1), "a=rtpmap:96 VP8/90000"), "a=rtcp-fb:96 nack pli")
	refusal := func(t *testing.T) *string {
		var reason string
		stop := relaytrace.Observe(func(_ time.Time, event, _ string, offer []byte) {
			if after, ok := strings.CutPrefix(event, "worker-restart-refused/"); ok {
				reason = after
				require.True(t, after == "identity" || len(offer) == 0, "other refusals trace only their reason")
			}
		})
		t.Cleanup(stop)
		return &reason
	}
	for name, tc := range map[string]struct {
		create, restart string
		reason          string
		change          [2]string // the accepted restart's answer against the create's
	}{
		"same offer":             {create: chrome, restart: chrome},
		"optional feedback lost": {create: chrome, restart: without(chrome, "a=rtcp-fb:109 ccm fir"), change: [2]string{"a=rtcp-fb:109 ccm fir\n", ""}},
		"nack pli lost":          {create: chrome, restart: without(chrome, "a=rtcp-fb:109 nack pli"), reason: "codec"},
		"nack pli lost, no VP8":  {create: noVP8, restart: without(noVP8, "a=rtcp-fb:109 nack pli"), reason: "codec"},
		"profile changed":        {create: chrome, restart: strings.Replace(chrome, "42e01f", "42e01e", 1), reason: "identity"},
		"VP8 stays VP8":          {create: without(chrome, "a=rtcp-fb:109 nack pli"), restart: chrome},
	} {
		t.Run(name, func(t *testing.T) {
			reason := refusal(t)
			answer, restart := codecRestart(t, &caps, tc.create)
			reply, err := restart(tc.restart)
			require.Equal(t, tc.reason, *reason)
			if tc.reason != "" {
				require.ErrorIs(t, err, ErrRestartMismatch)
				return
			}
			require.NoError(t, err)
			require.Equal(t, strings.ReplaceAll(answer, tc.change[0], tc.change[1]), reply.Answer)
		})
	}

	// Without the first video m-line's nack pli the VP8 m-line the create
	// rejected wins. It has no track to answer, but the reason stays codec.
	t.Run("another m-line", func(t *testing.T) {
		second := noVP8 + "m=video 9 UDP/TLS/RTP/SAVPF 120\r\nc=IN IP4 0.0.0.0\r\na=mid:2\r\na=sendrecv\r\na=rtcp-mux\r\na=rtpmap:120 VP8/90000\r\n"
		second = strings.Replace(second, "a=group:BUNDLE 0 1", "a=group:BUNDLE 0 1 2", 1)
		require.Contains(t, second, "a=group:BUNDLE 0 1 2")
		reason := refusal(t)
		_, restart := codecRestart(t, &caps, second)
		_, err := restart(without(second, "a=rtcp-fb:109 nack pli"))
		require.ErrorIs(t, err, ErrRestartMismatch)
		require.Equal(t, "codec", *reason)
	})

	// A lower-ranked H.264 payload is another selection too.
	t.Run("another H.264 payload", func(t *testing.T) {
		both := h264ModelCaps()
		both.Video[0].Profiles = []string{"42e0", "4d00"}
		reason := refusal(t)
		_, restart := codecRestart(t, &both, chrome)
		_, err := restart(without(chrome, "a=rtcp-fb:109 nack pli"))
		require.ErrorIs(t, err, ErrRestartMismatch)
		require.Equal(t, "codec", *reason)
	})
}

// A worker with another policy identity refuses the call's restore.
func TestCallerCodecRestoreRefusesOtherPolicy(t *testing.T) {
	formats := h264ModelCaps().Video
	require.True(t, chromeSelection.declared(formats))
	for name, change := range map[string]func(*modelVideo){
		"policy version":              func(v *modelVideo) { v.Policy++ },
		"packetization mode":          func(v *modelVideo) { v.Mode = 0 },
		"profile":                     func(v *modelVideo) { v.Profile = "4d00" },
		"level above":                 func(v *modelVideo) { v.Level = "28" },
		"asymmetric, not the maximum": func(v *modelVideo) { v.Level = "1e" },
	} {
		t.Run(name, func(t *testing.T) {
			video := *chromeSelection
			change(&video)
			require.False(t, video.declared(formats))
		})
	}
	t.Run("adapter takes no video", func(t *testing.T) {
		rig := startMoveRig(t, moveRigOptions{offer: []string{chromeVideoOffer()}, prepare: func(i int, a *scriptAdapter) {
			if i == 0 {
				takesH264(i, a)
			}
		}})
		liveModel(t, rig.adapters[0], rig.source)
		state, err := rig.workers[0].ExportSession(rig.source.id)
		require.NoError(t, err)
		_, err = rig.resumeOn(1, state)
		require.ErrorIs(t, err, agent.ErrIncompatibleAgent)
		require.ErrorContains(t, err, "another codec policy")
	})
}

// A cold call on a TURN carrier has the same codec policy. The carrier waits
// for delivery evidence on every negotiated track, but an H.264 call's video
// track never sends.
func TestCarrierH264(t *testing.T) {
	caps := h264ModelCaps()
	w := codecWorker(t, &caps)
	cfg, _ := localCarrierServer(t, nil)
	offer := strings.Replace(chromeVideoOffer(), "a=rtpmap:111", "a=candidate:1 1 udp 100 127.0.0.1 31234 typ host\r\na=rtpmap:111", 1)
	id, answer, _, err := w.createCarrierSession(t.Context(), offer, cfg, netip.Addr.IsLoopback, carrierLoopback)
	require.NoError(t, err)
	require.Contains(t, answer, "a=rtpmap:109 H264/90000\r\n")
	s := w.session(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NotNil(t, s.carrier)
	require.Equal(t, []string{"0"}, s.requiredMIDsLocked())
}

func TestDefaultAgentMustBeRegistered(t *testing.T) {
	_, err := New(modelWorkerConfig(AgentConfig{Default: "model/v1"}))
	require.ErrorContains(t, err, `default agent "model/v1" is not registered`)
}

// Without Default, new calls use Factory: a registration under an empty name
// must not make the worker answer H.264 for them.
func TestUnnamedRegistrationKeepsVP8(t *testing.T) {
	cfg := modelWorkerConfig(AgentConfig{Registrations: map[string]legacy.Factory{
		"": agenthost.Factory(agenthost.Registration{Name: "model/v1", Factory: agenthost.ModelBridgeFactory, Model: &agenthost.ModelBridge{Adapter: newScriptAdapter(h264ModelCaps())}}),
	}})
	cfg.Name = "worker"
	w, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, w.Close()) })
	_, answer, err := w.CreateSession(context.Background(), chromeVideoOffer())
	require.NoError(t, err)
	require.Equal(t, goldenVP8Answer, normalAnswer(answer))
}

// Only an adapter that takes video reserves host metadata for a selection.
func TestVideoSelectionReservation(t *testing.T) {
	require.Nil(t, worstModelState(newScriptAdapter(opusModelCaps()), ModelBridgeConfig{}).Video)
	require.NotNil(t, worstModelState(newScriptAdapter(h264ModelCaps()), ModelBridgeConfig{}).Video)
}
