# ADR 0021: Realtime model bridge

Status: **Draft, revision 3** 2026-12-18. Not accepted. Revision 2 answered an
independent design review (Codex, findings P0-1 to P2-14). Revision 3 answers
its second round (partial findings and new blocking items B1 to B9). The
"Review resolution" tables at the end map each finding to its change.
Part of [#798](https://github.com/relaishq/relais/issues/798). Code baseline:
`77c4f00`. No code changes with this ADR.

Related: [ADR 0006](0006-agent-interface.md) (agent interface, no codec in the
host), [ADR 0009](0009-planned-move-export-replay.md) (planned move and
export replay), [ADR 0014](0014-python-agent-bridge.md) (Python agent bridge,
permits), [ADR 0019](0019-video-input-for-agents.md) (video input for agents),
[ADR 0020](0020-multi-party-rooms.md) (rooms, forwarding without decoding).

**Terms.** A **realtime model** is a hosted model that hears, speaks and
(optionally) sees in one live session, for example OpenAI GPT-Live-1.2. A
**model adapter** is the code that talks to one vendor's realtime API. A
**model session** is one session at the vendor. A **model leg** is the
worker's connection for one model session. The **model bridge** is the worker
component that joins the caller leg to a model leg through an adapter.
"Bridge" alone keeps its ADR 0014 meaning (the Python agent bridge); this ADR
always says "model bridge". A **model generation** is a per-call counter that
names one authorized model session (see "Model sessions").

## Owner summary

- **What it does.** A media worker forwards a caller's audio, and optionally
  video, to a hosted realtime model and plays the model's voice back to the
  caller. It forwards encoded media and never decodes or encodes it.
- **Vendor neutral.** The worker talks to a model only through an adapter
  interface: open and close, declared input and output formats, declared
  commands, normalized events and typed failures. OpenAI GPT-Live (WebRTC) is
  the first adapter. A raw-Opus WebSocket vendor (shaped like xAI's Grok Voice
  Agent) is tested from the first slice. Vendors that need PCM audio or image
  frames are refused, not transcoded.
- **VP8 calls do not change.** H.264 is offered only on calls whose adapter
  needs it, and VP8 calls keep their echo, frame cache, video tap and checkpoint
  bytes. The H.264 choice is fixed for the call and saved in bridge state.
- **The model session does not move.** A GPT-Live session cannot resume after a
  drop. After a planned move, a crash takeover or a model-side drop, the worker
  opens a new model session with the saved text history. The caller stays
  connected. The model loses its audio context; recovery is not seamless.
- **Billed creates are bounded, money is not.** Each new model session is billed. The worker starts one
  only with a valid ownership permit, and a per-call budget caps how many it
  starts. A create whose reply is lost is counted as billed.
- **Key stays on the worker.** The vendor key never reaches callers, signal,
  relay, control, the store, logs, failure reports or support bundles.
- **Tests never call a paid API.** CI uses fake vendors on loopback that follow
  the documented protocols. A paid test comes later and needs owner approval.
  The adapter is not used for any paid test until the slice 2 recovery gates
  pass.
- **Deployment.** The AWS template allows workers only HTTPS egress. Slice 5
  part 1 showed on loopback that a worker without UDP reaches the model over
  TCP: directly, or through an operator's TURN server over TLS. GPT-Live offers
  a TCP candidate on port 443, and real sessions have used it. So the
  worker needs no wider egress; a TURN server, if used, needs UDP out.
- **Model gone for good (owner decision, 2026-12-19).** Relais keeps the caller
  connected and sends the application a typed event on the call's event stream.
  The application decides what to do with the call.

## Context

### Vendor facts (re-verified 2026-12-18 against public docs; no API called)

OpenAI GPT-Live, Live API:

| Fact | Source |
| --- | --- |
| `POST /v1/live/sessions`, `Content-Type: application/json`, bearer key. Body: `session` (startup configuration) and `transport` (`type: "webrtc"`, `sdp`: the offer). The offer must include audio; video needs an H.264 video section in the initial offer. The guide's server waits for ICE gathering to complete before posting the offer. | [create reference](https://developers.openai.com/api/reference/resources/live/methods/create); WebRTC guide |
| `session` holds `model` (`gpt-live-1.2`), `instructions` (≤16,384 tokens, immutable after startup), `input` (text-only initial history: ≤128 messages, one text part each, a rendered-token limit of 8,192 by default), `audio.output.voice` (immutable), `delegation`, `speech_eagerness` (immutable), `store` (default false). | same |
| `201 Created` after initialization; body `session.id` (opaque) and `transport.sdp` (the answer). Error bodies and status codes are not documented. | same; [WebRTC guide](https://developers.openai.com/api/docs/guides/voice-webrtc.md?api=live) |
| The offerer creates the `oai-events` data channel before the offer. The client waits for `session.started` on it before sending commands. The client must not send `session.start` there. | WebRTC guide |
| Video: a `sendonly` H.264 transceiver in the offer; video can start and stop without a new offer. | WebRTC guide |
| End: send `session.close`, keep reading until `session.closed`, which carries `reason` and final `usage`. The guide's example waits 15 s; after that, usage is unconfirmed. | WebRTC guide; [conversations guide](https://developers.openai.com/api/docs/guides/live-conversations.md) |
| `session.closed.reason`: `close_requested`, `expired`, `content`, `remote_hangup`, `connection_lost`. A closed session cannot resume; a new session can start with saved text history (≤128 messages, 8,192 combined tokens). | conversations guide |
| Transcripts: `session.input_transcript.delta` and `session.output_transcript.delta` with `delta`, `start_ms`, `end_ms`. "Transcript deltas have no item ID or event that marks a completed conversational turn." `start_ms`/`end_ms` are session milliseconds, so each new session's clock starts again. The session is full duplex; both speakers can talk at once. | conversations guide |
| Startup rejection: OpenAI tries to send a JSON `error` before closing. Command rejections arrive as `error` with `client_event_id`. | conversations guide |
| WebRTC init bills 15 s of voice up front, credited once the session runs. Backend and tool costs are separate. | WebRTC guide; [cost guide](https://developers.openai.com/api/docs/guides/voice-latency-cost.md?api=live) |
| Client delegation: `session.delegation.created` (no task text); the client answers with `session.commentary.append` or `session.thinking.append`. No documented timeout. An omitted or null `delegation` selects this mode. | [delegation guide](https://developers.openai.com/api/docs/guides/live-delegation.md) |
| Seen in the approved live check (2026-12-23), not documented: the answer offers `host udp` on another port and `host tcp passive` on port 443. | live check |
| Not documented: ICE candidate types, accepted H.264 profiles, session duration and concurrency limits for 1.2. | — |

xAI Grok Voice Agent ([docs](https://docs.grok.com/developers/model-capabilities/audio/speech-to-speech)):
WebSocket `wss://api.grok.com/v1/realtime`, bearer key on the server. Audio
format per direction: PCM16 (default), G.711, or `audio/opus`: one raw Opus
packet per binary frame or JSON field, 24 kHz mono, 10 ms by default or 20 ms.
Setup with `session.update`; no explicit ready event; cumulative input
transcripts; `response.done` ends a response; no video or image input.

Others checked by the review: Gemini Live takes PCM audio and JPEG/PNG frames;
Deepgram's documented Voice Agent configuration is PCM. Both are refused in v1.

[RFC 7587](https://www.rfc-editor.org/rfc/rfc7587.html): Opus RTP always uses a
48 kHz clock, whatever the encoder's internal rate. A raw Opus packet carries
its own mode and duration (RFC 6716 TOC), and any Opus decoder can decode it at
any supported output rate. So a 24 kHz raw-Opus vendor does not by itself need
transcoding; whether it accepts browser-encoded packets is unverified.

### What the code does today

| Area | Today | Receipt |
| --- | --- | --- |
| Caller codecs | One codec per media type: Opus 48 kHz and VP8. H.264 is left out of the answer. | `pkg/mediaworker/sdp.go:35-41` |
| Codec match | Name and clock rate only; the answer copies the offered fmtp; `nack pli` and `ccm fir` only; video-only offers are accepted. | `sdp.go:108-132`, `sdp.go:251-276`, `sdp.go:329-374` |
| Codec in state | A track stores its payload type, not its codec. The v10 component layout is frozen and exact; committed setup bytes cannot change. | `state.go:116-154`, `internal/componentcodec/schema.go:45-47`, `internal/componentcodec/binary.go:14-26`, `pkg/sessionstore/components.go:147-160` |
| Compatibility | `0.5.0` is the oldest live and rollback peer. Release preflight checks component read/write capability and agent identity across mixed pools. | `scripts/release/compatibility-policy.json:2-8`, `internal/releasecompat/preflight.go:266-310` |
| ICE restart | Re-parses the caller's offer under an identity hash that pins payload order and fmtp but not the registration's policy. | `relay_restart.go:301-345`, `relay_restart.go:386-418` |
| VP8-only parsers | Frame cache collector and ADR 0019 tap parse VP8 descriptors. | `framecache.go:13-55`, `video_tap.go:334-364` |
| Keyframes | PLI is refused before the video source is anchored and when rate-limited. The retry for the first video packet runs inside echo. | `session.go:754-800`, `session.go:662-664` |
| Single video source | A track rejects a second caller SSRC. | `state.go:166-176` |
| Agent input | Opus RTP payloads, one actor callback each. `Progress.Consumed` sets the relay replay floor; zero consumption removes the floor. Planned export drains queued input; the relay replays unconsumed input on the target. | `pkg/agent/agent.go:37-41`, `accepted_event.go:210-216`, `inbound.go:54-79`, `agent.go:483-513`, `handover.go:950-991` |
| Agent output | Pacer: pause, fence and Opened checks, catch-up limit of 5 packets, rebase after 200 ms, Opus duration validation. Checkpoint safety assumes a bounded output rate. | `agent_playback.go:18-20`, `agent_playback.go:341-416`, `checkpoint.go:138-147`, `checkpoint.go:190-203` |
| Resumed | `Resumed` may not start tasks; it is delivered once per adoption attempt, before renewal, required checkpoint persistence and adoption. | `pkg/agent/v2/agent.go:116-118`, `accepted_event.go:15-18`, `agent_v2.go:289-297`, `handover.go:375-465` |
| Export fence | Reversible: an encoding or validation failure clears it. | `checkpoint_capture.go:49-62`, `checkpoint_capture.go:90-100` |
| Leases and permits | Renewal separates confirmed lease loss from transient failure. The renewal-derived permit exists only for the Python bridge. | `worker.go:1049-1081`, `bridge_permit.go:15-30`, `bridge_permit.go:63-74`, ADR 0014 |
| History limits | Local history bytes are bounded before admission (default 8,192 B with split checkpoints). | `agent_limits.go:224-235`, `agent_v2.go:344-353` |
| Worker WebRTC deps | `pion/ice/v4` only; no `pion/webrtc`. | `go list -deps ./cmd/relais-worker` |
| AWS egress | Workers in private subnets behind NAT; only TCP 443 to the internet; enforced by a policy test. Worker and control share one secrets branch. | `deploy/aws/preview.yaml:613-622`, `deploy/aws/tests/policy.py:245-263`, `deploy/aws/boot/prepare.py:56-59` |
| Secrets precedent | `OPENAI_API_KEY` from the worker environment (voice-agent); failure reports use a field allowlist; the support bundle scrubs its own process environment. | `examples/voice-agent/main.go:17`, `internal/failurereport/failurereport.go:60-86`, `internal/supportbundle/bundle.go:59` |

### Scratch experiment (2026-12-18)

Two Pion v4.2.20 peers on loopback negotiated Opus `sendrecv`, H.264 `sendonly`
and an `oai-events` data channel. 40 synthetic H.264 packets crossed with a
sequence wrap; the first payload was byte-identical; the model-side PLI reached
the sender. This is **transport evidence only**. The scratch server used raw
SDP, not the documented JSON contract; its H.264 bytes are not decodable; it
compared only the first payload. It also showed that Pion's answerer accepts
H.264 after an fmtp mismatch (`rtpcodec.go:118-140`) and that
`TrackLocalStaticRTP` rewrites only SSRC and payload type
(`track_local_static.go:195-215`).

## Decision

| Question | Decision |
| --- | --- |
| Placement | A model-bridge v2 registration in the media worker, plus a host media path outside the actor. Session state, history and outcomes use the actor and checkpoints. |
| Interface | The adapter interface below. No vendor names, URLs or event shapes in the core. |
| Model leg | Owned by the adapter, from the worker host straight to the vendor. Never exported or moved. |
| Activation | One host activation path, gated by permit, a durable `Started` (new calls), a durable generation, and for a new epoch the predecessor permit's revocation or expiry. Never inside `Resumed`. |
| Media | Opus both ways; H.264 caller → model when the adapter declares it. No PCM, no images, no transcoding. |
| Recovery | New model session with bounded text history; per-call permit and spend budget. |
| Tests | Two loopback fakes in CI from slice 1. Paid tests later, with owner approval. |

## The adapter interface

Names are proposals for slice 1. The interface is internal (`internal/realtime`)
until slice 5's optional SDK decision.

```go
type Adapter interface {
	Name() string // versioned, part of the registration identity: "openai-gpt-live/v1"
	Capabilities() Capabilities
	// Open returns after the vendor is ready for media and commands
	// (GPT-Live: session.started), or with a *Failure.
	Open(ctx context.Context, req OpenRequest, sink Sink) (Session, error)
}

type Capabilities struct {
	Input, Output AudioFormat     // declared separately
	Video         []VideoFormat   // caller → model; empty = none
	Commands      []CommandKind   // what Send accepts; others return ErrUnsupported
	History       HistoryLimits   // vendor limits for OpenRequest.History
}

type AudioFormat struct {
	Encoding   string          // v1: "opus" only
	Framing    string          // "rtp" (48 kHz RTP clock, RFC 7587) or "raw" (one packet per message)
	Durations  []time.Duration // accepted or produced packet durations; empty = any valid Opus
	Channels   int             // 1 or 2; the encoded constraint, not the RTP clock
}

type VideoFormat struct {
	Encoding          string   // "h264"
	PacketizationMode int      // 1
	Profiles          []string // profile_idc+profile_iop pairs, e.g. "42e0"
	MaxLevel          string   // e.g. "1f"
}

type HistoryLimits struct{ MaxItems, MaxBytes int }

type OpenRequest struct {
	Scope        Scope           // call, ownership epoch, model generation
	Instructions string
	History      []HistoryItem   // committed, oldest first, already trimmed to Capabilities.History
	Video        *VideoFormat    // the call's fixed selection; nil = none
	Vendor       json.RawMessage // adapter-only settings, size-capped, opaque to the core
}

type Session interface {
	WriteAudio(Packet)  // never blocks; drops and counts when the adapter queue is full
	WriteVideo(Packet)
	Send(Command) error // only declared commands
	Close()             // graceful: GPT-Live sends session.close and waits for session.closed
	Done() <-chan struct{}
	Result() Result     // after Done: Failure, final usage, usage confirmed or not
}

type Sink interface { // every call carries the session's Scope; stale scopes are dropped
	Audio(Scope, Packet)
	KeyframeRequest(Scope)
	Event(Scope, Event)
}

type Packet struct {
	Payload  []byte // unchanged RTP payload or raw codec packet
	Seq      uint64 // optional: extended sequence; 0 with Timing=false
	RTPTime  uint32 // optional: source RTP timestamp
	Timing   bool   // false for raw-framed packets; the core derives timing from the Opus TOC
	Marker   bool
}

type Failure struct {
	Reason    string // see "Failure classes"
	Retryable bool
	Code      string // allowlisted vendor code only; see "Secrets"
}
```

**Capability check at worker startup.** The core refuses a registration whose
adapter declares an input or output encoding other than Opus, or video other
than H.264 packetization mode 1. PCM, G.711, JPEG and PNG vendors fail with
`codec_unsupported` at startup, never mid-call. There is no codec plug-in in
v1.

**Commands.** v1 kinds: `Close` (required) and `TextAppend` (adapter-defined:
GPT-Live `session.thinking.append` without a delegation ID; declared only after
slice 2 verifies it). A general tool interface is deferred: it needs delegation
IDs, pending-call tracking and continuation semantics.

**Normalized events.** `Ready{ProviderSessionID}`, `TranscriptFragment{Speaker,
Text, StartMS, EndMS, Cumulative}`, `ResponseDone`, `Usage{Seconds, Confirmed}`,
`Warning{Code}`, `Closed{Failure}`, and an opt-in, size-capped `Vendor{Type,
Data}` that the core never interprets.

### Mapping: OpenAI GPT-Live (WebRTC)

| Interface | GPT-Live adapter |
| --- | --- |
| `Capabilities` | Input and output: Opus, RTP framing, 1–2 channels. Video: H.264 mode 1, profiles from the call policy. Commands: `Close`. History: 128 items and a conservative byte budget (see "Text history"). |
| `Open` | Pion offer (Opus `sendrecv`, H.264 `sendonly` if `req.Video`, `oai-events` created before the offer); wait for ICE gathering to complete (Pion then writes all candidates and `a=end-of-candidates`, `webrtc/v4@v4.2.20/sdp.go:335-357`). JSON create request with `session.model`, `instructions`, `input` (history), voice, `delegation`, and `transport.sdp`. Check the 201 body's `transport.sdp` with a strict local fmtp check. Wait for DTLS, the data channel and `session.started`, each under one open deadline. |
| Media | Opus and H.264 RTP on the leg; the adapter sets its own sequence numbers (`TrackLocalStaticRTP` does not). |
| Events | `session.input_transcript.delta` → `TranscriptFragment{user}`; `session.output_transcript.delta` → `{assistant}`; `session.closed` → `Usage` and `Closed`; `error` → `Warning` or `Failure`. After `session.started`, `responses_validation_failed` (OpenAI refused the delegation settings) → `Warning{rejected_backend_settings}`; the session continues. |
| `Close` | `session.close`; wait up to 15 s for `session.closed`; close the PeerConnection outside any session lock. No `session.closed` → `Usage{Confirmed: false}`. |
| `delegation` | `{"type": "responses", "responses": {"model": "gpt-6-luna"}}`: OpenAI runs delegated reasoning on its own backend model, so no delegated task waits on Relais. No tools are configured. The default, `client`, would leave each `session.delegation.created` waiting for an answer that the model bridge never sends. The backend model is the one the [delegation guide](https://developers.openai.com/api/docs/guides/live-delegation.md) names to start with; its tokens are billed separately. **Corrected 2026-12-23:** slice 2 sent `{"type": "hosted"}`, which the [create reference](https://developers.openai.com/api/reference/resources/live/methods/create) does not list. The paid test still checks it. |

### Mapping: raw-Opus WebSocket vendor (Grok-shaped)

| Interface | WebSocket adapter |
| --- | --- |
| `Capabilities` | Input and output: Opus, raw framing, mono, 10 or 20 ms out. No video. Commands: `Close`. |
| `Open` | Dial with the key; `session.update` with `audio/opus` both ways and binary transport; ready after `session.updated` (Grok has no explicit ready event; the adapter declares this rule). |
| Media | One RTP payload per binary frame in; one raw packet per frame out, `Timing=false`. |
| Events | Cumulative input transcripts → `TranscriptFragment{Cumulative: true}`; `response.done` → `ResponseDone`; close codes → `Failure`. |
| Video | None. The caller's video stays VP8 with echo and tap as today. |

## Model sessions

**Scope.** Every open, retry, media packet, sink callback and close carries
`Scope{Call, Epoch, Generation}`. `Epoch` is the ownership lease epoch.
`Generation` is a per-call counter in bridge state. The host drops anything
whose scope is not the current one.

**Activation (one path).** The host activates a model session only when all
of these hold, checked in this order and never inside `Resumed` or any actor
callback:

1. **Ownership.** The session runs after a successful `w.adopt` (move or
   takeover) or a new call's handshake, is not fenced or frozen, and holds a
   **renewal-derived permit** (the ADR 0014 rule, generalized from
   `bridge_permit.go`): deadline = the last successful renewal's request start
   plus `min(5 s, lease TTL)`. A renewal reply cannot extend it past that.
2. **`Started` is durable.** A successful fenced checkpoint contains the
   accepted `Started` event. The first handshake checkpoint does not count:
   it is written before the actor accepts `Started` (`session.go:367-375`,
   `agent_tasks.go:985-994`), and generic snapshot readiness proves only that
   some checkpoint exists (`checkpoint_module.go:83-87`). New calls only.
3. **The generation is durable.** A successful fenced checkpoint contains the
   new `Generation`, the spend counters including this attempt, and the
   activation epoch (intent before start). A crash after that write and before
   the create counts as one possibly billed session.
4. **Predecessor permit gone** (cross-epoch replacement only; see below).

A failed renewal, refused checkpoint admission or store error stops activation
with no vendor request; the next successful step resumes it.

**Same-tenure deduplication.** Within one ownership epoch, activation is
idempotent per `Generation`. A retried adoption reply for the same session,
worker and epoch acknowledges the existing tenure without readoption
(`handover.go:290-302`) and must not create a model session. A model drop in
the same tenure moves to `Generation + 1` through steps 1 and 3 again; the
host's own scope invalidation is the revocation, so no wait is needed.

**Cross-epoch replacement.** A higher epoch (planned move, takeover, or the
rollback of an uncertain move that resumes the source from a recovery
checkpoint, `pkg/controlplane/move_recovery.go:357-442`) can coexist with a
predecessor that still holds an unexpired permit: transfer can happen while the
old lease is live (`pkg/sessionstore/owners.go:274-291`). As ADR 0014 requires
(`docs/adr/0014-python-agent-bridge.md:53-57`), before step 3 the new owner
needs either:

- **confirmed revocation:** the predecessor's own report, for that exact
  `(Epoch, Generation)`, that it stopped granting permits and invalidated the
  scope. For a planned move this rides on the successful export reply; it is
  absent when that reply is lost; or
- **expiry:** wait until the pool's maximum permit cap (5 s), measured on
  the predecessor's clock, has passed since the transfer. The new owner
  counts it from its first store-clock reply after the transfer, lengthened
  for clock slew: each host's clock may run up to 83,333 ppm fast or slow
  (ADR 0002 "Hold bound"), so a local wait that must outlast a span measured
  on another host's clock is that span times (1+s)/(1−s), about 13/11; for
  the cap, about 5.9 s. Delayed renewal replies cannot extend the
  predecessor's deadline, because it is anchored at request start.

So a takeover, and a planned move with a lost export reply, wait about
5.9 s after transfer before the new model session starts. This is slice 2 work. Until
it passes, slice 1 keeps one tenure per call (no moves or takeovers in its
gates) and the adapter is not used for paid tests.

**Exported tenure.** A confirmed revocation holds only if the exporting worker
never opens that tenure again. After a successful export of a model-bridge
call, the worker keeps the exported epoch and a SHA-256 digest of the exact
export bytes, after the session is gone. It refuses a later adoption of that
call at a lower epoch. At the same epoch, it accepts only those exact bytes:
the control plane's rollback after a failed transfer resends the export at
the source's unchanged lease. A delayed adoption of an older snapshot is
refused. Each new export replaces the record. A per-call lock serializes the
call's adoptions with its export on the worker: an adoption holds it from this
check through persistence and registration, an export from capture through
recording the export and removing the session. The worker drops a record only
on evidence that its lease is gone: the store shows a higher epoch (store
epochs strictly advance, so the owner does not matter) or no lease, or the
worker adopted the call at a higher epoch. Elapsed time is no evidence: a
rollback that renews the lease and then fails keeps the tenure alive. To bound
memory, each export also reads the store for the records whose call has no
session there; a record stays while the store still shows its epoch or the
read fails.

**Freeze at export.** When the export fence is set, the bridge stops forwarding
and starts nothing, but keeps the model session open. If the export fails and
the fence clears (`checkpoint_capture.go:49-62`), the bridge unfreezes and
keeps the same session. Only after a successful export (transfer committed)
does it invalidate the scope and close the session, with network I/O outside
`session.mu`.

**Ambiguous create.** A create whose reply is lost (timeout, reset) may have
started a billed session. The bridge records `billing_uncertain`, counts it in
the spend budget, and opens the next generation only after the open deadline.
An adapter reports it once the request that opens the vendor session may have
been sent: for the WebSocket adapter, any failure after its upgrade request
may have been written, except a status reply; only a dial or TLS failure stays
`network`. For GPT-Live, a `201` whose body is lost, cut short (also at a
close-delimited EOF) or does not name the session is one too.

Across tenures, each open attempt is armed before it can be authorized: a new
attempt number and its open deadline as store time, cleared once the create's
outcome is known. The deadline is an upper bound on the store's time when it
is armed (the last store-clock reading plus the local time since that read's
request started, plus 1 ms for a reading truncated to the millisecond, so a
slow reply cannot make it early), plus an authorization allowance, plus
`OpenTimeout`. The open must end here before the store's time reaches that
deadline, so its local span is shortened for clock slew by (1−s)/(1+s): the
open ends at `openBy`, and `authorizeBy` is `OpenTimeout` before it. The
open is entered only before `authorizeBy` and once a checkpoint holds that
exact attempt, so it gets the full `OpenTimeout`; the adapter's own
authorization may pass later, but the open itself ends by `openBy`.
Otherwise the attempt is armed again before anything is sent, its allowance
longer by `OpenTimeout`, up to 3 `OpenTimeout`s, so slow checkpoints delay
activation. Arming again spends no create. A new owner after a crash
between intent and outcome maps the deadline at its own lower bound on store
time, lengthens the wait by (1+s)/(1−s), and waits for the later of the
permit expiry and that deadline. Worst case: a deadline is at most 4
`OpenTimeout`s (plus the arming clock read's round trip and 1 ms) after the
store's time at the new owner's read, so the new owner waits at most about
4.73 `OpenTimeout`s from its restore, about 47 s at the default 10 s. With
the first allowance, it waits at most about 23.6 s.

**Spend budget per call.** At most 3 creates in any 60 s and at most 12 per
call lifetime, counting moves, takeovers, drops and uncertain creates. The
lifetime count is in bridge state, so it survives takeovers. So are the
creates still inside the rolling window, one per generation, as upper
bounds on their store times. A new owner after a takeover also counts a
create that may have been in flight, if the window does not hold its
generation yet, at the earlier of its open deadline and the store's time at
the restore: the old owner is gone, so the create was sent, if at all,
before then, and no window create lies in the future. It keeps it in the
window, so every later owner counts the same create once. Values are
operator-configurable; these defaults are for review. Past the budget the
outcome is `model_unavailable`. The budget limits creates, not money. The
usage that the adapter reports is voice seconds only: the vendor bills the
backend model's tokens apart (see `delegation` in the GPT-Live mapping), and
nothing counts them. The worker does not show usage in its status.

**One producer, not one remote session.** The invariant is: at most one
authorized local producer per call (scope plus permit). It does not promise one
remote session. After a crash or partition the old session can live at the
vendor until the vendor notices the loss; that time is not documented. Slice 2
and the paid test measure remote overlap.

**Failure classes.** `connection_lost`, `expired`, `content`, `remote_hangup`,
`rejected` (startup `error` or 4xx), `auth` (401/403), `rate_limited` (429),
`provider_error` (5xx), `network` (ICE, DTLS, data channel or ready timeout),
`billing_uncertain`, `codec_unsupported`. Retryable: `connection_lost`,
`expired`, `remote_hangup`, `provider_error`, `network`, `billing_uncertain`,
`rate_limited` (with backoff). Not retryable: `content`, `rejected`, `auth`,
`codec_unsupported`.

| Event | Caller | Model session |
| --- | --- | --- |
| Model drop, retryable | Connected; silence | New generation after 0.5 s, 1 s, 2 s backoff, within the spend budget |
| Not retryable, or budget spent | Connected | None; typed `model_unavailable` event |
| Planned move | Move gap, then setup time | Frozen at fence; closed after successful export; new generation after adoption and confirmed revocation (or about 5.9 s expiry wait if the export reply was lost) |
| Takeover | Takeover gap, about 5.9 s permit expiry wait, then setup time | Dead worker's session ends at the vendor on connection loss; new generation after adoption and predecessor permit expiry |
| Stale owner | Fenced by the relay | Stops forwarding at fence or confirmed lease loss; starts nothing without a permit; closes |

A cold call moves from its function worker to the media host once, soon after its
answer, so an agent with a model session would pay the planned move in its first
seconds. The function worker refuses such an agent, and these calls wait for the
media host ([ADR 0018](0018-turn-cold-carrier.md#agents-on-the-function-worker)).

**Model permanently gone (owner decision, 2026-12-19).** Keep the caller
connected, emit a typed `model_unavailable` event (with the
failure class) to the application through the call's event stream and agent
status, and let the application decide to end the call. Relais does not end
the call by itself.

*Delivery ([#858](https://github.com/relaishq/relais/issues/858), 2026-12-24).*
`GET /calls/{id}/events` sends
`model_unavailable` with `{"failure_class": "<class>"}`: a class above that is
not retryable, or `spend_budget`.

- **At least once while the call lives.** Each stream sends the event once. A
  stream opened later sends it again, also after a move, a crash takeover or a
  control restart. A call that ends within about one second after the class is
  stored can end without the event; the caller is gone then.
- **Only a stored class.** The worker reports the class when its checkpoint
  holds it. The next owner restores the class, starts no model and reports the
  same class. After a crash before that checkpoint, the application has heard
  nothing, and the next owner tries the model again.
- **Control keeps no copy.** While a stream is open, control reads the owner's
  private status once per second. So no control record changes. A call without a
  model bridge costs one read per stream.
- **Any call can open the stream**, also without `Relais-Relay-Change`. Before,
  such a call got `409`.
- **The field is not `reason`.** A caller that reads only the event data takes a
  `reason` as the end of the call.

Alternatives: a callback in the worker needs new public SDK surface, and the
application would still end the call through signaling. A push from the worker in
its heartbeat needs a new field, which an older control refuses.

## Text history

GPT-Live transcripts are fragments with no item ID and no end-of-turn event,
and speakers overlap. The adapter assembles; the core stores and trims.

- **Assembly.** One open utterance per speaker. Fragments append exactly as
  received, in arrival order, keeping `start_ms` of the first fragment.
  Cumulative vendors (Grok) replace the open utterance's text.
- **Commit.** An open utterance commits when its speaker is silent for 1.5 s
  (no fragment whose `end_ms` is later), when it reaches 1,024 B, when the
  other speaker's utterance commits after it started, or when the session
  closes. Values are for review.
- **Order.** Each item carries `(Generation, start_ms)`. Vendor times are
  relative to one session and restart at zero, so items sort by `Generation`
  first, then `start_ms`, then user before assistant. Trimming drops from the
  front of that order, so the newest conversation survives.
- **Checkpoint.** Bridge state holds committed items plus each speaker's open
  prefix, flagged partial, capped at 512 B per speaker. A new session receives
  partial prefixes as ordinary items of that role. The tail spoken after the
  last checkpoint is lost on a crash.
- **Split checkpoints required.** The default worker has split checkpoints off
  (`pkg/workerapp/flags.go:55`), which forces `MaxHistoryBytes` to zero
  (`agent_limits.go:224-236`). A model-bridge registration refuses to start
  without the split profile, as the Python bridge does (`agent_v2.go:96-98`).
  The call harness gains a split option (`pkg/callharness/topology.go:113-132`
  has none today).
- **Two trims.** Before actor admission, drop the oldest items until the encoded
  history fits the registration's effective `MaxHistoryBytes`. At open, trim
  again to the adapter's `HistoryLimits`. For GPT-Live: 128 items and 6,144 B,
  a conservative proxy for 8,192 rendered tokens that leaves room for
  per-message overhead, which is not documented. The fake enforces 128 items
  and its own token proxy.
- **Slice 2 gate.** Two reconnects whose vendor clocks restart at zero, with
  nonempty recovered history: the third session's `input` lists every kept
  item in `(Generation, start_ms)` order, and trimming removes only the
  oldest.

## Model input and duplicates

- **Model-input cursor.** The cursor is the highest caller audio index handed
  to the adapter, with its SSRC and a consumed count. It lives in a host field
  under the packet lock, not in the actor's copy of agent state, because actor
  publication would overwrite an independently advanced `Progress`
  (`accepted_event.go:196-216`, `accepted_event.go:312-318`,
  `agent.go:304-313`). Every capture (checkpoint, export, status) **projects**
  the live cursor into `Progress` at the moment it copies the transport
  counters, so the relay replay floor (`inbound.go:54-79`) and the checkpoint
  always agree.
- **Queued audio at a planned move: bounded move-only state.** A queued packet
  is already in the SRTP receive window (`session.go:532-549`). Planned export
  reports that window as consumed (`inbound.go:27-42`,
  `move_recovery.go:323-327`), the relay filters it (`pkg/relay/hold.go:188-198`,
  `hold.go:308-319`) and the target rejects it again (`handover.go:994-1005`).
  So the relay cannot deliver it. At export the bridge copies the queued,
  not-yet-handed-over audio (at most 2 s and 32 KiB) into the move payload,
  charged to the move budget, and the target hands it to the new model
  session first. **Why this and not relay changes:** it touches only the
  bridge's export and restore, uses existing move-only budgets, and keeps the
  ADR 0009 relay, control and receive-window rules unchanged for every other
  call. Move-only state is lost on a crash, which is the takeover case below.
- **After a takeover.** The relay replays caller audio above the checkpointed
  cursor. The duplicate window is (checkpointed cursor, last index the relay
  may replay], reported in `ResumeNotice.DuplicateWindows` as today. Its upper
  end is a conservative bound, not the exact last index handed to the old
  model: it contains every index handed over after the checkpoint, and caller
  audio the old model never heard may also lie in it. Audio in that window
  may already have reached the old model, and its transcript may or may not
  be in the restored history, so a new model can hear a request twice. Queued audio that was never handed over lies above
  the cursor and is replayed, if the relay ring still holds it.
- **Uncertain tail.** Audio the old model heard before the checkpoint, whose
  transcript was not committed, is lost to the new model.
- **Backlog while a session opens.** The queue keeps at most 2 s of caller
  audio. On ready it sends the backlog at up to 2× real time, then live audio;
  each generation's pace starts at its own start, so a reconnect earns no
  burst. Older audio is dropped, counted and still consumed. A packet the
  adapter refuses (its queue is full, its writer stopped, or the session
  ended) stays queued. A planned move's export also drops the oldest queued
  audio until the move payload fits the registration's mailbox limit that the
  target's restore enforces; the source worker counts it, and the move
  payload carries the call's drop count to the target.
- **Time across a move.** The move payload carries times only as store time:
  the export's store time, and the ages of the spend window's creates and of
  the caller timestamp clock before it. The target adds the store time that
  passed until its restore, so neither the transfer's duration nor a
  difference between host clocks moves them.
- **Time across a takeover.** The bridge state carries its own times as store
  time: the open deadline and the spend window's creates (each with its
  generation) as upper bounds, and the caller timestamp clock (the next
  timestamp and its due time, read at each capture) as a lower bound. Between
  readings that clock runs no faster than real time, so any checkpoint's
  reading is a safe point to go on from: the new owner's first timestamp
  follows everything the old owner sent, across a 32-bit wrap too. Waits
  that must outlast a span on another host's clock (the permit cap, the
  open deadline) are lengthened for clock slew, and the source's open is
  shortened against the deadline it publishes; the caller timestamp clock
  is mapped without a slew factor.
- **Metadata envelope.** Control receipts are admitted next to the bridge
  state's worst case (maximum counters, a full window, the caller clock),
  fixed when the host is built, as the state grows after admission and
  restore enforces `MaxPendingBytes`. Restore also refuses bridge state
  whose window is above its limit or out of generation order, that has more
  creates than generations, or a caller clock without its due time.
- **Bridge state version.** The bridge state carries a mandatory version; a
  restore refuses any other, the earlier unversioned format included
  (`ErrIncompatibleAgent`).
- **Slice 2 gates.** A packet queued at export reaches the target's model
  session exactly once; an export racing a transcript commit keeps the cursor
  and history consistent (the cursor in the checkpoint is never behind an
  index whose transcript it contains); crashes just before and just after a
  transcript checkpoint report the duplicate window correctly.

## The media path

```text
caller ==SRTP==> relay ==> worker: decrypt (session lock)
   |-- audio copy --> model input queue (2 s) --> Session.WriteAudio
   |-- H.264 copy --> video queue (1 s / 2 MiB) --> Session.WriteVideo
   '-- VP8: echo, frame cache and ADR 0019 tap, unchanged
Sink.Audio --> per-generation reorder buffer --> pacer --> caller audio track
Sink.KeyframeRequest --> pending keyframe request --> PLI to the caller
```

**Playback (model → caller).**

- **Reorder.** RTP-framed output enters a per-generation reorder buffer keyed by
  extended sequence number. It waits up to 60 ms for a gap, then skips it.
  Raw-framed output is already ordered.
- **Validation.** Each packet passes Opus framing validation and yields its
  duration (`agent_playback.go:392-416`).
- **Pacing.** The existing pacer rules apply: pause, fence and Opened checks,
  at most 5 packets per wake (`agent_playback.go:17-20`), rebase after 200 ms
  idle (`agent_playback.go:295-312`). Output sequence numbers are contiguous
  with ADR 0006 takeover margins. Each send passes the current agent state,
  not a stale copy. The pacing **rule** is stated in time, not packets: at
  every instant, the cumulative encoded duration sent in the current talk
  spurt is at most the elapsed time since the spurt started plus a 100 ms
  catch-up allowance. A packet count per interval is not the rule: five 20 ms
  packets per 20 ms would be 5× speed, and legal 2.5 ms packets need eight
  per 20 ms (`internal/opuspacket/duration.go:19-27`).
- **Timestamps.** Inside a talk spurt, each packet's caller timestamp is the
  previous one plus the previous packet's encoded duration (48 kHz ticks,
  32-bit wrap). After an idle gap of 200 ms or more (DTX or a pause), the
  rebase moves the timestamp forward by the real elapsed time, so the caller's
  receiver plays the silence instead of collapsing it.
- **Bounds and generations.** The bound depends on the adapter's output
  framing. RTP-framed output, which arrives in real time, keeps a jitter bound
  of 1 s or 64 KiB. Raw-framed output gets 30 s or 1 MiB per session: burst
  vendors send speech faster than real time, so the buffer must hold a full
  reply; flushing on caller barge-in is slice 2's interruption handling.
  Overflow drops the oldest and counts. A new generation clears the buffer;
  packets from older generations are dropped.
- **Slice 1 pacing gate** (deterministic clock): streams of 2.5 ms, 10 ms and
  20 ms packets, a 3 s burst from the WebSocket fake, reorder
  `100, 102, 101`, and a DTX gap. Pass: the cumulative-duration rule holds at
  every send; average speed over each spurt is within 1% of real time;
  timestamp steps inside a spurt equal encoded duration; the timestamp step
  across the DTX gap equals the gap; packets from an old generation are never
  sent. A timestamp wrap across a takeover is a slice 2 gate.

**Model input numbering.** The adapter owns its leg's SSRC and numbering: per
generation it maps the caller's extended index and timestamp with fixed
offsets, so loss gaps stay visible.

**Keyframes.** A pending keyframe request, independent of echo, is set by a
model request, a new generation, a video-queue overflow or a caller-side loss
inside an access unit. While pending, the worker sends a PLI on the next video
packet and retries after 0.5 s, 1 s, then every 2 s, inside the SRTCP rate
envelope and coalesced with ADR 0019 tap requests. A request refused before
the source is anchored stays pending. It clears only when a complete access
unit arrives with in-band SPS, PPS and an IDR slice
([RFC 7742 §6.2](https://www.rfc-editor.org/rfc/rfc7742.html#section-6.2)).
Until then the bridge forwards no inter frames to the model.

**RTCP and budgets.**

- The model leg's Pion interceptors (reports, NACK replies, TWCC feedback)
  stay on that leg. The adapter drains RTCP on both senders. Only PLIs whose
  media SSRC and FIRs whose entry SSRC match its video sender become keyframe
  requests; others are counted.
- Model-side NACK can repair only the worker → model hop; loss before the
  worker is repaired only by a keyframe.
- The caller leg negotiates no `transport-cc` or REMB, so the model cannot
  steer the caller's bitrate. Accepted in v1.
- Separate queues and writers for audio and video. Video overflow drops to the
  next keyframe and sets a pending request; audio never waits for video.
- One caller video source per call (`state.go:166-176`); a second SSRC is
  dropped as today.

### VP8 and H.264 on bridge calls

| Caller video | Echo, frame cache, ADR 0019 tap | Model |
| --- | --- | --- |
| VP8 (adapter has no video, or caller has no usable H.264) | Unchanged | No video |
| H.264 | No echo, no frame cache, no cached replay, no tap: H.264 never reaches a VP8 parser | Every packet, after the first complete keyframe |

The answer for H.264 stays `sendrecv` with nothing sent on the worker's video
track. Encoded H.264 delivery to application code is deferred to a separate
SDK decision.

## Caller-leg codec policy

1. Non-bridge registrations: unchanged; VP8 only; golden answers pin this.
2. Bridge registrations require an accepted Opus audio m-line; an offer without
   one is refused before any model work.
3. If the adapter declares H.264: pick the first H.264 payload in the caller's
   m-line order with `packetization-mode=1` and a profile (`profile_idc` and
   `profile_iop`) the adapter lists. Level follows
   [RFC 6184 §8.2.2](https://www.rfc-editor.org/rfc/rfc6184.html#section-8.2.2):
   with `level-asymmetry-allowed=1` on both sides, the answer states the
   adapter's `MaxLevel` as the level the worker can receive; otherwise the
   answer uses the lower of the offered level and `MaxLevel`. Malformed fmtp
   is skipped.
   **Feedback.** The answer's `rtcp-fb` for that payload is the intersection
   of what the caller offered (for that payload or `*`) and what the worker
   supports (`nack pli`, `ccm fir`), as the code already does for VP8
   (`sdp.go:363-368`) and as RFC 4585 §4.2 requires: never feedback the
   caller did not offer. The recovery policy needs `nack pli`, so an H.264
   payload without it is not selectable (the next candidate, or VP8, is
   used). `ccm fir` is optional.
4. No usable H.264: VP8 as today; the model gets no video;
   `Warning{video_codec_unavailable}`.
5. **Immutable selection.** The selected codec, payload type, packetization
   mode, profile, level, asymmetry flag and policy identity (adapter name and
   policy version) are fixed at create and saved in bridge state (below). ICE
   restart re-parses the offer; it must reproduce the saved selection
   exactly, including the required `nack pli` feedback, or the restart is
   refused (`restartMismatch` with reason `codec`, or `identity` when the
   offer also has a section the worker rejects). This check is separate
   from the restart identity hash, which strips `rtcp-fb`
   (`relay_restart.go`, `normalizeRestartOffer`).
   A worker whose registration has another policy identity refuses the
   restore.
6. **Model answer check.** The adapter checks the model's answer itself, not
   through Pion's fuzzy match: same profile, packetization mode 1, a level at
   least the caller's. Otherwise video is off for that generation with
   `Warning{video_rejected}`; audio continues.
7. `relais-signal` keeps validating without agent context.

## Compatibility

- VP8 setup, transport and history bytes do not change. Existing calls and
  `0.5.0` pairs are unaffected; pair evidence (both directions against
  `0.5.0`) is part of slice 3.
- **Preferred:** the selected format lives in the model bridge's own versioned
  agent state (`State.Version` of the bridge registration). Agent restore runs
  before adoption starts media (`initAgent` at `handover.go:334` and `:368`,
  `w.adopt` at `handover.go:459`), so the target
  knows the format before the first video packet. Slice 3 proves this order
  with a test that fails if a video packet can arrive before restore.
- **Fallback, only if that order cannot hold:** a distinct setup encoding used
  only by the model-bridge profile, with readers and release manifests
  updated, old encoding kept for every other call, and mixed-pool refusal.
- A model-bridge registration is new, so a `0.5.0` worker cannot restore its
  calls. Release preflight gains a model-bridge worker profile (like the
  `bridge` profile, `internal/releasecompat/preflight.go:96`) that refuses a
  pool mixing it with workers that do not register it.

## Secrets

- The vendor key is worker process configuration, read once at startup. On AWS
  it comes from a **worker-only** secrets branch and IAM grant, not the branch
  shared with control (`prepare.py:56-59`).
- No per-call keys in v1 (the Live API documents no ephemeral key).
- **Transport.** One pinned HTTPS origin per adapter. The HTTP client refuses
  every redirect (Go's client can forward `Authorization` on some redirects).
  Loopback plain HTTP is allowed only through an explicit test option.
- **ICE destinations.** Model-leg remote candidates must be public unicast
  addresses: no loopback, private, link-local, multicast or metadata ranges,
  except through the test option. A hostile answer cannot steer traffic into
  the private network.
- **Errors.** Vendor error text is never copied. The adapter maps the HTTP
  status class and a fixed table of known vendor values to **internal codes**
  (for GPT-Live, the documented `invalid_model` maps to `rejected_model`;
  `session.closed.reason` values map to the failure classes above). Any value
  not in the table becomes `unknown` and is dropped. Only internal codes reach
  logs, status, events and failure reports. A character filter is not used: a
  vendor string that matches it could still carry a secret.
- The key never enters SDP answers, events, signal, relay, control,
  checkpoints, agent state, task requests, move payloads, child process
  environments other than the worker's, or support bundles. The key type
  prints `[redacted]`.
- **Canary tests:** a planted key must not appear in logs, status, failure
  reports, checkpoints, a support bundle collected from another process, or
  child environments; a hostile 307 to another host must not receive the key;
  an error whose `type` and `code` each carry a canary shaped like a plausible
  code (lowercase letters, digits and underscores) must leave no trace of it
  anywhere.

## Network and deployment

- Locally the model leg uses Pion's own sockets. `pion/webrtc/v4` (with sctp,
  datachannel, interceptor) enters the worker binary; all are pure Go and
  already in `go.mod`. Slice 1 builds the worker with `CGO_ENABLED=0`.
- AWS workers have only TCP 443 egress. Before asking for more, slice 5 tests
  locally, with UDP egress blocked:
  1. **ICE over TCP:** Pion's active TCP candidates (TCP network types enabled)
     reach a passive TCP candidate, if the vendor offers one.
  2. **TURN over TLS on 443:** the worker uses an operator TURN server on TCP
     443 (RFC 8656); the TURN server relays UDP to the vendor. This moves the
     UDP egress need to that one server.
- Only if both fail does the project ask for a UDP egress rule. Serverless
  worker hosts are not checked.

**Slice 5 part 1 results (2026-12-23, loopback fakes only).** A real
GPT-Live session through TURN is NOT-RUN. The tests are
`internal/realtime/gptlive/restricted_test.go` and
`pkg/callharness/model_bridge_turn_test.go`. They block UDP with an injected
Pion network, not with a real firewall.

- **Before.** With UDP dropped, an open sent its create, which the vendor bills,
  and failed with `datachannel_timeout` at the end of the open deadline. This
  failure is now `ice_timeout`; the create is still sent. Without any local
  candidate, the open now fails with `no_local_candidate` and sends no create.
- **Both paths work** for audio in both directions and H.264 from the caller to
  the model, with one planned move and one takeover on the memory store.
- **ICE over TCP** needs a passive TCP candidate in the answer. GPT-Live offers
  one on port 443. Pion adds no TCP candidate to the offer: it dials out, and
  the vendor learns the worker's address from the ICE check. One live check (2026-12-23) had
  UDP blocked in the process: two real sessions, before and after a planned
  move, carried audio and H.264 over TCP 443, ready about 540 ms after the
  create's reply. A real firewall, a takeover over TCP with the real vendor and
  packet loss are NOT-RUN, so the setting stays off by default. On
  loopback, setup took about 200 ms longer than with UDP.
- **TURN over TLS.** The model leg uses only the relayed address, and the worker
  opens no UDP socket for it.
- **Configuration** of `examples/model-bridge`, off by default:
  `RELAIS_MODEL_ICE_TCP=1`; or `RELAIS_MODEL_TURN_URL` (`turns:`, TCP),
  `RELAIS_MODEL_TURN_USERNAME` and `RELAIS_MODEL_TURN_CREDENTIAL`. The two
  exclude each other, and `raw-opus-ws/v1` refuses both. The caller leg does not
  change. The TURN username and credential follow the key rules in "Secrets".
  They are read once, so when they expire no new model session opens until the
  worker restarts. The host's own authorities must trust the server's
  certificate.
- **Failures** have reason `network`, are retried, and leave the caller
  connected: `turn_connect`, `turn_certificate` and `turn_allocation` (a wrong
  credential or a refused allocation). They come before the create, so they
  spend no billed session. A connection lost between the offer and the create
  gives `turn_lost` and sends no create; a create in flight is not cancelled.
- **Lost TURN connection.** When it ends, or a write to it blocks for 5 s, the
  model session ends and the bridge opens the next one. A TURN server that goes
  silent without blocking a write is found by ICE, as a silent path without TURN
  is: after 30 s (Pion's 5 s to disconnected and 25 s to failed).
- **Limits.** Pion connects to a TURN server over IPv4 only. On both paths all
  model media shares one TCP connection, so a lost packet delays the packets
  behind it; the loopback tests do not measure this.

**Slice 5 part 2: the AWS template (2026-12-24).** A real AWS worker is NOT-RUN.

- **One optional parameter**, `WorkerSecretArn`, names the owner's own secret: a
  JSON object of the `RELAIS_MODEL_*` settings of `examples/model-bridge`. Only
  the worker role can read it, and `prepare.py` writes it only to `worker.env`.
- **A fixed list of names.** `prepare.py` refuses every other name, including
  `RELAIS_MODEL_LOOPBACK_TEST`. So a wrong name fails the boot, and the secret
  cannot replace a Relais setting or credential.
- **Alternative: the key alone in the secret and one parameter per setting.** The
  settings would show in the stack. But the endpoint, the adapter, ICE over TCP
  and TURN each need a parameter, and each new setting changes the template.
- **Split checkpoints.** The launcher adds `-agent-split-checkpoints` when the
  worker has a model key. Without the flag, a model bridge does not start.

## Testing

**Fakes (CI, loopback only, injected endpoints).**

- **OpenAI-shaped WebRTC fake.** `POST /v1/live/sessions`. It rejects, with
  4xx and no session: a missing or malformed `Authorization: Bearer` header;
  a `Content-Type` other than `application/json`; a body without
  `transport.type: "webrtc"`; an offer that has not finished ICE gathering
  (no `a=candidate` or no `a=end-of-candidates` on the bundled transport; a
  permissive Pion answerer would otherwise find missing candidates through
  inbound checks, `ice/v4@v4.4.2/agent.go:1858-1897`); a missing audio
  section; an `input` over 128 items or its token proxy; H.264 with fmtp it
  does not accept. Success: `201` with `session.id` and `transport.sdp`. It
  sends `session.started` on `oai-events` after a configurable delay and
  answers any command before it with `error`. It emits fragment transcripts
  with session-relative `start_ms`/`end_ms`, overlap and no item IDs, and
  answers `session.close` with `session.closed{reason, usage}`. At the moment
  a create arrives, it reads the call's stored checkpoint and records the
  durable generation, so tests can compare it with the request. Faults:
  delayed `session.started` (inside and beyond the open deadline); startup
  `error` then close after SDP acceptance; data channel never opens; no
  `session.closed`; lost 201 reply after the session starts; 401, 429, 500;
  `connection_lost`; hostile 307; errors carrying canaries; reordered and
  bursty output.
- **Grok-shaped raw-Opus WebSocket fake.** Requires the bearer header;
  `session.update` with `audio/opus` and binary transport; `session.updated`;
  raw 2.5, 10 and 20 ms output packets in bursts; cumulative input
  transcripts; `response.done`; close codes.
- **Fixtures.** The caller sends fixture **C** (Opus packets), and each fake
  speaks fixture **M** (different Opus packets, each payload unique). The
  caller's receiver records the ordered SHA-256 of every received payload.
  The existing recorder only matches caller-sent payloads
  (`pkg/callharness/recorder.go:435-456`), so slice 1 adds this comparison.
- **H.264 caller** (slice 4): a real pre-encoded fixture, generated offline and
  committed like the VP8 IVF fixture.
- **Real worker binary.** `cmd/relais-worker` passes empty options
  (`cmd/relais-worker/main.go:5`) and the harness injects agent configuration
  directly, so a build gate alone proves nothing. Slice 1 adds a worker
  entrypoint that registers the model bridge through `workerapp` (an example
  under `examples/`), builds it with `CGO_ENABLED=0`, and runs it as a process
  against the loopback fakes.

**Gates and negative controls** are listed per slice below. A control that does
not reach its precondition fails the run.

**Paid test plan (owner approval first).** Latency A/B direct vs through
Relais; proof the model sees video (known card, and video off as a control);
worker kill and planned move (time to the model speaking again, recall of an
earlier fact); cost per call-minute including uncertain creates; remote
session overlap after a kill; which H.264 profiles and Opus packets OpenAI
accepts; which ICE candidates it offers. Needs an account and key, spend caps
and a terms review.

## Out of scope

Rooms and mixing (ADR 0020); any transcoding (Opus ↔ PCM, VP8 ↔ H.264,
images); PCM, G.711, JPEG or PNG vendors; SIP; agent video output; moving a
live model leg; the sideband WebSocket; a general tool interface; encoded
H.264 delivery to application code.

## Slices

1. **Free audio tracer, one tenure per call.** `internal/realtime` interface;
   the OpenAI-shaped WebRTC adapter (audio only) and the Grok-shaped WebSocket
   adapter, each against its fake; the model-bridge registration (split
   profile required) and a `workerapp` entrypoint built with
   `CGO_ENABLED=0`; the bridge-only Opus admission check; durable activation
   (permit, `Started` checkpoint, generation checkpoint) with same-tenure
   retry after a model drop; the spend budget; reorder buffer and pacer; the
   error-code table and key canaries. Memory store, one caller, no moves or
   takeovers.
2. **Recovery before video.** Cross-epoch replacement with confirmed
   revocation or expiry; freeze, failed-export restore and close after
   export; queued input in move-only state and the projected cursor;
   transcript assembly, `(Generation, start_ms)` order and both trims; the
   duplicate window; ambiguous create across tenures; delegation mode
   decision; interruption handling, including flushing the raw-framed
   playout buffer on caller barge-in; one planned move and one crash takeover on memory and Redis.
   **The adapter is not used for any paid test until these gates pass.**
3. **Caller codec and compatibility.** H.264 selection with RFC 6184 levels
   and feedback intersection; immutable selection in bridge state and the
   restore-order proof; restart reproduce-or-refuse (including feedback); VP8
   golden answers; model-bridge release profile with mixed-pool refusal;
   `0.5.0` pair evidence in both directions.
4. **H.264 forwarding.** Real fixture; pending keyframe request and SPS/PPS/IDR
   check; mid-FU-A loss; RTCP filtering; queue budgets and overload without
   audio starvation; 10 planned moves and 10 takeovers per store plus
   `crash-run` with the fake.
5. **Deployment and optional SDK.** Restricted-network rehearsal (ICE-TCP,
   TURN-TLS on 443); worker-only secret branch; docs and guarantee rows. Behind
   separate approvals: the paid test, AWS egress changes, tool exposure,
   encoded application video.

### Slice 1 acceptance

Each gate runs in CI on loopback only. Each listed negative control must make
its gate fail; a control that does not reach its precondition fails the run.

1. **Round trip, both adapters.** The caller sends fixture C; each fake
   speaks fixture M. At the fake, the ordered hashes of received caller
   payloads equal C's. At the caller's receiver, the ordered hashes of all
   received payloads equal M's exactly, including when the fake sends
   `100, 102, 101`. Fail on any C payload at the caller (echo), any missing,
   duplicate or substituted M payload. *Controls:* echo one caller packet;
   drop one M packet; send one twice; swap two; skip the reorder buffer.
2. **OpenAI create contract.** The adapter's create has a bearer key, JSON,
   `transport.type: "webrtc"`, and a fully gathered offer with audio. The
   fake rejects each of: no bearer, wrong content type, no transport type,
   an ungathered offer. *Controls:* an adapter variant that omits each one
   must be rejected.
3. **Readiness.** No command or media counts as live before `session.started`.
   A `session.started` delayed but inside the open deadline succeeds; one
   beyond it fails with `network` and no media. Startup `error` after SDP
   acceptance, a data channel that never opens, 401, 429 and 500 each give
   their internal code and no media. *Control:* send a command before
   `session.started`.
4. **Close.** `session.close` then `session.closed` usage is recorded;
   without it, `Usage{Confirmed: false}`.
5. **Durable activation.** Separate runs withhold (a) lease renewal, (b) the
   checkpoint containing `Started`, (c) the checkpoint containing the new
   generation. Each run: zero vendor requests while withheld; exactly one
   after release. At every create, the generation the fake reads from the
   store equals the request's generation. Refused checkpoint admission and a
   failed handshake also give zero creates. *Controls:* activate after the
   handshake checkpoint; activate from `Resumed`; send the create before the
   generation write.
6. **Same-tenure retry.** A model drop (`connection_lost`) leads to exactly
   one new generation in the same epoch after backoff, with a durable
   generation before its create. Sink calls from the old generation are
   dropped. The spend budget stops creates at its limit and emits
   `model_unavailable`; the caller stays connected. *Control:* deliver an
   old-generation packet to the caller.
7. **Opus admission.** A video-only offer, and an offer whose audio is not
   Opus, to a model-bridge worker are refused before any model work: zero
   vendor requests. Non-bridge workers answer exactly as before (existing
   golden answers and suite unchanged).
8. **Pacing** (deterministic clock): 2.5, 10 and 20 ms packets, a 3 s burst,
   reorder and a DTX gap. The cumulative encoded duration sent never exceeds
   elapsed time plus 100 ms; speed per spurt within 1% of real time;
   timestamp steps inside a spurt equal encoded duration; the step across
   the DTX gap equals the gap. *Controls:* a pacer that sends 5 packets per
   20 ms regardless of duration; one that collapses the DTX gap.
9. **Errors and key.** Vendor errors reach logs, status and failure reports
   only as internal codes; unknown values become `unknown`. A canary key
   injected into both the error `type` and `code`, in a code-like format,
   appears nowhere (logs, status, failure reports, checkpoints, a support
   bundle collected from another process, child environments). A hostile
   307 gets no key. *Control:* copy the vendor `code` through.
10. **Registration and build.** A model-bridge registration without split
    checkpoints, or declaring PCM input, fails worker startup
    (`codec_unsupported` for PCM). The `CGO_ENABLED=0` worker entrypoint
    registers the bridge through `workerapp` and, run as a process, completes
    gate 1 against both fakes.

## Owner decisions

1. **Model permanently gone:** decided 2026-12-19 as above (keep connected,
   typed event, application ends).
2. Paid test: account, key, spend caps, timing.
3. Terms review before Relais offers proxied GPT-Live sessions as a service.
4. Any AWS egress change after slice 5's rehearsal, and how it fits the plan to
   drop NAT for scale-to-zero deployments.
5. Spend-budget defaults (3 per 60 s, 12 per call).
6. Optional SDK surface: tool exposure and encoded application video.

## Alternatives

- **Ordinary v2 agent** (per-packet `AudioInput`, task audio). Rejected: actor
  per packet, task emission spacing, decoded video.
- **Python bot (ADR 0014).** Possible later through the same interface.
- **Sideband WebSocket for events.** Needed only if the leg moved; adds a
  connection and the provider session ID.
- **Move the model leg through the relay.** Needs DTLS-client and SCTP export
  and vendor tolerance; a spike, not v1.
- **Codec plug-in for PCM vendors.** Cut from v1: no validated pure-Go Opus
  encoder, and cgo is not allowed.
- **Transcode VP8 → H.264.** Breaks the no-codec rule.
- **Caller sends VP8 and H.264.** Doubles caller upload; needs a join pattern.
- **Pick the caller codec after the model answers.** Adds a billed vendor round
  trip to every call setup.
- **Setup-component version bump for every call.** Rejected: breaks `0.5.0`
  pair compatibility for VP8 calls that do not need it.

## Consequences

- VP8 calls keep their bytes and behavior; H.264 appears only on model-bridge
  pools.
- The worker binary grows by Pion's PeerConnection stack.
- Every new model session is billed, and the model forgets its audio context.
  Permits and the spend budget bound the cost; remote overlap after crashes is
  measured, not promised.
- Application Go code cannot see H.264 video in v1.
- AWS workers need no egress change with ICE over TCP to the vendor's port 443
  (proven live from a developer machine, NOT-RUN on AWS), or if the operator has a TURN server that
  they reach on TCP 443; that server needs UDP out to the vendor.
- `GLOSSARY.md` gains "model adapter", "model session", "model leg", "model
  bridge" and "model generation" when this ADR is accepted.

## Review resolution (revision 2, round 1)

| Finding | Resolution |
| --- | --- |
| P0-1 fake contract | Fake follows the JSON create contract, `session.started`, startup `error`, data-channel readiness and `session.close`/`session.closed`, re-verified against the cited docs. Scratch experiment demoted to transport evidence. |
| P0-2 activation in `Resumed` | One host activation path after adoption or the first checkpoint; permit and durable generation required; idempotent per epoch and generation; failed-adoption and lost-reply tests in slice 1. |
| P0-3 final transcripts | Fragment assembly with commit rules, overlap order, partial prefixes, and trims to the local byte limit and the vendor limits. |
| P1-4 narrow media contract | Separate input and output formats; RTP clock separate from encoded constraints; optional timing; optional video; declared commands; Grok-shaped fake in slice 1; PCM and image vendors refused; codec plug-in cut. |
| P1-5 one billed session | Scope by call, epoch, generation; freeze at fence, close only after successful export; renewal-derived permits; ambiguous create counted as billed; spend budget; invariant restated as one local producer. |
| P1-6 replay contract | Model-input cursor via agent `Progress`; unconsumed queued audio replayed by the relay; duplicate window reported; uncertain tail documented. |
| P1-7 arrival-order playback | Per-generation reorder buffer with a 60 ms loss deadline, Opus validation, existing pacer rules, wrap handling, bounds, backlog drain rule. |
| P1-8 setup version bump | VP8 bytes unchanged; selection in bridge state (preferred) with a restore-order proof; distinct bridge-only setup encoding only as fallback; mixed-pool refusal; `0.5.0` pair evidence. |
| P1-9 immutable selection | Selection fixed and saved with policy identity; RFC 6184 level rules; restart reproduce-or-refuse; strict model-answer check; Opus required. |
| P2-10 single PLI | Pending keyframe request with retries, independent of echo, cleared only by SPS+PPS+IDR. |
| P2-11 RTCP and bandwidth | RTCP drained and SSRC-checked; separate audio and video budgets; single-source video stated. |
| P2-12 VP8 echo contradiction | VP8 echo, cache and tap unchanged; H.264 bypasses echo, cache, replay and tap; encoded H.264 delivery deferred. |
| P2-13 UDP egress | ICE-TCP and TURN-over-TLS on 443 rehearsed locally first. |
| P2-14 key isolation | No redirects, public-only ICE destinations, error-field allowlist, worker-only secrets branch, broader canary tests. |

## Review resolution (revision 3, round 2)

| Item | Resolution |
| --- | --- |
| P0-1 (partial) / B1 | The fake rejects missing bearer, wrong content type, missing `transport.type: "webrtc"` and an ungathered offer (no candidates or no `a=end-of-candidates`); delayed `session.started` tested inside and beyond the open deadline (slice 1 gates 2–3). |
| P0-3 (partial) / B7 | History ordered by `(Generation, start_ms)`; model-bridge registrations require split checkpoints; harness gains a split option; two reconnects with reset clocks is a slice 2 gate. |
| P1-5 (partial) / B3 | Same-tenure deduplication separated from cross-epoch replacement; replacement needs the predecessor permit's confirmed revocation or expiry (ADR 0014:53–57), up to 5 s; slice 2 watches both workers' creates with delayed renewal replies. |
| P1-6 (partial) / B6 | Queued input at a planned move goes into bounded move-only state (2 s, 32 KiB), not relay replay, because the receive window makes the relay filter it; the live cursor is a host field projected into every capture; slice 2 gates. |
| P1-7 (partial) / B4 | Pacing rule stated in encoded time with a 100 ms catch-up allowance; 2.5/10/20 ms packets, DTX silence preserved, deterministic clock (slice 1 gate 8). |
| P1-9 (partial) / B8 | H.264 `rtcp-fb` is the intersection with the offer; `nack pli` required for selection; a restart that drops it is refused. |
| P2-14 (partial) / B9 | Fixed table from known vendor values to internal codes; unknown values dropped; canary in both `type` and `code` (slice 1 gate 9). |
| B2 | Activation requires permit, a durable `Started` checkpoint (not the handshake checkpoint) and a durable generation; each withheld in its own run with zero requests; the fake reads the stored generation at request time (slice 1 gate 5). |
| B5 | Distinct caller and model fixtures; complete ordered model payload hashes compared at the caller; echo, missing, duplicate and substituted packets fail (slice 1 gate 1). |
| Slice 1 verdict | Scope narrowed to one tenure per call; Opus admission moved into slice 1; the real `CGO_ENABLED=0` entrypoint runs the registration path; cross-epoch replacement, queued-input migration and transcript recovery moved to slice 2; no paid use before slice 2 passes. |

