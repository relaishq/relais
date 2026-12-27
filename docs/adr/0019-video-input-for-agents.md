# ADR 0019: Video input for agents

Status: **Accepted** 2026-12-14 (revision 3, after an independent review and its verification).
The owner accepted every recommendation on 2026-12-14: adopt `gen2brain/vpx` built
`noasm` with one thread; a 1920×1088 default size cap that operators can raise; keep
echoing caller video on agent calls in phase 1; agent video output is phase 2 and
needs separate approval.
Part of [#720](https://github.com/relaishq/relais/issues/720).
Amends the video scope cut in [ADR 0006](0006-agent-interface.md) ("Video keeps its
existing echo and frame-cache path") and the "audio only (no video)" scope limit in
[ADR 0014](0014-python-agent-bridge.md). Related: [ADR 0005](0005-relay-buffer-replay.md),
[ADR 0009](0009-planned-move-export-replay.md), [ADR 0010](0010-pluggable-agents.md),
[#254](https://github.com/relaishq/relais/issues/254), [#170](https://github.com/relaishq/relais/issues/170).

## Context

A Relais agent hears the caller but cannot see them. The worker already
authenticates the caller's VP8 video, echoes it, reassembles complete frames for
the frame cache and relays keyframe requests. No video reaches `pkg/agent`.
On 2026-12-14 the project owner decided that video should reach agents, with
the move and takeover guarantees that audio agents have.

Constraints that shape the design:

- Worker binaries build with `CGO_ENABLED=0` and need no system libraries
  (ADR 0006, ADR 0010 F/G).
- The v2 actor runs one callback at a time (`runV2` in
  `pkg/mediaworker/agent_tasks.go`). Any video callback delays queued audio by
  its own duration.
- A decoder's reference pictures are megabytes per call. They cannot ride in a
  checkpoint, and a takeover cannot restore them.
- The worker answers `nack pli` and `ccm fir` only (`pkg/mediaworker/sdp.go`).
  It negotiates no generic NACK, so a lost video packet cannot be repaired by
  retransmission.
- The split hot checkpoint has little room left: a full-size call measures
  5,982 of 6,144 B, a 162 B margin (`TestSplitFullSizeCallFitsHotCap`).
- One video track per call today. Rooms (#170) will add more tracks.

## Decision

| Question | Decision |
| --- | --- |
| Delivery form, Go agents | The host decodes every complete VP8 frame **off the media path** with `gen2brain/vpx` built **without assembly** (`noasm`) and with one decoder thread. It delivers the newest decoded picture as a `VideoInput` event, at most at the rate the agent declares (default 1 fps, operator ceiling 5 fps). |
| Delivery form, Python bridge | The worker forwards **complete encoded VP8 frames** to the bot. The bot decodes with PyAV and samples at its own rate. The worker does not decode bridge video. |
| Keyframe rule | A **video tap** waits for a keyframe at late join, after every planned move or takeover, after bot re-attach and after any break in frame continuity. It requests a keyframe (PLI) with backoff and delivers nothing until a **live** keyframe decodes. Replayed input and the frame cache never reach agents. |
| Checkpoint semantics | Slice 1 persists **nothing** about video. Each event carries the frame's identity. Relais never redelivers a video frame. An agent can miss frames; it never receives the same frame twice. |
| Agent video output | Phase 2, which needs separate owner approval. Rules are fixed below so phase 1 does not block them. |
| First-slice gate | Real local processes on Redis, plus the in-process harness on memory and Redis. A long-keyframe-interval fixture forces real keyframe requests. Gates cover first frame after a move or takeover, skipped frames, checksums, duplicates and frame accounting, each with a negative control. |

## Delivery form and decoding

### The video tap

Each session with a video-input agent has one **video tap** per video track.
Under the packet lock the UDP reader only copies, as it does for the frame cache
today. It never blocks and never decodes.

The tap checks **continuity between frames**, which `frameCollector` does not:
that collector checks only within a frame (`pkg/mediaworker/framecache.go`).

- Every authenticated packet on the track, including padding-only packets,
  must have the last seen RTP sequence number + 1. Padding-only packets advance
  the expected sequence and are otherwise ignored.
- When the VP8 payload descriptor carries a PictureID, each new frame must
  carry the previous PictureID + 1 (modulo its 7- or 15-bit width).
- Inside a frame the `frameCollector` rules apply: partition start, contiguous
  sequence, final marker, 8 MiB and 8,192-packet bounds.

Any break marks the chain broken. The tap discards frames until a keyframe and
requests one (see the keyframe rule).

A completed frame goes into a bounded per-session queue (8 frames or 2 MiB). A
per-session goroutine decodes it. A worker-wide decode-slot semaphore bounds
concurrent decodes (default half the CPUs). Because each decoder runs on one
thread, one slot is one core at most. A decode waits for a free slot; when the
slots stay busy, the queue fills, so overload shows as queue overflow. Queue
overflow drops the frame, counts it and breaks the chain.

### Why decode every frame

VP8 inter frames depend on earlier frames. To deliver one picture per second,
the decoder must still decode every frame since the last keyframe. **Decode
cost follows the caller's frame rate and resolution, not the delivery rate.**
Only keyframes decode alone. Browsers send keyframes rarely unless asked.

### Decoder choice

Research on 2026-12-14:

- [`golang.org/x/image/vp8`](https://pkg.go.dev/golang.org/x/image/vp8) is
  already a dependency (`pkg/callharness/video.go`). It is the WebP still-image
  decoder. Inter frames return `vp8: Golden / AltRef frames are not implemented`.
  It decodes keyframes only.
- [`github.com/gen2brain/vpx`](https://github.com/gen2brain/vpx) v0.4.1
  (BSD-3-Clause, no cgo) decodes full VP8 video. It has Go assembly for amd64,
  arm64 and riscv64, and a `noasm` build tag for pure Go. Upstream claims exact
  output against `vpxdec` on the libvpx test vectors. It ships `FuzzDecodeFrame`,
  `FuzzDecodeSequence` and `FuzzKernels`.
- [`github.com/go-avkit/vpx`](https://github.com/go-avkit/vpx) v0.5.9
  (BSD-3-Clause, no cgo, a port of `govpx`) also decodes full VP8. It too runs
  assembly, through `go-videodsp/kernels`. It is recorded here as a known
  alternative only; CI does not test it.
- Native libvpx through cgo, or an ffmpeg subprocess, breaks the
  `CGO_ENABLED=0`/no-system-library rule.

Both full decoders were first published in 2026 and have few users. Pin
**gen2brain/vpx** behind a host interface, with three fixed settings:

1. **`noasm` is the only supported build.** The assembly kernels check only the
   start offset before they run (`vp8/dsp_arm64.go` takes `&p[off]`). An
   out-of-bounds access inside a kernel would silently corrupt worker memory
   shared with other calls, including SRTP keys. Pure Go keeps every access
   bounds-checked. The cost in the spike: 2.85 versus 2.50 ms per 720p frame
   (+14%) and 0.43 versus 0.22 ms at 320×240 (about 2x), with identical MD5s.
   Worker builds and releases pass `-tags noasm`. A build-tagged constant in our
   wrapper refuses to create a decoder without it. A Go registration whose video
   input **decodes in the worker** then fails startup with a typed error. The
   bridge declares video input but does not decode, so it is exempt. No other
   current worker dependency reads the `noasm` tag (checked with
   `go list -deps`). Slice 1 wires the tag everywhere a worker is built or
   checked: the Makefile's build, test, test-affected and lint targets, the
   golangci-lint build tags, the `ci.yml`, `release.yml`,
   `operator-rehearsal.yml` and `deploy-template.yml` workflows, and
   `docs/build-an-agent.md` for teams that build their own worker with
   `workerapp`.
2. **`Threads: 1`.** `Threads: 0` means `GOMAXPROCS` and starts extra goroutines
   (`vp8/threads.go`). A panic there cannot be recovered by us, and the extra
   threads would break the one-core-per-slot bound.
3. **`FrameSizeLimit`** is set from the single operator pixel limit (below), so
   the decoder refuses an oversize keyframe before it allocates buffers.

Our wrapper recovers any panic at its call boundary. A recovered panic ends
video input for that call only, with a counted `decode_panic`; audio and the
call continue. With `noasm` and one thread, every decoder fault is a Go panic
on that goroutine, so this boundary covers it. The remaining risk is a decoder
bug that returns wrong pixels or runs too slowly. The decode-slot bound and the
conformance gate cover those.

CI gates for the decoder, all on the `noasm` build:

- the libvpx VP8 conformance vectors (`vp80-00-comprehensive`), run by our CI
  against their published MD5s, from a pinned, checksummed source;
- per-frame MD5 of the repository fixtures against a committed reference;
- a short run of the upstream fuzz targets, plus a fuzz target on our wrapper
  (arbitrary frame sequences, panics recovered, size limit enforced).

### CPU, memory and garbage collection per call

Local spike, **one loaded Apple M2 Pro laptop** (load average 95–115 on 12 cores),
CPU time from `getrusage`, `GOMAXPROCS=1`, one decoder thread, three passes.
Streams are `testsrc2` encoded with libvpx realtime settings. These are not CI
runner numbers.

| Stream | gen2brain `noasm` CPU/frame | gen2brain with assembly | go-avkit (note only) | ffmpeg 7.1.1 native, 1 thread | `noasm` share of one core at 30 fps |
| --- | --- | --- | --- | --- | --- |
| 320×240, repo fixture | 0.43 ms | 0.19–0.22 ms | 0.65 ms | ≈0.19 ms | 1.3% |
| 640×480, 600 kb/s | not measured | 0.87 ms | 1.84 ms | ≈0.40 ms | — |
| 1280×720, 1.5 Mb/s | 2.85 ms | 2.50–2.59 ms | 3.21 ms | ≈0.88 ms | 8.6% |

`x/image/vp8` took 0.97 ms per 320×240 keyframe and 5.2 ms per 1280×720
keyframe. Go's `image/jpeg` took 8.3 ms to encode one decoded 720p picture at
quality 80 (49 KB) and 3.2 ms at 640×480. The ffmpeg column includes process
start-up and is an upper bound.

Per 720p30 call, in this sample:

- **CPU:** about 0.086 core-seconds per call-second for decode alone. The
  recorded per-call cost of today's echo calls, with no decode, is 0.022–0.044
  total CPU seconds per call-second across all processes
  ([capacity results](../dev/capacity-results.md)). That baseline includes
  320×240 VP8 echo. A 720p30 video agent would add roughly 2–4 times the whole
  existing per-call cost. **This is a cross-machine comparison**: a `noasm`
  decode on an arm64 laptop against process totals on x86 CI runners. It shows
  scale only; slice 2 measures both on one runner.
- **Memory:** VP8 keeps the last, golden and alt-ref pictures plus the frame
  being decoded: about 4 × 1.38 MB ≈ 6 MB at 720p. The tap queue adds up to
  2 MiB and retained pictures (slice 3) up to 2.8 MB.
- **Garbage:** each delivered picture is an owned copy, 1.38 MB at 720p. At the
  default 1 fps that is 1.4 MB/s per call; at the 5 fps ceiling, 6.9 MB/s.
  The host reuses picture buffers from a pool once the agent's callback and any
  retained reference release them.

Capacity tests must count video-agent calls separately. The Python bridge
moves the decode cost to the bot.

### Resolution limit

There is one limit: an operator **MaxPixels** setting, default 1920×1088
(about 2.1 MP). It becomes the decoder's `FrameSizeLimit`. A refused keyframe
delivers nothing and counts `too_large`. The tap then waits for a keyframe
without sending keyframe requests, since another keyframe would have the same
size, and counts the frames it skips as `too_large`. A later natural keyframe
that fits (a browser sends one when it changes resolution) ends the wait and
delivery resumes. The call and its audio continue.
Agents cannot raise it.

## Keyframe rule

The tap is in one of two states: **waiting** (no decodable reference) or
**decoding**. It starts waiting. It enters waiting again after:

- a planned move or takeover (the target's tap starts empty);
- bot re-attach on the bridge;
- a continuity break, lost packet, broken frame, queue overflow or decode error;
- an SSRC change on the track.

While waiting, the tap discards frames and counts them as skipped. The first
video packet seen while waiting triggers a keyframe request through the
existing `requestKeyframe` path (`agent-wait` trigger). The exception is a wait
that follows a `too_large` keyframe: the tap sends no requests and resumes on
the next natural keyframe that fits.

**Backoff.** While the tap still waits, it repeats the request after 0.5 s,
then 1 s, then every 2 s. The backoff resets only after 5 s of continuous
decoding, not after any single keyframe, so a path that breaks right after each
keyframe stays at the 2 s spacing. All requests stay inside the existing SRTCP
rate envelope.

**Overload limit.** A wait entered because of local overload (queue overflow,
which is how saturated decode slots show) uses 5 s spacing for its first
request and every repeat, until a keyframe queued after the wait began
decodes. More keyframes would add work, not remove it. If a loss break happens
during an overload wait, the 5 s spacing still applies.
Loss-caused and overload-caused requests are counted separately.

**Live keyframes only.** After a takeover the relay can replay buffered caller
input (ADR 0005). Every replayed packet lies in the resume notice's
`DuplicateWindows`. The tap ignores all video inside those windows: it neither
decodes nor delivers it. The **first deliverable frame after an adoption** is
the first keyframe received after adoption whose packets all lie outside every
duplicate window, or a frame decoded from it. After a planned move, ADR 0009's
pre-marker replay contains only input the source never authenticated, so the
source never delivered it; the target still waits for a live keyframe because
its decoder is empty.

This adds one keyframe request per adoption for video-agent sessions, including
planned moves and buffered takeovers that need none for echo today
(`handover.go` sets `needsKeyframe` only without relay replay). Echo,
cached-picture replay and relay replay keep their current behaviour.

**Why not the frame cache.** The cache holds the current keyframe group for the
caller's echo. It is a poor source for an agent:

- Browsers send long keyframe groups. Past 300 frames the cache group becomes
  unavailable ([frame-cache limits](../dev/frame-cache.md)), so it is often empty.
- When it is present, decoding a full group costs up to 300 frames of CPU
  (about 0.86 s at 720p with `noasm`) during adoption.
- Its pictures are stale. The agent might see again a picture it saw before the
  move, which breaks the "never twice" rule below.

The cache stays an echo mechanism.

**Loss.** Without generic NACK, loss on the caller's path breaks the chain and
costs a keyframe round trip. On lossy profiles this can mean frequent keyframes,
bounded by the backoff. Slice 1 measures `lan`; lossy profiles are slice 2, and
NACK/RTX is deferred.

## Video progress and checkpoints

Slice 1 adds **no persisted video state**: no snapshot field, no component
version and no new registration identity. The hot checkpoint keeps its 162 B
margin.

- Each event carries the frame's **progress**: SSRC, caller inbound SRTP index
  of the frame's last packet, and source RTP timestamp (90 kHz).
- **`Skipped`** on each event is owned and changed only by the host tap. It
  counts frames since the previous delivery in this tenure that were not
  delivered, by reason. It resets to zero at adoption. Worker metrics keep
  cumulative counts by reason. Two reasons close the books on a tenure:
  `fence` counts frames still in the mailbox, tap queue or decoder when an
  export fence or close stops the session, and `disabled` counts frames that
  arrive after a `decode_panic` ended video input for the call. A session
  whose registration has no video input has no tap and counts nothing.
- An agent that wants to remember what it saw stores that in its own state,
  inside its own byte limits.
- Picture bytes never enter a checkpoint, `Request` bytes, pending bytes or
  move-only state.

**Checkpoint traffic.** A `VideoInput` that the actor accepts is an accepted
event, like `AudioInput`: it runs `Save` and checkpoint admission. It requests a
checkpoint only when the agent's state comparison changes
(`agentStateEqual`: application state, history or v2 envelope), and requests
coalesce at the existing `SaveInterval` (100 ms). A handler that returns no
state change and no effects adds no store writes. At most `Rate` such events
arrive per second.

What an agent can miss or see twice:

| Situation | Can miss | Can see twice |
| --- | --- | --- |
| Steady state | Frames between deliveries, frames dropped on overload, frames after a continuity break until the next keyframe. All are counted in `Skipped`. | Never. |
| Planned move | Frames from the export fence until the first live keyframe decodes on the target. A pending undelivered frame is dropped, not exported. | Never. The target decodes only input received after adoption. |
| Takeover | As for a planned move. The restored state also lacks whatever the agent learned from frames the source delivered after its last checkpoint; those frames are not redelivered. | Never. Video inside duplicate windows is ignored. Without the relay buffer there is no replay. |
| Bridge bot re-attach | Frames until the next live keyframe. | Never. |

A `VideoInput` whose `Handle` passes its deadline follows the `AudioInput` rule
in `pkg/agent/v2`: quarantine, Restore, drop that input (`callback`). As for
`AudioInput`, a `Handle` error is terminal. A frame whose saved state snapshot
admission refuses, or that meets task-admission backpressure, is restored and
dropped as `callback`; video has no input progress to record a refusal against.

## Go SDK shape

Additions to `pkg/agent/v2` (names are proposals for slice 1):

```go
const VideoInput EventKind = "video_input"

type Event struct {
	// ... existing fields
	Video *VideoFrame
}

type VideoFrame struct {
	Track          VideoTrack    // kind ("video") and SSRC; rooms add a participant
	Index          uint64        // caller inbound SRTP index of the last packet
	Timestamp      uint32        // source RTP timestamp, 90 kHz
	Picture        *image.YCbCr  // owned 4:2:0 copy; nil when Unavailable is set
	Keyframe       bool
	FirstAfterWait bool          // first frame after a keyframe wait
	ArrivedAt      time.Time     // last packet authenticated, worker clock
	Skipped        map[string]uint64 // host-owned, since the previous delivery
	Unavailable    string        // set only in reply to RequestVideoFrame
	Ref            VideoRef      // for tasks; slice 3
}

type VideoInputConfig struct {
	Rate float64 // frames per second; 0 means host default 1
}
```

- `workerapp.Registration` gains `Video *agent.VideoInputConfig`. Nil means no
  video input and no decode cost. In slice 1 the setting is worker-local and not
  persisted. All workers in a pool must use the same registration, as today.
- **Rate.** The host starts at most one delivery per `1/Rate` seconds, measured
  from the previous delivery's dispatch. Each delivery carries the newest
  decoded picture at dispatch time. The first frame after a keyframe wait is
  delivered at once and restarts the clock. The delivered rate can be lower than
  `Rate` (no newer picture, actor busy, caller frame rate below `Rate`). It is
  never higher, except for replies to `RequestVideoFrame`, which also restart
  the clock. Operators cap `Rate` (default ceiling 5).
- **Audio first.** The actor stays serial. It takes a video event only when no
  audio input is waiting. The video mailbox has one slot; a newer picture
  replaces an undelivered one and counts as skipped (`replaced`). A picture
  that waits longer than `1/Rate` in the mailbox counts as `starved` when it is
  replaced, and the worker exports the oldest mailbox age as a metric. A frame
  that the stream marks as not shown has no picture and counts as `rate`.
- **Deadlines.** Today one `CallbackTimeout` (100 ms default) spans `Handle`,
  task preparation, `Save` and checkpoint admission (`agentCall` in
  `pkg/mediaworker/agent.go`; `acceptedEvents.submit` in
  `accepted_event.go`). For `VideoInput` the host splits it. **`Handle` alone**
  gets a 20 ms deadline. Task preparation, `Save` and admission keep the full
  `CallbackTimeout`, as for every other event. The split matters: a timeout
  during `Save` is a terminal `ErrSave` today, so a 20 ms limit on `Save` would
  end the agent. A `Handle`-only miss on `VideoInput` follows the `AudioInput`
  quarantine rule: quarantine, Restore, drop that frame (`callback`), call
  continues. A `Save` miss stays terminal, unchanged. (Amended 2026-12-27,
  #645: one late `Save` for `AudioInput` or `VideoInput` also drops the input;
  a second in a row stays terminal.) The 20 ms deadline
  decides whether the frame is dropped; it does not preempt a `Handle` that
  ignores cancellation. So video delays audio by at most one video callback per
  delivery: for an agent that honours its deadlines, up to 20 ms of `Handle`
  plus `Save` and admission, within `CallbackTimeout`; a `Handle` that ignores
  cancellation delays audio until it returns, as an `AudioInput` callback does
  today.
- **Vision work runs in tasks, not in `Handle`.** `Handle` should only decide
  whether a frame is worth looking at and start a ReadOnly task. A helper
  `agent.EncodeJPEG(pic, maxSide, quality)` is for task handlers.
- **Tasks (slice 3).** `TaskSpec.Request` carries only a `VideoRef`. The handler
  reads pixels with `run.VideoFrame(ref)`. The host keeps the last two delivered
  pictures per session under a worker-wide byte cap. After a move, takeover or
  eviction the read returns `ErrVideoFrameGone`, and the agent starts a new task
  on a newer frame.
- **Frame on demand (slice 3).** The `RequestVideoFrame` effect delivers only a
  picture newer than the last delivered one, as soon as one has decoded. If the
  tap is waiting or has no newer picture within one second, the host delivers a
  `VideoInput` with `Unavailable` set (`waiting`, `no_video`, `no_newer_frame`)
  and no picture. It saves no decode CPU.

The legacy v1 `pkg/agent` interface does not gain video.

## Python bridge and `pipecat-relais`

The bridge (ADR 0014) adds one binary message type on the existing private
WebSocket: a small header (track, SSRC, inbound index, RTP timestamp, keyframe
flag, `reset` flag) and the complete VP8 frame. The registration declares
video input; the worker host forwards frames and does not decode.

- The worker applies the same tap rules without decoding: continuity checks,
  keyframe waits, backoff and the overload limit.
- It forwards **nothing inside `DuplicateWindows`**. After a takeover, a move or
  a bot re-attach, the first frame it sends is a **live keyframe with `reset`
  set**.
- The per-bot video queue is bounded (1 s of frames or 2 MiB). Overflow drops
  to the next keyframe and counts skipped frames. Audio has its own queue and
  is written first.
- `relais-agent` exposes a frame iterator. `pipecat-relais` decodes with PyAV,
  samples to a configured frame rate and emits Pipecat's user-image frames. It
  also answers Pipecat's user-image requests with the newest picture. Exact
  Pipecat class names follow the tested Pipecat/PyAV pair (ADR 0014 Q6).
- The bot's checkpoint contains no video.

Decoding in the bot matches ADR 0014's choice to do Opus work in Python. It also
keeps the heaviest per-call cost off the media workers. Slice 4 measures bridge
input audio latency with video on, so video cannot quietly slow the voice path.

## Rooms (#170)

Every structure is keyed by track: one tap, decoder and keyframe state per
video SSRC. `VideoTrack` has room for a participant ID. A room agent can then
receive several tracks without a contract change. Mixing or forwarding between
participants is #170's decision, not this ADR's.

## Agent video output (phase 2)

Phase 2 needs separate owner approval. Output would follow ADR 0006's audio
output rules, adapted for video:

- Agents emit **pre-encoded** VP8 frames from tasks, as `EncodedAudio` today.
  The worker gets no encoder.
- Custom output replaces echo on the video track. It has its own continuous RTP
  sequence, with the existing persisted counters and takeover margins of the
  video track state.
- After any adoption, output must restart with a keyframe from the agent. The
  host refuses inter frames until then. A caller PLI or FIR becomes a keyframe
  request event to the agent.
- The output frame cache and cached replay can reuse `reserveReplay` for the
  output track, so a takeover can show the caller the last output picture.

Phase 2 needs its own measured gates and an amendment to this ADR.

## Measurement and first-slice gates

**Topology.** Real local processes (relay, control, two or more workers and a
dedicated throwaway Redis, never port 6379) run on the Redis store. Separate
processes cannot share a memory store, so the in-process harness repeats every
scenario on the memory store and on Redis. **This deviates from #720's literal
wording** ("real local processes … on memory and Redis stores"); the memory
store gets in-process coverage only.

**Fixture.** The repository fixture has a keyframe every 30 frames
(`pkg/callharness/media.go`), so a keyframe would arrive within 1 s without any
request. The gates use a new **long-keyframe-interval fixture**: only the first
frame is a keyframe. The Pion caller rewinds to that keyframe when it receives
a PLI (`sendVideo` in `pkg/callharness/call.go`), and also when the file ends
(`vp8Source.next` in `media.go`), which emits a natural keyframe. So either the
fixture outlasts the whole run, or the test schedules every move and kill so
that no loop point falls between the event and its first delivered frame. The
caller records which keyframes answered a request.

A demo agent computes a luma checksum of each delivered picture.

| Measure | Definition | Slice 1 gate |
| --- | --- | --- |
| Decodability | Each delivered checksum equals the reference decode of the frame the caller sent with that RTP timestamp. | 0 mismatches. |
| Accounting | Frames completed by the tap = delivered + skipped, per reason (`rate`, `replaced`, `starved`, `waiting`, `broken`, `overload`, `decode_error`, `too_large`, `replay`, `callback`, `fence`, `disabled`, with `disabled` caused only by `decode_panic`). Each tenure's books close at its fence. | Exact, per call, per tenure and per event window. |
| Rate | Delivered frames per 10 s window outside moves, at configured 2 fps. | Within −10% of `Rate`; never above. |
| Delivery latency | Caller send of the frame's last packet → `Handle` dispatch. | Report p50/p95/max; p95 ≤ 200 ms on the CI runner. |
| Move gap | Move commit → first delivered frame on the target, and the count of caller frames sent in between. | Reported per move; ≤ 500 ms; the first frame comes from a requested keyframe (see keyframe source). |
| Takeover gap | SIGKILL → first delivered frame, and frames skipped. | Reported per takeover; ≤ 1.5 s; the first frame comes from a requested keyframe (see keyframe source). |
| Keyframe source | The caller's record of which request a keyframe answered, matched to the target worker's keyframe-request trace by trigger (`agent-wait`, `resume-first-video`, `resume-cache-complete`, `relay-change`, `PLI`/`FIR`). | Every post-event first frame answers an `agent-wait` request from the adopting worker, or the run reports which other trigger produced it. A keyframe from a loop point fails the event. |

Today the trigger appears only in a debug log (`requestKeyframe` in `session.go`); the `keyframe-request` trace event carries no trigger. Slice 1 adds the trigger to that trace.
| Duplicates | Frames delivered twice, by SSRC and RTP timestamp. | 0. |
| Existing gates | Audio and video echo move/takeover rules. | Unchanged. |

Ten moves and ten takeovers per store. The gap thresholds hold about 2x margin
over the echo path's measured values (takeover video pause max 529 ms in the
#85 soak) plus one keyframe round trip; tighten them only after CI data.

**Negative controls.** Each must make its gate fail. A control that does not
reach its precondition is inconclusive and fails the run, never a pass.

| Control | Expected failure |
| --- | --- |
| Turn off the `agent-wait` keyframe request. | Move and takeover gap gates fail (no keyframe arrives within the window). |
| Turn off duplicate-window suppression. A test hook holds the source's checkpoints (no new writes) from a chosen instant. Then a forced continuity break on the source makes it request and decode a keyframe K, which it delivers at once as `FirstAfterWait`. The kill follows 100–300 ms after K's delivery, so K lies after the held checkpoint and inside the relay's replay range. | The target delivers K again: duplicates > 0. The control checks its own preconditions (K delivered by the source, checkpoint older than K, K in the duplicate window) and is inconclusive otherwise. |
| Turn off the between-frame continuity check and drop one whole inter frame at the caller side of the relay. | Checksum mismatch on the following frames. |

An SRTP-corrupted frame is not a useful control: SRTP authentication rejects it
before the tap sees it.

Slice 1 also reports decode CPU per frame and decoder memory from worker
metrics. Capacity gates come in slice 2.

## Spike evidence

Throwaway spike, 2026-12-14, outside the repository. Four VP8 streams: the
repository fixture (320×240, keyframe every 30 frames), 640×480 and 1280×720
with only a first keyframe, and 1280×720 with a keyframe every 30 frames.
gen2brain (with assembly) and go-avkit produced per-frame MD5s equal to
`ffmpeg -f framemd5` for all 1,050 frames. gen2brain `noasm` matched on the
320×240 and long-interval 720p streams. `x/image/vp8` matched on the 16
keyframes checked. With this synthetic source, at the same target bitrate, a
1 s keyframe interval did not lower PSNR (36.1 versus 35.8 dB). Keyframes were
4–8x the mean inter-frame size. Real camera and screen content were not
measured.

## Alternatives

- **Encoded frames to Go agents.** Every agent would need a decoder, and
  decoding 30 frames per second in serial actor callbacks would delay audio.
  Deferred as an opt-in form for agents that forward video to a provider.
- **Keyframe on demand.** Send a PLI for each sample and decode only keyframes
  with `x/image/vp8`. It needs no new dependency and saves the worker's decode
  CPU (about 8.6% of a core at 720p30 here). The cost moves to the caller: each
  sample is a keyframe, 4–8x an inter frame on camera content here. A screen
  share keyframe carries the whole screen at once, so at high resolution and
  detail it is far larger in absolute bytes (not measured here). Each sample
  also waits a round trip plus an encoder frame, the agent's rate drives the
  caller's encoder and every room viewer's, and browser handling of frequent
  PLIs is unmeasured. Rejected as the default; it can return as a low-cost mode.
- **Assembly kernels.** About 14% faster at 720p and 2x at 320×240, but an
  out-of-bounds kernel access corrupts memory silently. Rejected.
- **Native decoder (cgo libvpx or an ffmpeg subprocess).** About 3x faster at
  720p in the spike, but it breaks the `CGO_ENABLED=0` worker build and adds a
  system dependency.
- **Decode in the worker for the bridge and send JPEG.** Less bot bandwidth,
  but the media worker would decode every frame (about 8.6% of a core at 720p30
  here) and encode each sample (8.3 ms per 720p JPEG). ADR 0014 keeps that
  codec work in the bot.
- **Persisted video progress in slice 1.** It would need a new snapshot
  component version and bytes in a hot checkpoint with a 162 B margin, for
  information the agent can keep itself. Deferred until a use needs it.
- **Frame cache as the resume source.** See the keyframe rule.
- **Move decoder state in planned moves.** Reference pictures are about 6 MB per
  720p call, beyond the move-only budgets, and a takeover still needs a keyframe.
- **Replay video into the agent like audio.** Video has no replay floor and the
  relay retains about 1.5 s. Redelivering stale pictures adds duplicates for no
  product gain.

## Deferred

| Work | Decision or evidence needed |
| --- | --- |
| Persisted video progress and resume-notice video fields | A use that agent state cannot cover, and room in the hot checkpoint. |
| Generic NACK/RTX for agent video | Lossy-profile keyframe rate from slice 2. |
| Cached picture on resume | Only if measured gaps need it. |
| H.264, VP9, AV1 | Codec negotiation; the host interface is keyed by codec. |
| Encoded delivery to Go agents | A provider-forwarding use case. |
| Capacity profile for video-agent calls | CI runner decode CPU, memory and GC at 320×240, 640×480 and 720p (slice 2). |
| Mobile browsers and real cameras | Same scope as the existing non-guarantees (#98, #45). |

## Consequences

Go agents can see the caller with no cgo, no system library and no assembly.
Each video-agent call costs decode CPU that scales with the caller's resolution
and frame rate, roughly 2–4 times today's whole per-call cost at 720p30
(a cross-machine estimate until slice 2 measures it on one runner). The worker takes a new, young decoder dependency, with conformance-vector
and fuzz gates on the `noasm` build. Every adoption of a video-agent session
sends one extra keyframe request. Snapshots and checkpoints do not change in
slice 1. `docs/guarantees.md` keeps "video input for agents" as a non-guarantee
until slice 1's gates pass; then it gains an agent video row with the measured
scope.
