//go:build !race

package callharness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/relaishq/relais/internal/agenthost"
	"github.com/relaishq/relais/internal/workerprobe"
	agent "github.com/relaishq/relais/pkg/agent/v2"
	"github.com/relaishq/relais/pkg/agent/videodemo"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/vp8decode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ADR 0019 slice 1 gates for a Go video agent. Decoding every caller frame
// at 30 fps needs a core under the race detector, so these run without it,
// in the timing jobs.
const (
	videoGateRate     = 2.0
	videoGateMoveGap  = 500 * time.Millisecond
	videoGateKillGap  = 1500 * time.Millisecond
	videoGateLatency  = 200 * time.Millisecond
	videoGateSteady   = 2500 * time.Millisecond // held after each event's first frame
	videoGateWait     = 4 * time.Second         // longest wait for a first frame
	videoGateRateSpan = 10 * time.Second
)

// videoGate observes one call: what the caller sent, what the demo agents
// handled, and every worker's keyframe requests.
type videoGate struct {
	log  *videodemo.Log
	ref  []uint64 // luma checksum by fixture position
	mu   sync.Mutex
	sent map[[2]uint32]VideoFrameSent
	all  []VideoFrameSent
	kfr  []mediaworker.PacketTrace
}

func newVideoGate(t *testing.T) *videoGate {
	t.Helper()
	dec, err := vp8decode.New(vp8decode.DefaultMaxPixels)
	require.NoError(t, err)
	reader, _, err := ivfreader.NewWith(bytes.NewReader(LongKeyframeIntervalVideo))
	require.NoError(t, err)
	g := &videoGate{log: &videodemo.Log{}, sent: map[[2]uint32]VideoFrameSent{}}
	for {
		frame, _, err := reader.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		pic, err := dec.Decode(frame)
		require.NoError(t, err)
		g.ref = append(g.ref, videodemo.LumaI420(pic.I420, pic.Width, pic.Height))
	}
	require.Len(t, g.ref, 300)
	return g
}

const requestStampSlack = 20 * time.Millisecond

func (g *videoGate) frameSent(f VideoFrameSent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sent[[2]uint32{f.SSRC, f.Timestamp}] = f
	g.all = append(g.all, f)
}

func (g *videoGate) trace(p mediaworker.PacketTrace) {
	if p.Origin != "keyframe-request" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.kfr = append(g.kfr, p)
}

func (g *videoGate) options(store sessionstore.Store, disableResumePLI bool) Options {
	return Options{Relay: true, Workers: 3, SessionStore: store, DisableResumePLI: disableResumePLI, PacketTrace: g.trace,
		// Like the other agent harness tests, allow a loaded runner a 2 s Save
		// budget; VideoInput Handle keeps its own 20 ms deadline.
		AgentCallbackTimeout: 2 * time.Second,
		Agent: func(name string) mediaworker.AgentConfig {
			f := agenthost.Factory(agenthost.Registration{Name: videodemo.Name, Factory: g.log.Factory(name), Video: &agent.VideoInputConfig{Rate: videoGateRate}})
			return mediaworker.AgentConfig{Factory: f}
		}}
}

// firstAfter is the first picture a worker handled after at.
func (g *videoGate) firstAfter(id, worker string, at time.Time) (videodemo.Picture, bool) {
	for _, p := range g.log.Pictures(id) {
		if p.Worker == worker && p.DispatchedAt.After(at) {
			return p, true
		}
	}
	return videodemo.Picture{}, false
}

// videoEvent is one move or takeover and what followed it.
type videoEvent struct {
	kind          string // move or takeover
	at            time.Time
	from, to      int
	toAddr        string
	first         videodemo.Picture
	found         bool
	gap           time.Duration
	callerSkipped int    // caller frames sent between the event and the first frame
	steady        int    // pictures in the steady period after the first frame
	keyframe      string // how the first frame's keyframe came to be
	trigger       string // the adopting worker's request that it answered
	failures      []string
}

func (e *videoEvent) limit() time.Duration {
	if e.kind == "move" {
		return videoGateMoveGap
	}
	return videoGateKillGap
}

// evaluate checks the first frame after an event: its time, and that it
// comes from a keyframe that answered the adopting worker's agent-wait
// request rather than from a loop point.
func (g *videoGate) evaluate(id string, e *videoEvent, strict bool) {
	deadline := time.Now().Add(videoGateWait)
	for !e.found && time.Now().Before(deadline) {
		e.first, e.found = g.firstAfter(id, strconv.Itoa(e.to), e.at)
		if !e.found {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !e.found {
		e.failures = append(e.failures, fmt.Sprintf("no frame within %v", videoGateWait))
		return
	}
	e.gap = e.first.DispatchedAt.Sub(e.at)
	if e.gap > e.limit() {
		e.failures = append(e.failures, fmt.Sprintf("gap %v > %v", e.gap.Round(time.Millisecond), e.limit()))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	sent, ok := g.sent[[2]uint32{e.first.SSRC, e.first.Timestamp}]
	if !ok {
		e.failures = append(e.failures, "first frame not sent by the caller")
		return
	}
	var key *VideoFrameSent
	for i := range g.all {
		f := &g.all[i]
		if f.At.After(e.at) && !f.At.After(sent.At) {
			e.callerSkipped++
			if f.Keyframe {
				key = f
			}
		}
	}
	e.callerSkipped-- // the first frame itself
	switch {
	case key == nil:
		e.keyframe = "none after the event"
		e.failures = append(e.failures, "first frame does not follow a keyframe sent after the event")
		return
	case key.Loop:
		e.keyframe = "loop point"
		e.failures = append(e.failures, "first frame from a loop-point keyframe")
		return
	case key.KeyframeRequestAt.IsZero():
		e.keyframe = "unrequested"
		e.failures = append(e.failures, "first frame from an unrequested keyframe")
		return
	}
	e.keyframe = fmt.Sprintf("answered a request received %v after the event", key.KeyframeRequestAt.Sub(e.at).Round(time.Millisecond))
	// The caller keeps the latest request it received and rewinds once on
	// its next frame tick, so the keyframe answers the adopting worker's
	// latest request sent no later than that receipt. The worker stamps
	// SentAt after the send returns, so a loaded runner can stamp it just
	// after the caller's receipt; requestStampSlack absorbs that.
	var answered *mediaworker.PacketTrace
	for i := range g.kfr {
		p := &g.kfr[i]
		if p.SessionID == id && p.Worker.String() == e.toAddr && !p.SentAt.Before(e.at.Add(-time.Second)) && !p.SentAt.After(key.KeyframeRequestAt.Add(requestStampSlack)) &&
			(answered == nil || !p.SentAt.Before(answered.SentAt)) {
			answered = p
		}
	}
	if answered == nil {
		e.failures = append(e.failures, "the first keyframe answers no request from the adopting worker")
		return
	}
	e.trigger = answered.Trigger
	// With the takeover resume request on, the worker sends it on the first
	// video packet and the SRTCP rate limit can hold the tap's agent-wait
	// request that follows; the keyframe then answers the resume request,
	// which the report names (ADR 0019, keyframe source).
	recovery := e.trigger == "resume" || strings.HasPrefix(e.trigger, "resume-") || e.trigger == "relay-change"
	if e.trigger != "agent-wait" && (strict || !recovery) {
		e.failures = append(e.failures, fmt.Sprintf("the first keyframe answers a %q request, not agent-wait", e.trigger))
	}
}

// videoGateRun is one call through moves and takeovers on a three-worker
// relay topology.
type videoGateRun struct {
	t       *testing.T
	g       *videoGate
	h       *Harness
	call    *Call
	id      string
	stop    func()
	sending chan error
	events  []*videoEvent
	// lifetimes holds every worker object, its name, and when it lived.
	lifetimes map[*mediaworker.Worker]*workerLifetime
	dead      int
	faults    workerprobe.VideoFaults
	closed    bool
	strict    bool // the first frame must answer agent-wait (resume requests off)
}

func startVideoGateRun(t *testing.T, g *videoGate, opts Options, call CallOptions, faults workerprobe.VideoFaults) *videoGateRun {
	t.Helper()
	disable := workerprobe.Enable()
	t.Cleanup(disable)
	h, err := Start(opts)
	require.NoError(t, err)
	r := &videoGateRun{t: t, g: g, h: h, dead: -1, strict: opts.DisableResumePLI, faults: faults, lifetimes: map[*mediaworker.Worker]*workerLifetime{}}
	for i, w := range h.workers.list {
		r.lifetimes[w] = &workerLifetime{name: strconv.Itoa(i)}
		require.NoError(t, workerprobe.SetVideoFaults(w.LocalAddr(), faults))
	}
	ctx, cancel := context.WithCancel(context.Background())
	call.Video, call.VideoData, call.VideoFrameSent = true, LongKeyframeIntervalVideo, g.frameSent
	r.call, err = h.Dial(ctx, call)
	require.NoError(t, err)
	r.id = r.call.SessionID()
	r.sending = make(chan error, 1)
	go func() { r.sending <- r.call.SendMedia(ctx, 10*time.Minute) }()
	r.stop = cancel
	t.Cleanup(func() {
		cancel()
		if !r.closed {
			require.NoError(t, h.Close())
		}
	})
	return r
}

func (r *videoGateRun) owner() int {
	owner, ok := r.h.SessionOwner(r.id)
	require.True(r.t, ok)
	return owner
}

func (r *videoGateRun) addr(worker int) string { return r.h.workers.list[worker].LocalAddr().String() }

// move makes a planned move to the next live worker.
func (r *videoGateRun) move() *videoEvent {
	from := r.owner()
	to := (from + 1) % 3
	if to == r.dead {
		to = (to + 1) % 3
	}
	t := r.h.workers.relay
	r.h.statusPollMu.RLock()
	result, err := t.plane.Move(context.Background(), r.id, strconv.Itoa(to))
	r.h.statusPollMu.RUnlock()
	require.NoError(r.t, err)
	require.False(r.t, result.Lost)
	// The move commits by its end; measuring from there is the ADR's "after
	// move commit".
	e := &videoEvent{kind: "move", at: result.End, from: from, to: to, toAddr: r.addr(to)}
	r.events = append(r.events, e)
	return e
}

// kill hard-kills the owner and waits for the automatic takeover. The
// previously killed worker restarts only afterwards, so a call cycles
// through all three.
func (r *videoGateRun) kill() *videoEvent {
	from := r.owner()
	at := time.Now()
	r.lifetimes[r.h.workers.list[from]].end = at
	require.NoError(r.t, r.h.Kill(from))
	to := -1
	if !assert.Eventually(r.t, func() bool {
		owner, ok := r.h.SessionOwner(r.id)
		to = owner
		return ok && owner != from
	}, 10*time.Second, 5*time.Millisecond, "automatic takeover") {
		status, err := r.h.Status(context.Background())
		owner, oerr := r.h.workers.relay.owners.Owner(context.Background(), r.id)
		var lines []string
		for _, tk := range status.Takeovers {
			lines = append(lines, fmt.Sprintf("%s %s->%s lost=%t err=%q", tk.Kind, tk.From, tk.To, tk.Lost, tk.Error))
		}
		var ids []string
		for _, w := range r.h.workers.list {
			ids = append(ids, fmt.Sprint(w.OwnerID()))
		}
		r.t.Fatalf("no takeover from %d: %v %v; owner %q %v; workers %v", from, err, lines, owner, oerr, ids)
	}
	e := &videoEvent{kind: "takeover", at: at, from: from, to: to, toAddr: r.addr(to)}
	r.events = append(r.events, e)
	return e
}

func (r *videoGateRun) restartDead(newDead int) {
	if r.dead >= 0 {
		require.NoError(r.t, r.h.RestartWorker(r.dead))
		w := r.h.workers.list[r.dead]
		r.lifetimes[w] = &workerLifetime{name: strconv.Itoa(r.dead), start: time.Now()}
		require.NoError(r.t, workerprobe.SetVideoFaults(w.LocalAddr(), r.faults))
	}
	r.dead = newDead
}

// event runs one move or takeover and evaluates its first frame.
func (r *videoGateRun) event(kind string) *videoEvent {
	var e *videoEvent
	if kind == "move" {
		e = r.move()
	} else {
		e = r.kill()
	}
	r.g.evaluate(r.id, e, r.strict)
	if kind == "takeover" {
		r.restartDead(e.from)
	}
	return e
}

// videoGateReport is the whole call's verdict.
type videoGateReport struct {
	pictures              int
	duplicates            int
	events                []*videoEvent
	mismatches, unmatched int
	latencies             []time.Duration // caller send of the last packet to Handle dispatch
	rateWindows           []string
	rateFailures          []string
	accounting            []string
	accountingFailures    []string
}

// finish hangs up and checks the whole call (videoGate.report), once each
// worker object's taps have closed (one call per harness).
func (r *videoGateRun) finish() videoGateReport {
	t := r.t
	time.Sleep(time.Second)
	end := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.stop()
	<-r.sending
	_, err := r.call.Hangup(ctx)
	require.NoError(t, err)
	if r.dead >= 0 {
		r.restartDead(-1)
	}
	var workers []videoWorkerStats
	for w, life := range r.lifetimes {
		var stats mediaworker.VideoStats
		require.Eventually(t, func() bool {
			stats = w.VideoStats()
			return closedStats(stats)
		}, 5*time.Second, 10*time.Millisecond)
		workers = append(workers, videoWorkerStats{life: life, addr: w.LocalAddr().String(), stats: stats, known: true})
	}
	rep := r.g.report(r.id, r.events, end, workers)
	r.closed = true
	require.NoError(t, r.h.Close())
	return rep
}

// videoWorkerStats are one worker object's video counters for one call.
// known is false when a SIGKILL took the process and its counters.
type videoWorkerStats struct {
	life  *workerLifetime
	addr  string
	stats mediaworker.VideoStats
	known bool
}

// closedStats reports whether every frame the taps took is finished:
// delivered or skipped by reason.
func closedStats(s mediaworker.VideoStats) bool {
	sum := s.Delivered
	for _, n := range s.Skipped {
		sum += n
	}
	return s.Frames == sum
}

// report checks a whole call: checksums, duplicates, latency, rate per 10 s
// window outside event gaps and after each event, and exact accounting per
// worker object.
func (g *videoGate) report(id string, events []*videoEvent, end time.Time, workers []videoWorkerStats) videoGateReport {
	rep := videoGateReport{events: events}
	pictures := g.log.Pictures(id)
	rep.pictures = len(pictures)
	seen := map[[2]uint32]bool{}
	var latencies []time.Duration
	g.mu.Lock()
	for _, p := range pictures {
		key := [2]uint32{p.SSRC, p.Timestamp}
		if seen[key] {
			rep.duplicates++
		}
		seen[key] = true
		sent, ok := g.sent[key]
		switch {
		case !ok:
			rep.unmatched++
		case g.ref[sent.Position] != p.Luma:
			rep.mismatches++
		}
		if ok {
			latencies = append(latencies, p.DispatchedAt.Sub(sent.At))
		}
	}
	g.mu.Unlock()
	rep.latencies = latencies

	// Rate after each event: in the steady period that follows its first
	// frame, the adopting worker delivers Rate per second, never more. The
	// floor allows one picture for phase and one late picture on a loaded
	// runner; a stalled adopter delivers none. This covers every event,
	// including the tail of a call that no full 10 s window reaches.
	steadyWant := int(videoGateRate * videoGateSteady.Seconds())
	for _, e := range events {
		if !e.found {
			continue
		}
		from, to := e.first.DispatchedAt, e.first.DispatchedAt.Add(videoGateSteady)
		for _, p := range pictures {
			if p.Worker == strconv.Itoa(e.to) && p.DispatchedAt.After(from) && p.DispatchedAt.Before(to) {
				e.steady++
			}
		}
		if e.steady < steadyWant-2 || e.steady > steadyWant {
			e.failures = append(e.failures, fmt.Sprintf("%d pictures in the %v after the first frame, want %d-%d", e.steady, videoGateSteady, steadyWant-2, steadyWant))
		}
	}

	// Rate: deliveries per 10 s window, against Rate times the window's time
	// outside event gaps (event to first frame).
	var gaps [][2]time.Time
	for _, e := range events {
		if e.found {
			gaps = append(gaps, [2]time.Time{e.at, e.first.DispatchedAt})
		} else {
			gaps = append(gaps, [2]time.Time{e.at, e.at.Add(videoGateWait)})
		}
	}
	if len(pictures) == 0 {
		rep.rateFailures = append(rep.rateFailures, "no pictures")
		return rep
	}
	firstPicture := pictures[0].DispatchedAt
	for from := firstPicture; from.Add(videoGateRateSpan).Before(end); from = from.Add(videoGateRateSpan) {
		to := from.Add(videoGateRateSpan)
		steady := videoGateRateSpan
		for _, gap := range gaps {
			if s, e := maxTime(gap[0], from), minTime(gap[1], to); e.After(s) {
				steady -= e.Sub(s)
			}
		}
		count, paced := 0, 0
		for _, p := range pictures {
			if !p.DispatchedAt.Before(from) && p.DispatchedAt.Before(to) {
				count++
				if !p.FirstAfterWait {
					paced++
				}
			}
		}
		want := videoGateRate * steady.Seconds()
		line := fmt.Sprintf("%d delivered (%d paced) in %v with %v outside gaps; want %.1f", count, paced, videoGateRateSpan, steady.Round(time.Millisecond), want)
		rep.rateWindows = append(rep.rateWindows, line)
		if float64(count) < 0.9*want || float64(paced) > want+1 {
			rep.rateFailures = append(rep.rateFailures, line)
		}
	}

	// Accounting per worker object: once its tap closed, every frame it
	// finished was delivered or skipped by reason, and its agents handled
	// exactly the delivered pictures (plus a Handle that a kill fenced).
	for _, w := range workers {
		life := w.life
		var handled, reported uint64
		for _, p := range pictures {
			if p.Worker == life.name && life.contains(p.DispatchedAt) {
				handled++
				for _, n := range p.Skipped {
					reported += n
				}
			}
		}
		if !w.known {
			rep.accounting = append(rep.accounting, fmt.Sprintf("worker %s %s: counters lost with the SIGKILL; agent handled %d, reported skipped %d", life.name, w.addr, handled, reported))
			continue
		}
		stats := w.stats
		if stats.Frames == 0 {
			if handled > 0 {
				// The agent handled pictures this worker never counted: the
				// counters were not read (for example a renamed metric), so
				// the books cannot close.
				rep.accountingFailures = append(rep.accountingFailures, fmt.Sprintf("worker %s %s: agent handled %d pictures but the worker counted no frames", life.name, w.addr, handled))
			}
			continue
		}
		var skipped uint64
		for _, n := range stats.Skipped {
			skipped += n
		}
		line := fmt.Sprintf("worker %s %s: frames %d = delivered %d + skipped %d %v; agent handled %d, reported skipped %d", life.name, w.addr, stats.Frames, stats.Delivered, skipped, stats.Skipped, handled, reported)
		rep.accounting = append(rep.accounting, line)
		if handled < stats.Delivered || handled > stats.Delivered+stats.Skipped[agent.SkipFence] || reported > skipped || stats.Skipped[agent.SkipDisabled] > 0 {
			rep.accountingFailures = append(rep.accountingFailures, line)
		}
	}
	return rep
}

// workerLifetime tells apart the worker objects that share a name: a
// restarted worker starts only after its predecessor was killed.
type workerLifetime struct {
	name       string
	start, end time.Time
}

func (l *workerLifetime) contains(at time.Time) bool {
	return !at.Before(l.start) && (l.end.IsZero() || at.Before(l.end))
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (rep *videoGateReport) add(o videoGateReport) {
	rep.pictures += o.pictures
	rep.duplicates += o.duplicates
	rep.mismatches += o.mismatches
	rep.unmatched += o.unmatched
	rep.events = append(rep.events, o.events...)
	rep.rateWindows = append(rep.rateWindows, o.rateWindows...)
	rep.rateFailures = append(rep.rateFailures, o.rateFailures...)
	rep.accounting = append(rep.accounting, o.accounting...)
	rep.accountingFailures = append(rep.accountingFailures, o.accountingFailures...)
}

func (rep *videoGateReport) log(t *testing.T) {
	t.Helper()
	for i, e := range rep.events {
		t.Logf("event %2d %-8s %d->%d gap %4dms, caller frames skipped %2d, keyframe %s, trigger %q, %d pictures in the next %v %v", i+1, e.kind, e.from, e.to,
			e.gap.Milliseconds(), e.callerSkipped, e.keyframe, e.trigger, e.steady, videoGateSteady, e.failures)
	}
	for _, line := range rep.rateWindows {
		t.Logf("rate: %s", line)
	}
	for _, line := range rep.accounting {
		t.Logf("accounting: %s", line)
	}
	t.Logf("pictures %d, duplicates %d, checksum mismatches %d, unmatched %d", rep.pictures, rep.duplicates, rep.mismatches, rep.unmatched)
}

// TestVideoAgentGate: a Go agent that declares 2 fps video input sees the
// caller through ten planned moves and ten worker kills per store (ADR 0019
// slice 1 acceptance). The first three calls use the production keyframe
// requests; the last two turn the takeover resume request off. The events run on five calls of two moves and two
// kills each: an agent that never sends audio leaves the audio track
// unsent, and each takeover's sequence margin spends that track's
// pre-wrap runway, which allows three to seven takeovers per call.
func TestVideoAgentGate(t *testing.T) {
	if testing.Short() {
		t.Skip("video agent gate runs in the timing jobs")
	}
	forAgentStores(t, func(t *testing.T, store sessionstore.Store) {
		g := newVideoGate(t)
		var rep videoGateReport
		var latencies []time.Duration
		for i := range 5 {
			// Calls 4 and 5 turn the takeover resume request off, so every
			// first frame must answer the tap's own agent-wait request.
			r := startVideoGateRun(t, g, g.options(store, i >= 3), CallOptions{Worker: 0}, workerprobe.VideoFaults{})
			require.Eventually(t, func() bool { return len(g.log.Pictures(r.id)) > 0 }, 10*time.Second, 10*time.Millisecond, "first picture")
			time.Sleep(videoGateSteady)
			for _, kind := range []string{"move", "takeover", "move", "takeover"} {
				r.event(kind)
				time.Sleep(videoGateSteady)
			}
			call := r.finish()
			latencies = append(latencies, call.latencies...)
			rep.add(call)
		}
		rep.log(t)
		requireVideoGate(t, rep, latencies, 20)
	})
}

// requireVideoGate reports delivery latency and fails on any gate.
func requireVideoGate(t *testing.T, rep videoGateReport, latencies []time.Duration, events int) {
	t.Helper()
	p50, p95, top := percentile(latencies, 50), percentile(latencies, 95), percentile(latencies, 100)
	t.Logf("delivery latency (caller send of last packet to Handle dispatch): p50 %v p95 %v max %v over %d pictures", p50, p95, top, len(latencies))
	require.Len(t, rep.events, events)
	for _, e := range rep.events {
		require.Empty(t, e.failures, "%s %d->%d", e.kind, e.from, e.to)
	}
	require.Zero(t, rep.duplicates)
	require.Zero(t, rep.mismatches+rep.unmatched)
	require.Empty(t, rep.rateFailures)
	require.Empty(t, rep.accountingFailures)
	require.LessOrEqual(t, p95, videoGateLatency, "delivery latency p95")
}

// loopAfter waits for the caller's next loop-point keyframe after at.
func (g *videoGate) loopAfter(t *testing.T, at time.Time) time.Time {
	t.Helper()
	var loop time.Time
	require.Eventually(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, f := range g.all {
			if f.Loop && f.At.After(at) {
				loop = f.At
				return true
			}
		}
		return false
	}, 15*time.Second, 10*time.Millisecond, "loop-point keyframe")
	return loop
}

// keyframesBetween counts the keyframes the caller sent in [from, to).
func (g *videoGate) keyframesBetween(from, to time.Time) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, f := range g.all {
		if f.Keyframe && !f.At.Before(from) && f.At.Before(to) {
			n++
		}
	}
	return n
}

// TestVideoAgentGateControls: each negative control from ADR 0019 makes its
// gate fail. A control that misses its precondition fails the test as
// inconclusive.
func TestVideoAgentGateControls(t *testing.T) {
	if testing.Short() {
		t.Skip("video agent gate runs in the timing jobs")
	}
	t.Run("agent-wait off", func(t *testing.T) {
		// With the takeover resume request off as well, only a loop point
		// brings a keyframe. Events start 1 s after a loop point, so the
		// next one is 9 s away, after every gap window.
		g := newVideoGate(t)
		r := startVideoGateRun(t, g, g.options(sessionstore.NewMemory(), true), CallOptions{Worker: 0}, workerprobe.VideoFaults{NoAgentWait: true})
		require.Eventually(t, func() bool { return len(g.log.Pictures(r.id)) > 0 }, 10*time.Second, 10*time.Millisecond, "first picture")
		after := time.Now()
		for range 2 {
			loop := g.loopAfter(t, after)
			time.Sleep(time.Until(loop.Add(time.Second)))
			for _, kind := range []string{"move", "takeover"} {
				e := r.event(kind)
				require.Zero(t, g.keyframesBetween(e.at, e.at.Add(e.limit())), "inconclusive: a keyframe came within the %s window", e.kind)
			}
			after = time.Now()
		}
		g.mu.Lock()
		for _, p := range g.kfr {
			require.NotEqual(t, "agent-wait", p.Trigger, "inconclusive: an agent-wait request went")
			require.True(t, p.Trigger != "resume" && !strings.HasPrefix(p.Trigger, "resume-"), "inconclusive: a resume request went (%s)", p.Trigger)
		}
		g.mu.Unlock()
		rep := r.finish()
		rep.log(t)
		for _, e := range rep.events {
			require.NotEmpty(t, e.failures, "%s %d->%d passed its gate without agent-wait", e.kind, e.from, e.to)
			require.True(t, !e.found || e.gap > e.limit(), "the gap gate fails: %+v", e.failures)
		}
	})
	dropOne := func(at int) (func(VideoFrameSent) bool, func() time.Time) {
		var mu sync.Mutex
		var dropped time.Time
		return func(f VideoFrameSent) bool {
				mu.Lock()
				defer mu.Unlock()
				if f.Position != at || !dropped.IsZero() {
					return false
				}
				dropped = time.Now()
				return true
			}, func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return dropped
			}
	}
	for _, control := range []struct {
		name   string
		faults workerprobe.VideoFaults
	}{{"continuity off, one inter frame dropped", workerprobe.VideoFaults{NoContinuity: true}}, {"continuity on, one inter frame dropped (control of the control)", workerprobe.VideoFaults{}}} {
		t.Run(control.name, func(t *testing.T) {
			// The caller drops the whole inter frame at position 60 (2 s into
			// the file) on its side of the relay; nothing else changes.
			g := newVideoGate(t)
			drop, droppedAt := dropOne(60)
			r := startVideoGateRun(t, g, g.options(sessionstore.NewMemory(), false), CallOptions{Worker: 0, DropVideoFrame: drop}, control.faults)
			require.Eventually(t, func() bool { return !droppedAt().IsZero() }, 10*time.Second, 10*time.Millisecond, "the drop")
			time.Sleep(4 * time.Second)
			end := time.Now()
			rep := r.finish()
			rep.log(t)
			after := 0
			for _, p := range g.log.Pictures(r.id) {
				if p.ArrivedAt.After(droppedAt()) {
					after++
				}
			}
			require.GreaterOrEqual(t, after, 3, "inconclusive: too few pictures after the drop")
			if control.faults.NoContinuity {
				require.Zero(t, g.keyframesBetween(droppedAt(), end), "inconclusive: a keyframe repaired the chain")
				require.Positive(t, rep.mismatches, "the checksum gate fails")
				return
			}
			require.Positive(t, g.keyframesBetween(droppedAt(), end), "the continuity check asks for a keyframe")
			require.Zero(t, rep.mismatches+rep.unmatched+rep.duplicates)
		})
	}
}

// TestVideoGateKeyframeSourceVerdicts: the first-frame verdict passes a
// keyframe that answered the adopting worker's agent-wait request, and fails
// a loop-point keyframe, an unrequested keyframe, a keyframe that answered
// only another worker's request, and a late frame.
func TestVideoGateKeyframeSourceVerdicts(t *testing.T) {
	event := time.Now()
	adopter, other := netip.MustParseAddrPort("127.0.0.1:1001"), netip.MustParseAddrPort("127.0.0.1:1002")
	request := mediaworker.PacketTrace{SessionID: "s", Worker: adopter, Trigger: "agent-wait", SentAt: event.Add(10 * time.Millisecond)}
	requested := VideoFrameSent{SSRC: 1, Timestamp: 3000, At: event.Add(40 * time.Millisecond), Keyframe: true, KeyframeRequestAt: event.Add(11 * time.Millisecond)}
	for _, c := range []struct {
		name    string
		key     VideoFrameSent
		request mediaworker.PacketTrace
		kind    string
		after   time.Duration // first frame dispatch after the event
		strict  bool
		fail    string
	}{
		{name: "agent-wait answered", key: requested, request: request, kind: "move", after: 60 * time.Millisecond},
		{name: "resume answered, reported", key: requested, request: mediaworker.PacketTrace{SessionID: "s", Worker: adopter, Trigger: "resume", SentAt: request.SentAt}, kind: "takeover", after: 60 * time.Millisecond},
		{name: "resume answered, strict", key: requested, request: mediaworker.PacketTrace{SessionID: "s", Worker: adopter, Trigger: "resume", SentAt: request.SentAt}, kind: "takeover", after: 60 * time.Millisecond, strict: true, fail: `a "resume" request, not agent-wait`},
		{name: "loop point", key: VideoFrameSent{SSRC: 1, Timestamp: 3000, At: requested.At, Keyframe: true, Loop: true}, request: request, kind: "move", after: 60 * time.Millisecond, fail: "loop-point"},
		{name: "unrequested", key: VideoFrameSent{SSRC: 1, Timestamp: 3000, At: requested.At, Keyframe: true}, request: request, kind: "move", after: 60 * time.Millisecond, fail: "unrequested"},
		{name: "another worker's request", key: requested, request: mediaworker.PacketTrace{SessionID: "s", Worker: other, Trigger: "agent-wait", SentAt: request.SentAt}, kind: "move", after: 60 * time.Millisecond, fail: "no request from the adopting worker"},
		{name: "late", key: requested, request: request, kind: "move", after: 600 * time.Millisecond, fail: "gap"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := &videoGate{log: &videodemo.Log{}, sent: map[[2]uint32]VideoFrameSent{}}
			g.frameSent(c.key)
			g.trace(mediaworker.PacketTrace{SessionID: c.request.SessionID, Worker: c.request.Worker, Trigger: c.request.Trigger, SentAt: c.request.SentAt, Origin: "keyframe-request"})
			a := g.log.Factory("1")(agent.FactoryArgs{SessionID: "s"})
			_, err := a.Handle(context.Background(), agent.Event{Kind: agent.VideoInput, At: event.Add(c.after), Video: &agent.VideoFrame{Track: agent.VideoTrack{SSRC: 1}, Timestamp: 3000,
				Picture: image.NewYCbCr(image.Rect(0, 0, 2, 2), image.YCbCrSubsampleRatio420), Keyframe: true, FirstAfterWait: true}})
			require.NoError(t, err)
			e := &videoEvent{kind: c.kind, at: event, to: 1, toAddr: adopter.String()}
			g.evaluate("s", e, c.strict)
			require.True(t, e.found)
			if c.fail == "" {
				require.Empty(t, e.failures)
				return
			}
			require.Len(t, e.failures, 1)
			require.Contains(t, e.failures[0], c.fail)
		})
	}
}
