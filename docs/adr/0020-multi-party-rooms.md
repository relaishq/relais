# ADR 0020: Multi-party rooms on one worker

Status: **Accepted** 2026-12-14, after three independent design reviews. The owner
accepted the recommendation for every open question on 2026-12-14 (see
"Owner decisions" below). Part of [#170](https://github.com/relaishq/relais/issues/170).
Code baseline: `3dd074f`. No code changes with this ADR.

Related: [#163](https://github.com/relaishq/relais/issues/163) chose WebSocket
for room application data and Relais for voice; the DataChannel prototype in
[#162](https://github.com/relaishq/relais/issues/162) stays on hold. Video input
for agents is ADR 0019 (accepted, #720). This ADR leaves
room for video tracks in a room. It does not design agent video.

**Terms.** A **room member** (short: **member**) is one caller in a room. This
ADR avoids "participant", which already names a retirement participant in the
idle-stop store contract (`pkg/sessionstore/contract.go`, `wake.go`,
`worker_idle.go`).

## Owner summary

- **What a room is.** One room is one owned unit: one lease, one epoch, one
  checkpoint and one agent. Each member keeps its own WebRTC connection, ICE
  credentials, DTLS/SRTP keys and relay route.
- **One worker per room.** All members of a room are on the same worker. A
  move, a drain or a crash takeover moves the whole room. No room is split
  across workers.
- **Forward, do not mix.** The worker forwards each member's media to the
  other members without decoding it (an SFU, a selective forwarding unit). It
  never decodes or encodes audio. This keeps ADR 0006's no-codec rule and keeps
  moves exact. Each peer reaches a member on its own fixed receive track,
  called a slot.
- **The agent hears each person separately.** Each audio input carries the
  speaker's member ID. The agent speaks on one track. In v1 every member hears
  it. Output to only some members is reserved for later.
- **No repeated or lost peer speech after a crash.** Forwarded audio is
  numbered from the sender's own packet numbers. After a takeover, a packet a
  member already heard is re-sent with exactly the same bytes, and the
  member's browser throws it away. With the relay buffer on, members hear no
  repeat and lose nothing, as for a call today. A spike at the start of slice
  1b must prove this with a real receiver. If it fails, a fallback design
  allows a short, bounded gap and still no repeats. The agent can see repeated
  input inside a reported window, as it does today. The price: when a member
  joins, the others miss its first 100–150 ms, while the worker saves the
  numbering for that member's audio before forwarding it.
- **A new member can be lost in a crash.** A member who is not yet in a saved
  room checkpoint (its first save follows its connection setup) is dropped by
  a takeover and must rejoin. The rest of the room continues.
- **Cost grows with the square of the room size.** An 8-member audio room with
  an agent moves about 36 times the packets of one echo call, all on one worker
  and under one lock. No run has measured that. Slice 3 measures it before any
  size claim.
- **Code impact is large.** The worker's call object today mixes the
  connection with ownership, checkpoints and the agent. We first split it, so
  that a call becomes a one-member room with no change in behaviour. This
  lands as a series of small mechanical changes, each proven against saved
  byte-exact recordings of today's formats. Then rooms are built on that split.
- **Capacity cap.** When the operator sets a per-worker call cap, a room
  reserves room for one more member. A room on a full worker cannot grow, even
  if other workers are free; the join is refused and the member retries.
- **Joining.** A member joins with one SDP offer that already contains fixed
  receive slots. Relais does not renegotiate when members join or leave.
  Roster changes arrive on the existing signaling event stream.
- **Cold start.** Creating a room only records it. The deployment wakes at
  the first join, through host-wait, not the TURN cold carrier. An unjoined
  room expires, the number of unjoined rooms is capped, and they never block
  idle stop.
- **Room data.** Game or app state stays on the application's own WebSocket
  (#163). Relais carries voice, later video, and the roster.

## Context

Today a call has one caller, one session and one optional agent. The session is
the unit of every safety mechanism:

| Mechanism | Unit today | Source |
| --- | --- | --- |
| Ownership and fencing | One lease and epoch per session, in one Redis hash slot `{sess:ID}` | `pkg/sessionstore/redis.go` `keys`; `owners.go` `Store` |
| Checkpoint | One fenced write of transport counters, DTLS sequence bound, agent state and consumed input | ADR 0006, ADR 0012; `checkpoint_module.go`, `checkpoint_dtls.go` |
| Planned move | Hold the caller's route, drain marker, export, Transfer, resume, release | ADR 0009; `controlplane.Plane.Move` |
| Crash takeover | Transfer, fence the old relay leg, restore the checkpoint, replay the relay ring | ADR 0005, ADR 0013 |
| Relay routing | The worker ICE ufrag is the session ID. The relay looks up owners, routes and relay assignments by session ID | `pkg/relay/relay.go` `owner`; `persistence.go`; `RelayOwner` |
| Agent input | One caller SSRC and one consumed-input position | `pkg/agent` `Progress`; `pkg/agent/v2` |
| SDP | First `sendrecv` audio and video m-lines only; one shared msid stream `relais-echo` | `pkg/mediaworker/sdp.go` `parseOffer`, `answerStreamID` |

A room breaks one assumption: the agent's state now depends on input from
several transports. ADR 0006 requires agent state, consumed input and
transport counters to come from **one validated checkpoint**. Every room
design must keep that rule.

The guarantee matrix excludes multi-party rooms, fan-out, simulcast and SVC
(`docs/guarantees.md`, explicit non-guarantees). This ADR does not change that
until a slice passes its gates.

## 1. Room model

**Decision: one room session with one transport per member.**

- The **room** is the owned unit. It has one lease (owner ID, epoch, expiry),
  one membership record, one agent and one checkpoint.
- A **member** is one caller with its own PeerConnection. Its transport state
  (ICE, DTLS, SRTP contexts, DTLS sequence bound, outbound slot counters) is a
  component of the room checkpoint. A member has no lease of its own.
- The agent is not a member. It has no transport. Its output is forwarded to
  members like a member's audio.
- A plain call stays a plain call on the wire and in the store: same key
  layout, same snapshot formats, same guarantees.

**Member session IDs.** A member's session ID is its worker ICE ufrag, as for a
call. Format: `room` + the 16-character room ID + a 2-character base-62 join
counter, 22 characters in all. It uses only `[A-Za-z0-9]`. It has no `+`,
which `iceufrag` reserves for the relay generation suffix. It cannot be confused
with a plain call ID (16 characters) or a carrier ID (`turn` + 16 = 20
characters; `session.go` `newSessionWithCarrier`). The counter is never
reused within a room, so a rejoin gets a new member ID. A room refuses joins
when the counter is spent (3,844 joins). Any reader derives the room ID from
the member ID alone, with no store lookup.

A member ID is recognized by **length 22 and the `room` prefix together**; no
other ID format has both. The session-level store API (`Claim`, `PutState`,
`GetState`, `Release`, `Renew`, `Transfer`) refuses member-format IDs with a
typed error, so no path can create a plain session in a room's name. Control
checks that the room ID embedded in a member ID equals the `{room}` in the
request path, and refuses a mismatch.

**One hash slot per room.** Every key that belongs to a room uses the Redis
Cluster hash tag `{room:<room ID>}`:

- the room record (created by `POST /rooms`, before any lease) and the room
  lease, epoch and ended tombstone, in separate keys;
- membership record, membership version and per-member tombstones;
- agent components (ADR 0012 working and history banks);
- each member's setup and mutable transport components;
- each member's relay routes, relay assignment and relay-change confirmation
  records (ADR 0016);
- the room's control intents (the control journal uses the owned unit's slot
  today, `sessionstore/control.go`).

Route keys keep the `routes:` prefix, so the relay's startup
`SCAN routes:*` (`redis_routes.go` `LoadRouteOwners`) still finds member
routes. Keys outside the room slot: the deployment-slot live set holds **one
tenure per room** (`MaxLiveRecords` counts rooms, not members), and the
per-worker index lists the room lease. The operator key inventory (#704,
`ComponentKeyInventory`) counts room keys by kind.

One Lua script can therefore commit a room checkpoint, change membership, or
transfer the room, atomically.

**Size.** A room declares `max_members` at creation. The v1 hard limit is 8
(owner decision 1). The limit bounds the store script, the checkpoint, the
forwarding table and the placement weight.

## 2. Code impact and the worker refactor

The worker's `session` (`session.go`, the struct at lines 60–140) mixes two
things:

- **transport** (one per member): `state` minus `Agent` and `Checkpoint`;
  `dtlsConn`, `srtpIn`, `srtpOut`, `earlyPackets`; the carrier's ICE state
  (`carrier`, `carrierPeers`, `nomination`, `commitTimer`); `pendingRestart`,
  `relayDelivery`, `relayAborted`, `previousRelay`/`previousUntil`,
  `revokedRelayLegs`; `restoredWindows`, `decryptFailures`, `replayRejections`;
  the rate meters (`audioRate`, `videoRate`, `rtcpRate`);
  `callerSequenceReserve`; consent, nomination, frame collection and replay,
  scratch buffers;
- **owned unit** (one per call or room): the lock (`mu`), `lease`, the
  carrier guard (the control lease that admitted a carrier), the checkpoint
  module (including each member's DTLS sequence bound), the agent host,
  `state.Agent`, `state.Checkpoint`, move reservation (`moveMu`,
  `moveReserved`, export scratch), store-clock observation, and task-launch
  diagnostics.
- **split or assigned explicitly:**
  - `fenced` becomes two fences: a unit fence, set by export or lease loss,
    which stops every member's packet path at one point; and a transport
    close fence, set when one member closes, which stops only that member.
  - `ctx`, `cancel`, `closeOnce` and `closeErr` exist on both: a member can
    close alone (leave, consent loss), and the unit closes all its members.
  - `componentMode` and `componentHistory` go to the unit: they choose the
    checkpoint format and the agent's bounds.
  - `state.RestartIdentity` goes to the transport: it comes from that member's
    offer and guards that member's relay restart (`worker.go`,
    `relay_restart.go`).

`sessionState` (`state.go` 42–57) has exactly one `Audio` and one `Video`
track, one `Agent` and one `Checkpoint`. The agent host and the checkpoint
module are both bound to the session's one lock (`agent.go` `agentHost`:
"guarded by the session's mu"; `checkpoint_module.go` `sessionCheckpoint`
holds `*session` and the per-connection DTLS sequence bounds).

Measured at `3dd074f` (non-test Go in `pkg/mediaworker`):

| Measure | Value |
| --- | ---: |
| Non-test lines in the package | 18,929 |
| Lines in owned-unit files (`checkpoint*`, `component*`, `handover`, `agent*`, `accepted_event*`, `bridge*`) | 10,481 (55 %) |
| Files that define methods on `*session` | 29 |
| Methods on `*session` | 162 |
| Occurrences of `s.agent` / `s.state.Agent` / `s.checkpoint` / `s.lease` | 315 / 73 / 50 / 34 |
| `s.mu.Lock` sites | 147 |
| Test files that use `*session` directly | 30 of 112 |

Two options:

- **A. Split, then build rooms on the split.** Move the owned-unit fields from
  `session` into a new owned unit. The unit holds one lock, the lease, the
  checkpoint module, the agent host and a list of member transports. A call is
  a unit with one member. Its lock is the same single lock it has today, and
  its snapshot encodes byte-for-byte to today's formats. The change touches
  the 29 files above, mostly by mechanically re-pointing about 470 field
  references. Rooms then add a room snapshot format, forwarding and members.
- **B. A parallel room path.** Keep `session` as is and write a room type next
  to it. The room needs its own multi-transport checkpoint capture, DTLS
  bounds per member, export and resume, and an agent host bound to a room lock.
  That means forking or generalizing most of the 10,481 owned-unit lines
  anyway. The result is two copies of the most safety-critical code, and every
  later fix has to be made twice.

**Decision: A.** It is the smaller total change. It keeps one implementation
of checkpoints, export and the agent host. Its risk is that it touches every
call path. So it ships first as its own behaviour-preserving slice (S0), with
no room code, as a stack of small mechanical PRs. Each PR moves one group of
fields (for example lease and store clock; then the checkpoint module; then
the agent host; then move reservation) and passes the whole suite on its own.

**S0 gate.** The existing golden tests (`pkg/mediaworker/testdata`, v7 to
v10) stay unchanged. They do not cover everything S0 can break, so before S0
starts, one PR (S0.0) records new fixtures **at the baseline commit**:

- fixed state values with their encoded bytes, for: the plaintext export blob
  of a planned move, including DTLS state; the v10 split components (setup,
  transport, working, history); and the version 12 relay-path snapshot
  (`relay_restart.go` `agentRelayStateVersion`). Each fixture also checks a
  decode → re-encode round trip;
- the component write sequence of one call lifecycle, recorded in a fake-clock
  unit test as an ordered list of (kind, format, length).

`session.go` reads `crypto/rand` directly (`newTrackState` and
`randomString`), so S0.0 also adds the randomness seams the fixtures need. It
adds them before any field moves, so the seams themselves are checked against
the existing tests. Every later S0 PR must reproduce the fixtures byte for
byte. The known-bad control stays: a deliberately reordered snapshot field
must fail the fixture test. The harness move and takeover gates and
`crash-run` must also pass unchanged.

Code outside the worker: `pkg/sessionstore` gains room scripts and a member
projection (section 5). `pkg/controlplane` gains room operations and
generalizes move recovery, takeover and placement from "one session" to "one
owned unit". `pkg/relay` needs only the store projection and per-member
forget calls (section 8).

## 3. Media: forwarding, not mixing

**Decision: the worker forwards.** For each received packet, the worker
decrypts once with the sender's SRTP context. Then it encrypts once for each
receiver, with that receiver's outbound context. A member never receives its
own audio. The agent's input never includes its own output.

**Slots and SSRCs.** Each receiver has one outbound track per slot. Each such
track has **one constant SSRC for the receiver's whole life**, declared in the
answer with `a=ssrc` and its own msid stream (one stream per slot, replacing
the shared `relais-echo`). When a slot gets a new sender, the worker
re-anchors that track's sequence and timestamp offsets (section 7). The SSRC
never changes. All outbound SSRCs of one receiver (agent track and every slot)
must be distinct, because they share that receiver's SRTP keys: two tracks
with one SSRC would encrypt different packets under the same key and index.
`newTrackState` draws each SSRC at random (`session.go`), so room mode adds a
uniqueness check and draws again on a collision. This matters: today's SDP negotiates
no MID header extension, and all slots share one Opus payload type. A new
unsignaled SSRC would be dropped by libwebrtc's payload-type demultiplexing,
and Firefox stops payload-type matching once it knows an SSRC.

Each (receiver, slot) track reuses the existing `trackState` rewrite
(`state.go` `rewrite`, `noteSent`). It already maps the payload type and keeps
loss visible to the receiver's jitter buffer. Re-anchoring adds one method; it
does not change the call path. Slot tracks use **deterministic numbering and
no takeover margin** (section 7). The `sendrecv` agent track keeps today's
custom-output numbering and takeover margins (ADR 0006).

**Capacity model.** Opus audio sends 50 packets/s. One echo call moves 100
packets/s through the worker: 50 in, 50 out. A room with N members and an
agent receives 50·N packets/s. Each member receives N−1 peers plus the agent,
so the worker sends 50·N² packets/s. The total is 50·N·(N+1). The relay handles
the same datagrams. These are worst cases: everyone, including the agent, sends
all the time.

| Audio room | Into worker (pkt/s) | Out of worker (pkt/s) | Echo-call equivalents |
| --- | ---: | ---: | ---: |
| 1 caller, echo (today) | 50 | 50 | 1 |
| 2 members + agent | 100 | 200 | 3 |
| 4 members + agent | 200 | 800 | 10 |
| 8 members + agent | 400 | 3,200 | 36 |

**CPU estimate, unmeasured.** Per packet, the worker does one SRTP transform
and one UDP send. The relay does a receive and a send. Allowing for Go
scheduling and syscall cost, an 8-member room is likely **3–8 % of one core on
each side**. This is an estimate, not evidence. Today every UDP send happens
inside the session lock (`session.go` line 621, the echo send). A room has
one lock for all members, so the 3,200 sends per second serialize under it.
Slice 3 measures the lock hold time and decides whether to send outside the
lock.

Existing evidence does not cover this shape. The capacity sample measured
1,370.7 forwarded relay datagrams/s at 8 audio/VP8 calls on a four-vCPU runner,
a floor limited by the load generator. The full soak carried 50 such calls on a
32-vCPU VM (`docs/guarantees.md`, capacity). Neither run concentrated fan-out on
one owned unit and one lock. Slice 3 measures worker and relay CPU, packet
rate, lock hold time and `UdpRcvbufErrors` at N = 2, 4 and 8.

**What the forwarder does not do.** The worker answers no NACK, TWCC or REMB
feedback, and sends no RTCP Sender Reports (`sdp.go` codec feedback). For
audio rooms this is acceptable: receivers conceal loss, and there is no
cross-stream lip sync to keep. Video rooms (slice 5) must decide bandwidth
estimation and Sender Reports before any video size claim.

**Later reductions.** If slice 3 finds 8-member rooms too costly, forward only
the K loudest speakers to each receiver. That needs the
`urn:ietf:params:rtp-hdrext:ssrc-audio-level` extension (RFC 6464), which the
answer does not negotiate today. Output is then capped at 50·N·(K+1).

**Video.** The same slot model applies to video slots (section 9). After a
join, move or takeover, the worker sends **one keyframe request (PLI) per
video sender**, not one per receiver; the resulting keyframe goes to every
receiver. Simulcast and SVC stay out of scope. Frame-cache use in rooms is part
of the video slice. Agent video is ADR 0019.

## 4. The agent in a room

**Decision: the agent hears each member separately, with identity. It speaks
on one output track.**

Rooms need `pkg/agent/v2` agents that declare room support at registration.
Legacy `pkg/agent` agents, and v2 agents without the flag, are refused for
rooms with the typed error `agent_not_room_capable`. Echo has no meaning in a
room. A room with no agent is a plain forwarding room.

Additive changes (bodies omitted; names can change in review):

```go
// pkg/workerapp
type Registration struct { /* existing fields */ ; Rooms bool }

// pkg/agent/v2
type MemberID string // the member session ID; unique per join
type Member struct {
    ID    MemberID
    Label string // set by the application at join; bounded; not verified by Relais
}
const (
    MemberJoined EventKind = "member_joined"
    MemberLeft   EventKind = "member_left"
)
type Event struct { /* existing fields */ ; Member *Member; Left *LeaveNotice }
type LeaveNotice struct { Reason string } // left, consent_lost, removed, failed
type Audio struct { /* existing fields */ ; To []MemberID } // nil: every member present
type FactoryArgs struct { /* existing fields */ ; RoomID string; MaxMembers int }
type MemberResume struct {
    Member           Member
    Progress         legacy.Progress
    DuplicateWindows []legacy.DuplicateWindow
}
type ResumeNotice struct { /* existing fields */ ; Members []MemberResume }
```

Rules:

- **Input identity.** Every room `AudioInput` sets `Member`. Its `Progress` is
  in that member's inbound SRTP index space. The input `EventID` includes the
  member ID, because two browsers can choose the same SSRC.
- **Progress.** Consumed progress is a vector with one entry per present
  member. Each member's agent replay floor is its consumed index (ADR 0006).
- **Queue.** In slices 1–2 the agent input queue is one bounded FIFO with a
  per-member drop counter. Per-member bounds and round-robin service, so that
  one loud member cannot starve the others, come in slice 3, where load makes
  them testable.
- **Roster.** `MemberJoined` and `MemberLeft` are ordered with audio input in
  the same actor. They are redelivered until a checkpoint records them, like
  `Started`.
- **Output.** The agent's audio has one playback queue for the room. The host
  sends each packet on the agent track (the `sendrecv` m-line) of every present
  member. `PlaybackFinished` means local send completion to every receiver.
  `ClearAudioBefore` and `CancelBefore` act room-wide, so barge-in by any
  member can stop the agent for everyone.
- **Targeted output** (`Audio.To`) is reserved. v1 refuses a non-nil `To` with
  a typed error (owner decision 2). When it ships, a packet for a subset
  spends sequence numbers only on the receivers that get it.
- **State budget.** The room has one agent state budget, with the same
  defaults as a call (ADR 0012: 3 KiB working, 8 KiB history). The operator can
  raise it per registration.
- **After a takeover**, `ResumeNotice.Members` lists only the restore set
  (section 5). A member dropped by the takeover produces `MemberLeft{failed}`
  only if the restored agent state had already seen its `MemberJoined`;
  otherwise the agent never hears of it.
- **Terminal agent errors** end the room with a typed reason, as they end a
  call today.
- **Python bots** (ADR 0014) get member fields on the bridge wire in slice 4.
  Until then, rooms support Go agents only.

## 5. Store, membership and fencing

**One room lease, not one lease per member.** `Renew`, `Transfer`, `Release`
and the per-worker index work on the room lease. Takeover and target wait
(ADR 0013) treat a room as one owned unit with a larger weight.

**Room record and first claim.** `POST /rooms` writes a room record in its own
key, with no lease. The existing `Claim` refuses any existing record
(`owners.go` `Store.Claim`), so rooms get their own claim script: it creates
the room lease only if the room record exists, is not ended, and has no lease.
Concurrent first joins race on that one script. Exactly one wins and places the
room; every loser joins the winner's worker as an ordinary join. The claim
allocates the room epoch from the one global epoch counter (`redis.go`
`allocate`), as `Claim` does, so epochs stay monotonic across the deployment.

Unjoined room records are listed in a bounded deployment-slot set (default cap
1,024); `POST /rooms` over the cap returns 503 `room_limit`. The set is in a
different Cluster slot from the room, so leaving it is a two-step change: the
claim script clears the record's unjoined expiry inside the room slot, and a
second write then removes the set entry. If that second write is lost, the
stale entry only counts against the cap until the 10-minute grace prunes it.

**Weight in the room record.** The room's placement weight (section 6) is
stored in the room record, in the room slot. It is not stored in the
`owner:<worker>` index: that index is in another Cluster slot, and its members
are fenced (ID, epoch) identities (`redis.go` index notes and `indexMember`).
`ListByWorker` returns each room lease with the weight read from its record,
and placement sums weights (`pool.go` `readWorkerLoad`) under the existing
`loadVersion` re-check. A join that raises the weight writes it in the same
script as the membership change.

**Membership and checkpoint ordering.**

- The room record holds the member list and a **membership version**. Every
  join or leave increments the version in the same script that writes the
  member's setup component or its tombstone.
- Every room checkpoint carries the membership version it was captured under.
  The checkpoint script rejects a write whose version is not current, as
  superseded. The worker recaptures. Joins and leaves are rare next to
  100 ms checkpoints, so this costs little.
- A **member tombstone** rejects every later write for that member: transport
  component, route, relay assignment. A late write from a member that left
  cannot bring it back.
- **What a checkpoint contains.** Each room checkpoint contains every active
  member whose DTLS handshake is complete. DTLS keys exist only after the
  handshake (`session.go`, the post-handshake checkpoint; `checkpoint_dtls.go`
  sequence bound), so a member before its handshake is not in any checkpoint.
- **Restorable.** A member becomes restorable when a committed room
  checkpoint contains it. Before that it is **joining**.
- **Restore set** = members that are active in the membership record **and**
  present in the restored checkpoint. A member outside the restore set at a
  takeover gets a member tombstone and an `ended` event on its event stream;
  the agent rule is in section 4. The rest of the room continues. The client
  rejoins as a new member.

**Room checkpoint.** One fenced Lua write. It contains the agent components,
the consumed-progress vector, the slot anchors and forwarded floors
(section 7), and the mutable transport component of every member that is in
it (above), including its DTLS sequence bound. It follows ADR 0012: never
split one checkpoint into uncoordinated writes.

**The relay's per-member view.** The relay looks up owners, routes and relay
assignments by session ID (`relay.go` `owner` and the route cleanup lookup;
`persistence.go`; `RelayOwner`). For a member session ID, the store returns a
**projection of the room lease**: the member session ID, the room's owner
worker, the room epoch, and `ErrEnded` if the member or the room has a
tombstone. `PutRoute` is fenced by the room epoch; each route's `Generation` is
the room epoch. The relay code does not learn what a room is.

**Store traffic.** A room writes one checkpoint per tick, not one per member.
Commands per member-second therefore fall. Bytes grow with N, because every
transport's counters change every tick. The existing budget (100 commands and
128 KiB per call-second) applies per member-second.

The key layout and script contracts change (`KeyContractVersion`,
`ScriptContractVersion`). They are in no release, so they need no migration.
The Memory store implements the same observable contract.

## 6. Move, drain and crash takeover

The mechanisms stay. The unit changes from one session to one room.

**Placement and relay pairing.** A room is placed on one worker. Every member's
relay slot must be paired with that worker (`relayPairLocked`,
`relay_admission.go`). A join chooses a relay slot that is paired with the
room's current worker. A planned-move or drain target must be paired with
every slot the members use. A takeover target follows the existing call rule
for each member (`pickCapacityAtRelay`): prefer a target paired with all
members' slots; a member whose slot is unavailable uses another joined slot,
as a call does today.

**Weight.** Placement counts a room as w(n) = n·(n+1)/2 call units (the packet
model in section 3), where n = current members + 1 of headroom, capped at
`max_members`. A join that would push the worker past its cap is refused with
the existing `at_capacity` (503, `Retry-After: 1`); v1 does not move a room to
make it grow (owner decision 7). A growing join reserves its extra weight under
the same `loadVersion` re-check that placement uses (`controlplane.go`
`loadVersion`), so a join and a new call, or two joins, cannot both take the
last capacity. No ready worker at all returns `no_target` (409), as for calls.
The default `-worker-call-cap` is 0 (unlimited), so weight only matters when
the operator sets a cap. With a cap, a room is not split, so a drain needs one
target with w free, not just enough total free capacity. Slice 3 gates drain of
a worker holding an 8-member room at half cap. A crash takeover may exceed the
cap, as for calls. Drain parallelism counts a room by its weight.

**Planned move.**

1. Control takes the room's operator lock and selects a target (pairing and
   weight as above).
2. Control holds every member's route at its relay, in parallel, and sends
   each route's drain marker. All markers must be acknowledged.
3. The source exports the room under the room lock. It pauses the agent actor,
   flushes accepted input within the ADR 0010 export budget, and fences every
   member transport and the forwarding table at one point. The export is one
   blob.
4. Control transfers the room lease once (epoch E → E+1).
5. The target resumes the room. All restorable members adopt, or none do.
6. Control moves each member's route at epoch E+1, replays each held queue
   (ADR 0009) and releases the holds.

Before Transfer, any failure rolls back the whole room to the source. After
Transfer, planned-move recovery continues for the whole room. A member whose
route move fails is healed by the relay's **STUN owner lookup**: the member's
next consent check or packet makes the relay resolve the owner by session ID
through the projection, and the relay routes to the current owner. The room
epoch does not heal anything. It only makes stale route and checkpoint writes
fail.

**Drain** moves each room as one planned move.

**Crash takeover.** Detection and target wait do not change. Control transfers
the room lease and fences each member's old relay leg. The target restores the
last room checkpoint, using the restore set from section 5. The relay replays
each member's ring from that member's replay floor (section 7). The agent
receives replayed input from each member's consumed index; duplicates are
possible only inside the reported per-member windows, as today. Peers receive
forwarded audio by the rules of section 7.

A failed restore on one target tries another target. If no target can restore
the room, the whole room ends with one typed cause. v1 never recovers some
restorable members and loses others.

**Per-member faults.** A member whose consent expires or whose transport fails
leaves the room: a membership change, not a room loss. The agent gets
`MemberLeft` with the reason.

## 7. Peer media after takeover: deterministic slot forwarding

**Decision, to be proven by the spike that opens slice 1b.** On a slot track,
the outbound packet is a pure function of the sender's packet:

- outbound extended index o = i + D (mod 2^48), where i is the sender's
  48-bit extended inbound index (ROC · 2^16 + sequence number) and D is a fixed
  offset for this (receiver, slot) anchor;
- outbound timestamp = sender timestamp + T, also fixed for the anchor;
- payload, marker and padding copied; payload type mapped; header extensions
  dropped; SSRC = the slot's constant SSRC (section 3).

D, T and the anchored sender's member ID are in the room checkpoint, with the
**slot rewrite format version** (below). A slot track takes **no takeover
margin on RTP sequence numbers**. The SRTCP index margin stays: RTCP the worker
sends is not a function of the sender's packets (`handover.go`, the SRTCP
margin and its exhaustion check). Per sender, the checkpoint also records the
**forwarded floor**: the lowest index of that sender that some receiver had not
yet been sent at capture. After a takeover, the relay replays each sender's
ring from the **replay floor** = min(the agent's consumed index, the forwarded
floor). The target forwards every replayed packet again, through the restored
anchors.

**Why peers get no duplicates and no loss.**

- A packet the receiver already got is re-sent at the same index o with the
  same plaintext. SRTP's AES counter mode and HMAC-SHA1 tag use no random IV:
  both depend only on the session keys, the SSRC and the index. So the re-sent
  packet is byte-identical, and the receiver's SRTP replay check drops it:
  as a duplicate inside the receiver's replay window, or as too old below it.
  The window that matters is the receiver's, not the worker's inbound one:
  libwebrtc uses 1,024 packets, Pion 64. The relay ring holds 1.5 s, about 75
  audio packets, so a replay can reach below a Pion receiver's window. SRTP
  replay protection rejects any index below the window as too old, whether or
  not it was received, so a deep re-send is dropped, not played. Firefox's
  window size is unverified; the spike or slice 2 records it.
- **Requirement:** receivers keep SRTP replay protection on. Every browser
  does by default; a custom client that turns it off would play re-sends.
- A packet the old owner never sent is above the receiver's highest index, or
  is a hole inside its window. The receiver accepts it once.
- So each receiver gets every packet the relay ring kept, once. With the relay
  buffer on, this matches today's zero-content-loss takeover
  (`docs/guarantees.md`, buffered takeover row).

**Why keystream reuse is safe here.** SRTP is broken when two *different*
plaintexts are encrypted under the same key, SSRC and index: the XOR of the two
ciphertexts reveals the XOR of the plaintexts. The worker prefers AES-GCM
(`session.go` `supportedSRTPProfiles`), where the stakes are higher. Under
RFC 7714 the 12-byte IV is the salt XOR (SSRC, ROC, SEQ), and the RTP header is
authenticated data, so GCM is as deterministic as AES-CM with HMAC-SHA1: same
keys, index, header and payload give the same bytes. But GCM nonce reuse with
different plaintexts also leaks the GHASH authentication key, and then anyone
can forge packets under that key. So the invariant "one index, one plaintext"
is a security invariant, not a quality one. Under one anchor, o ↔ i is a
one-to-one map. Index i of an authenticated sender stream names exactly one
plaintext: the worker accepts only packets that pass SRTP authentication and
the replay check, and the sender never sends two packets at one index. The
rewrite has no per-send input. So every encryption at (slot SSRC, o) has the
same plaintext and yields the same ciphertext that the network already
carried. Nothing new is revealed. The rules below (exact ROC, anchor
acknowledgement, format version, distinct SSRCs) exist to keep that invariant
true in every case.

**Exact ROC for backward indexes.** Re-sent packets go backward in index.
Pion's outbound context infers the ROC from the last sequence number it saw.
For a backward packet across a 2^16 boundary it could pick the wrong ROC. It
would then encrypt at another index o′, which may later carry a different
plaintext: real keystream reuse. So slot tracks never let the context infer.
The worker computes the full 48-bit o and encrypts with ROC = o >> 16, set
explicitly for that packet. Afterwards the context's forward state stays at the
highest index sent, as `restoreOutboundIndex` (`handover.go`) does when it
primes a context. The spike confirms that Pion can encrypt at an explicit
index without moving that forward state. If it cannot, slot tracks use their
own small per-(receiver, slot) encrypt path; if that also fails, use the
fallback in 7.1.

**Sequence placement.** A slot's first anchor lands at ROC 0, in the lower
half of the sequence space, as `newTrackState` already does for echo
(`InitialSeq` masked to 15 bits, `session.go`): a receiver that has never seen
the SSRC assumes ROC 0. Every later re-anchor jump stays inside the
receiver's 2^15 index-guess budget (RFC 3711 index estimation). The existing
`checkSequenceMarginWithReserve` guard (`handover.go`) enforces this. A
re-anchor that would exceed it fails with `ErrSequenceBudgetExhausted`, and
that receiver leaves with a typed reason, rather than risk a wrong ROC guess.

**Slot rewrite format version.** The room checkpoint records a version for the
slot rewrite: the header rewrite rules, the index and timestamp mapping, and
the SRTP encrypt path. The target re-sends deterministically only when its own
version matches. On a mismatch, for example a rolling upgrade or a Pion
upgrade that changes encrypt output, it re-anchors every slot with the
age-scaled takeover margin. A golden byte test of the slot rewrite and encrypt
output (fixed keys, SSRC, index and input packet; both GCM and AES-CM) fails CI
on any byte change and forces a version bump.

**Why this differs from echo, and why it is safe.** Echo and agent tracks take
a takeover sequence margin (`handover.go`, the resume path: `SeqOffset` and
`HighestSentIndex` advance by `SequenceMargin` before `restoreOutboundIndex`).
There the target cannot know which outbound indexes the old owner used after
the checkpoint. For agent output, one index can carry different content before
and after a takeover, because output is not a function of input. The margin
puts new output at indexes nobody used. A slot track is different: its index
is a function of the sender's index, and its bytes a function of the sender's
packet, so a reused index always carries the same bytes. A margin is not
needed. It would also be harmful: re-sent packets at fresh indexes would pass
the receiver's replay check and be heard twice.

**Where numbering is not deterministic: these keep a margin.**

- **Re-anchor.** When a slot gets a new sender, or its first sender, the new D
  is chosen so that the first packet lands at the slot's highest sent index
  plus the ADR 0002 sequence margin. Two rules make this safe:
  - **Acknowledge before forwarding.** The owner forwards under a new anchor
    only after a checkpoint that records the anchor is acknowledged. This is
    the DTLS bound's rule (`checkpoint_dtls.go`: only successful writes
    advance the bound). The anchor checkpoint bypasses the save-interval rate
    limit. Cost: peers miss the new sender's first 100–150 ms (one write round
    trip plus up to one save interval). The agent still hears it.
  - **Unconditional takeover margin.** In a takeover tenure, the first
    re-anchor of every slot uses the age-scaled `CheckpointMargins` margin
    (`checkpoint.go`), not the base margin. The target cannot see indexes the
    old owner sent after the checkpoint that the relay ring no longer holds.
- **Worked case.** Checkpoint C has slot S anchored to A. Then B replaces A on
  S, the owner crashes, and later X joins S on the target.
  - If B's anchor checkpoint C′ was acknowledged before the crash, the owner
    may have forwarded B on S. The target restores C′ or later, so it has B's
    anchor and re-sends B's replayed packets as identical bytes. When X joins,
    X's anchor starts above the restored highest index plus the age-scaled
    margin, so it cannot reach any index the old owner used for B.
  - If C′ was not acknowledged, the owner never forwarded B on S. B is not in
    the restored checkpoint, so B is outside the restore set and leaves
    (section 5). X's anchor again starts above C's highest index for A plus
    the age-scaled margin, which covers every A packet the owner sent after C.
  - In neither case can one index of S carry two plaintexts.
- **Injected media.** v1 injects nothing on slot tracks; relay-change silence
  goes only on the agent track (section 8). Any later injection on a slot takes
  a margin.
- **Frame-cache frames** (video, slice 5). A frame-cache burst shifts the
  track's `SeqOffset` (`framecache.go`), so it is a re-anchor, under both rules
  above.
- **The agent track.** Unchanged: custom output numbering with a margin.

**The spike.** Slice 1b starts with it, and the rest of 1b waits for it. It
must show:

1. a re-sent packet is byte-identical, including a backward packet across a
   ROC boundary, under both AES-GCM and AES-CM with HMAC-SHA1;
2. a real receiver (the Pion caller; Chrome through the headless shell later)
   drops the re-sent packet and plays each filled hole once;
3. after a SIGKILL takeover with the relay buffer on, peers hear zero
   duplicate and zero lost audio units.

Known-bad controls: re-send at a fresh index, as a margin would (the receiver
plays duplicates; the test must fail); let the context infer the ROC for a
backward packet across a boundary (the bytes differ; the test must fail);
forward on a new anchor before its checkpoint is acknowledged, then crash (the
index-collision checker must fail).

### 7.1 Fallback if the spike fails: forward reservation

Use this only if the spike fails. It trades a bounded gap for no duplicates.

- Per sender, the checkpoint stores a forward reservation F. The owner may
  forward sender indexes up to the F of its last **acknowledged** checkpoint.
  Each checkpoint proposes F = highest forwarded + R. F advances only when a
  write is acknowledged, and never decreases, like the DTLS sequence bound
  (`checkpoint_dtls.go`).
- A checkpoint rejected for a stale membership version advances neither F nor
  the DTLS bound.
- When forwarding comes within R/2 of F, the owner requests a checkpoint that
  bypasses the save-interval rate limit.
- If the store stalls and forwarding reaches F, the owner keeps forwarding,
  because a store stall must not silence a live room (ADR 0008). It counts each
  unreserved forward.
- R is set in time: R_t = SaveInterval + p99 checkpoint write latency
  (measured), and R = R_t × the sender's maximum packet rate (50 packets/s for
  20 ms Opus).
- After a takeover, the target forwards only indexes above F. Its resume
  checkpoint must carry F′ ≥ F before it forwards anything, so a second crash
  cannot lower F.
- The target infers "peer duplicates possible" when the restored checkpoint's
  store-clock age exceeds R_t, and reports it, like `checkpoint_unsafe`
  (ADR 0002).
- **Loss bound:** after a takeover, each receiver loses at most R packets per
  sender, plus anything the relay ring lacks.

Fallback gate: zero peer duplicates when the restored checkpoint age is at most
R_t; per sender, at most R lost packets beyond the outage. Known-bad controls:
forward from the agent floor (duplicates; must fail); let a rejected write
advance F, then crash twice (duplicates; must fail).

## 8. Relay

Each member is a normal relay session: its own STUN ufrag, caller address,
route, ring buffer (ADR 0005 limits per session) and hold. The relay reads the
room-lease projection from the store (section 5). When a room ends or a member
leaves, control forgets each affected member session at its relay
(`ForgetSession`, `ForgetSessionTenure`). Ending a room of N members means N
forget calls.

Members can use different relay slots. A relay change (ADR 0016) runs per
member; the room stays on its worker. The required media for confirmation is
only the member's `sendrecv` MID (the agent track): the worker sends encoded
silence there when the agent is quiet. The `recvonly` slot tracks are not
required, because a silent peer is normal. Losing one relay host restarts ICE
only for the members on that relay.

## 9. Join, leave and the API

**Fixed slots, no renegotiation.** A member's offer must contain one
`sendrecv` audio m-line (its microphone up, the agent down) and exactly
`max_members − 1` `recvonly` audio m-lines, all in one BUNDLE group.
`parseOffer` today accepts only the first `sendrecv` audio and video m-lines
(`sdp.go` 96–113); rooms add a room mode that accepts the `recvonly` slots and
answers them `sendonly`, each with its constant SSRC and msid stream
(section 3). An offer with another layout is refused with a typed
`room_layout` error. The SDP stays constant for the member's life, so a move or
takeover carries no renegotiation state. Third-party WHIP clients can join a
room only if they send this layout (owner decision 5). Video rooms add
`recvonly` video slots in the same way.

**Public API** (`relais-signal`, same bearer authorization and access checks
as calls; control has the same private shape):

| Request | Effect |
| --- | --- |
| `POST /rooms` | Record a room. JSON: `agent`, `max_members`. Returns the room ID and `max_members`. No placement and no wake (see section 10). |
| `POST /rooms/{room}/members` | Join with an `application/sdp` offer and an optional bounded `label`. Returns the answer, the member ID and a `Location`. Uses the keyed-create journal, so a retried join returns the same member or a typed absence. |
| `GET /rooms/{room}/members/{m}/events` | The ADR 0016 event stream, plus `roster` events: member joined or left, with its slot MID and label. |
| `POST /rooms/{room}/members/{m}/ice-restart`, `/media-progress` | As for calls (ADR 0016). |
| `DELETE /rooms/{room}/members/{m}` | Leave. |
| `DELETE /rooms/{room}` | End the room for everyone. |

Private control only: `POST /rooms/{room}/move`,
`POST /rooms/{room}/agent/control`, rooms in `GET /status`, and rooms in
`POST /workers/{name}/drain`.

**Ordering.** Joins, leaves, moves and ends take the room's operator lock. A
join that arrives during a move or takeover waits up to 2 s, then returns 503
`room_busy` with `Retry-After: 1`. A leave during a move is applied by the
owner that completes the move.

**Room end.** A placed room ends 30 s after its last member leaves, so a
dropped member can rejoin (owner decision 3). `DELETE /rooms/{room}` ends it at
once. v1 has no persistent empty rooms.

## 10. Scale to zero and the cold carrier

**Decision: `POST /rooms` only records the room; placement waits for the
first join.** Reasons: room creation carries no media and no offer, so waking
the deployment then can waste a cold start on a room nobody joins. The first
join already carries an offer, so it uses the same wake and admission path as
a first call. There is one place where cold start happens, not two.

- An **unjoined room** is a store record with no lease, no worker and no
  media. It is not ownership work, so it never blocks idle stop (ADR 0017). It
  expires after an unjoined grace (default 10 min). At most 1,024 unjoined
  rooms exist at once (section 5).
- A **placed room** counts as live calls. Idle stop needs zero placed rooms.
  After its last member leaves, a room holds its worker for at most the 30 s
  empty grace.
- Usage facts record member-seconds and peak simultaneous members, so usage
  stays per caller.
- Rooms never use the TURN cold carrier (ADR 0018). A carrier is per call, and
  a function worker cannot hand a room over as one unit. A cold first join uses
  host-wait. If host-wait is not available, the join returns 503 with
  `Retry-After` (owner decision 4).

## 11. Limits in v1

- One room on one worker; at most 8 members.
- Audio first. Video slots in slice 5. No simulcast or SVC. No NACK, TWCC,
  REMB or Sender Reports.
- One agent per room. Broadcast output only.
- Go agents only, until slice 4.
- A takeover drops members who were not yet in a committed checkpoint.
  Otherwise the room is recovered whole or lost whole.
- Zero peer duplicates and zero peer loss after a takeover depend on the
  slice 1b spike (section 7). If it fails, the fallback allows a bounded gap.
- Peers miss the first 100–150 ms of a new sender in a slot (anchor
  acknowledgement).
- Receivers must keep SRTP replay protection on.
- No DataChannel. App data stays on the app's WebSocket (#163).

## 12. Measurement and gates for slices 1a and 1b

Slice 1a is a planned move of a two-member audio room with one Go agent, in
the in-process call harness, on the Memory and Redis stores. Slice 1b adds
crash takeover: in-process on both stores, and in the separate-process
topology with real SIGKILL through a room mode of `crash-run`. `crash-run` is
Redis-only (`cmd/crash-run/main.go`), so the Memory store runs in-process only.
Both use the `lan` profile.

Every gate has pass, fail and inconclusive tests, and a known-bad control that
must fail. Each rule applies **per member and per received stream**. A pooled
average must not hide a failing member.

| Gate | Slice | Rule | Known-bad control |
| --- | --- | --- | --- |
| Delivery | 1a | Each member receives the other member and the agent, never itself. Outside move and takeover windows, no audio unit is lost on any received stream. | Loop a member's audio back to itself; drop one forwarded packet. |
| Room isolation | 1a | Two rooms on one worker exchange zero packets. | Route one packet across rooms. |
| SDP and SSRC | 1a | Each slot track keeps its declared SSRC across a sender change, a move and a takeover. | Rotate one slot's SSRC; the Pion receiver must stop playing that slot. |
| Planned move | 1a | 20 room moves. At least 19 of 20 gaps within the same-run baseline p95 + 50 ms and at or below 150 ms. Zero content loss with the relay buffer on. | Delay one member's route release past the rule. |
| Agent continuity, move | 1a | Per-member consumed counters continue with no loss or duplicate. Agent output continues to both members. | Drop one member's queued input at export. |
| Membership race | 1a | Joins and leaves racing with checkpoints and moves (control-plane race tests) end with membership ∩ checkpoint consistent; a tombstoned member's later writes are rejected. | Accept a checkpoint captured under an old membership version. |
| Store traffic | 1a | Commands and bytes per member-second within 100 commands and 128 KiB. | Write each member's transport as a separate checkpoint; the gate must fail on commands. |
| First-join race | 1a | Concurrent first joins produce one room lease; every member lands on the winner's worker. | Use the plain `Claim` path; two owners must be detected and the gate must fail. |
| Member ID checks | 1a | Session-level store calls refuse member-format IDs; control refuses a member ID whose embedded room differs from the path. | Accept a member ID under another room's path; the test must fail. |
| Takeover | 1b | 10 SIGKILL runs (Redis, `crash-run`) plus in-process runs on both stores; 60 s of media and consent after each kill. Per member: gap within the existing `lan` takeover limit, consent kept, zero decryption failures, no content loss beyond the rule. | Skip one member's ring replay (or restore one member from a stale component). The pooled result passes; that member must fail. |
| Spike: deterministic slots | 1b (first) | Re-sent packets are byte-identical under AES-GCM and AES-CM/HMAC, including backward across a ROC boundary; the Pion receiver drops them and plays filled holes once. | Re-send at a fresh index; infer the ROC on a backward packet. Each must fail. |
| Slot rewrite golden bytes | 1b | Fixed keys, SSRC, index and input give the recorded output bytes for both SRTP profiles. | Change one header rewrite rule without a version bump; the test must fail. |
| No index reuse | 1b | Across moves, takeovers, re-anchors and a format-version mismatch, no (receiver SSRC, index) pair is ever sent with two different ciphertexts. Receiver SSRCs are distinct. | Forward before the anchor checkpoint is acknowledged, or use the base margin for the first re-anchor after a takeover; the collision checker must fail. |
| Peer duplicates and loss | 1b | After each takeover with the relay buffer on, every receiver hears zero duplicate and zero lost audio units from each sender. Agent duplicates stay inside the reported windows. (Fallback rule in 7.1 if the spike fails.) | Forward with a takeover margin on slot tracks; duplicates must fail the gate. |
| Late joiner | 1b | A member not yet in a committed checkpoint is outside the restore set at takeover: tombstone, `ended` event, and `MemberLeft{failed}` only if the agent had seen its `MemberJoined`. The other member and the agent continue. | Restore that member from its pre-handshake setup; adoption must refuse it. |
| Fencing | 1b | A stale owner's room, route or membership write after Transfer is rejected. A control crash between route moves heals through the relay's owner lookup. | Accept a write at the old epoch. |
| Cost sample | 1b | Report worker and relay CPU, packets/s and `UdpRcvbufErrors` for one room versus two separate calls on the same runner. One-runner sample. | Report only, no gate: a sample with a saturated generator is marked inconclusive. |

The existing call gates must still pass unchanged.

## Owner decisions

The owner accepted each recommendation below on 2026-12-14; the body assumes them.

1. **Room size cap in v1.** Recommend 8 members, lowered to the largest size
   that passes slice 3 if 8 does not.
2. **Agent output to only some members (`Audio.To`) in v1.** Recommend no:
   broadcast only in v1; targeted output in slice 4 if wanted.
3. **Rooms that outlive their members.** Recommend no: a room ends 30 s after
   it empties, and an unjoined room expires after 10 minutes.
4. **Host-wait instead of the TURN carrier for rooms.** Recommend yes: a
   room's first join on a cold deployment is slower, but the carrier cannot
   hand a room over as one unit.
5. **Rooms require the Relais join pattern (fixed slots).** Recommend yes:
   plain third-party WHIP clients cannot join, but no SDP state moves with the
   room.
6. **Browser coverage in slice 2.** Recommend the Pion client plus Chrome
   through the headless shell, with Firefox and Safari reported NOT-RUN.
7. **Room growth under a call cap.** With a cap set, a room on a busy worker
   cannot grow even when other workers are free. Recommend accepting this for
   v1: the join gets `at_capacity` and retries; moving a room to let it grow
   is later work.

## Alternatives

- **Separate calls joined by a room object** (one lease per member).
  Rejected. The agent's state depends on every member's input, but each call
  would fence and checkpoint on its own. No single checkpoint could pair agent
  state with every transport's counters, which ADR 0006 requires. A room move
  would be N transfers that can stop halfway. In Redis Cluster the N leases sit
  in different slots, so no script can change them together.
- **A parallel room path in the worker.** Rejected (section 2): it duplicates
  most of the owned-unit code.
- **Mixing on the worker** (an MCU). Rejected for v1. It needs an Opus encoder
  per listener; no pure-Go encoder has been validated, and cgo breaks the
  `CGO_ENABLED=0` archives. Encoder state cannot be exported, so every move and
  takeover would cause an audible reset. It also adds a jitter buffer and
  latency. An agent that wants a mix can decode and mix its own inputs through
  the ADR 0006 decoder seam.
- **The agent hears a mix.** Rejected. It loses speaker identity, which
  speech-to-text and turn-taking need, and it needs a codec in the host.
- **One forwarding floor with a margin** (the agent's consumed floor, slot
  tracks numbered like echo). Rejected: after a takeover, peers would hear
  repeated speech.
- **Forward reservation as the main design.** Kept only as the fallback (7.1):
  it always costs a gap of up to R packets per sender after a takeover, while
  deterministic slots cost none.
- **SSRC rotation on slot reuse.** Rejected: without a MID header extension,
  browsers drop the new unsignaled SSRC.
- **Members spread across workers** (cascaded forwarding). Rejected for v1. It
  needs worker-to-worker media legs and a distributed fence for the agent.
- **Renegotiation on every join.** Rejected for v1. Every join would change
  every member's SDP, and that state would have to move with the room.
- **Wake at `POST /rooms`.** Rejected: it can spend a cold start on a room
  nobody joins.
- **Room data on a DataChannel.** Rejected by #162 and #163.

## Consequences

- The worker refactor (S0) changes every call path, with no behaviour change.
  It lands as small stacked PRs, each reproducing baseline fixtures byte for
  byte, before any room code lands.
- Peer media after a takeover rests on a spike (section 7). The fallback is
  specified, so a failed spike changes a gate, not the design.
- The store key layout and script contracts change. Calls keep their layout.
- The relay gains only the member projection and per-member forget calls.
- Room cost grows with N², on one lock. Size claims wait for slice 3.
- A worker crash drops members not yet in a committed checkpoint; otherwise it
  saves or ends the whole room.
