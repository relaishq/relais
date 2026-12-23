package mediaworker

// ADR 0021 slice 4 at the worker: caller H.264 to the model session.

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
	"github.com/stretchr/testify/require"
)

// h264Units is the caller fixture: one keyframe, then inter pictures.
func h264Units(t *testing.T) [][]byte {
	t.Helper()
	stream, err := os.ReadFile("../callharness/testdata/caller-video.h264")
	require.NoError(t, err)
	units := realtimetest.H264Units(stream)
	require.Len(t, units, 150)
	return units
}

// pictures packetizes units[which...] with contiguous numbering from first;
// each unit has its own timestamp.
func pictures(units [][]byte, first uint64, which ...int) []realtime.Packet {
	var chosen [][]byte
	for _, i := range which {
		chosen = append(chosen, units[i])
	}
	packets := realtimetest.H264Packets(chosen, first)
	for i := range packets {
		packets[i].RTPTime += uint32(first) * 90
	}
	return packets
}

// drain empties the feed's queue.
func drain(f *modelVideoFeed) []realtime.Packet {
	var out []realtime.Packet
	for len(f.queue) > 0 {
		p, ok := f.next(f.queue[0].at)
		if !ok {
			break
		}
		out = append(out, p)
	}
	return out
}

func startedFeed() *modelVideoFeed {
	f := &modelVideoFeed{}
	f.start()
	return f
}

// The pending request clears only on a whole access unit with SPS, PPS and
// IDR; until then the model gets nothing.
func TestModelVideoKeyframeGate(t *testing.T) {
	units := h264Units(t)
	key := pictures(units, 100, 0) // STAP-A with SPS and PPS, then the IDR in FU-A fragments
	require.GreaterOrEqual(t, len(key), 4)
	stap, idr := key[0], key[1:]
	require.EqualValues(t, 24, stap.Payload[0]&0x1f)
	for _, p := range idr {
		require.EqualValues(t, 28, p.Payload[0]&0x1f)
	}
	sps := realtime.Packet{Payload: stap.Payload[3 : 3+int(stap.Payload[1])<<8+int(stap.Payload[2])], RTPTime: stap.RTPTime}
	pps := realtime.Packet{Payload: stap.Payload[3+len(sps.Payload)+2:], RTPTime: stap.RTPTime}
	require.EqualValues(t, 7, sps.Payload[0]&0x1f)
	require.EqualValues(t, 8, pps.Payload[0]&0x1f)
	otherTime := stap
	otherTime.RTPTime--
	inter := pictures(units, 200, 1)
	// renumber makes a contiguous unit; the last packet carries the marker.
	renumber := func(packets ...realtime.Packet) []realtime.Packet {
		out := slices.Clone(packets)
		for i := range out {
			out[i].Seq, out[i].Marker = 100+uint64(i), i == len(out)-1
		}
		return out
	}
	with := func(first []realtime.Packet, more ...realtime.Packet) []realtime.Packet {
		return append(slices.Clone(first), more...)
	}
	retype := func(p realtime.Packet, kind byte) realtime.Packet {
		p.Payload = slices.Clone(p.Payload)
		p.Payload[1] = p.Payload[1]&0xe0 | kind
		return p
	}
	extend := func(p realtime.Packet, more ...byte) realtime.Packet {
		p.Payload = append(slices.Clone(p.Payload), more...)
		return p
	}
	for _, tc := range []struct {
		name   string
		unit   []realtime.Packet
		clears bool
	}{
		{"SPS and PPS in a STAP-A, IDR in FU-As", key, true},
		{"single NAL unit packets", renumber(with([]realtime.Packet{sps, pps}, idr...)...), true},
		{"no SPS", renumber(with([]realtime.Packet{pps}, idr...)...), false},
		{"no PPS", renumber(with([]realtime.Packet{sps}, idr...)...), false},
		{"no IDR", renumber(stap, inter[0]), false},
		{"parameter sets only", renumber(stap), false},
		{"lost mid FU-A fragment", with(key[:2:2], key[3:]...), false},
		{"lost first FU-A fragment", with(key[:1:1], key[2:]...), false},
		{"lost packet with the marker", key[:len(key)-1], false},
		{"marker before the last FU-A fragment", renumber(key[:len(key)-1]...), false},
		{"parameter sets under another timestamp", with([]realtime.Packet{otherTime}, idr...), false},
		{"an inter picture", inter, false},
		{"IDR without its first FU-A fragment", renumber(with(key[:1:1], key[2:]...)...), false},
		{"IDR of two FU-A fragments that both begin it", renumber(with(key[:2:2], key[1:]...)...), false},
		{"another NAL unit inside the FU-A fragments", renumber(with(key[:2:2], append([]realtime.Packet{{Payload: []byte{0x41, 1}, RTPTime: stap.RTPTime}}, key[2:]...)...)...), false},
		{"FU-A fragments of another type inside the IDR", renumber(with(key[:2:2], append([]realtime.Packet{retype(key[2], 1)}, key[2:]...)...)...), false},
		{"STAP-A with a cut unit after SPS and PPS", renumber(with([]realtime.Packet{extend(stap, 0, 9, 6)}, idr...)...), false},
		{"STAP-A with bytes after its units", renumber(with([]realtime.Packet{extend(stap, 0)}, idr...)...), false},
		{"a packet type outside packetization mode 1", renumber(with(key[:1:1], append([]realtime.Packet{{Payload: []byte{25, 0, 0}, RTPTime: stap.RTPTime}}, idr...)...)...), false},
		{"an empty FU-A fragment", renumber(with(key[:2:2], append([]realtime.Packet{{Payload: []byte{0x7c, 0x05}, RTPTime: stap.RTPTime}}, key[2:]...)...)...), true},
		{"padding inside the unit", renumber(with(key[:2:2], append([]realtime.Packet{{RTPTime: stap.RTPTime}}, key[2:]...)...)...), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startedFeed()
			now := time.Unix(1000, 0)
			for _, p := range tc.unit {
				require.False(t, f.push(p, now))
			}
			if tc.clears {
				require.False(t, f.pending)
				require.Equal(t, tc.unit, drain(f), "the whole unit is queued, unchanged")
				return
			}
			require.True(t, f.pending)
			require.Empty(t, f.queue)
			require.Zero(t, f.queueBytes)
			// The next picture cannot complete it, and an inter picture
			// after it reaches nobody.
			next := tc.unit[len(tc.unit)-1].Seq + 1
			for _, p := range pictures(units, next, 1, 2) {
				f.push(p, now)
			}
			require.True(t, f.pending)
			require.Empty(t, f.queue)
			for _, p := range pictures(units, next+50, 0) {
				f.push(p, now)
			}
			require.False(t, f.pending, "a later whole keyframe clears it")
		})
	}
	t.Run("loss before the SPS packet", func(t *testing.T) {
		f := startedFeed()
		f.push(realtime.Packet{Payload: []byte{9, 0xf0}, Seq: 98, RTPTime: stap.RTPTime}, time.Unix(1000, 0))
		for _, p := range key {
			f.push(p, time.Unix(1000, 0))
		}
		require.False(t, f.pending)
		require.Equal(t, key, drain(f))
	})
}

// A caller loss after the keyframe sets the request again: the model gets the
// packets up to the loss, then nothing before the next whole keyframe.
func TestModelVideoCallerLoss(t *testing.T) {
	units := h264Units(t)
	now := time.Unix(1000, 0)
	packets := pictures(units, 1, 0, 1, 2, 3, 0, 1, 2)
	for lost := range packets {
		f := startedFeed()
		for i, p := range packets {
			if i != lost {
				f.push(p, now)
			}
		}
		got := drain(f)
		require.Empty(t, realtimetest.H264Problems(got), "lost packet %d", lost)
		if lost > 0 && lost < len(packets)-2 {
			require.True(t, slices.ContainsFunc(got, func(p realtime.Packet) bool { return p.Seq > packets[lost].Seq }) || f.pending)
		}
	}
	require.NotEmpty(t, realtimetest.H264Problems(slices.Delete(slices.Clone(packets), 7, 8)), "control: the receiver sees a loss that is not withheld")
	t.Run("reordered", func(t *testing.T) {
		f := startedFeed()
		swapped := pictures(units, 1, 0, 1, 2)
		n := len(swapped)
		swapped[n-1], swapped[n-2] = swapped[n-2], swapped[n-1]
		for _, p := range swapped {
			f.push(p, now)
		}
		require.True(t, f.pending)
	})
	t.Run("padding is not a loss", func(t *testing.T) {
		f := startedFeed()
		key := pictures(units, 1, 0)
		for _, p := range key {
			f.push(p, now)
		}
		f.push(realtime.Packet{Seq: key[len(key)-1].Seq + 1, RTPTime: key[0].RTPTime}, now)
		require.False(t, f.pending)
		require.Len(t, drain(f), len(key)+1)
	})
}

// The queue holds at most 1 s and 2 MiB. Past either, everything queued is
// dropped and the model gets nothing before the next whole keyframe.
func TestModelVideoQueueBounds(t *testing.T) {
	units := h264Units(t)
	start := time.Unix(1000, 0)
	filled := func(t *testing.T) (*modelVideoFeed, uint64) {
		t.Helper()
		f := startedFeed()
		key := pictures(units, 1, 0)
		for _, p := range key {
			require.False(t, f.push(p, start))
		}
		return f, key[len(key)-1].Seq + 1
	}
	inter := func(seq uint64, size int) realtime.Packet {
		return realtime.Packet{Payload: append([]byte{0x41}, make([]byte, size-1)...), Seq: seq, RTPTime: uint32(seq) * 90, Marker: true}
	}
	t.Run("age", func(t *testing.T) {
		f, seq := filled(t)
		require.False(t, f.push(inter(seq, 100), start.Add(time.Second)), "1 s is inside the bound")
		require.True(t, f.push(inter(seq+1, 100), start.Add(time.Second+time.Millisecond)))
		require.Empty(t, f.queue)
		require.Zero(t, f.queueBytes)
		require.True(t, f.pending)
		require.False(t, f.push(inter(seq+2, 100), start.Add(1100*time.Millisecond)))
		require.Empty(t, f.queue, "inter pictures wait for the keyframe")
	})
	t.Run("bytes", func(t *testing.T) {
		f, seq := filled(t)
		size := 1200
		for f.queueBytes+size+modelInputCharge <= modelVideoBytes {
			require.False(t, f.push(inter(seq, size), start))
			seq++
		}
		require.False(t, f.pending)
		require.True(t, f.push(inter(seq, size), start))
		require.Empty(t, f.queue)
		require.True(t, f.pending)
	})
	t.Run("age while the caller sends nothing", func(t *testing.T) {
		f, _ := filled(t)
		n := len(f.queue)
		_, ok := f.next(start.Add(time.Second))
		require.True(t, ok, "1 s is inside the bound")
		require.Len(t, f.queue, n-1)
		_, ok = f.next(start.Add(time.Second + time.Millisecond))
		require.False(t, ok)
		require.Empty(t, f.queue)
		require.True(t, f.pending)
	})
	t.Run("a keyframe that arrives slowly", func(t *testing.T) {
		f := startedFeed()
		key := pictures(units, 1, 0)
		at := start
		for _, p := range key {
			f.push(p, at)
			at = at.Add(time.Second)
		}
		_, ok := f.next(at)
		require.True(t, ok, "its age counts from its last packet")
	})
	t.Run("a unit of many small packets", func(t *testing.T) {
		f := startedFeed()
		for seq := uint64(1); seq <= 40000; seq++ {
			f.push(realtime.Packet{Payload: []byte{0x41}, Seq: seq, RTPTime: 1}, start)
			require.LessOrEqual(t, len(f.unit), modelVideoBytes/modelInputCharge)
			require.Empty(t, f.queue)
		}
	})
	t.Run("a new keyframe replaces an old queue", func(t *testing.T) {
		f, seq := filled(t)
		f.request() // the model asked
		key := pictures(units, seq, 0)
		require.Empty(t, f.queue, "the model gets nothing more before the keyframe")
		require.Zero(t, f.queueBytes)
		for _, p := range key {
			require.False(t, f.push(p, start.Add(2*time.Second)))
		}
		require.False(t, f.pending)
		require.Equal(t, key, drain(f))
	})
	t.Run("a keyframe over the byte bound is not held", func(t *testing.T) {
		f := startedFeed()
		key := pictures(units, 1, 0)
		f.push(key[0], start)
		for seq := uint64(2); seq < 4000; seq++ {
			f.push(realtime.Packet{Payload: append([]byte{0x7c, 0x05}, make([]byte, 1186)...), Seq: seq, RTPTime: key[0].RTPTime}, start)
			require.LessOrEqual(t, f.unitBytes, modelVideoBytes)
		}
		require.True(t, f.pending)
	})
}

// Requests go out at once, then after 0.5 s, 1 s and every 2 s; a request
// sent for another reason within 0.5 s covers a new one.
func TestModelVideoRequestSchedule(t *testing.T) {
	f := startedFeed()
	start := time.Unix(1000, 0)
	var sent []time.Duration
	run := func(from, to time.Duration) {
		for at := from; at < to; at += 10 * time.Millisecond {
			if f.due(start.Add(at)) {
				f.requested(start.Add(at))
				sent = append(sent, at)
			}
		}
	}
	run(0, 8*time.Second)
	require.Equal(t, []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond, 3500 * time.Millisecond, 5500 * time.Millisecond, 7500 * time.Millisecond}, sent)

	f.pending = false // a keyframe came, and the session refused it
	f.request()
	sent = nil
	run(8*time.Second, 14*time.Second)
	require.Equal(t, []time.Duration{9500 * time.Millisecond, 11500 * time.Millisecond, 13500 * time.Millisecond}, sent, "still every 2 s")
	f.delivered()
	require.NotZero(t, f.tries, "an earlier picture does not restart the schedule")

	f.pending = false // the keyframe came
	f.delivered()
	start = start.Add(10 * time.Second)
	require.False(t, f.due(start.Add(time.Hour)))
	f.requested(start.Add(9 * time.Second)) // the caller's own PLI
	f.request()
	sent = nil
	run(9*time.Second, 12*time.Second)
	require.Equal(t, []time.Duration{9500 * time.Millisecond, 10 * time.Second, 11 * time.Second}, sent, "coalesced with the last request, then the schedule from its start")
	f.tries = 1
	f.request()
	require.Equal(t, 1, f.tries, "a request while one is pending does not restart the schedule")
}

// --- on a call ---

func startVideoRig(t *testing.T, prepare func(int, *scriptAdapter)) *modelMoveRig {
	t.Helper()
	return startMoveRig(t, moveRigOptions{offer: []string{chromeVideoOffer()}, prepare: func(i int, a *scriptAdapter) {
		takesH264(i, a)
		if prepare != nil {
			prepare(i, a)
		}
	}})
}

// handVideo stands in for authenticated caller H.264, as handPayload does
// for audio.
func handVideo(s *session, packets ...realtime.Packet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range packets {
		header := rtp.Header{Version: 2, SSRC: 77, SequenceNumber: uint16(p.Seq), Timestamp: p.RTPTime, Marker: p.Marker}
		if _, ok := s.state.Video.rewrite(&header); !ok {
			panic("caller video on another SSRC")
		}
		s.state.SRTP.noteInbound(77, header.SequenceNumber)
		s.forwardModelVideoLocked(&rtp.Packet{Header: header, Payload: p.Payload})
	}
}

// videoPLIs is how many keyframe requests the call has sent its caller: each
// takes one SRTCP index of the video track.
func videoPLIs(s *session) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Video.SRTCPIndex
}

func sawVideo(t *testing.T, o scriptOpen, want []realtime.Packet) {
	t.Helper()
	require.Eventually(t, func() bool { return len(o.session.saw()) >= len(want) }, 5*time.Second, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond) // a packet too many would arrive by now
	got := o.session.saw()
	for i := range got {
		got[i].Timing = false
	}
	for i := range want {
		want[i].Timing = false
	}
	require.Equal(t, seqs(want), seqs(got))
	require.Equal(t, want, got)
}

func pinnedClock(s *session) *fakeClock {
	c := &fakeClock{}
	c.set(time.Now())
	useClock(s, c)
	return c
}

// A new model session starts from a keyframe asked for on the first video
// packet; a model request asks again; the caller's own PLIs coalesce.
func TestModelVideoForwarding(t *testing.T) {
	units := h264Units(t)
	rig := startVideoRig(t, nil)
	s := rig.source
	open := liveModel(t, rig.adapters[0], s)
	require.Equal(t, &realtime.VideoFormat{Encoding: realtime.EncodingH264, PacketizationMode: 1, Profiles: []string{"42e0"}, MaxLevel: "1f"}, open.req.Video)
	clock := pinnedClock(s)
	require.Zero(t, videoPLIs(s), "nothing to ask before the video source is known")

	first := pictures(units, 1, 1, 2) // joined in the middle of a stream
	handVideo(s, first...)
	require.EqualValues(t, 1, videoPLIs(s))
	want := pictures(units, first[len(first)-1].Seq+1, 0, 1, 2, 3)
	handVideo(s, want...)
	sawVideo(t, open, want)
	require.EqualValues(t, 1, videoPLIs(s), "the keyframe answered the request")

	clock.add(10 * time.Second)
	open.sink.KeyframeRequest(open.req.Scope)
	open.sink.KeyframeRequest(open.req.Scope)
	require.EqualValues(t, 1, videoPLIs(s), "the request waits for the next video packet")
	seq := want[len(want)-1].Seq + 1
	withheld := pictures(units, seq, 4, 5)
	handVideo(s, withheld...)
	require.EqualValues(t, 2, videoPLIs(s), "two requests, one PLI")
	key := pictures(units, withheld[len(withheld)-1].Seq+1, 0, 1)
	handVideo(s, key...)
	sawVideo(t, open, append(slices.Clone(want), key...))

	s.mu.Lock()
	require.True(t, s.requestKeyframe("PLI"))
	s.mu.Unlock()
	open.sink.KeyframeRequest(open.req.Scope)
	seq = key[len(key)-1].Seq + 1
	handVideo(s, pictures(units, seq, 2)...)
	require.EqualValues(t, 3, videoPLIs(s), "the caller's PLI just now covers the model's request")

	stale := open.req.Scope
	stale.Generation++
	readModel(s, func(m *modelHost) { m.video.pending = false })
	open.sink.KeyframeRequest(stale)
	readModel(s, func(m *modelHost) {
		require.False(t, m.video.pending, "a request from another generation asks for nothing")
		require.EqualValues(t, 1, m.stale)
	})
	require.Zero(t, func() uint64 { s.mu.Lock(); defer s.mu.Unlock(); return s.state.Video.Packets }(), "no echo")
}

// A request that the SRTCP rate refuses stays pending and goes out later.
func TestModelVideoRefusedRequestStaysPending(t *testing.T) {
	units := h264Units(t)
	rig := startVideoRig(t, nil)
	s := rig.source
	liveModel(t, rig.adapters[0], s)
	clock := pinnedClock(s)
	first := pictures(units, 1, 1, 2)
	s.fenced.Store(true) // requestKeyframe refuses it, as it does over the rate
	handVideo(s, first[0])
	require.Zero(t, videoPLIs(s))
	s.fenced.Store(false)
	clock.add(time.Millisecond)
	handVideo(s, first[1])
	require.EqualValues(t, 1, videoPLIs(s), "the next packet asks at once: a refused request is no attempt")
}

// A model that takes no video in this generation gets none, and its caller
// is asked for no keyframe; audio goes on.
func TestModelVideoRejected(t *testing.T) {
	units := h264Units(t)
	rig := startVideoRig(t, func(_ int, a *scriptAdapter) { a.warn = realtime.WarningVideoRejected })
	s := rig.source
	open := liveModel(t, rig.adapters[0], s)
	handVideo(s, pictures(units, 1, 0, 1, 2)...)
	open.sink.KeyframeRequest(open.req.Scope)
	handVideo(s, pictures(units, 50, 3)...)
	handAudio(s, 42, 1)
	heard(t, open, []uint64{1})
	require.Empty(t, open.session.saw())
	require.Zero(t, videoPLIs(s))
	readModel(s, func(m *modelHost) { require.Equal(t, "video_rejected", m.warning) })

	// The next generation asks the model again.
	rig.adapters[0].warn = ""
	open.session.drop(realtime.NewFailure(realtime.ReasonNetwork, "test"))
	next := liveModel(t, rig.adapters[0], s)
	require.NotNil(t, next.req.Video)
	want := pictures(units, 100, 0, 1)
	handVideo(s, want...)
	sawVideo(t, next, want)
}

// A model session that stops taking video holds up video only: audio goes on
// while the video queue overflows, and video goes on from the next keyframe.
func TestModelVideoBlockedWriterKeepsAudio(t *testing.T) {
	units := h264Units(t)
	block := make(chan struct{})
	rig := startVideoRig(t, func(_ int, a *scriptAdapter) { a.blockVideo = block })
	s := rig.source
	open := liveModel(t, rig.adapters[0], s)
	clock := pinnedClock(s)
	before := pictures(units, 1, 0, 1, 2)
	handVideo(s, before...)
	sawVideo(t, open, before[:1]) // the writer is held in its first packet
	var audio []uint64
	for seq := uint16(1); seq <= 20; seq++ {
		handAudio(s, 42, seq)
		audio = append(audio, uint64(seq))
	}
	heard(t, open, audio)
	asked := videoPLIs(s)
	clock.add(1001 * time.Millisecond)
	late := pictures(units, before[len(before)-1].Seq+1, 3)
	handVideo(s, late...)
	require.Equal(t, asked+1, videoPLIs(s), "the overflow asks for a keyframe")
	close(block)
	key := pictures(units, late[len(late)-1].Seq+1, 0, 1)
	handVideo(s, key...)
	sawVideo(t, open, append(slices.Clone(before[:1]), key...))
}

// A packet the session did not send is a loss for the model: it gets nothing
// more before a new keyframe.
func TestModelVideoRefusedPacketNeedsKeyframe(t *testing.T) {
	units := h264Units(t)
	rig := startVideoRig(t, nil)
	s := rig.source
	open := liveModel(t, rig.adapters[0], s)
	clock := pinnedClock(s)
	want := pictures(units, 1, 0)
	handVideo(s, want...)
	sawVideo(t, open, want)
	asked := videoPLIs(s)
	big := realtime.Packet{Payload: append([]byte{0x41}, make([]byte, 1499)...), Seq: want[len(want)-1].Seq + 1, RTPTime: 5000, Marker: true}
	handVideo(s, big)
	require.Eventually(t, func() (pending bool) {
		readModel(s, func(m *modelHost) { pending = m.video.pending })
		return pending
	}, 5*time.Second, time.Millisecond)
	clock.add(time.Second)
	inter := pictures(units, big.Seq+1, 1, 2)
	handVideo(s, inter...)
	require.Equal(t, asked+1, videoPLIs(s))
	key := pictures(units, inter[len(inter)-1].Seq+1, 0, 1)
	handVideo(s, key...)
	sawVideo(t, open, slices.Concat(want, []realtime.Packet{big}, key))
}

// A refusal that comes back late, after a new keyframe arrived, does not cost
// that keyframe.
func TestModelVideoLateRefusalKeepsNewKeyframe(t *testing.T) {
	units := h264Units(t)
	block := make(chan struct{})
	rig := startVideoRig(t, func(_ int, a *scriptAdapter) { a.blockVideo = block })
	s := rig.source
	open := liveModel(t, rig.adapters[0], s)
	readModel(s, func(m *modelHost) { m.video.pending = false })
	big := realtime.Packet{Payload: append([]byte{0x41}, make([]byte, 1499)...), Seq: 1, RTPTime: 90, Marker: true}
	handVideo(s, big)
	sawVideo(t, open, []realtime.Packet{big}) // the writer is held in it
	key := pictures(units, 3, 0)              // after a gap
	handVideo(s, key...)
	close(block)
	sawVideo(t, open, append([]realtime.Packet{big}, key...))
	require.Eventually(t, func() (ok bool) {
		readModel(s, func(m *modelHost) { ok = !m.video.pending && m.video.tries == 0 })
		return ok
	}, 5*time.Second, time.Millisecond, "the delivered keyframe restarts the retry schedule")
}

// The export fence holds queued video; a failed export goes on with it.
func TestModelVideoFrozen(t *testing.T) {
	units := h264Units(t)
	rig := startVideoRig(t, nil)
	s := rig.source
	open := liveModel(t, rig.adapters[0], s)
	want := pictures(units, 1, 0, 1, 2)
	placeFence(s, true)
	handVideo(s, want...)
	time.Sleep(50 * time.Millisecond)
	require.Empty(t, open.session.saw())
	placeFence(s, false)
	sawVideo(t, open, want)
}

// The next generation, on the same worker, after a planned move or after a
// takeover, starts from a keyframe of its own; nothing the previous session
// had queued or received continues in it.
func TestModelVideoNewGeneration(t *testing.T) {
	units := h264Units(t)
	for name, replace := range map[string]func(*testing.T, *modelMoveRig, scriptOpen) (*session, *scriptAdapter){
		"same worker": func(t *testing.T, r *modelMoveRig, open scriptOpen) (*session, *scriptAdapter) {
			open.session.drop(realtime.NewFailure(realtime.ReasonNetwork, "test"))
			require.Eventually(t, func() (ended bool) {
				readModel(r.source, func(m *modelHost) { ended = m.live == nil && m.video.wake == nil })
				return ended
			}, 5*time.Second, time.Millisecond, "no session takes video")
			return r.source, r.adapters[0]
		},
		"planned move": func(t *testing.T, r *modelMoveRig, _ scriptOpen) (*session, *scriptAdapter) {
			return r.move(t, nil), r.adapters[1]
		},
		"takeover": func(t *testing.T, r *modelMoveRig, _ scriptOpen) (*session, *scriptAdapter) {
			target, _ := r.takeover(t, 1)
			return target, r.adapters[1]
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := startVideoRig(t, nil)
			open := liveModel(t, rig.adapters[0], rig.source)
			settled(t, rig.source)
			before := pictures(units, 1, 0, 1, 2)
			handVideo(rig.source, before...)
			sawVideo(t, open, before)
			sourceIndex := videoPLIs(rig.source)
			require.EqualValues(t, 1, sourceIndex)
			placeFence(rig.source, name == "takeover") // the lost owner sends nothing more

			target, adapter := replace(t, rig, open)
			next := liveModel(t, adapter, target)
			require.EqualValues(t, 2, next.req.Scope.Generation)
			resumed := videoPLIs(target)
			require.GreaterOrEqual(t, resumed, sourceIndex, "a used SRTCP index is never sent again")
			pinnedClock(target).add(time.Second)
			inter := pictures(units, before[len(before)-1].Seq+1, 3, 4)
			handVideo(target, inter...)
			require.Equal(t, resumed+1, videoPLIs(target))
			key := pictures(units, inter[len(inter)-1].Seq+1, 0, 1)
			handVideo(target, key...)
			sawVideo(t, next, key)
		})
	}
}
