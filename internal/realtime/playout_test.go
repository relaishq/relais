package realtime_test

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
	"github.com/relaishq/relais/internal/realtime/realtimetest"
)

var epoch = time.Unix(1_700_000_000, 0)

type stream struct {
	toc     byte
	packets int
}

// pacingPushes builds bursts of model audio: each stream arrives at once,
// separated by a DTX gap. RTP-framed streams arrive with sequence numbers
// reordered 100, 102, 101 at their head; raw-framed streams arrive in order
// without timing.
func pacingPushes(streams []stream, gap time.Duration, raw bool) ([]realtimetest.Push, [][]byte) {
	var pushes []realtimetest.Push
	var want [][]byte
	at := epoch
	seq := uint64(100)
	for _, s := range streams {
		payloads := realtimetest.FixtureM(s.packets, s.toc)
		// Tag payloads per stream so hashes stay unique across streams.
		for i := range payloads {
			payloads[i] = append(payloads[i], byte(len(want)>>8), byte(len(want)))
			want = append(want, payloads[i])
		}
		order := make([]int, s.packets)
		for i := range order {
			order[i] = i
		}
		if s.packets >= 3 && !raw {
			order[1], order[2] = 2, 1
		}
		for _, i := range order {
			pushes = append(pushes, realtimetest.Push{At: at, Generation: 1, Packet: realtime.Packet{Payload: payloads[i], Seq: seq + uint64(i), Timing: !raw}})
		}
		seq += uint64(s.packets)
		d := map[byte]time.Duration{realtimetest.TOC2500us: 2500 * time.Microsecond, realtimetest.TOC10ms: 10 * time.Millisecond, realtimetest.TOC20ms: 20 * time.Millisecond}[s.toc]
		at = at.Add(time.Duration(s.packets)*d + gap)
	}
	return pushes, want
}

var (
	// RTP-framed output: real-time streams that fit the 1 s jitter bound.
	rtpStreams = []stream{
		{realtimetest.TOC2500us, 400}, // 1 s of 2.5 ms packets
		{realtimetest.TOC10ms, 100},
		{realtimetest.TOC20ms, 50},
	}
	// Raw-framed output from a burst vendor: a 3 s burst, then more speech.
	rawStreams = []stream{
		{realtimetest.TOC20ms, 150}, // a 3 s burst
		{realtimetest.TOC2500us, 400},
		{realtimetest.TOC10ms, 100},
	}
)

func framingName(raw bool) string {
	if raw {
		return realtime.FramingRaw
	}
	return realtime.FramingRTP
}

// Gate 8: the pacer keeps the cumulative encoded duration within elapsed time
// plus 100 ms, plays each spurt at real speed, steps timestamps by encoded
// duration inside a spurt and by the gap across DTX, and reorders 100, 102, 101.
// The default bound for the output framing delivers everything, including a
// 3 s raw burst.
func TestPacingGate(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(framingName(raw), func(t *testing.T) {
			streams := map[bool][]stream{false: rtpStreams, true: rawStreams}[raw]
			pushes, want := pacingPushes(streams, 700*time.Millisecond, raw)
			p := realtime.NewPlayout(realtime.DefaultPlayoutConfig(framingName(raw)), 1, 12345)
			sent := realtimetest.Drive(p, pushes, nil)
			if problems := realtimetest.PacingProblems(sent, 100*time.Millisecond, true); len(problems) > 0 {
				t.Fatalf("%d problems, first: %v", len(problems), problems[:min(5, len(problems))])
			}
			if d := realtimetest.CompareHashes(hashSent(sent), realtimetest.Hashes(want)); d != "" {
				t.Fatal(d)
			}
			if markers := countMarkers(sent); markers != len(streams) {
				t.Fatalf("%d talk spurts, want %d", markers, len(streams))
			}
			if got := p.Counters(); got != (realtime.PlayoutCounters{}) {
				t.Fatalf("drops %+v", got)
			}
		})
	}
	// A bound smaller than the burst drops the oldest audio and counts it.
	t.Run("small bound drops the oldest", func(t *testing.T) {
		pushes, want := pacingPushes(rawStreams, 700*time.Millisecond, true)
		cfg := realtime.DefaultPlayoutConfig(realtime.FramingRaw)
		cfg.MaxDuration = time.Second
		p := realtime.NewPlayout(cfg, 1, 0)
		sent := realtimetest.Drive(p, pushes, nil)
		if problems := realtimetest.PacingProblems(sent, 100*time.Millisecond, true); len(problems) > 0 {
			t.Fatalf("%d problems, first: %v", len(problems), problems[:min(5, len(problems))])
		}
		// The 3 s burst keeps its newest second: packets 100 to 149.
		if d := realtimetest.CompareHashes(hashSent(sent), realtimetest.Hashes(want[100:])); d != "" {
			t.Fatal(d)
		}
		if got := p.Counters(); got != (realtime.PlayoutCounters{Overflow: 100}) {
			t.Fatalf("drops %+v", got)
		}
	})
}

// Late wakes may catch up, but never past the 100 ms allowance.
func TestPacingLateWakesStayInsideAllowance(t *testing.T) {
	for _, raw := range []bool{false, true} {
		t.Run(framingName(raw), func(t *testing.T) {
			pushes, want := pacingPushes(map[bool][]stream{false: rtpStreams, true: rawStreams}[raw], 700*time.Millisecond, raw)
			rng := rand.New(rand.NewPCG(1, 2))
			sent := realtimetest.Drive(realtime.NewPlayout(realtime.DefaultPlayoutConfig(framingName(raw)), 1, 0), pushes, func(int) time.Duration {
				return time.Duration(rng.IntN(150)) * time.Millisecond
			})
			if problems := realtimetest.PacingProblems(sent, 100*time.Millisecond, false); len(problems) > 0 {
				t.Fatalf("%d problems, first: %v", len(problems), problems[:min(5, len(problems))])
			}
			if d := realtimetest.CompareHashes(hashSent(sent), realtimetest.Hashes(want)); d != "" {
				t.Fatal(d)
			}
		})
	}
}

// Gate 8 controls: each broken pacer must fail the gate check.
func TestPacingGateControls(t *testing.T) {
	rawPushes, _ := pacingPushes(rawStreams, 700*time.Millisecond, true)
	t.Run("five packets per 20 ms regardless of duration", func(t *testing.T) {
		if problems := realtimetest.PacingProblems(countingPacer(rawPushes), 100*time.Millisecond, true); len(problems) == 0 {
			t.Fatal("a packet-count pacer passed the gate")
		}
	})
	t.Run("collapsed DTX gap", func(t *testing.T) {
		sent := realtimetest.Drive(realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRaw), 1, 0), rawPushes, nil)
		if countMarkers(sent) < 2 {
			t.Fatal("control did not reach its precondition: no DTX gap")
		}
		for i := 1; i < len(sent); i++ {
			sent[i].Timestamp = sent[i-1].Timestamp + uint32(sent[i-1].Duration*48000/time.Second)
		}
		if problems := realtimetest.PacingProblems(sent, 100*time.Millisecond, true); len(problems) == 0 {
			t.Fatal("collapsing the DTX gap passed the gate")
		}
	})
	t.Run("pacer misreads 10 ms packets as 5 ms", func(t *testing.T) {
		right := func(toc byte) time.Duration {
			switch toc {
			case realtimetest.TOC2500us:
				return 2500 * time.Microsecond
			case realtimetest.TOC10ms:
				return 10 * time.Millisecond
			}
			return 20 * time.Millisecond
		}
		if problems := realtimetest.PacingProblems(durationPacer(rawPushes, right), 100*time.Millisecond, true); len(problems) > 0 {
			t.Fatalf("control did not reach its precondition: a correct duration pacer fails: %v", problems[0])
		}
		misread := func(toc byte) time.Duration {
			if toc == realtimetest.TOC10ms {
				return 5 * time.Millisecond
			}
			return right(toc)
		}
		if problems := realtimetest.PacingProblems(durationPacer(rawPushes, misread), 100*time.Millisecond, true); len(problems) == 0 {
			t.Fatal("a pacer that misreads 10 ms packets as 5 ms passed the gate")
		}
	})
	t.Run("skip the reorder buffer", func(t *testing.T) {
		pushes, want := pacingPushes(rtpStreams, 700*time.Millisecond, false)
		raw := slices.Clone(pushes)
		for i := range raw {
			raw[i].Packet.Timing = false
		}
		sent := realtimetest.Drive(realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRTP), 1, 0), raw, nil)
		if d := realtimetest.CompareHashes(hashSent(sent), realtimetest.Hashes(want)); d == "" {
			t.Fatal("arrival order passed without the reorder buffer")
		}
	})
}

// countingPacer is the control: five packets per 20 ms wake, whatever their
// encoded duration, with timestamps stepped by duration.
func countingPacer(pushes []realtimetest.Push) []realtimetest.Sent {
	var out []realtimetest.Sent
	now := pushes[0].At
	ts := uint32(0)
	for i := 0; i < len(pushes); {
		for n := 0; n < 5 && i < len(pushes) && !pushes[i].At.After(now); n, i = n+1, i+1 {
			d := 20 * time.Millisecond
			switch pushes[i].Packet.Payload[0] {
			case realtimetest.TOC2500us:
				d = 2500 * time.Microsecond
			case realtimetest.TOC10ms:
				d = 10 * time.Millisecond
			}
			out = append(out, realtimetest.Sent{At: now, PlayoutSend: realtime.PlayoutSend{Payload: pushes[i].Packet.Payload, Timestamp: ts, Duration: d, Marker: len(out) == 0}})
			ts += uint32(d * 48000 / time.Second)
		}
		now = now.Add(20 * time.Millisecond)
	}
	return out
}

// durationPacer is a control: it sends each packet when the previous one's
// audio ends, using its own reading of packet durations, and reports that
// reading as the sent duration, so its log is self-consistent.
func durationPacer(pushes []realtimetest.Push, duration func(toc byte) time.Duration) []realtimetest.Sent {
	var out []realtimetest.Sent
	var end time.Time
	var ts uint32
	tick := func(d time.Duration) uint32 { return uint32(d * 48000 / time.Second) }
	for _, p := range pushes {
		d := duration(p.Packet.Payload[0])
		at, marker := end, false
		if len(out) == 0 || p.At.After(end) {
			if len(out) > 0 {
				ts += tick(p.At.Sub(end))
			}
			at, marker = p.At, true
		}
		out = append(out, realtimetest.Sent{At: at, PlayoutSend: realtime.PlayoutSend{Payload: p.Packet.Payload, Timestamp: ts, Duration: d, Marker: marker}})
		ts += tick(d)
		end = at.Add(d)
	}
	return out
}

func hashSent(sent []realtimetest.Sent) [][32]byte {
	payloads := make([][]byte, len(sent))
	for i, s := range sent {
		payloads[i] = s.Payload
	}
	return realtimetest.Hashes(payloads)
}

func countMarkers(sent []realtimetest.Sent) int {
	n := 0
	for _, s := range sent {
		if s.Marker {
			n++
		}
	}
	return n
}

// A new generation drops buffered audio and every later packet of the old
// generation; the caller clock continues.
func TestPlayoutGenerations(t *testing.T) {
	p := realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRTP), 1, 0)
	old := realtimetest.FixtureM(10, realtimetest.TOC20ms)
	for i, payload := range old {
		p.Push(epoch, 1, realtime.Packet{Payload: payload, Seq: uint64(i), Timing: true})
	}
	sends, _ := p.Due(epoch)
	if len(sends) != 1 {
		t.Fatalf("first wake sent %d", len(sends))
	}
	p.Reset(2)
	p.Push(epoch, 1, realtime.Packet{Payload: old[9], Seq: 50, Timing: true})
	fresh := realtimetest.FixtureC(3)
	for i, payload := range fresh {
		p.Push(epoch.Add(time.Second), 2, realtime.Packet{Payload: payload, Seq: uint64(7 + i), Timing: true})
	}
	got, _ := p.Due(epoch.Add(time.Second))
	got2, _ := p.Due(epoch.Add(time.Second + 40*time.Millisecond))
	got = append(got, got2...)
	if len(got) != 3 || string(got[0].Payload) != string(fresh[0]) || !got[0].Marker {
		t.Fatalf("new generation sends %d", len(got))
	}
	// The new spurt starts 1 s after the first packet: 48,000 ticks.
	if want := sends[0].Timestamp + 48000; got[0].Timestamp != want {
		t.Fatalf("timestamp after a 1 s gap %d, want %d", got[0].Timestamp, want)
	}
	if c := p.Counters(); c.Stale != 1 {
		t.Fatalf("counters %+v", c)
	}
}

func TestPlayoutBoundsAndGaps(t *testing.T) {
	cfg := realtime.DefaultPlayoutConfig(realtime.FramingRTP)
	p := realtime.NewPlayout(cfg, 1, 0)
	// 2 s of audio into a 1 s buffer drops the oldest second.
	m := realtimetest.FixtureM(100, realtimetest.TOC20ms)
	for i, payload := range m {
		p.Push(epoch, 1, realtime.Packet{Payload: payload, Seq: uint64(i), Timing: true})
	}
	if c := p.Counters(); c.Overflow != 50 || p.Buffered() != time.Second {
		t.Fatalf("counters %+v buffered %v", c, p.Buffered())
	}
	// Raw framing holds a full reply: 30 s, then the oldest is dropped.
	raw := realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRaw), 1, 0)
	for _, payload := range realtimetest.FixtureM(1550, realtimetest.TOC20ms) {
		raw.Push(epoch, 1, realtime.Packet{Payload: payload})
	}
	if c := raw.Counters(); c.Overflow != 50 || raw.Buffered() != realtime.RawPlayoutMaxDuration {
		t.Fatalf("raw counters %+v buffered %v", c, raw.Buffered())
	}
	// A missing sequence number is skipped after the reorder wait.
	q := realtime.NewPlayout(cfg, 1, 0)
	q.Push(epoch, 1, realtime.Packet{Payload: m[0], Seq: 10, Timing: true})
	q.Push(epoch, 1, realtime.Packet{Payload: m[2], Seq: 12, Timing: true})
	sends, next := q.Due(epoch)
	if len(sends) != 1 || next != epoch.Add(60*time.Millisecond) {
		t.Fatalf("gap not held: sends %d next %v", len(sends), next.Sub(epoch))
	}
	if sends, _ = q.Due(epoch.Add(59 * time.Millisecond)); len(sends) != 0 {
		t.Fatal("gap skipped before the reorder wait")
	}
	if sends, _ = q.Due(epoch.Add(60 * time.Millisecond)); len(sends) != 1 || string(sends[0].Payload) != string(m[2]) || q.Counters().Skipped != 1 {
		t.Fatalf("gap not skipped: %d %+v", len(sends), q.Counters())
	}
	// Duplicates, late packets and invalid Opus are dropped and counted.
	q.Push(epoch, 1, realtime.Packet{Payload: m[0], Seq: 10, Timing: true})
	q.Push(epoch, 1, realtime.Packet{Payload: []byte{}, Seq: 13, Timing: true})
	if c := q.Counters(); c.Late != 1 || c.Invalid != 1 {
		t.Fatalf("counters %+v", c)
	}
}

// drainAll wakes the pacer every 5 ms from start to end, applying each push
// at its time, and returns every sent payload in order.
func drainAll(p *realtime.Playout, start, end time.Duration, pushes map[time.Duration][]func(time.Time)) [][]byte {
	var out [][]byte
	for at := start; at <= end; at += 5 * time.Millisecond {
		now := epoch.Add(at)
		for _, push := range pushes[at] {
			push(now)
		}
		sends, _ := p.Due(now)
		for _, s := range sends {
			out = append(out, s.Payload)
		}
	}
	return out
}

// A second gap that opens after the first one closes gets its own reorder
// wait: the clock re-arms per gap.
func TestPlayoutReorderWaitRearmsPerGap(t *testing.T) {
	p := realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRTP), 1, 0)
	m := realtimetest.FixtureM(5, realtimetest.TOC20ms)
	push := func(seq int) func(time.Time) {
		return func(now time.Time) {
			p.Push(now, 1, realtime.Packet{Payload: m[seq-10], Seq: uint64(seq), Timing: true})
		}
	}
	got := drainAll(p, 0, 300*time.Millisecond, map[time.Duration][]func(time.Time){
		0:                     {push(10), push(12)},
		50 * time.Millisecond: {push(14)},
		55 * time.Millisecond: {push(11)}, // closes gap 11; gap 13 opens now
		65 * time.Millisecond: {push(13)}, // 10 ms into gap 13's wait
	})
	if c := p.Counters(); c.Skipped != 0 || c.Late != 0 || !slices.EqualFunc(got, m, func(a, b []byte) bool { return string(a) == string(b) }) {
		t.Fatalf("sent %d of 5 in order? counters %+v", len(got), c)
	}
}

// Reset drops packets held behind a gap, so a new generation that reuses
// their sequence numbers plays only its own audio.
func TestPlayoutResetDropsHeldPackets(t *testing.T) {
	p := realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRTP), 1, 0)
	old := realtimetest.FixtureM(3, realtimetest.TOC20ms)
	fresh := realtimetest.FixtureC(3)
	got := drainAll(p, 0, 300*time.Millisecond, map[time.Duration][]func(time.Time){
		0: {
			func(now time.Time) { p.Push(now, 1, realtime.Packet{Payload: old[0], Seq: 5, Timing: true}) },
			func(now time.Time) { p.Push(now, 1, realtime.Packet{Payload: old[2], Seq: 7, Timing: true}) }, // held behind gap 6
		},
		10 * time.Millisecond: {
			func(time.Time) { p.Reset(2) },
			func(now time.Time) {
				for i, payload := range fresh {
					p.Push(now, 2, realtime.Packet{Payload: payload, Seq: uint64(6 + i), Timing: true}) // reuses seq 7
				}
			},
		},
	})
	want := append([][]byte{old[0]}, fresh...)
	if !slices.EqualFunc(got, want, func(a, b []byte) bool { return string(a) == string(b) }) {
		t.Fatalf("sent %d payloads; want old[0] then the 3 fresh payloads; counters %+v", len(got), p.Counters())
	}
}

// An overflow eviction that moves past a gap re-arms the reorder wait like
// any other gap closure. 20 ms buffer: play 10, hold 12 (20 ms); at 50 ms,
// 14 (10 ms) evicts 12 and opens gap 13; 13 at 65 ms is inside its wait.
func TestPlayoutOverflowEvictionRearmsReorderWait(t *testing.T) {
	cfg := realtime.DefaultPlayoutConfig(realtime.FramingRTP)
	cfg.MaxDuration = 20 * time.Millisecond
	p := realtime.NewPlayout(cfg, 1, 0)
	m20 := realtimetest.FixtureM(3, realtimetest.TOC20ms)
	m10 := realtimetest.FixtureM(5, realtimetest.TOC10ms)
	push := func(payload []byte, seq int) func(time.Time) {
		return func(now time.Time) { p.Push(now, 1, realtime.Packet{Payload: payload, Seq: uint64(seq), Timing: true}) }
	}
	var got [][]byte
	got = append(got, drainAll(p, 0, 0, map[time.Duration][]func(time.Time){0: {push(m20[0], 10)}})...)
	push(m20[2], 12)(epoch) // after 10 is sent, so it fits the 20 ms buffer
	got = append(got, drainAll(p, 5*time.Millisecond, 300*time.Millisecond, map[time.Duration][]func(time.Time){
		50 * time.Millisecond: {push(m10[4], 14)},
		65 * time.Millisecond: {push(m10[3], 13)},
	})...)
	want := [][]byte{m20[0], m10[3], m10[4]}
	c := p.Counters()
	if c.Overflow != 1 || c.Late != 0 || !slices.EqualFunc(got, want, func(a, b []byte) bool { return string(a) == string(b) }) {
		t.Fatalf("sent %d payloads, want 10, 13, 14; counters %+v", len(got), c)
	}
}

// Barge-in (ADR 0021 slice 2 interruption handling), deterministic clock: a
// burst vendor's 3 s reply is buffered; the caller barges in 100 ms into it.
// Flush drops the unsent rest and counts it; nothing of it plays later. The
// next reply, 300 ms on, plays as a new talk spurt whose timestamp step
// covers the real gap, so the pacing rule holds across the flush.
func TestPlayoutFlushOnBargeIn(t *testing.T) {
	reply := realtimetest.FixtureM(150, realtimetest.TOC20ms) // 3 s
	next := realtimetest.FixtureM(160, realtimetest.TOC20ms)[150:]
	p := realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRaw), 1, 0)
	for _, payload := range reply {
		p.Push(epoch, 1, realtime.Packet{Payload: payload})
	}
	var sent []realtimetest.Sent
	drain := func(until time.Time) {
		for now := epoch; !now.After(until); now = now.Add(time.Millisecond) {
			sends, _ := p.Due(now)
			for _, s := range sends {
				sent = append(sent, realtimetest.Sent{At: now, PlayoutSend: s})
			}
		}
	}
	drain(epoch.Add(100 * time.Millisecond))
	played := len(sent)
	if played == 0 || played > 11 { // 100 ms plus the 100 ms allowance of 20 ms packets
		t.Fatalf("%d packets played before the barge-in", played)
	}
	p.Flush()
	if got := p.Counters(); got != (realtime.PlayoutCounters{Flushed: uint64(len(reply) - played)}) {
		t.Fatalf("counters %+v, want %d flushed", got, len(reply)-played)
	}
	if p.Buffered() != 0 {
		t.Fatalf("%v still buffered", p.Buffered())
	}
	at := epoch.Add(400 * time.Millisecond)
	for _, payload := range next {
		p.Push(at, 1, realtime.Packet{Payload: payload})
	}
	for now := at; len(sent) < played+len(next) && now.Before(at.Add(time.Second)); now = now.Add(time.Millisecond) {
		sends, _ := p.Due(now)
		for _, s := range sends {
			sent = append(sent, realtimetest.Sent{At: now, PlayoutSend: s})
		}
	}
	want := append(slices.Clone(reply[:played]), next...)
	if d := realtimetest.CompareHashes(hashSent(sent), realtimetest.Hashes(want)); d != "" {
		t.Fatal(d)
	}
	if problems := realtimetest.PacingProblems(sent, 100*time.Millisecond, false); len(problems) > 0 {
		t.Fatalf("%d problems, first: %v", len(problems), problems[:min(5, len(problems))])
	}
	if !sent[played].Marker {
		t.Fatal("the next reply does not start a new talk spurt")
	}
}

// RTP-framed output arrives in real time: a barge-in leaves its buffer and
// its sequence floor alone, so a late packet stays late.
func TestPlayoutFlushIgnoresRTP(t *testing.T) {
	p := realtime.NewPlayout(realtime.DefaultPlayoutConfig(realtime.FramingRTP), 1, 0)
	pkts := realtimetest.FixtureM(4, realtimetest.TOC20ms)
	for i, payload := range pkts[1:] {
		p.Push(epoch, 1, realtime.Packet{Payload: payload, Seq: uint64(10 + i), Timing: true})
	}
	buffered := p.Buffered()
	p.Flush()
	if p.Buffered() != buffered || buffered != 60*time.Millisecond {
		t.Fatalf("buffered %v after the flush, want %v", p.Buffered(), buffered)
	}
	p.Push(epoch, 1, realtime.Packet{Payload: pkts[0], Seq: 9, Timing: true})
	if got := p.Counters(); got != (realtime.PlayoutCounters{Late: 1}) {
		t.Fatalf("counters %+v, want one late packet", got)
	}
}
