package mediaworker

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/workerprobe"
	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/vp8decode"
)

// ADR 0019 bounds for the video tap of a session whose agent declares video.
const (
	videoQueueFrames     = 8
	videoQueueBytes      = 2 << 20
	videoFrameBytes      = 8 << 20 // frameCollector's in-frame bounds
	videoFramePackets    = 8192
	videoHandleTimeout   = 20 * time.Millisecond
	videoBackoffReset    = 5 * time.Second // continuous decoding that resets the backoff
	videoOverloadSpacing = 5 * time.Second
	videoFreeBuffers     = 2
	defaultVideoMaxRate  = 5.0
)

// videoBackoff is the spacing after the n-th agent-wait request since the
// backoff last reset: the first request goes at once, then 0.5 s, 1 s and 2 s.
var videoBackoff = [...]time.Duration{0, 500 * time.Millisecond, time.Second, 2 * time.Second}

// VideoConfig holds the operator's limits for agent video input.
type VideoConfig struct {
	// MaxPixels refuses larger keyframes (outcome too_large). Agents cannot
	// raise it. Default 1920×1088.
	MaxPixels int
	// MaxRate caps every registration's VideoInputConfig.Rate. Default 5.
	MaxRate float64
	// DecodeSlots bounds concurrent decodes on the worker. Each decoder runs
	// on one thread, so one slot is one core at most. Default half the CPUs.
	DecodeSlots int
}

func (c VideoConfig) defaults() VideoConfig {
	if c.MaxPixels <= 0 {
		c.MaxPixels = vp8decode.DefaultMaxPixels
	}
	if c.MaxRate <= 0 {
		c.MaxRate = defaultVideoMaxRate
	}
	if c.DecodeSlots <= 0 {
		c.DecodeSlots = max(1, runtime.NumCPU()/2)
	}
	return c
}

// ValidateVideoInput checks a registration's video declaration at startup.
// A Go registration decodes in the worker, which ADR 0019 allows only in a
// noasm build: it fails with vp8decode.ErrAssemblyBuild otherwise.
func ValidateVideoInput(c *agent.VideoInputConfig) error {
	if c == nil {
		return nil
	}
	if !c.Valid() {
		return fmt.Errorf("%w: video input rate %v is not a finite positive rate", agent.ErrIncompatibleAgent, c.Rate)
	}
	if !vp8decode.BuiltWithNoAsm {
		return vp8decode.ErrAssemblyBuild
	}
	return nil
}

func validateVideoRegistrations(cfg AgentConfig) error {
	for name, factory := range cfg.Registrations {
		if factory == nil {
			continue // ValidateSnapshotProfiles reports the missing adapter.
		}
		if adapter, ok := factory("").(*agenthost.Adapter); ok && adapter != nil {
			if err := ValidateVideoInput(adapter.Registration.Video); err != nil {
				return fmt.Errorf("registration %q: %w", name, err)
			}
		}
	}
	return nil
}

var videoSkipReasons = [...]string{
	agent.SkipRate, agent.SkipReplaced, agent.SkipStarved, agent.SkipWaiting, agent.SkipBroken,
	agent.SkipOverload, agent.SkipDecodeError, agent.SkipTooLarge, agent.SkipDecodePanic,
	agent.SkipReplay, agent.SkipCallback, agent.SkipFence, agent.SkipDisabled,
}

type videoSkip uint8

const (
	skipRate videoSkip = iota
	skipReplaced
	skipStarved
	skipWaiting
	skipBroken
	skipOverload
	skipDecodeError
	skipTooLarge
	skipDecodePanic
	skipReplay
	skipCallback
	skipFence
	skipDisabled
)

// videoCounters are lifetime worker counters. Sessions without a video
// agent never touch them.
type videoCounters struct {
	frames, delivered          atomic.Uint64
	handleDeadlines            atomic.Uint64
	skipped                    [len(videoSkipReasons)]atomic.Uint64
	decodes, decodeNS          atomic.Uint64
	requestsLoss, requestsLoad atomic.Uint64
}

// VideoStats are lifetime agent video counters, with no session labels.
// Frames counts frames the video taps finished; once every tap has closed,
// Frames equals Delivered plus the sum of Skipped.
type VideoStats struct {
	Frames, Delivered        uint64
	Skipped                  map[string]uint64
	Decodes                  uint64
	DecodeTime               time.Duration
	KeyframeRequestsLoss     uint64 // agent-wait requests of a loss or start wait
	KeyframeRequestsOverload uint64 // agent-wait requests of an overload wait
	HandleDeadlines          uint64 // VideoInput Handle calls past their 20 ms deadline
}

func (w *Worker) VideoStats() VideoStats {
	c := &w.video
	stats := VideoStats{Frames: c.frames.Load(), Delivered: c.delivered.Load(), Skipped: map[string]uint64{},
		Decodes: c.decodes.Load(), DecodeTime: time.Duration(c.decodeNS.Load()),
		KeyframeRequestsLoss: c.requestsLoss.Load(), KeyframeRequestsOverload: c.requestsLoad.Load(),
		HandleDeadlines: c.handleDeadlines.Load()}
	for i, reason := range videoSkipReasons {
		if n := c.skipped[i].Load(); n > 0 {
			stats.Skipped[reason] = n
		}
	}
	return stats
}

// keyframeWait is the tap's keyframe rule. It is pure state over a supplied
// clock. Waiting means the decoder has no usable reference: the tap discards
// inter frames and requests keyframes with backoff.
type keyframeWait struct {
	waiting       bool
	overload      bool      // set by an overload wait; cleared only when a keyframe decodes
	overloadSince time.Time // start of the overload wait
	last          time.Time // last agent-wait request
	step          int       // requests since the backoff last reset
	decodingSince time.Time // start of continuous decoding; zero while waiting
	gen           uint64    // counts wait entries; a queued frame records it
	overloadGen   uint64    // gen when the overload wait began
}

func (k *keyframeWait) enter(now time.Time, overload bool) {
	k.waiting = true
	k.decodingSince = time.Time{}
	k.gen++
	if overload {
		// A new overload, even during an overload wait, moves the generation:
		// a keyframe queued before it says nothing about it.
		if !k.overload {
			k.overload, k.overloadSince = true, now
		}
		k.overloadGen = k.gen
	}
}

// due reports whether a keyframe request may go now.
func (k *keyframeWait) due(now time.Time) bool {
	if !k.waiting {
		return false
	}
	if k.overload {
		return !now.Before(maxTime(k.last, k.overloadSince).Add(videoOverloadSpacing))
	}
	return k.step == 0 || !now.Before(k.last.Add(videoBackoff[min(k.step, len(videoBackoff)-1)]))
}

func (k *keyframeWait) requested(now time.Time) {
	k.last = now
	k.step++
}

// keyframeQueued ends discarding: a keyframe is on its way to the decoder.
// The decoder re-enters the wait if that keyframe fails.
func (k *keyframeWait) keyframeQueued() { k.waiting = false }

// decoded records a successful decode of a frame queued at wait generation
// gen. Only a keyframe queued after the overload wait began ends it: an
// earlier keyframe still in the queue says nothing about the overload. Only
// 5 s of continuous decoding resets the backoff, so a path that breaks right
// after each keyframe keeps the longest spacing.
func (k *keyframeWait) decoded(now time.Time, keyframe bool, gen uint64) {
	if keyframe && gen >= k.overloadGen {
		k.overload = false
	}
	if k.waiting {
		return
	}
	if k.decodingSince.IsZero() {
		k.decodingSince = now
	} else if now.Sub(k.decodingSince) >= videoBackoffReset {
		k.step = 0
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// tapFrame is one complete VP8 frame copied off the packet path.
type tapFrame struct {
	data      []byte // VP8 payloads without their descriptors
	ssrc      uint32
	index     uint64 // inbound SRTP index of the last packet
	timestamp uint32
	keyframe  bool
	first     bool   // the first keyframe queued after a wait
	gen       uint64 // keyframe wait generation when queued
	arrived   time.Time
}

// pendingPicture is a decoded picture in the one-slot mailbox.
type pendingPicture struct {
	frame tapFrame
	pic   *vp8decode.Picture
	at    time.Time // when it entered the mailbox
}

// videoTap follows one session's video track for a video agent. The packet
// path only copies under the packet lock; a per-session goroutine decodes.
// mu nests inside session.mu and guards every field below it.
type videoTap struct {
	counters *videoCounters
	interval time.Duration // 1/Rate
	windows  []legacy.DuplicateWindow
	signal   chan struct{} // a frame is queued
	ready    chan struct{} // a picture is in the mailbox

	mu sync.Mutex
	// Continuity between frames.
	haveSeq bool
	lastSeq uint16
	havePID bool
	pidMask uint16
	lastPID uint16
	// The frame being assembled.
	building bool
	frame    tapFrame
	packets  int
	broken   bool
	replay   bool

	wait     keyframeWait
	disabled bool
	// tooLarge holds a wait after a keyframe above MaxPixels. Asking for
	// another keyframe would bring the same size, so the tap sends no
	// requests; a later natural keyframe whose header fits (a browser sends
	// one when it changes resolution) ends it before decode, so a failed
	// decode of that keyframe asks again. Skipped frames count as too_large.
	tooLarge bool
	closed   bool
	faults   workerprobe.VideoFaults // test seam; zero in production

	queue      []tapFrame
	queueBytes int

	mailbox      *pendingPicture
	lastDispatch time.Time
	pending      [len(videoSkipReasons)]uint64 // skipped since the previous delivery
	free         [][]byte                      // picture buffers for reuse
}

func newVideoTap(c *videoCounters, rate float64, windows []legacy.DuplicateWindow) *videoTap {
	t := &videoTap{counters: c, interval: time.Duration(float64(time.Second) / rate), windows: windows,
		signal: make(chan struct{}, 1), ready: make(chan struct{}, 1)}
	t.wait.enter(time.Time{}, false)
	return t
}

func (t *videoTap) skipLocked(reason videoSkip) {
	t.pending[reason]++
	t.counters.skipped[reason].Add(1)
}

func (t *videoTap) inWindow(ssrc uint32, index uint64) bool {
	if t.faults.NoDuplicateWindows {
		return false
	}
	for _, w := range t.windows {
		if w.SSRC == ssrc && index >= w.First && index <= w.Last {
			return true
		}
	}
	return false
}

// push takes one authenticated packet of the video track. It runs under
// session.mu, copies at most the payload and never blocks. It reports whether
// the caller should request a keyframe for the tap (trigger agent-wait).
func (t *videoTap) push(in *rtp.Packet, index uint64, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.haveSeq && in.SequenceNumber != t.lastSeq+1 && !t.faults.NoContinuity {
		// A lost or reordered packet. A frame in progress is incomplete.
		if t.building {
			t.broken = true
		}
		t.wait.enter(now, false)
	}
	t.haveSeq, t.lastSeq = true, in.SequenceNumber
	if len(in.Payload) == 0 && in.Padding {
		// Padding-only packets hold their place in the sequence only.
		return t.requestDueLocked(now)
	}
	if t.building && in.Timestamp != t.frame.timestamp {
		t.finishLocked(false, now) // the previous frame ended without its marker
	}
	var desc codecs.VP8Packet
	payload, err := desc.Unmarshal(in.Payload)
	if !t.building {
		t.startLocked(in, &desc, err, payload, now)
	} else if err != nil {
		t.broken = true
	}
	if t.inWindow(in.SSRC, index) {
		t.replay = true
	}
	t.packets++
	// Inter frames that arrive while waiting are discarded; copy nothing.
	if !t.broken && !t.replay && !t.disabled && !t.closed && (t.frame.keyframe || !t.wait.waiting) {
		if len(t.frame.data)+len(payload) > videoFrameBytes || t.packets > videoFramePackets {
			t.broken = true
			t.frame.data = nil
		} else {
			t.frame.data = append(t.frame.data, payload...)
		}
	}
	t.frame.index, t.frame.arrived = index, now
	if in.Marker {
		t.finishLocked(true, now)
	}
	return t.requestDueLocked(now)
}

func (t *videoTap) startLocked(in *rtp.Packet, desc *codecs.VP8Packet, err error, payload []byte, now time.Time) {
	t.building, t.packets, t.replay = true, 0, false
	t.broken = err != nil || desc.S != 1 || desc.PID != 0 || len(payload) == 0
	t.frame = tapFrame{ssrc: in.SSRC, timestamp: in.Timestamp, keyframe: !t.broken && payload[0]&1 == 0}
	if err != nil || desc.I == 0 {
		return
	}
	// With I set, the third descriptor byte starts the PictureID; its M bit
	// selects the 15-bit form.
	mask := uint16(0x7f)
	if in.Payload[2]&0x80 != 0 {
		mask = 0x7fff
	}
	if t.havePID && mask == t.pidMask && desc.PictureID != (t.lastPID+1)&mask && !t.faults.NoContinuity {
		t.wait.enter(now, false) // a whole frame is missing
	}
	t.havePID, t.pidMask, t.lastPID = true, mask, desc.PictureID
}

// finishLocked ends the frame being assembled: it is queued for decoding or
// counted as skipped under one reason.
func (t *videoTap) finishLocked(complete bool, now time.Time) {
	f := t.frame
	t.building, t.frame = false, tapFrame{}
	t.counters.frames.Add(1)
	switch {
	case t.closed:
		t.skipLocked(skipFence)
	case t.disabled:
		t.skipLocked(skipDisabled)
	case t.replay:
		// The decoder never sees replayed frames, so its chain needs a new keyframe.
		t.skipLocked(skipReplay)
		t.wait.enter(now, false)
	case !complete || t.broken:
		t.skipLocked(skipBroken)
		t.wait.enter(now, false)
	case t.wait.waiting && !f.keyframe:
		t.skipLocked(t.waitReasonLocked())
	case len(t.queue) >= videoQueueFrames || len(f.data) > videoQueueBytes-t.queueBytes:
		t.skipLocked(skipOverload)
		t.wait.enter(now, true)
	default:
		if t.wait.waiting {
			f.first = true
			t.wait.keyframeQueued()
		}
		f.gen = t.wait.gen
		t.queue = append(t.queue, f)
		t.queueBytes += len(f.data)
		select {
		case t.signal <- struct{}{}:
		default:
		}
	}
}

func (t *videoTap) requestDueLocked(now time.Time) bool {
	return !t.disabled && !t.closed && !t.tooLarge && !t.faults.NoAgentWait && t.wait.due(now)
}

// requested records an agent-wait keyframe request that was sent.
func (t *videoTap) requested(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wait.overload {
		t.counters.requestsLoad.Add(1)
	} else {
		t.counters.requestsLoss.Add(1)
	}
	t.wait.requested(now)
}

// next removes the oldest queued frame.
func (t *videoTap) next() (tapFrame, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.queue) == 0 || t.closed {
		return tapFrame{}, false
	}
	f := t.queue[0]
	t.queue[0] = tapFrame{}
	t.queue = t.queue[1:]
	t.queueBytes -= len(f.data)
	return f, true
}

func (t *videoTap) skip(reason videoSkip) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.skipLocked(reason)
}

// waitReasonLocked names the reason for a frame discarded while waiting.
func (t *videoTap) waitReasonLocked() videoSkip {
	if t.tooLarge {
		return skipTooLarge
	}
	return skipWaiting
}

// skipWaiting counts a frame the decoder discards while it needs a keyframe.
func (t *videoTap) skipWaiting() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.skipLocked(t.waitReasonLocked())
}

// decodeFailed counts a frame the decoder refused and waits for a keyframe.
// A decoder panic ends video input for the call. A keyframe above MaxPixels
// starts a too_large wait without keyframe requests (ADR 0019).
func (t *videoTap) decodeFailed(reason videoSkip, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.skipLocked(reason)
	if reason == skipTooLarge {
		t.tooLarge = true
	}
	if reason == skipDecodePanic {
		t.disabled = true
		for range t.queue {
			t.skipLocked(skipDisabled)
		}
		t.queue, t.queueBytes = nil, 0
		return
	}
	t.wait.enter(now, false)
}

func (t *videoTap) decoded(now time.Time, f tapFrame) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.wait.decoded(now, f.keyframe, f.gen)
}

// keyframeFits ends a too_large wait: the decoder is about to decode a
// keyframe whose header fits MaxPixels.
func (t *videoTap) keyframeFits() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.tooLarge = false
}

// wants reports whether a picture decoded now may enter the mailbox. The
// first picture after a wait goes at once; a picture can always replace an
// undelivered one; otherwise the previous dispatch must be 1/Rate ago.
func (t *videoTap) wants(now time.Time, first bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.wantsLocked(now, first)
}

func (t *videoTap) wantsLocked(now time.Time, first bool) bool {
	return first || t.mailbox != nil || t.lastDispatch.IsZero() || !now.Before(t.lastDispatch.Add(t.interval))
}

// buffer returns a reusable picture buffer, or nil.
func (t *videoTap) buffer() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n := len(t.free); n > 0 {
		b := t.free[n-1]
		t.free = t.free[:n-1]
		return b
	}
	return nil
}

func (t *videoTap) recycleLocked(p *vp8decode.Picture) {
	if p != nil && len(t.free) < videoFreeBuffers {
		t.free = append(t.free, p.I420)
	}
}

// offer puts a decoded picture in the one-slot mailbox. A newer picture
// replaces an undelivered one, which counts as replaced, or as starved when
// it waited longer than 1/Rate.
func (t *videoTap) offer(f tapFrame, pic *vp8decode.Picture, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		t.skipLocked(skipFence)
		return
	}
	if !t.wantsLocked(now, f.first) {
		// The actor dispatched since wants; the picture would exceed Rate.
		t.skipLocked(skipRate)
		t.recycleLocked(pic)
		return
	}
	if old := t.mailbox; old != nil {
		if now.Sub(old.at) > t.interval {
			t.skipLocked(skipStarved)
		} else {
			t.skipLocked(skipReplaced)
		}
		f.first = f.first || old.frame.first
		t.recycleLocked(old.pic)
	}
	t.mailbox = &pendingPicture{frame: f, pic: pic, at: now}
	select {
	case t.ready <- struct{}{}:
	default:
	}
}

// take removes the mailbox picture for dispatch and restarts the rate clock.
// skipped is the per-reason count since the previous delivery.
func (t *videoTap) take(now time.Time) (*pendingPicture, map[string]uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.mailbox
	if p == nil || t.closed {
		return nil, nil
	}
	t.mailbox = nil
	t.lastDispatch = now
	skipped := make(map[string]uint64)
	for i, n := range t.pending {
		if n > 0 {
			skipped[videoSkipReasons[i]] = n
		}
	}
	return p, skipped
}

// settle records the outcome of a dispatched picture. A delivery clears the
// counts it reported; a dropped picture counts under reason (callback, or
// fence when the session stopped mid-dispatch) and the agent sees the
// earlier counts again with the next delivery.
func (t *videoTap) settle(delivered bool, reported map[string]uint64, reason videoSkip) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !delivered {
		t.skipLocked(reason)
		return
	}
	t.counters.delivered.Add(1)
	for i, reason := range videoSkipReasons {
		t.pending[i] -= reported[reason]
	}
}

// mailboxAge is how long the current mailbox picture has waited.
func (t *videoTap) mailboxAge(now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.mailbox == nil {
		return 0
	}
	return now.Sub(t.mailbox.at)
}

// close ends the tenure: queued, decoding and mailbox frames count as fence.
// It is idempotent; frames finished later also count as fence.
func (t *videoTap) close(decoding bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if decoding {
		t.skipLocked(skipFence)
	}
	if t.closed {
		return
	}
	t.closed = true
	for range t.queue {
		t.skipLocked(skipFence)
	}
	t.queue, t.queueBytes = nil, 0
	if t.mailbox != nil {
		t.skipLocked(skipFence)
		t.mailbox = nil
	}
}
