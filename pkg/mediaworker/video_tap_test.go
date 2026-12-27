package mediaworker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/relaishq/relais/internal/agenthost"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/vp8decode"
	"github.com/stretchr/testify/require"
)

func TestVideoKeyframeWaitBackoff(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	var k keyframeWait
	k.enter(t0, false)
	require.True(t, k.due(t0), "the first request of a fresh wait goes at once")
	k.requested(t0)
	require.False(t, k.due(at(499*time.Millisecond)))
	require.True(t, k.due(at(500*time.Millisecond)))
	k.requested(at(500 * time.Millisecond))
	require.False(t, k.due(at(1499*time.Millisecond)))
	require.True(t, k.due(at(1500*time.Millisecond)))
	k.requested(at(1500 * time.Millisecond))
	require.False(t, k.due(at(3499*time.Millisecond)))
	require.True(t, k.due(at(3500*time.Millisecond)), "spacing caps at 2 s")
	k.requested(at(3500 * time.Millisecond))
	require.True(t, k.due(at(5500*time.Millisecond)))

	// A keyframe decodes, then the path breaks again 1 s later: no reset.
	k.keyframeQueued()
	require.False(t, k.due(at(4*time.Second)), "no requests while not waiting")
	k.decoded(at(4*time.Second), true, k.gen)
	k.decoded(at(5*time.Second), false, k.gen)
	k.enter(at(5*time.Second), false)
	require.False(t, k.due(at(5*time.Second)), "a break right after a keyframe keeps the 2 s spacing")
	require.True(t, k.due(at(5500*time.Millisecond)))
	k.requested(at(5500 * time.Millisecond))

	// Five seconds of continuous decoding reset the backoff.
	k.keyframeQueued()
	k.decoded(at(6*time.Second), true, k.gen)
	k.decoded(at(10*time.Second), false, k.gen)
	require.NotZero(t, k.step, "4 s of decoding is not enough")
	k.decoded(at(11*time.Second), false, k.gen)
	require.Zero(t, k.step)
	k.enter(at(11*time.Second), false)
	require.True(t, k.due(at(11*time.Second)))
	k.requested(at(11 * time.Second))
	require.False(t, k.due(at(11400*time.Millisecond)), "backoff restarts at 0.5 s")
}

func TestVideoKeyframeWaitOverloadSpacing(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	var k keyframeWait
	k.enter(t0, true)
	require.False(t, k.due(t0), "an overload wait does not request at once")
	require.False(t, k.due(at(4999*time.Millisecond)))
	require.True(t, k.due(at(5*time.Second)))
	k.requested(at(5 * time.Second))
	k.enter(at(6*time.Second), false) // a loss break during the overload wait
	require.False(t, k.due(at(9999*time.Millisecond)), "loss during an overload wait keeps 5 s spacing")
	require.True(t, k.due(at(10*time.Second)))
	k.requested(at(10 * time.Second))
	k.keyframeQueued()
	queued := k.gen
	k.enter(at(10050*time.Millisecond), true) // the queue overflows again before K decodes
	k.decoded(at(10100*time.Millisecond), true, queued)
	require.True(t, k.overload, "a keyframe queued before the latest overload does not end it")
	k.keyframeQueued()
	k.decoded(at(10100*time.Millisecond), true, k.gen)
	require.False(t, k.overload, "a decoded keyframe ends the overload limit")
	k.enter(at(13*time.Second), false)
	require.True(t, k.due(at(13*time.Second)), "after the overload ends, loss backoff applies (2 s since the last request)")
}

// vp8Packet builds one VP8 RTP payload with a 15-bit PictureID, or without
// a PictureID when noPID is set.
func vp8Packet(start, key, noPID bool, pid uint16) []byte {
	b0 := byte(0x80) // X
	if start {
		b0 |= 0x10 // S, partition 0
	}
	payload := []byte{b0, 0x80, 0x80 | byte(pid>>8), byte(pid)}
	if noPID {
		payload = []byte{b0 &^ 0x80}
	}
	switch {
	case !start:
		return append(payload, 0xaa)
	case key:
		return append(payload, 0x00)
	default:
		return append(payload, 0x01)
	}
}

type tapStream struct {
	noPID bool
	t     *videoTap
	now   time.Time
	seq   uint16
	pid   uint16
	ts    uint32
}

// frame pushes one two-packet frame; drop skips one of its packets, or both
// when drop is 2.
func (s *tapStream) frame(key bool, drop int) (requests int) {
	s.ts += 3000
	for i := range 2 {
		seq := s.seq
		s.seq++
		if i == drop || drop == 2 {
			continue
		}
		in := &rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: s.ts, Marker: i == 1, SSRC: 7}, Payload: vp8Packet(i == 0, key, s.noPID, s.pid)}
		if s.t.push(in, uint64(seq), s.now) {
			requests++
			s.t.requested(s.now)
		}
		s.now = s.now.Add(time.Millisecond)
	}
	s.pid = (s.pid + 1) & 0x7fff
	return requests
}

func (s *tapStream) padding() {
	in := &rtp.Packet{Header: rtp.Header{SequenceNumber: s.seq, Timestamp: s.ts, SSRC: 7, Padding: true, PaddingSize: 4}}
	s.seq++
	s.t.push(in, uint64(in.SequenceNumber), s.now)
}

func (s *tapStream) queued() (keys []bool, first []bool) {
	s.t.mu.Lock()
	defer s.t.mu.Unlock()
	for _, f := range s.t.queue {
		keys, first = append(keys, f.keyframe), append(first, f.first)
	}
	return keys, first
}

func (s *tapStream) skipped() map[string]uint64 {
	s.t.mu.Lock()
	defer s.t.mu.Unlock()
	out := map[string]uint64{}
	for i, n := range s.t.pending {
		if n > 0 {
			out[videoSkipReasons[i]] = n
		}
	}
	return out
}

func newTapStream(windows ...legacy.DuplicateWindow) *tapStream {
	return &tapStream{t: newVideoTap(&videoCounters{}, 2, windows), now: time.Unix(1000, 0), seq: 100}
}

func TestVideoTapContinuity(t *testing.T) {
	t.Run("clean stream", func(t *testing.T) {
		s := newTapStream()
		require.Equal(t, 1, s.frame(false, -1), "the first packet while waiting requests a keyframe")
		require.Zero(t, s.frame(true, -1), "within 0.5 s no second request")
		s.frame(false, -1)
		s.padding() // padding-only packets advance the sequence only
		s.frame(false, -1)
		keys, first := s.queued()
		require.Equal(t, []bool{true, false, false}, keys)
		require.Equal(t, []bool{true, false, false}, first)
		require.Equal(t, map[string]uint64{agent.SkipWaiting: 1}, s.skipped())
		require.EqualValues(t, 4, s.t.counters.frames.Load())
	})
	t.Run("lost packet", func(t *testing.T) {
		for _, lose := range []bool{false, true} { // the clean run is the control
			s := newTapStream()
			s.frame(true, -1)
			drop := -1
			if lose {
				drop = 0
			}
			s.frame(false, drop)
			s.frame(false, -1)
			s.frame(true, -1)
			keys, first := s.queued()
			if !lose {
				require.Equal(t, []bool{true, false, false, true}, keys)
				continue
			}
			require.Equal(t, []bool{true, true}, keys, "after the loss only the next keyframe is queued")
			require.Equal(t, []bool{true, true}, first)
			require.Equal(t, map[string]uint64{agent.SkipBroken: 1, agent.SkipWaiting: 1}, s.skipped())
		}
	})
	t.Run("lost last packet", func(t *testing.T) {
		s := newTapStream()
		s.frame(true, -1)
		s.frame(false, 1) // the marker packet is lost; the next timestamp ends the frame
		s.frame(false, -1)
		keys, _ := s.queued()
		require.Equal(t, []bool{true}, keys)
		require.Equal(t, map[string]uint64{agent.SkipBroken: 1, agent.SkipWaiting: 1}, s.skipped())
	})
	t.Run("whole frame lost", func(t *testing.T) {
		for _, lose := range []bool{false, true} { // the clean run is the control
			s := newTapStream()
			s.noPID = true // only the sequence number shows the loss
			s.frame(true, -1)
			if lose {
				s.frame(false, 2)
			} else {
				s.frame(false, -1)
			}
			s.frame(false, -1)
			keys, _ := s.queued()
			if !lose {
				require.Equal(t, []bool{true, false, false}, keys)
				continue
			}
			require.Equal(t, []bool{true}, keys, "a sequence gap between frames breaks the chain")
			require.Equal(t, map[string]uint64{agent.SkipWaiting: 1}, s.skipped())
		}
	})
	t.Run("picture id gap", func(t *testing.T) {
		s := newTapStream()
		s.frame(true, -1)
		s.pid++ // the sender dropped a whole frame before packetization
		s.frame(false, -1)
		keys, _ := s.queued()
		require.Equal(t, []bool{true}, keys)
		require.Equal(t, map[string]uint64{agent.SkipWaiting: 1}, s.skipped())
	})
	t.Run("duplicate window", func(t *testing.T) {
		s := newTapStream(legacy.DuplicateWindow{SSRC: 7, First: 100, Last: 103})
		s.frame(true, -1)
		s.frame(false, -1)
		s.frame(false, -1)
		s.frame(true, -1)
		keys, first := s.queued()
		require.Equal(t, []bool{true}, keys, "replayed frames never reach the decoder; the first live keyframe does")
		require.Equal(t, []bool{true}, first)
		require.Equal(t, map[string]uint64{agent.SkipReplay: 2, agent.SkipWaiting: 1}, s.skipped())
	})
	t.Run("duplicate window fault", func(t *testing.T) {
		// The negative-control seam: the replayed keyframe reaches the decoder.
		s := newTapStream(legacy.DuplicateWindow{SSRC: 7, First: 100, Last: 103})
		s.t.faults.NoDuplicateWindows = true
		s.frame(true, -1)
		s.frame(false, -1)
		keys, first := s.queued()
		require.Equal(t, []bool{true, false}, keys)
		require.Equal(t, []bool{true, false}, first)
		require.Empty(t, s.skipped())
	})
	t.Run("replay after decoding", func(t *testing.T) {
		for _, replay := range []bool{false, true} { // no window is the control
			var windows []legacy.DuplicateWindow
			if replay {
				windows = []legacy.DuplicateWindow{{SSRC: 7, First: 104, Last: 105}} // the third frame
			}
			s := newTapStream(windows...)
			s.frame(true, -1)
			s.frame(false, -1)
			s.frame(false, -1)
			s.frame(false, -1)
			keys, _ := s.queued()
			if !replay {
				require.Equal(t, []bool{true, false, false, false}, keys)
				continue
			}
			require.Equal(t, []bool{true, false}, keys, "a skipped replay frame breaks the decoder chain")
			require.Equal(t, map[string]uint64{agent.SkipReplay: 1, agent.SkipWaiting: 1}, s.skipped())
			require.True(t, s.t.wait.waiting)
		}
	})
	t.Run("too large wait", func(t *testing.T) {
		s := newTapStream()
		s.frame(true, -1) // the start request goes
		s.t.next()
		s.t.decodeFailed(skipTooLarge, s.now)
		for range 3 {
			s.now = s.now.Add(time.Second)
			require.Zero(t, s.frame(false, -1), "no keyframe requests while too large")
		}
		require.Equal(t, map[string]uint64{agent.SkipTooLarge: 4}, s.skipped())
		s.frame(true, -1) // a natural keyframe that fits
		k, _ := s.t.next()
		s.t.keyframeFits() // the decode loop, before it decodes
		s.t.decoded(s.now, k)
		require.False(t, s.t.tooLarge, "a keyframe whose header fits ends the too_large wait")
		s.now = s.now.Add(time.Second)
		require.Equal(t, 1, s.frame(false, 0), "a later loss requests keyframes again")
		require.Equal(t, map[string]uint64{agent.SkipTooLarge: 4, agent.SkipBroken: 1}, s.skipped())
	})
	t.Run("no copy while waiting", func(t *testing.T) {
		s := newTapStream()
		in := &rtp.Packet{Header: rtp.Header{SequenceNumber: 1, Timestamp: 1, SSRC: 7}, Payload: vp8Packet(true, false, false, 0)}
		s.t.push(in, 1, s.now)
		require.Empty(t, s.t.frame.data, "an inter frame that will be discarded is not copied")
	})
	t.Run("sequence and picture id wrap", func(t *testing.T) {
		s := newTapStream()
		s.seq, s.pid = 65534, 0x7ffe
		for i := range 4 {
			s.frame(i == 0, -1)
		}
		keys, _ := s.queued()
		require.Len(t, keys, 4, "%v", s.skipped())
	})
	t.Run("queue overflow", func(t *testing.T) {
		s := newTapStream()
		s.frame(true, -1)
		for range videoQueueFrames {
			s.frame(false, -1)
		}
		keys, _ := s.queued()
		require.Len(t, keys, videoQueueFrames)
		require.Equal(t, map[string]uint64{agent.SkipOverload: 1}, s.skipped())
		require.True(t, s.t.wait.overload)
		require.Zero(t, s.frame(false, -1), "an overload wait does not request at once")
		s.now = s.now.Add(videoOverloadSpacing)
		require.Equal(t, 1, s.frame(false, -1))
		require.EqualValues(t, 1, s.t.counters.requestsLoad.Load())
	})
}

// An overload wait entered after keyframe K was queued, but before K
// decodes: K's decode must not end the overload limit, or the next packet
// sends a loss-backoff request at once (review of 85c36c1).
func TestVideoOverloadOutlivesEarlierKeyframe(t *testing.T) {
	s := newTapStream()
	s.frame(true, -1) // K0; the start request is already sent
	f, _ := s.t.next()
	s.t.decoded(s.now, f)
	s.now = s.now.Add(2 * time.Second)
	s.frame(true, -1) // K1, queued while decoding
	for range videoQueueFrames {
		s.frame(false, -1) // the last one overflows
	}
	require.True(t, s.t.wait.overload)
	k1, _ := s.t.next()
	s.t.decoded(s.now, k1)
	require.True(t, s.t.wait.overload, "a keyframe queued before the overload wait does not end it")
	s.now = s.now.Add(10 * time.Millisecond)
	require.Zero(t, s.frame(false, -1), "the overload wait keeps its 5 s spacing")
	s.now = s.now.Add(videoOverloadSpacing)
	require.Equal(t, 1, s.frame(false, -1))
	require.EqualValues(t, 1, s.t.counters.requestsLoad.Load())
	require.EqualValues(t, 1, s.t.counters.requestsLoss.Load(), "only the start request is a loss request")
	// A keyframe queued after the overload began ends it.
	for {
		if _, ok := s.t.next(); !ok {
			break
		}
	}
	s.frame(true, -1)
	k2, _ := s.t.next()
	s.t.decoded(s.now, k2)
	require.False(t, s.t.wait.overload)
}

func testPicture() *vp8decode.Picture {
	return &vp8decode.Picture{Width: 2, Height: 2, I420: make([]byte, 6)}
}

func TestVideoMailboxRate(t *testing.T) {
	t0 := time.Unix(1000, 0)
	t.Run("idle actor", func(t *testing.T) {
		tap := newVideoTap(&videoCounters{}, 2, nil)
		var dispatched []time.Time
		offered := 0
		for i := range 90 { // 3 s at 30 fps
			now := t0.Add(time.Duration(i) * time.Second / 30)
			offered++
			if !tap.wants(now, i == 0) {
				tap.skip(skipRate)
				continue
			}
			tap.offer(tapFrame{first: i == 0}, testPicture(), now)
			p, skipped := tap.take(now)
			require.NotNil(t, p)
			require.Equal(t, i == 0, p.frame.first)
			tap.settle(true, skipped, skipCallback)
			dispatched = append(dispatched, now)
		}
		require.Len(t, dispatched, 6)
		for i := 1; i < len(dispatched); i++ {
			require.GreaterOrEqual(t, dispatched[i].Sub(dispatched[i-1]), 500*time.Millisecond, "never above Rate")
		}
		stats := tap.counters
		require.EqualValues(t, offered, stats.delivered.Load()+stats.skipped[skipRate].Load())
	})
	t.Run("busy actor", func(t *testing.T) {
		tap := newVideoTap(&videoCounters{}, 2, nil)
		tap.offer(tapFrame{first: true, timestamp: 1}, testPicture(), t0)
		for i, at := range []time.Duration{33 * time.Millisecond, 700 * time.Millisecond} {
			require.True(t, tap.wants(t0.Add(at), false), "a picture can always replace an undelivered one")
			tap.offer(tapFrame{timestamp: uint32(2 + i)}, testPicture(), t0.Add(at))
		}
		p, skipped := tap.take(t0.Add(time.Second))
		require.EqualValues(t, 3, p.frame.timestamp, "newest wins")
		require.True(t, p.frame.first, "first-after-wait survives replacement")
		// The second picture waited 667 ms, longer than 1/Rate, before replacement.
		require.Equal(t, map[string]uint64{agent.SkipReplaced: 1, agent.SkipStarved: 1}, skipped)
		tap.settle(false, skipped, skipCallback)
		tap.offer(tapFrame{timestamp: 99}, testPicture(), t0.Add(2*time.Second))
		_, again := tap.take(t0.Add(2 * time.Second))
		require.Equal(t, map[string]uint64{agent.SkipReplaced: 1, agent.SkipStarved: 1, agent.SkipCallback: 1}, again,
			"a dropped delivery keeps the earlier counts for the next one")
		tap.settle(true, again, skipCallback)
		tap.offer(tapFrame{timestamp: 100}, testPicture(), t0.Add(3*time.Second))
		_, cleared := tap.take(t0.Add(3 * time.Second))
		require.Empty(t, cleared)
		require.Len(t, tap.free, videoFreeBuffers, "replaced picture buffers are reused, up to the bound")
	})
	t.Run("close counts fence", func(t *testing.T) {
		c := &videoCounters{}
		tap := newVideoTap(c, 2, nil)
		tap.offer(tapFrame{}, testPicture(), t0)
		tap.queue = []tapFrame{{}, {}}
		tap.close(true)
		tap.close(false)
		require.EqualValues(t, 4, c.skipped[skipFence].Load(), "mailbox, two queued and one decoding")
		p, _ := tap.take(t0)
		require.Nil(t, p)
	})
}

func readFixtureFrames(t *testing.T) [][]byte {
	t.Helper()
	data, err := os.ReadFile("../callharness/testdata/caller-video.ivf")
	require.NoError(t, err)
	reader, _, err := ivfreader.NewWith(bytes.NewReader(data))
	require.NoError(t, err)
	var frames [][]byte
	for {
		frame, _, err := reader.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return frames
		}
		require.NoError(t, err)
		frames = append(frames, frame)
	}
}

type videoRecorder struct {
	mu        sync.Mutex
	frames    []*agent.VideoFrame
	dispatch  []time.Time
	handle    time.Duration
	save      time.Duration
	state     agent.State
	restores  int
	saveCalls int
}

func (a *videoRecorder) Handle(_ context.Context, e agent.Event) (agent.Effects, error) {
	a.mu.Lock()
	delay := a.handle
	a.mu.Unlock()
	time.Sleep(delay) // ignores cancellation, like a slow handler
	a.mu.Lock()
	defer a.mu.Unlock()
	if e.Kind == agent.VideoInput {
		a.frames = append(a.frames, e.Video)
		a.dispatch = append(a.dispatch, e.At)
	}
	if e.Kind == agent.VideoInput || e.Kind == agent.AudioInput {
		a.state.Bytes = append(a.state.Bytes, 1)
	}
	return agent.Effects{}, nil
}
func (a *videoRecorder) Save(ctx context.Context) (agent.State, error) {
	a.mu.Lock()
	delay := a.save
	a.saveCalls++
	a.mu.Unlock()
	select { // Save honours its deadline
	case <-time.After(delay):
	case <-ctx.Done():
		return agent.State{}, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return agent.State{Version: 1, Bytes: bytes.Clone(a.state.Bytes)}, nil
}
func (a *videoRecorder) Restore(_ context.Context, s agent.State) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.restores++
	a.state = agent.State{Version: 1, Bytes: bytes.Clone(s.Bytes)}
	return nil
}
func (a *videoRecorder) delivered() []*agent.VideoFrame {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*agent.VideoFrame(nil), a.frames...)
}

func videoRegistration(a agent.Agent, rate float64) legacy.Factory {
	return agenthost.Factory(agenthost.Registration{Name: "video/v1", Factory: func(agent.FactoryArgs) agent.Agent { return a },
		Video: &agent.VideoInputConfig{Rate: rate}})
}

type keyframeTraces struct {
	mu       sync.Mutex
	triggers []string
}

func (k *keyframeTraces) record(p PacketTrace) {
	if p.Origin != "keyframe-request" {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.triggers = append(k.triggers, p.Trigger)
}

// TestVideoInputDeliversDecodedFrames sends the caller video fixture through
// the packet path: the agent receives decoded pictures equal to the reference
// decode, at no more than Rate, never twice, with exact accounting. A
// registration without video is the control: it does no decode work.
func TestVideoInputDeliversDecodedFrames(t *testing.T) {
	frames := readFixtureFrames(t)
	ref, err := vp8decode.New(vp8decode.DefaultMaxPixels)
	require.NoError(t, err)
	want := map[uint32][]byte{}
	for i, f := range frames {
		pic, err := ref.Decode(f)
		require.NoError(t, err)
		want[uint32(i)*3000] = pic.I420
	}
	send := func(t *testing.T, factory legacy.Factory, traces func(PacketTrace), video ...[][]byte) (*Worker, *session) {
		w, s, caller := packetSession(t, factory, traces)
		frames := frames[:45]
		if len(video) > 0 {
			frames = video[0]
		}
		payloader := codecs.VP8Payloader{EnablePictureID: true}
		seq := uint16(500)
		start := time.Now()
		for i, f := range frames[:45] {
			packets := payloader.Payload(400, f)
			for j, p := range packets {
				s.handleRTP(callerVP8(t, caller, 4242, seq, uint32(i)*3000, j == len(packets)-1, p))
				seq++
			}
			time.Sleep(time.Until(start.Add(time.Duration(i+1) * time.Second / 30)))
		}
		return w, s
	}
	t.Run("video agent", func(t *testing.T) {
		a := &videoRecorder{}
		traces := &keyframeTraces{}
		w, s := send(t, videoRegistration(a, 5), traces.record)
		require.Eventually(t, func() bool { return len(a.delivered()) >= 5 }, 5*time.Second, 5*time.Millisecond, "stats %+v delivered %d", w.VideoStats(), len(a.delivered()))
		require.Eventually(t, func() bool {
			s.video.mu.Lock()
			defer s.video.mu.Unlock()
			return len(s.video.queue) == 0
		}, 5*time.Second, 5*time.Millisecond, "the decoder drains its queue")
		s.close()
		require.Eventually(t, func() bool {
			v := w.VideoStats()
			sum := v.Delivered
			for _, n := range v.Skipped {
				sum += n
			}
			return v.Frames == 45 && sum == 45
		}, 5*time.Second, 5*time.Millisecond, "every finished frame is delivered or skipped by reason: %+v", w.VideoStats())
		got := a.delivered()
		v := w.VideoStats()
		t.Logf("video stats: %+v", v)
		// A Handle still running when close stops the session is restored and
		// counted as fence, not delivered.
		require.True(t, uint64(len(got)) >= v.Delivered && uint64(len(got)) <= v.Delivered+v.Skipped[agent.SkipFence], "%d handled, %+v", len(got), v)
		require.EqualValues(t, 45-v.Skipped[agent.SkipOverload]-v.Skipped[agent.SkipWaiting], v.Decodes, "every queued frame decodes, whatever the delivery rate: %+v", v)
		seen := map[uint32]bool{}
		var reported uint64
		for i, f := range got {
			require.False(t, seen[f.Timestamp], "frame %d delivered twice", f.Timestamp)
			seen[f.Timestamp] = true
			if i == 0 || f.FirstAfterWait {
				// Later waits happen only after a counted break or overload.
				require.True(t, f.FirstAfterWait && (i == 0 || v.Skipped[agent.SkipOverload]+v.Skipped[agent.SkipBroken] > 0), "delivery %d: %+v", i, v)
			}
			require.EqualValues(t, 4242, f.Track.SSRC)
			require.Equal(t, image420(f), want[f.Timestamp], "picture %d equals the reference decode", f.Timestamp)
			for _, n := range f.Skipped {
				reported += n
			}
		}
		require.LessOrEqual(t, reported+uint64(len(got)), uint64(45))
		a.mu.Lock()
		// The first delivery is the live keyframe, unless a newer picture
		// replaced it in the mailbox while the actor was busy.
		require.True(t, got[0].Keyframe || v.Skipped[agent.SkipReplaced]+v.Skipped[agent.SkipStarved] > 0, "%+v", v)
		// TestVideoMailboxRate checks the exact spacing on a fake clock. Here
		// Event.At trails the rate clock by scheduling jitter, so count instead:
		// apart from first-after-wait frames, no more than one per 1/Rate.
		paced := 0
		for _, f := range got[1:] {
			if !f.FirstAfterWait {
				paced++
			}
		}
		span := a.dispatch[len(a.dispatch)-1].Sub(a.dispatch[0])
		require.LessOrEqual(t, paced, int(span/(200*time.Millisecond))+1, "never above Rate: %d in %v", paced, span)
		a.mu.Unlock()
		traces.mu.Lock()
		require.Contains(t, traces.triggers, "agent-wait", "the first video packet while waiting requests a keyframe")
		traces.mu.Unlock()
		require.EqualValues(t, 1, w.VideoStats().KeyframeRequestsLoss)
	})
	t.Run("too large", func(t *testing.T) {
		// The caller's first keyframe claims 4000x3000, above MaxPixels. The
		// tap waits without asking for keyframes (only the start request
		// goes) and resumes on the fixture's next natural keyframe, frame 30.
		big := bytes.Clone(frames[0])
		require.Equal(t, []byte{0x9d, 0x01, 0x2a}, big[3:6], "VP8 keyframe start code")
		big[6], big[7], big[8], big[9] = 4000&0xff, 4000>>8, 3000&0xff, 3000>>8
		stream := append([][]byte{big}, frames[1:45]...)
		a := &videoRecorder{}
		traces := &keyframeTraces{}
		w, s := send(t, videoRegistration(a, 5), traces.record, stream)
		require.Eventually(t, func() bool { return len(a.delivered()) > 0 }, 5*time.Second, 5*time.Millisecond, "%+v", w.VideoStats())
		s.close()
		v := w.VideoStats()
		require.EqualValues(t, 30, v.Skipped[agent.SkipTooLarge], "the refused keyframe and the 29 frames after it: %+v", v)
		require.Zero(t, v.Skipped[agent.SkipDisabled], "too_large does not disable video: %+v", v)
		if v.Skipped[agent.SkipOverload] == 0 {
			// A loaded runner can overflow the queue after delivery resumes;
			// that wait is counted as overload and waiting, not too_large.
			require.Zero(t, v.Skipped[agent.SkipWaiting], "%+v", v)
		}
		got := a.delivered()
		require.EqualValues(t, 30*3000, got[0].Timestamp, "delivery resumes on the next keyframe that fits")
		require.True(t, got[0].FirstAfterWait && got[0].Keyframe)
		require.Equal(t, image420(got[0]), want[got[0].Timestamp])
		require.EqualValues(t, 1, v.KeyframeRequestsLoss, "no agent-wait requests while too large")
		traces.mu.Lock()
		defer traces.mu.Unlock()
		require.Equal(t, []string{"agent-wait"}, traces.triggers)
	})
	t.Run("too large, then a fitting keyframe that fails", func(t *testing.T) {
		// The caller shrinks, but its first keyframe that fits is cut short
		// (#720 slice 1.2 review): its header shows 320x240, then decoding
		// fails. The fitting header ends the too_large wait before decode, so
		// the decode_error wait asks for a keyframe again and the frames after
		// it count as waiting, not too_large.
		big := bytes.Clone(frames[0])
		big[6], big[7], big[8], big[9] = 4000&0xff, 4000>>8, 3000&0xff, 3000>>8
		require.False(t, frames[30][0]&1 == 1, "frame 30 is a keyframe")
		cut := bytes.Clone(frames[30][:20])
		stream := append(append(append([][]byte{big}, frames[1:30]...), cut), frames[31:45]...)
		a := &videoRecorder{}
		traces := &keyframeTraces{}
		w, s := send(t, videoRegistration(a, 5), traces.record, stream)
		require.Eventually(t, func() bool {
			v := w.VideoStats()
			sum := v.Delivered
			for _, n := range v.Skipped {
				sum += n
			}
			return v.Frames == 45 && sum == 45
		}, 5*time.Second, 5*time.Millisecond, "%+v", w.VideoStats())
		s.close()
		v := w.VideoStats()
		require.Empty(t, a.delivered(), "nothing decodable follows the cut keyframe")
		require.EqualValues(t, 30, v.Skipped[agent.SkipTooLarge], "only the refused keyframe and the 29 frames before the fitting one: %+v", v)
		require.EqualValues(t, 1, v.Skipped[agent.SkipDecodeError], "%+v", v)
		require.EqualValues(t, 14, v.Skipped[agent.SkipWaiting], "%+v", v)
		require.EqualValues(t, 2, v.KeyframeRequestsLoss, "the start request, then one after the decode error: %+v", v)
		traces.mu.Lock()
		defer traces.mu.Unlock()
		require.Equal(t, []string{"agent-wait", "agent-wait"}, traces.triggers)
	})
	t.Run("no video registration", func(t *testing.T) {
		w, s := send(t, agenthost.Factory(agenthost.Registration{Name: "quiet/v1", Factory: func(agent.FactoryArgs) agent.Agent { return quietV2Agent{} }}), nil)
		s.mu.Lock()
		packets := s.state.Video.Packets
		s.mu.Unlock()
		require.Positive(t, packets, "echo continues")
		require.Equal(t, VideoStats{Skipped: map[string]uint64{}}, w.VideoStats(), "no tap, no decode work")
	})
}

func image420(f *agent.VideoFrame) []byte {
	p := f.Picture
	return append(append(bytes.Clone(p.Y), p.Cb...), p.Cr...)
}

// TestVideoHandleDeadlineSplit: only VideoInput's Handle has the 20 ms
// deadline; Save and admission keep the full CallbackTimeout.
func TestVideoHandleDeadlineSplit(t *testing.T) {
	setup := func(t *testing.T, handle, save time.Duration) (*Worker, *session, *videoRecorder) {
		a := &videoRecorder{state: agent.State{Version: 1, Bytes: []byte("accepted")}}
		w, s := v2UnitSession(t, a, func(c *AgentConfig) { c.Factory = videoRegistration(a, 1) })
		require.NoError(t, s.initAgent(false, ResumeOptions{}))
		require.NotNil(t, s.video)
		_, err := (acceptedEvents{s}).submit(agent.Event{Kind: agent.Started}, eventLive)
		require.NoError(t, err)
		a.mu.Lock()
		a.handle, a.save = handle, save
		a.mu.Unlock()
		return w, s, a
	}
	video := agent.Event{ID: "video/1/1", Kind: agent.VideoInput, Video: &agent.VideoFrame{}}
	t.Run("short handle, slow save accepted", func(t *testing.T) {
		_, s, a := setup(t, time.Millisecond, 50*time.Millisecond)
		_, err := (acceptedEvents{s}).submit(video, eventLive)
		require.NoError(t, err)
		require.Equal(t, []byte("accepted\x01"), s.unit.agent.latest.State.Bytes)
		require.Len(t, a.delivered(), 1)
	})
	t.Run("slow handle quarantined, call continues", func(t *testing.T) {
		w, s, a := setup(t, 30*time.Millisecond, 0)
		before := w.AgentStats().CallbackDeadlines
		_, err := (acceptedEvents{s}).submit(video, eventLive)
		require.ErrorIs(t, err, errVideoDropped)
		require.Equal(t, []byte("accepted"), s.unit.agent.latest.State.Bytes, "state restored")
		a.mu.Lock()
		require.Equal(t, []byte("accepted"), a.state.Bytes, "Restore ran")
		a.mu.Unlock()
		require.Equal(t, before, w.AgentStats().CallbackDeadlines, "video Handle misses have their own counter")
		require.EqualValues(t, 1, w.VideoStats().HandleDeadlines)
		require.NoError(t, s.ctx.Err())

		// Through the actor path the frame counts as callback, and the next
		// delivery reports it.
		s.video.offer(tapFrame{ssrc: 1, index: 2, first: true}, testPicture(), time.Now())
		require.NoError(t, s.deliverVideo())
		require.EqualValues(t, 1, w.VideoStats().Skipped[agent.SkipCallback])
		a.mu.Lock()
		a.handle = time.Millisecond
		a.mu.Unlock()
		s.video.offer(tapFrame{ssrc: 1, index: 3, first: true}, testPicture(), time.Now())
		require.NoError(t, s.deliverVideo())
		got := a.delivered()
		require.Equal(t, map[string]uint64{agent.SkipCallback: 1}, got[len(got)-1].Skipped)
		require.EqualValues(t, 1, w.VideoStats().Delivered)
	})
	t.Run("close mid-dispatch counts fence", func(t *testing.T) {
		w, s, _ := setup(t, time.Millisecond, 0)
		s.video.offer(tapFrame{ssrc: 1, index: 2, first: true}, testPicture(), time.Now())
		s.close()
		require.NoError(t, s.deliverVideo())
		v := w.VideoStats()
		require.EqualValues(t, 1, v.Skipped[agent.SkipFence], "%+v", v)
		require.Zero(t, v.Skipped[agent.SkipCallback])
	})
	t.Run("control: audio handle has no 20 ms limit", func(t *testing.T) {
		_, s, _ := setup(t, 30*time.Millisecond, 0)
		in := legacy.Input{Payload: []byte{1}, Progress: legacy.Progress{SSRC: 1, Index: 1}}
		_, err := (acceptedEvents{s}).submit(agent.Event{ID: "audio/1/1", Kind: agent.AudioInput, Input: &in}, eventLive)
		require.NoError(t, err)
	})
	// One late Save is a stall of the host: the input is dropped, the accepted
	// state is back and the call goes on. Two in a row end the call.
	audio := agent.Event{ID: "audio/1/1", Kind: agent.AudioInput, Input: &legacy.Input{Payload: []byte{1}, Progress: legacy.Progress{SSRC: 1, Index: 1}}}
	for _, tc := range []struct {
		event   agent.Event
		dropped error
	}{{audio, nil}, {video, errVideoDropped}} {
		t.Run("late save/"+string(tc.event.Kind), func(t *testing.T) {
			_, s, a := setup(t, time.Millisecond, 150*time.Millisecond)
			save := func(d time.Duration) {
				a.mu.Lock()
				defer a.mu.Unlock()
				a.save = d
			}
			submit := func() error {
				_, err := (acceptedEvents{s}).submit(tc.event, eventLive)
				return err
			}
			for range 2 { // an accepted event between two stalls resets the count
				before := cloneAgentState(s.unit.agent.latest)
				require.ErrorIs(t, submit(), tc.dropped)
				require.True(t, agentStateEqual(before, s.unit.agent.latest), "the dropped input published nothing")
				a.mu.Lock()
				require.Equal(t, before.State.Bytes, a.state.Bytes, "Restore ran")
				a.mu.Unlock()
				require.NoError(t, s.ctx.Err())
				save(0)
				require.NoError(t, submit())
				require.Equal(t, append(before.State.Bytes, 1), s.unit.agent.latest.State.Bytes)
				save(150 * time.Millisecond)
			}
			require.ErrorIs(t, submit(), tc.dropped)
			err := submit()
			require.ErrorIs(t, err, legacy.ErrSave)
			require.NotErrorIs(t, err, errVideoDropped)
		})
	}
	t.Run("late save of another event is terminal", func(t *testing.T) {
		_, s, _ := setup(t, time.Millisecond, 150*time.Millisecond)
		_, err := (acceptedEvents{s}).submit(agent.Event{ID: "timer/1", Kind: agent.TimerFired, Timer: &agent.TimerNotice{ID: "t", Generation: 1}}, eventLive)
		require.ErrorIs(t, err, legacy.ErrSave)
	})
}

func TestValidateVideoInput(t *testing.T) {
	require.NoError(t, ValidateVideoInput(nil))
	for _, rate := range []float64{-1, math.Inf(1), math.NaN()} {
		require.ErrorIs(t, ValidateVideoInput(&agent.VideoInputConfig{Rate: rate}), agent.ErrIncompatibleAgent)
	}
	err := ValidateVideoInput(&agent.VideoInputConfig{})
	if vp8decode.BuiltWithNoAsm {
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, err, vp8decode.ErrAssemblyBuild, "a Go registration that decodes video needs the noasm build")
	}
	_, err = New(Config{Agent: AgentConfig{Registrations: map[string]legacy.Factory{"video/v1": videoRegistration(quietV2Agent{}, -1)}}})
	require.ErrorIs(t, err, agent.ErrIncompatibleAgent, "New refuses an invalid video declaration at startup")
	require.Equal(t, 1.0, (&agent.VideoInputConfig{}).Effective(5))
	require.Equal(t, 5.0, (&agent.VideoInputConfig{Rate: 30}).Effective(5), "the operator ceiling caps Rate")
}
