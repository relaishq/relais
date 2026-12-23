package gptlive

// ADR 0021 slice 4: caller H.264 on the model leg.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/gptlive/gptlivefake"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
)

var callVideo = &realtime.VideoFormat{Encoding: realtime.EncodingH264, PacketizationMode: 1, Profiles: []string{"42e0"}, MaxLevel: "1f"}

func (h *harness) openVideo(t *testing.T, video *realtime.VideoFormat) (*session, *realtime.Failure) {
	t.Helper()
	s, err := h.adapter.Open(context.Background(), realtime.OpenRequest{Scope: scope, Video: video}, h.sink)
	if err != nil {
		return nil, err.(*realtime.Failure)
	}
	t.Cleanup(s.Close)
	return s.(*session), nil
}

func fixturePackets(t *testing.T, units int, first uint64) []realtime.Packet {
	t.Helper()
	stream, err := os.ReadFile("../../../pkg/callharness/testdata/caller-video.h264")
	if err != nil {
		t.Fatal(err)
	}
	return realtimetest.H264Packets(realtimetest.H264Units(stream)[:units], first)
}

func hashes(packets []realtime.Packet) [][32]byte {
	payloads := make([][]byte, len(packets))
	for i, p := range packets {
		payloads[i] = p.Payload
	}
	return realtimetest.Hashes(payloads)
}

func received(h *harness) []realtime.Packet {
	var out []realtime.Packet
	for _, p := range h.fake.Video(1) {
		out = append(out, p.Packet)
	}
	return out
}

func sendVideo(s *session, packets []realtime.Packet) {
	for _, p := range packets {
		s.WriteVideo(p)
		time.Sleep(time.Millisecond)
	}
}

func audioReaches(t *testing.T, h *harness, s realtime.Session) {
	t.Helper()
	c := realtimetest.FixtureC(10)
	for i, p := range c {
		s.WriteAudio(realtime.Packet{Payload: p, Seq: uint64(i), RTPTime: uint32(i * 960), Timing: true})
	}
	if !realtimetest.WaitFor(5*time.Second, func() bool { return len(h.fake.Received()) >= len(c) }) {
		t.Fatalf("the fake heard %d of %d audio packets", len(h.fake.Received()), len(c))
	}
	if d := realtimetest.CompareHashes(h.fake.Received(), realtimetest.Hashes(c)); d != "" {
		t.Fatal("audio: " + d)
	}
}

// The model gets the caller's payloads unchanged, on the video section's own
// SSRC and numbering, with the caller's loss gap and marks; audio is apart.
func TestVideoRoundTrip(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	s, f := h.openVideo(t, callVideo)
	if f != nil {
		t.Fatal(f)
	}
	if got := h.fake.Creates()[0].Video; got != "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f" {
		t.Fatalf("offered fmtp %q", got)
	}
	sent := fixturePackets(t, 20, 1<<16-10) // across a sequence wrap
	sent = append(sent[:15:15], sent[16:]...)
	sendVideo(s, sent)
	audioReaches(t, h, s)
	if !realtimetest.WaitFor(5*time.Second, func() bool { return len(received(h)) >= len(sent) }) {
		t.Fatalf("the fake received %d of %d video packets", len(received(h)), len(sent))
	}
	got := received(h)
	if d := realtimetest.CompareHashes(hashes(got), hashes(sent)); d != "" {
		t.Fatal("video: " + d)
	}
	for i := range got {
		if uint16(got[i].Seq-got[0].Seq) != uint16(sent[i].Seq-sent[0].Seq) || got[i].RTPTime-got[0].RTPTime != sent[i].RTPTime-sent[0].RTPTime || got[i].Marker != sent[i].Marker {
			t.Fatalf("packet %d: numbering or mark changed: %+v, sent %+v", i, got[i], sent[i])
		}
	}
	if s.dropped.Load() != 0 {
		t.Fatalf("%d packets dropped", s.dropped.Load())
	}
}

// A payload that Pion refuses is reported: the host then asks the caller for
// a keyframe.
func TestVideoRefusedPayload(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	s, f := h.openVideo(t, callVideo)
	if f != nil {
		t.Fatal(f)
	}
	payload := append([]byte{0x65}, make([]byte, 1499)...)
	if s.WriteVideo(realtime.Packet{Payload: payload, Seq: 1}) {
		t.Fatal("1,500 bytes were taken")
	}
	if !s.WriteVideo(realtime.Packet{Payload: payload[:1200], Seq: 2}) {
		t.Fatal("1,200 bytes were refused")
	}
}

// Without requested video the offer has no video section, as before.
func TestAudioOnlyOfferUnchanged(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	s, f := h.openVideo(t, nil)
	if f != nil {
		t.Fatal(f)
	}
	if sdp := s.pc.LocalDescription().SDP; strings.Contains(sdp, "m=video") || strings.Contains(sdp, "H264") {
		t.Fatalf("video in an audio-only offer: %s", sdp)
	}
	s.WriteVideo(realtime.Packet{Payload: []byte{0x65}})
	audioReaches(t, h, s)
	if len(received(h)) != 0 || len(h.sink.Events()) != 1 {
		t.Fatalf("video %d, events %+v", len(received(h)), h.sink.Events())
	}
}

// Only a PLI or a FIR for the video sender's own SSRC is a keyframe request.
func TestVideoRTCPFilter(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{}, Config{})
	s, f := h.openVideo(t, callVideo)
	if f != nil {
		t.Fatal(f)
	}
	sendVideo(s, fixturePackets(t, 2, 1))
	if !realtimetest.WaitFor(5*time.Second, func() bool { return len(received(h)) > 0 }) {
		t.Fatal("no video at the fake")
	}
	report := func(video uint32) rtcp.Packet {
		return &rtcp.ReceiverReport{SSRC: 1, Reports: []rtcp.ReceptionReport{{SSRC: video}}}
	}
	for _, tc := range []struct {
		name  string
		build func(video uint32) []rtcp.Packet
		asks  bool
	}{
		{"PLI", func(v uint32) []rtcp.Packet { return []rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: v}} }, true},
		{"FIR", func(v uint32) []rtcp.Packet {
			return []rtcp.Packet{&rtcp.FullIntraRequest{FIR: []rtcp.FIREntry{{SSRC: v + 1}, {SSRC: v, SequenceNumber: 1}}}}
		}, true},
		{"PLI in a compound packet", func(v uint32) []rtcp.Packet {
			return []rtcp.Packet{report(v), &rtcp.PictureLossIndication{MediaSSRC: v}}
		}, true},
		{"PLI for another stream", func(v uint32) []rtcp.Packet {
			return []rtcp.Packet{report(v), &rtcp.PictureLossIndication{SenderSSRC: v, MediaSSRC: v + 1}}
		}, false},
		{"FIR for another stream", func(v uint32) []rtcp.Packet {
			return []rtcp.Packet{report(v), &rtcp.FullIntraRequest{MediaSSRC: v, FIR: []rtcp.FIREntry{{SSRC: v + 1}}}}
		}, false},
		{"reports and NACK", func(v uint32) []rtcp.Packet {
			return []rtcp.Packet{report(v), &rtcp.TransportLayerNack{MediaSSRC: v, Nacks: []rtcp.NackPair{{PacketID: 1}}}}
		}, false},
	} {
		// The rule itself: Pion's SRTCP demultiplexer hides some of these.
		if asksKeyframe(tc.build(1000), 1000) != tc.asks {
			t.Errorf("%s: asksKeyframe is not %v", tc.name, tc.asks)
		}
		want := h.sink.Keyframes() + 1
		if tc.asks {
			want++
		}
		if err := h.fake.SendRTCP(1, tc.build); err != nil {
			t.Fatal(err)
		}
		// The PLI after each case proves that the case itself was read.
		if err := h.fake.RequestKeyframe(1); err != nil {
			t.Fatal(err)
		}
		realtimetest.WaitFor(5*time.Second, func() bool { return h.sink.Keyframes() >= want })
		time.Sleep(20 * time.Millisecond)
		if got := h.sink.Keyframes(); got != want {
			t.Fatalf("%s: %d requests, want %d", tc.name, got, want)
		}
	}
}

// editVideo rewrites only the answer's video section.
func editVideo(pairs ...string) func(string) string {
	return func(sdp string) string {
		at := strings.Index(sdp, "m=video")
		end := at + strings.Index(sdp[at:], "m=application")
		return sdp[:at] + strings.NewReplacer(pairs...).Replace(sdp[at:end]) + sdp[end:]
	}
}

// The strict answer check: the offered profile, packetization mode 1 and at
// least the caller's level, or this session has no video, says so, and keeps
// its audio.
func TestVideoAnswerCheck(t *testing.T) {
	low := *callVideo
	low.MaxLevel = "1e"
	for _, tc := range []struct {
		name  string
		video *realtime.VideoFormat
		edit  func(string) string
		takes bool
	}{
		{"as offered", callVideo, nil, true},
		{"higher level", callVideo, editVideo("42e01f", "42E02A"), true},
		{"the caller's lower level", &low, nil, true},
		{"lower level", callVideo, editVideo("42e01f", "42e01e"), false},
		{"another profile", callVideo, editVideo("42e01f", "64001f"), false},
		{"packetization mode 0", callVideo, editVideo("packetization-mode=1", "packetization-mode=0"), false},
		{"no packetization mode", callVideo, editVideo("packetization-mode=1;", ""), false},
		{"another codec", callVideo, editVideo("H264/90000", "VP8/90000"), false},
		{"inactive", callVideo, editVideo("a=recvonly", "a=inactive"), false},
		{"sendonly", callVideo, editVideo("a=recvonly", "a=sendonly"), false},
		{"rejected section", callVideo, editVideo("m=video 9", "m=video 0"), false},
		{"a second format without a mapping", callVideo, editVideo("SAVPF 102", "SAVPF 102 103"), true},
		{"a second fmtp line", callVideo, editVideo("42e01f", "42e01f\r\na=fmtp:102 packetization-mode=1;profile-level-id=42e00a"), false},
		{"a first fmtp line of a lower level", callVideo, editVideo("a=fmtp:102 ", "a=fmtp:102 packetization-mode=1;profile-level-id=42e00a\r\na=fmtp:102 "), false},
		{"a first rtpmap line of another codec", callVideo, editVideo("a=rtpmap:102 ", "a=rtpmap:102 VP8/90000\r\na=rtpmap:102 "), false},
		{"wildcard mappings", callVideo, editVideo("a=rtpmap:102 ", "a=rtpmap:* ", "a=fmtp:102 ", "a=fmtp:* "), false},
		{"wildcard feedback", callVideo, editVideo("a=rtpmap:102 ", "a=rtcp-fb:* nack pli\r\na=rtpmap:102 "), true},
		{"a second rtpmap line", callVideo, editVideo("H264/90000", "H264/90000\r\na=rtpmap:102 VP8/90000"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edited := tc.edit == nil
			edit := func(sdp string) string {
				if tc.edit == nil {
					return sdp
				}
				out := tc.edit(sdp)
				edited = out != sdp
				return out
			}
			h := newHarness(t, gptlivefake.Options{EditAnswer: edit}, Config{})
			s, f := h.openVideo(t, tc.video)
			if f != nil {
				t.Fatalf("open: %+v", f)
			}
			if !edited {
				t.Fatal("the case did not change the answer")
			}
			var warnings []string
			for _, e := range h.sink.Events() {
				if e.Event.Kind == realtime.EventWarning {
					warnings = append(warnings, e.Event.Warning)
				}
			}
			sent := fixturePackets(t, 3, 1)
			sendVideo(s, sent)
			audioReaches(t, h, s)
			if tc.takes {
				if len(warnings) != 0 || !realtimetest.WaitFor(5*time.Second, func() bool { return len(received(h)) == len(sent) }) {
					t.Fatalf("warnings %v, %d video packets", warnings, len(received(h)))
				}
				return
			}
			if len(warnings) != 1 || warnings[0] != "video_rejected" || len(received(h)) != 0 || int(s.dropped.Load()) != len(sent) {
				t.Fatalf("warnings %v, %d video packets, %d dropped", warnings, len(received(h)), s.dropped.Load())
			}
		})
	}
}

// The fake refuses a video section it does not accept, so a wrong offer
// cannot pass.
func TestFakeRejectsVideoOffer(t *testing.T) {
	h := newHarness(t, gptlivefake.Options{VideoProfiles: []string{"6400"}}, Config{})
	if _, f := h.openVideo(t, callVideo); f == nil || f.Reason != realtime.ReasonRejected {
		t.Fatalf("failure %+v", f)
	}
	if got := h.fake.Rejections(); len(got) != 1 || got[0] != "video_fmtp" {
		t.Fatalf("rejections %v", got)
	}
}
