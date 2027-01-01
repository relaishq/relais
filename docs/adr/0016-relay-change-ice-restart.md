# ADR 0016: Move live calls to a new relay address through ICE restart

Status: **Accepted** 2026-11-02 by the project lead (proposed 2026-10-29), including the 2026-11-01 amendment and its detail defaults. The 2026-11-05 amendment was accepted by the owner on 2026-11-05.
[ADR 0018](0018-turn-cold-carrier.md) adds an amendment dated 2026-12-12, **accepted** by the project lead on 2026-12-12, for carrier admission, ICE checks and rollback.

**Amended 2026-11-01 (owner decision A+C).** Receiver reports give a fast
delivery signal; a capable caller reports decoded media through signaling.
The amendment defines completion in sections 5, 7 and 10.

**Amended 2026-11-05 (owner decision 2026-11-04, [#380](https://github.com/relaishq/relais/issues/380)).**
Relay state that is in no release is not migrated. Section 10 rule 3 now
refuses or discards it. The refusals in rules 5 and 6 do not change. See
[the amendment in section 10](#amendment-2026-11-05-no-migration-for-unreleased-state).

Part of [#278](https://github.com/relaishq/relais/issues/278), step 3 of the
scale-to-zero map [#275](https://github.com/relaishq/relais/issues/275).
It chooses the "several relays / ICE restart" path that
[ADR 0011](0011-deploy-and-autoscale.md) section 3 left open, and it builds on
the worker dial-out mode ([ADR 0015](0015-worker-dial-out.md)). Code baseline: `cb64d96`.

Today every call is tied to one relay address for its whole life. A relay
process can restart in place (ADR 0003, ADR 0004), but a lost relay host drops
every call (ADR 0011). This ADR lets a live call change to a relay with a
different public address. The caller learns the new address from signaling and
completes an ICE restart. DTLS and SRTP do not change, so media continues with
the same keys.

## Owner summary

- **Mechanism.** Control asks the caller, over a signaling event stream, to
  restart ICE. The caller sends a new offer. The owning worker answers with new
  ICE credentials and the new relay's address as its only candidate.
- **Completion (A+C).** Worker receiver-report evidence (C) confirms packet
  delivery on the new path. In A mode, C is diagnostic; decoded-media proof for
  every required track (A) plus the fenced switch commit completes recovery.
  Other restart-capable callers use C for every required track plus that commit.
  A switch commit alone never completes recovery.
- **Planned change** (we retire a relay): keep the call through rollback. If
  rollback stays unconfirmed, an explicit end can occur after about 25 s. The
  caller gap target stays the same as for planned moves: pooled, at most one
  gap in each full 20 changes above 150 ms.
- **Unplanned relay-host loss:** every call recovers within **5 s**, with no
  dropped calls. This needs a second relay that is already running.
- **Fence.** The worker, which holds the media keys, is the fence. It sends a
  call's media through exactly one relay. A per-call relay generation in the
  store names which relays may carry the call, and it only goes up.
- **Fallback.** A planned change that does not finish rolls back to the old
  relay. An unplanned change retries on another relay. An unconfirmed rollback
  also enters stall recovery. One 15 s deadline, fixed at loss detection, covers
  every retry and stall restart in that episode. Without confirmation by that
  deadline, the call ends explicitly. No call waits forever in a frozen state.
- **Browsers this round:** real headless Chrome and the Pion caller. Safari is
  later and untested.
- **No feature flag.** Ordinary calls still work with one relay. A capable
  single-slot call can restart on that slot; changing to another relay address
  needs another slot.
- **Open source.** The whole mechanism in this ADR is open source and works on
  its own: the event stream, the ICE restart, the relay generation fence and
  control's relay-loss rule. Tasks such as starting replacement relay hosts,
  keeping warm spares, managed failover policy and alerting may later be offered
  as an operations layer, through the documented interfaces below.

## Today

| Topic | Current behaviour |
| --- | --- |
| How the caller learns the relay | Once, in the SDP answer to `POST /calls`. The worker's answer has one host candidate: the relay's public address (`RelayConfig.PublicAddr`, worker flag `-relay-media`). |
| Signaling | Request and reply only: `POST /calls`, `DELETE /calls/{id}`, `POST /calls/{id}/agent/control` through `relais-signal`. The server cannot send anything to the caller after the answer. |
| ICE role | The worker is ICE-lite (RFC 8445 section 2.5). It never sends checks. It answers the caller's checks with `pion/stun` and keeps ufrag, password and nominated address in the session state. A `USE-CANDIDATE` from a new address re-nominates, and the worker moves the session there. |
| Session ID | The worker's ICE ufrag **is** the session ID (16 characters from `[a-zA-Z0-9]`). The relay routes a binding request by the ufrag before the `:` in `USERNAME`. |
| Relay set | One. Control has one `-relay` URL. A worker has one `-relay-leg` and one `-relay-media` address, and accepts leg datagrams only from that leg. |
| In-band channel | None. The worker rejects `application` m-lines, so there is no data channel. A web page cannot read RTCP. |
| Relay recovery | ADR 0004: a same-host standby takes over the **same** addresses after verified process exit or lease staleness. Measured caller gap below 1 s. No cross-host takeover. |

## What an ICE-lite server can and cannot start

An ICE restart replaces the ICE ufrag and password on both sides (RFC 8445
section 9). In browsers, the side that makes the offer starts it
(`RTCPeerConnection.restartIce()` or `createOffer({iceRestart: true})`, JSEP
RFC 8829). The DTLS association and SRTP keys stay. Only the ICE path changes.

An ICE-lite worker **cannot**:

- send connectivity checks, so it cannot test or nominate a new path itself;
- signal in-band: there is no data channel, and RTCP is not visible to page code;
- make a browser switch to another candidate pair after nomination without a
  restart (RFC 8445 section 8.1.1, cited as E39 in ADR 0011).

An ICE-lite worker **can**:

- answer a restart offer with new credentials and new candidates;
- in theory, send a new offer itself. Relais has no server-to-caller channel for
  this, and the worker only answers offers today;
- stop answering checks, so the browser's ICE state goes to `disconnected` and
  later `failed`. This is slow, it looks like a real outage, and the page still
  needs code to restart.

**Decision: server-requested, caller-started ICE restart.** Control sends a
`relay-change` event on a signaling event stream. The caller runs the standard
browser restart and sends the new offer. The caller also starts a restart on
its own when its media stops (section 4), so a lost event stream does not block
recovery.

## Decision

### 1. Relay set, relay slot and relay assignment

New terms (added to the glossary when this ADR is accepted):

- **Relay slot:** one relay's public UDP address, private leg address, private
  HTTP address and ADR 0004 lease key. A slot can have a same-host standby, as
  today. A standby takeover keeps the slot. The slot ID is the lease key.
- **Relay set:** the slots control knows. Control takes `-relay name=URL`,
  repeated. The shipped control command enables the set with several entries.
  One entry, including the old `-relay URL` form, keeps legacy behavior without
  a configured set (configuration amendment 2026-11-23, #536). With several
  entries, every listed relay must answer when control starts; admitting a
  slot later is #545.
- **Relay assignment:** per call, stored in the call's existing session hash
  (`{sess:ID}`, next to the lease and the ADR 0003 routes): `relay` (slot ID),
  `relay_gen` (a counter that never goes down) and, during a change,
  `relay_pending` (slot ID for `relay_gen + 1`).

Control chooses the slot for each new call (least loaded, not draining, not
lost) and passes it to the worker in create. The worker's answer uses that
slot's public address. Workers learn the relay set from control: an inbound
worker through its private API, a dial-out worker through its command link
(ADR 0015). The worker flags `-relay-leg` and `-relay-media` remain as the
bootstrap slot.

A worker keeps a leg to every slot in the set. A session's **path** becomes
(relay slot, caller address), not only the caller address. The relay-leg header
does not change.

### 2. The restarted ufrag

ICE requires a new ufrag on restart, but routing depends on the ufrag. The
worker's ufrag for generation `g > 0` is `<session ID>+<g>`, for example
`a1B2c3D4e5F6g7H8+3`. `+` is a valid ICE character and never appears in a
session ID, so the split is exact. Generation 0 keeps the bare session ID, so
existing calls and old callers do not change. The relay and the worker take the
session ID from the part before `+`. A new random password is made for each
generation.

### 3. One relay change, step by step

Control runs a relay change under the call's existing per-call lock. A worker
move, takeover or agent operation for the same call cannot run at the same time.

```text
caller            signal/control              worker (owner)         relay R2   relay R1
  |                     |-- CAS assignment: pending=R2, gen g -> g+1 (store)    |
  |<- event: relay-change (g+1)                   |                     |        |
  |-- restart offer --->|-- restart(offer, g+1, R2) ->|                 |        |
  |                     |   worker checks offer, makes creds g+1 bound to R2   |
  |<-- answer (ufrag id+g+1, R2 candidate) ---------|                   |        |
  |== media continues on R1 =========================================================|
  |-- checks (g+1) ------------------------------------------------->|  |        |
  |                     |                         |<- forwarded check --|        |
  |                     |                         |   USE-CANDIDATE or caller media: switch|
  |<-------------------------------------- binding success ----------|          |
  |== media on R2 ====================================================|         |
  |                     |<- switched (g+1) -------|                    |        |
  |                     |   worker commits: relay=R2, gen=g+1 (fenced store write)
  |                     |-- forget session tenure ---------------------------->|
```

1. Control writes the pending assignment with a compare-and-set on
   `{sess:ID}`. It checks the current lease epoch and `relay_gen = g`. A call
   has at most one pending change.
2. Control sends `relay-change` with `g + 1` on the call's event stream
   (section 5).
3. The caller restarts ICE and sends the full new offer to
   `POST /calls/{id}/ice-restart`. Control forwards it to the owner with
   `g + 1` and the target slot. Control refuses an offer for any other
   generation.
4. The worker checks that the offer keeps the session: the same DTLS
   fingerprint and, for each accepted audio or video m-section, the same MID
   and the same answered payload type (for H.264 the same selection). An
   accepted m-section may not appear or disappear. Other parts may change,
   because browsers change them between two offers of one connection
   ([#808](https://github.com/relaishq/relais/issues/808)). Firefox moves the
   answered codec first. In Safari and Firefox, the SDP that `createOffer`
   returns also differs in unused codecs from `localDescription`.
   Workers up to v0.10.0 compare a hash of the accepted offer instead. Later
   workers still store that hash, so a call can move back to them. There, a
   restart is still refused for an H.264 call from Firefox, and for a Safari or
   Firefox page that sends `createOffer`'s SDP at create and `localDescription`
   at the restart. A page avoids the second case when it always sends
   `localDescription`. Workers up to v0.7.0 hash rejected m-sections too, such
   as a data channel. They refuse a call with one when a later worker created
   it, or when the browser changed that m-section.
   A change to the pinned session identity produces a typed
   `restart_mismatch` outcome. It answers with the original `a=setup` role
   and fingerprint, the new ufrag and password, and the target slot's public
   address as the only candidate. It keeps generation `g` credentials valid
   on the current path.
5. The caller sends checks to R2. R2 routes the binding request by session ID,
   as today. It forwards it only if the assignment names R2 as current or
   pending (an extra field on the existing owner lookup).
6. The worker authenticates the check with the `g + 1` credentials. It
   switches the session's path to (R2, caller address) **at once** on the
   first of two signals: `USE-CANDIDATE` on an authenticated check, or the
   first authenticated SRTP packet from the caller through R2 after such a
   check. The second signal follows a caller that starts sending on the new
   pair before it nominates it; such a caller may already ignore packets from
   the old relay. The worker answers the check and asks the caller for a
   keyframe, as after a planned move. RTP sequence numbers, timestamps and the
   SRTP state continue.
7. The worker commits `relay = R2, relay_gen = g + 1` with a store write fenced
   by its lease epoch, then reports the switch to control. The commit also
   records its time for section 7's confirmation bound. Control tells R1 to
   forget the call's routes with the existing tenure-checked cleanup.

The switch in step 6 does not wait for the store write: R2 is already
authorized by the pending assignment from step 1. A failed commit is retried. It
never moves the path back.

A worker move or takeover after the commit works as today: the snapshot carries
the current generation, its credentials and the path's slot. A snapshot never
carries pending credentials. If the owner dies during a change, the new owner
resumes on generation `g`. The caller's checks for `g + 1` then fail, and the
caller's own restart deadline (section 4) starts a new change. Control first
retires the attempted generation as in section 6; it never reuses it.

### 4. Triggers

| Trigger | When | What control does |
| --- | --- | --- |
| Planned: relay drain | Operator or management API: `POST /relays/{name}/drain` | Mark the slot draining (no new calls), then change each of its calls to another slot. Bounded concurrency (default 8 calls at a time). |
| Unplanned: relay-loss rule | The slot's ADR 0004 lease shows no renewal for **2 s** of reachable observation (the same rule as ADR 0004: failed store polls add no time) | Mark the slot lost (no new calls), remove it from every worker's relay set, and change all its calls to live slots at once. |
| Caller stall | The caller sees ICE `disconnected` or `failed`, or no inbound RTP or RTCP for 2 s while the call is live. During an unconfirmed A-mode attempt only, decoded output also fails to advance for 2 s on a required track while fresh RTP keeps arriving and the worker guarantees decodable media. | The caller calls `POST /calls/{id}/ice-restart` without an event. Control makes a new generation: on the same slot if it is live and untried in this episode (this also repairs a caller NAT change), otherwise on another live, untried slot. For an already committed but unconfirmed A attempt, use section 7's retry rule instead. The reply carries the generation, required MIDs and unchanged episode deadline (section 5). |

The 2 s relay-loss threshold is above the measured same-host standby takeover
(below 1 s, [guarantees](../guarantees.md#same-host-standby-relay)), so a
process crash with a standby normally recovers in place without a restart. A
wrong relay-loss decision is safe: it causes one extra relay change, not a lost
call. The caller-stall trigger covers a relay that renews its lease but has lost
its public network.

### 5. The event stream and caller media report

`relais-signal` and control add `GET /calls/{id}/events`, a long-lived
Server-Sent Events stream over the existing HTTPS listener, with the same bearer
authorization as `DELETE /calls/{id}`. The caller opens it right after `POST
/calls`. Events are JSON: `relay-change` (`generation`, `deadline`,
`required_mids`, `confirmation`) and `ended` (`reason`, `detail`). Confirmation
is `decode` for A mode or `delivery` for C-only mode. ADR 0021 adds
`model_unavailable`, which any call can get. The deadline is an absolute
UTC time. The stream sends a comment line every 5 s so that proxies keep it
open. A caller reconnects with backoff and receives the current `relay-change`
again, including a committed generation still awaiting confirmation.

Required tracks are the negotiated audio and video MIDs on which the worker is
expected to send media for this change. Control and the worker fix the set
before switching, using negotiated directions and server-side media state.
The caller cannot omit a stalled track. Until confirmation, the worker must
keep required audio sending decodable media and required video sending at
least **4 frames/s**. For a silent source it supplies encoded silence (for
example Opus silence with DTX disabled); for paused video it supplies decodable
repeated still frames. Injected media fills gaps in caller output only. It
never replaces available source output and is never delivered to the agent.
Missing source input must not silently remove a required MID. The worker must
advertise support for this behaviour with its confirmation contract. This
requirement ends on confirmation, abort, supersession or call end. No required
track may rely on packet-loss concealment to pass A.

Every successful `POST /calls/{id}/ice-restart` reply keeps the
`application/sdp` answer and adds these response headers, including when the
caller requested the restart without an event:

| Header | Value |
| --- | --- |
| `Relais-Relay-Generation` | The assigned generation as a decimal integer. |
| `Relais-Relay-Deadline` | The same absolute UTC deadline as the event, in RFC 3339 format. |
| `Relais-Required-Mids` | The same MID set as a JSON array of strings. |
| `Relais-Relay-Confirmation` | `decode` or `delivery`, the call's accepted mode. |

`relais-signal` forwards these headers and exposes them to browser code. A
reissued event, answer or caller retry does not extend a deadline. When a
planned change becomes a stall episode, control reissues `relay-change` with
the episode deadline. If the current attempt has expired, first supersede it
with a higher generation under the abort or rollback rules. An unexpired
attempt may keep its generation, but its existing attempt bound cannot grow.
Every later generation shares that episode deadline until completion or end.

The create request has a `relay_change` capability field. Control only plans
relay changes for capable calls. A call without the capability is not moved by
a drain; the drain waits for it within its deadline and reports it. On relay
loss it ends with `relay_lost`.

The create request adds the boolean capability `media_progress`, alongside
`relay_change`. It is true only if the caller can report decode progress for
every required receive track. Control echoes the accepted values in the create
response and stores the accepted mode for the whole call (section 10).
`media_progress` requires `relay_change`; a missing or false value selects C
only. This includes older restart-capable callers and callers without a decoder.
The accepted mode never changes because A is missing. A single-slot set accepts
`media_progress: true` when signaling, control and the worker support the
contracts; caller-stall recovery can restart on the same slot.

A caller requesting A checks both capability echoes. If neither capability is
echoed as true, it keeps the call without relay change, as today, and reports
`relay_unsupported` to its application. Relay loss then ends that call with
`relay_lost`. If `relay_change: true` is echoed without `media_progress: true`,
the caller deletes the call with `DELETE /calls/{id}` and reports
`relay_unsupported`: that echo identifies a commit-only control. A requires
both echoes to be true. A new C-only call is allowed only under an explicit
application fallback policy and with known C support; that is a separate create.

**A freshness.** Let `t` be the time the caller has both applied the answer and
selected that generation's candidate pair. Discard decode observations through
`t + 500 ms`, matching the previous-path receive grace. Then take fresh
per-MID baselines and observe at least another **500 ms** of output while that
same pair remains selected. A MID qualifies only with sustained progress:

| Kind | Observation after the grace period |
| --- | --- |
| Audio | `inbound-rtp.totalSamplesReceived - inbound-rtp.concealedSamples`, or an equivalent non-concealed decoded-sample counter. Require at least 100 ms of new decoded samples at the track's sample rate, with positive increments in both halves of the observation window. `totalSamplesReceived` alone includes concealment and is insufficient. |
| Video | `inbound-rtp.framesDecoded`, or an equivalent actual decoder-output counter. Require increases at two observations separated by at least 500 ms after the fresh baseline; repeated rendering of one old frame does not count. |

These are minimum observation windows, not a new deadline. Reset all baselines
and observations if the generation or selected pair changes. For each MID,
`packetsReceived` must also increase in both halves of the observation window.
Receipt and decode must both continue after the grace period; old-pair
observations and buffered output alone cannot qualify. A caller unable to distinguish these observations
must declare C-only at create. This gate assumes old-path buffered media drains
within the grace period; a longer buffer needs a longer caller freshness window
or media provenance that distinguishes new-path output. As a tuning option,
the grace may follow the reported receive-buffer delay instead of a fixed
500 ms; this must not extend the attempt or episode deadline. The acceptance
tests must include a broken new return path with old media buffered and require
no A.
The current Pion test caller has no decoder and declares C-only. Depacketized
complete frames count as reception evidence, not decode. An A test with Pion
requires a real decoder and the same freshness checks.

A capable caller sends A through the existing authenticated signaling path:

| Item | Contract |
| --- | --- |
| Request | `POST /calls/{id}/media-progress`, `Content-Type: application/json`, through `relais-signal` to control. Same bearer authorization and call access checks as the event stream and `DELETE /calls/{id}`. |
| Body | `{"generation": 3, "decoded_mids": ["0", "1"]}`. Each MID has passed the freshness gate for that generation. Control binds the generation to its assigned slot; the caller supplies no slot or success flag. |
| Retention and completion | Control unions the reported MIDs for the matching pending or switched generation. It durably saves the set, required MIDs, generation, slot and attempt state before returning `204`, using the session-slot attempt/intent fence. All required MIDs plus the matching fenced switch commit complete the change. Whichever prerequisite is written last must atomically record the confirmed outcome too. Thus a saved full pre-commit report is consumed by the matching commit, including after restart. |
| Ordering and replies | Current or pending reports and duplicates return `204` only after durable retention. An already confirmed current generation also returns `204`. Stale, aborted, expired, superseded, future or unknown generations, and MIDs outside the required set, return `409` with no effect. Malformed bodies or a call without accepted `media_progress` return `400`. An ended call returns `410`. A failed or uncertain retention write returns `503`; no successful acknowledgement is sent. |
| Idempotency and pacing | Retain one cumulative MID set for the current attempt. The caller normally reports at most once per second. It may report immediately when the set grows, within the server burst. Control permits one request per second per call, with burst 2, and returns `429` with `Retry-After: 1` above that bound. The caller stops only after `204` for its full required set, or after supersession or end. A lost response is retried idempotently. `409` is never treated as success; the caller follows the current event or restart reply. |
| Size and time bounds | Body limit: 4 KiB; MID count and lengths are bounded by the negotiated session. Oversize bodies return `413`. Partial sets, write retries and repeated reports never extend the attempt or episode deadline. |

Control must hold authority before writing. The atomic write checks the
session-slot attempt/intent fence; it does not check a control lease in another
Redis Cluster slot. Control durably records completion before stopping the
watchdog. That transition is ordered against timeout and supersession. It must
occur before the applicable
deadline. On restart, saved full A plus a matching switch commit completes the
same attempt within its remaining deadline; A is not requested again. A timeout
or aborted generation cannot be reversed by a delayed write. This durable
acknowledgement contract needs no additional confirmation event.

A is the authenticated caller's assertion, not independent inspection by
control. Tests must check the declared evidence. A restart offer can disrupt a
call but cannot decrypt it: DTLS is not repeated, and the fingerprint check
stops a new certificate. This is the same power as `DELETE /calls/{id}`.

### 6. Fencing: two relays never both forward a call

The worker holds the keys, so the worker is the fence. The store assignment is
the second line, as kernel socket exclusivity is for ADR 0004.

1. **One forwarding relay.** At any moment the worker sends a call's media and
   keyframe requests on exactly one path. It never sends the same packet
   through two relays. The only exception: a binding response to an
   authenticated check of the pending generation goes back on the path that
   check arrived on, as ICE requires. A caller nominates the pending relay only
   after it has answered a check there.
2. **Bounded receive.** The worker accepts the caller's media from the current
   path. It also accepts it, receive only, from two other paths: from the
   pending path once a check of the pending generation has been authenticated
   through it, until the change commits or rolls back; and from the previous
   path for **500 ms** after a switch. Some callers start sending on the
   pending path before they nominate it, and others still have packets in
   flight on the old path. SRTP replay protection drops any duplicate index.
3. **Assignment bound.** A relay that is not current or pending in the
   assignment gets nothing from the worker for that call, and the worker drops
   what it sends for the call. A relay drops a binding request for a call whose
   assignment does not name it.
4. **Generation only goes up.** Credentials of an older generation are deleted
   after the switch. A rollback is a new, higher generation that names the old
   slot again. An acknowledged abort consumes the attempted generation: clear
   pending, retain the old slot and advance the assignment counter to the
   aborted generation. The live ICE credentials may still be from the earlier
   generation. This retirement is not a switch commit and cannot confirm media.
   The next attempt uses a strictly higher generation, including after owner
   death. Delayed reports for an aborted generation are refused, never reused.
5. **Lost slots are cut off.** When control marks a slot lost, workers drop all
   leg traffic from that slot. A frozen relay host that comes back can still send
   packets, but no worker accepts them, and no worker sends to it. It serves
   again only after it restarts as an empty relay with a new instance token.

These rules do not depend on the old relay stopping. This matters because
ADR 0004 cannot fence a relay on another host, and a relay keeps forwarding
existing routes while its store is unreachable.

Relay-held state stays per slot. ADR 0005 replay and ADR 0009 holds use only the
call's current slot. A relay change drops the old slot's ring for that call, as
ADR 0011 already records for relay replacement. ADR 0003 route records gain the
slot ID. A relay restores only routes whose assignment names its slot.

### 7. Fallback when ICE restart fails

A worker's switch and fenced assignment commit (section 3, step 7) establish
the new path. They do not complete the relay change. A connected ICE state or
a new selected candidate pair does not count as success by itself.

**C: fast delivery signal.** After the switch, the owning worker reads the
caller's authenticated SRTCP receiver reports arriving through the new relay.
It uses the existing private worker-control link; there is no new caller
endpoint for C. For each required MID, the worker maps the report block's SSRC
to that track. The reported extended highest received sequence must cover RTP
sent only on the new path, beyond the last sequence sent on the old path
(with sequence wrap accounted for). An old report arriving late cannot satisfy
this test. Merely receiving RTCP, an empty report or a report for only another
track does not count.

The worker reports delivery per MID to control, with the call, current lease
epoch, generation and slot. Control checks these against the matching
**pending-or-committed** attempt before retaining C. It evaluates C for success
only after the matching switch commit. C for every required MID sets that
generation's `delivered` state to true. It proves packet reception, not decode.
Nonzero loss does not by itself fail C if the track has fresh reception
evidence. A track without that evidence remains unconfirmed. Audio alone
cannot confirm a change that also requires video.

Private status, per-call metrics and logs expose `generation`, `slot`,
`confirmation`, `delivered` and the delivered and decoded MID sets. Each new
generation starts with `delivered = false`; evidence from a previous attempt
cannot set it. A-mode delivery is diagnostic: it does not start, stop or reset
an attempt timer, and it does not cause a retry. At terminal failure, the
`relay_change_failed` reason has detail `delivered_decode_unconfirmed` when C
is complete but required A is missing, or `delivery_unconfirmed` when C is
incomplete. These describe confirmed evidence; a missing report is not proof
that packets were physically lost or that decode never occurred. The detail
also names the generation, slot, mode and missing MIDs.

**A: decoded-media proof.** For a call with accepted `media_progress`, only A
for every required MID, plus the matching fenced commit, completes the change
and ends the recovery watchdog. C remains diagnostic. For a restart-capable
call without `media_progress`, C for every required MID plus that commit
completes the change and ends the watchdog. This weaker result is recorded as
packet delivery, never as proven decode. Such callers can still have a decode
failure that C cannot detect. An empty required set confirms neither mode;
the same deadline and fallback apply.

| Signals for the committed generation | With `media_progress` | Without `media_progress` |
| --- | --- | --- |
| C for every required track; no complete A | Record `delivered = true`; wait for A until the attempt bound, then retry or roll back. The episode deadline still applies. | Complete on C; stop the watchdog. |
| A for every required track; missing or incomplete C | Complete on A; stop the watchdog. A does not wait for C. | A is not accepted. Wait for C. |
| Neither signal, or only some required tracks confirmed | Keep the watchdog active. Retry at the attempt bound within the remaining budget; end at the episode deadline. | Wait for C or a caller-stall restart. At the applicable deadline, use the fallback below. |
| C reports loss or no progress on one track | Complete only if A proves decode on every required track. Otherwise use the same A attempt bound. | Nonzero loss with fresh reception on every track can pass. A missing track cannot; keep waiting within the same deadline. |

**Unconfirmed A attempts.** Each switched A-mode generation has a **3 s**
confirmation bound from its fenced commit time, clipped by the active outer
deadline: the planned 10 s deadline before a loss episode, or the episode
deadline after it starts. Compute and persist that attempt bound once. Changing
from planned to recovery never extends an existing attempt; only a new, higher
generation gets a bound under the active episode deadline. The commit time
and bound are durable; repeated messages and takeover do not restart them.
No A by this bound fails that attempt even if RTP keeps arriving and C is
complete. In an unplanned or stall episode, retry with a higher generation on
a live, non-draining slot not yet tried in that episode. Record a slot as tried
when issuing its attempt, including pending attempts and C-only mode. When an
episode adopts an existing attempt, its target is already tried. Retain this
set across restart. Never clear it to retry an exhausted slot: wait for an
untried live slot or the fixed deadline. Thus a blocked public address is not
retried merely because its lease still renews.

A planned failure first rolls back to the original live slot with a higher
generation. A rollback uses the same attempt bound and active outer deadline.
Before a loss episode, retries stay on that original slot while it is live.
Once an episode starts, the tried-slot rule also applies to rollback. C-only
mode has no 3 s A timer. Missing C alone does not trigger that timer or its
retry rule.

**Planned drain rollback (2026-11-20).** During an episode, control may try the
original live slot once even while it is draining. Rollback uses the remaining
episode time unless another live, untried, non-draining relay is available.
With such a relay, use a 4 s rollback window clipped by the episode deadline
to leave time for recovery. A-mode confirmation ends at the earlier of commit
time + 3 s and the rollback window end. Record both the failed planned target
and the original slot as tried. If rollback does not confirm, recovery selects
an untried, non-draining slot within the same episode deadline.

During an unconfirmed A-mode attempt only, the caller requests a stall restart
when a required track has no non-concealed decoded audio or decoded video
progress for **2 s** while fresh RTP keeps arriving (section 4). The worker
guarantees decodable media during this period, including silent or paused
sources as section 5 requires. After confirmation, this decode-stall trigger
is disabled; ordinary Opus DTX pauses must not cause an ICE restart. Missing
transport progress still uses the existing stall trigger. A committed,
unconfirmed attempt uses the same retry rule. Control serializes these
requests with its attempt timer; neither parallel generations nor deadline
extensions are allowed.

**Confirmation fence.** Control matches C against pending-or-committed
attempt state and the worker lease, generation and slot. Success requires an
actual switch commit, not an abort that consumed a generation. The worker
discards previous-path reports, including the 500 ms receive grace, and resets
its per-track sequence boundaries for each switch. A is bound to its attempt's
generation, slot and required MIDs. Old, aborted or superseded generations and
old slots cannot complete the current attempt. Partial evidence never moves to
a higher generation. Durable completion, abort and deadline expiry are ordered;
completion must be recorded before the deadline, and no late report revives
an ended call.

**One loss episode, one deadline.** Control fixes the hard deadline at loss
detection plus **15 s**, before waiting for the per-call lock or store work.
For a caller-stall episode, detection is control's first accepted stall request.
A control crash before that detection time is saved may cause detection again
after restart and a later deadline. This pre-persistence window is accepted.
Once saved, all retries, new generations, caller stall restarts and waits for
A or C in that unfinished episode share the deadline. A switch commit, C-only
delivery for an A-capable caller, repeated events and control restart never
reset that saved deadline. Control restores the saved detection time and mode.
A planned change that remains switched but unconfirmed at its 10 s deadline
enters a stall episode then, unless an earlier loss or stall already set the
deadline. Reissue the current event with that episode deadline (section 5).
Without a crash before detection is saved, the worst case from the original
planned event is **10 s + 15 s = 25 s** before explicit end; earlier stall
detection shortens that bound. The **5 s** recovery target and section 9's
numbers remain unchanged.

| Case | Deadline | Fallback |
| --- | --- | --- |
| Planned change | 10 s from the event to confirmation, including the switch. Before switching, media continues on the old relay, so that wait is not a gap. A mode also has the clipped 3 s post-commit attempt bound. | Before switching, abort and consume the attempted generation; clear pending and delete its credentials. If the caller still uses the old pair, nothing else happens. After switching, or if the caller dropped the old pair, rollback uses a higher generation on the old live slot; never undo a committed generation. Confirm rollback under the same mode. Retry the drain later with backoff; after 3 failures report the call as not movable. Keep it while the old path still works. If still switched and unconfirmed at the planned deadline, rollback and retries share the stall episode's single 15 s deadline, preserving any earlier detection time. |
| Unplanned loss or caller-stall episode | 5 s target. One hard deadline 15 s from detection, below the 30 s consent limit (RFC 7675 section 5.1). A mode also has the clipped 3 s post-commit attempt bound. | Retry within the remaining time. Without required confirmation at the hard deadline, control durably records the episode as ended with one compare-and-set on the call's confirmation record. That write is ordered against any confirmation; valid proof present at that point completes the change instead. Control then ends with `relay_change_failed` and the delivery detail above, and sends `ended`. When one decision attempt (2 s) gets a definite result while control holds authority, `ended` follows the deadline by at most 2.1 s. An uncertain result, a store outage or a control authority gap delays it until a definite decision (ADR 0008: the outage budget is not a termination timer). Past worker ownership expiry the call ends as `ownership_expired`. This includes complete C but missing required A. The page shows an error and may start a new call. This is a dropped call and fails the gate. |
| Caller cannot restart, or worker cannot supply C | Immediate on loss or restart failure | Without `relay_change`, end with `relay_lost`. If restart throws, end with `relay_change_failed`. A relay-capable call whose worker lacks the C contract ends with `relay_change_failed`, detail `confirmation_unsupported`, including in C-only mode. It is not silently completed on commit. A planned drain instead leaves that call on the old slot and reports it as not movable. |

**C timing risk (unverified).** Browser audio receiver reports may be several
seconds apart. The reviewers' estimate of about 5 s with randomization has not
been measured or verified for the target browsers here. C-only confirmation can
therefore approach the 10 s planned bound even when media flows. Measure this
before tuning the defaults; do not relax the fixed loss-episode deadline.

A reconnect into the same agent session (new peer connection, same call and
agent state) is a possible later improvement. It is not part of this ADR.

### 8. How this composes with other relay and worker mechanisms

- **Same-host standby (ADR 0004).** Unchanged. Each slot keeps its lease,
  its standby and its fixed addresses. A process crash recovers in place with no
  restart. Relay change handles a lost or retired host, which ADR 0004 does not
  cover. The two do not race on fencing: a standby takeover keeps the slot ID,
  and the assignment uses the slot ID.
- **Planned moves and takeover (ADR 0009, ADR 0013).** One operation per call
  at a time. A worker move keeps the assignment. The new owner must have a leg to
  the call's current slot; control already registers every worker with every slot.
- **Dial-out workers (ADR 0015).** A dial-out worker keeps one leg binding per
  slot: a leg hello and keepalives to each relay. When a slot joins, control
  sends the worker a leg token for it over the command link. Behind a NAT, each
  relay can see a different worker address. The lease keeps one worker identity
  (the address seen by the first relay, as ADR 0015 section 5 says). Control
  gives each other relay the mapping from that identity to the address it saw,
  in `POST /workers`. This needs a short amendment to ADR 0015 section 5 if both
  are accepted. Inbound workers use the same private address for every relay.
- **Store outage (ADR 0008).** A relay change needs store writes. During a store
  outage, changes wait like other ownership changes. Media on the current relay
  continues.
- **Scale to zero (#275).** A new relay is a new slot that joins the set. A slot
  with no calls can stop. Starting a relay on demand is slower than 5 s today, so
  the unplanned 5 s target needs a second slot that is already running.

### 9. Unplanned recovery budget

Measured per call, from the last caller media before the loss to the first
decoded caller media after the switch.

| Stage | Allowance |
| --- | ---: |
| Detection (relay-loss rule, or caller stall) | 2.0 s |
| Assignment write and event push | 0.3 s |
| Restart offer to worker answer | 0.5 s |
| Checks and nomination through the new relay | 0.5 s |
| Keyframe and first decoded media | 0.7 s |
| Margin for many calls changing at once | 1.0 s |
| **Total** | **5.0 s** |

### 10. Release compatibility

Relay change is unreleased: `d5735a6` is not an ancestor of `v0.3.0` or
`v0.3.1`. No release ships relay change without this amendment.

The [#252 release manifest](https://github.com/relaishq/relais/issues/252) adds:

- the relay behaviour for `+<generation>` ufrags and assignment checks, as a
  raised relay contract version;
- the private worker API `restart` command and relay set updates;
- the session state format: live ICE generation, consumed assignment generation
  and path slot;
- the store schema fields `relay`, `relay_gen`, `relay_pending`,
  `relay_confirmation` and `relay_confirmation_state`. `relay_confirmation` is
  `none`, `delivery` or `decode`, accepted at create and fixed for the whole call.
  The bounded `relay_confirmation_state` record holds the current attempt's
  generation, slot, phase (pending, switched, expired, aborted or confirmed),
  required MIDs, durably acknowledged A set, delivered MID set, operation kind
  (planned or recovery), tried-slot set, commit time, attempt bound, planned
  deadline, first saved loss detection time and episode deadline.
  Supersession replaces the attempt fields and consumes the old generation,
  preserving the episode's tried-slot set and saved deadline;
- a worker-control contract for fenced per-track C, durable switch time and
  continued decodable media on required tracks until confirmation;
- a signaling contract for capability acceptance, restart response metadata,
  the event stream, `POST /calls/{id}/ice-restart` and
  `POST /calls/{id}/media-progress`;
- a control recovery contract for durable A acknowledgement and completion.
  A takeover restores saved A, mode, attempt state and original deadlines.
  It must not complete on commit alone or ask for A already acknowledged.

Preflight rules:

1. Control starts a relay change only when control, each slot and the owning
   worker support their required contracts, including C and confirmation media.
   An old worker that reports only commit is ineligible for a change. Ordinary
   single-slot calls without relay change still need no new contracts.
2. Signaling and control must support the signaling contract before accepting
   `media_progress: true`; the selected worker must support confirmation too.
   Otherwise create is refused as `relay_unsupported`. A single-slot set is
   sufficient when these checks pass. With neither capability echo, the caller
   keeps an ordinary call without relay change and reports `relay_unsupported`.
   With `relay_change: true` but no `media_progress: true`, it deletes the call
   as section 5 requires. There is no implicit C downgrade.
3. Calls without `media_progress` use persisted `delivery` mode if
   `relay_change` is true, otherwise `none`. A call without a saved mode has
   `none`. Unreleased state is not migrated (amendment 2026-11-05 below). A
   confirmation record in an unknown format is refused. Control deletes it and
   logs the session ID and reason; the call then has no saved mode, and relay
   loss ends it with `relay_lost`. A journal entry in an unknown format is
   deleted as stale.
4. Before acknowledging any A, control must persist the union of MIDs fenced
   against supersession, abort and timeout. A restart restores it before
   processing reports, retries or timeout. The write that supplies the last
   prerequisite (full A or matching commit) must also record confirmation
   atomically. A full saved set awaiting commit is consumed by that commit; a
   durable confirmed outcome stays confirmed. If the deadline expired first,
   the call ends. Lost or unacknowledged A may be retried by the caller;
   acknowledged A never depends on another report. C evidence that was not
   durably saved is re-established by the current worker from fresh post-resume
   sequence boundaries and new receiver reports, within the original deadline. A worker takeover that
   aborts a pending change consumes that generation and requires new proof for
   the higher generation. An already valid saved confirmation is not discarded
   merely because control restarted.
5. A call with `relay_gen > 0` cannot move to a worker without the relay-change
   release. A call using this amendment cannot move to a worker without C and
   confirmation-media support or a control without durable acknowledgement.
   Its accepted mode, consumed generations and unfinished deadlines survive
   moves and takeover. An old signaling frontend without the A route or reply
   metadata cannot serve A-capable calls. Missing routes return an explicit
   error, never an acknowledgement.
6. Control or relays cannot roll back below the relay-change release while any
   call has `relay_gen > 0` or the set has more than one slot. Control and workers
   cannot roll back below this amendment while a call uses its confirmation
   contract or an episode is unfinished. Signaling cannot roll back while an
   A-capable call exists. Drain or end such calls first; commit-only completion
   cannot substitute for either confirmation mode.

### Amendment 2026-11-05: no migration for unreleased state

Owner decision 2026-11-04, recorded for
[#380](https://github.com/relaishq/relais/issues/380). It applies the
[compatibility rule](../../CODING_STANDARDS.md#compatibility) for formats that
are in no release.

As accepted on 2026-11-02, rule 3 required a migration at upgrade:

> Calls created by the upgraded control without `media_progress` use persisted
> `delivery` mode if `relay_change` is true, otherwise `none`. At upgrade,
> existing relay-capable calls with no stored mode are assigned `delivery`
> before any further change; they do not remain commit-only. Calls without
> `relay_change` get `none`. This migration never invents A support. Completed
> historical commits are not relabelled as C proof. An unfinished episode keeps
> its original detection time and must collect fresh C within the remaining
> deadline. If its worker lacks C, apply section 7's unsupported-worker rule.

That migration served only state that no release contains. Relay change
(`d5735a6`), the confirmation record and the episode journal are not in
`v0.3.0` or `v0.3.1`. The #278 confirmation change (`a524555`) replaced the
migration text in rule 3 without a dated note. This amendment records that
change and makes the refusal exact:

- A call without a saved mode has mode `none`. Control does not start a relay
  change for it, and relay loss ends it with `relay_lost`. It is never given
  `delivery` mode after create.
- A confirmation record in an unknown format is refused. It accepts no A or C
  evidence and completes no attempt. An attempt without a saved store-clock
  bound accepts no evidence.
- Control deletes such a record and logs it; the call then has mode `none`
  ([#392](https://github.com/relaishq/relais/issues/392)). While control runs,
  the call's recovery proposal becomes a `relay-recovery-unsupported` entry
  with the same detection time. At restart the proposal is deleted, so the
  next loss detection starts a new deadline.
- At control restart, a `relay-recovery-unsupported` watchdog entry has no
  `seq` and is restored. A journal entry with an unknown kind, or a
  `relay-recovery` entry without `seq`, is deleted as stale.

Rules 5 and 6 do not change. They refuse to move a call to, or roll back to, a
version that cannot read its state. They are refusals, not migration paths.

### Amendment 2026-11-24: late relay slot admission

**Implemented:** pending slots, epoch-fenced enrollment and durable cutoffs. This addresses
[#545](https://github.com/relaishq/relais/issues/545). It replaces
section 1's requirement that every listed relay answer at startup. Sections 6,
8 and 9 keep their safety rules and product thresholds.

**Slot states.** Admission permits new calls; it grants no call ownership.
Keep the configured name and HTTP URL before UDP addresses are known.

- **Pending:** listed, but admission is incomplete. No new calls use it. It
  becomes joined after acknowledgement, or lost under the relay-loss rule.
- **Joined:** at least one eligible worker has acknowledged admission. It can
  become draining on request, lost under section 4, or pending when a new relay
  instance needs admission.
- **Draining:** new placement is stopped. Existing calls can finish, move or
  roll back under section 7. It can become lost, or pending after a completed
  drain when an empty new instance returns.
- **Lost:** new placement is stopped and workers must acknowledge cutoff. It
  becomes pending only for an empty replacement that passes the epoch rule below.

All other transitions are refused. A healthy status reply alone clears neither
lost nor draining. A failed HTTP probe alone does not prove relay loss.

**Startup and readiness.** Start listed slots as pending. Keep management
available even when all relays are down; refuse creates as not ready until a
worker/slot pair joins. This keeps the same behavior as today's single-relay
startup (`cmd/relais-control/relays_test.go`, `pkg/controlplane/pool.go`).
An unreachable slot does not stop rebuild or calls on joined pairs. Readiness
still needs the existing control authority, store and rebuild checks.

Reuse the per-relay `registerRestartedRelay` loop in
`cmd/relais-control/main.go`: a 1 s context per sync, 100 ms healthy pacing,
and failure backoff doubling from 100 ms to at most 5 s. Each slot runs
independently. Tests wait up to 8 s for a pair to join.

Before this change, the plane-wide `relayReady` flag reset on any relay instance change
(`relay_registration.go:51`, `pool.go:53`). The relay set now uses per-slot knowledge
of the observed relay epoch and per-pair registration acknowledgements. The
worker-wide `relayPending` flag cleared when whichever relay registers
first (`relay_registration.go:74`, `worker_observation.go:208`). The set now uses
per-worker/slot eligibility. Rebuild permits a usable pair while other slots
stay pending; its single-relay gates remain unchanged. This is why publication must be per pair. Keep the other worker
liveness, rejoin, drain and authority checks.

**The epoch rule (section 6).** The slot's ADR 0004 relay lease epoch is its
single admission identity. An epoch is the store counter advanced for a new
lease holder. Both memory and Redis preserve it on renewal and release; renewal
can revive the same expired epoch when no successor exists
(`pkg/sessionstore/relay_leases.go`, `redis_relay_leases.go`). The relay command
already sets status instance to the lease holder's `Owner` and reports its epoch
in status `Continuity` (`cmd/relais-relay/main.go:103`, `:123`).

Each enrollment carries the relay lease epoch. Each worker keeps, per slot,
the highest epoch it has cut off and refuses any add at or below it. Control
admits a slot only when status instance equals the current lease holder's
`Owner`, the reported epoch equals that lease's epoch, and the epoch is above
the worker's cutoff epoch for that slot. An expired or unreadable lease grants
no admission. There is no separate command counter or old-instance token list.

Cutoff means acknowledged removal of leg traffic, including queued packets
and previous-path grace. A cutoff for epoch e removes enrollment at or below e;
it cannot remove a later epoch. A worker never replaces an enrolled epoch with
a lower epoch. Workers keep their cutoff epochs across control
restarts. A renewed frozen instance at the same epoch remains refused even
when a restarted control has forgotten its lost mark.

Before sending a cutoff, persist the observed loss epoch in the existing control
record as `relay-cutoff:<slot>`. Before publication, `relay-joined:<slot>` saves
the admitted lease epoch. A cutoff is a current loss only when it is at least
that admitted epoch; older cutoffs remain history. Rebuild reads these records,
even if every former worker has died. Bootstrap `ConfigureRelaySet` and worker
registration enrollment both carry the relay lease epoch, so no published
worker has an enrolled slot with an unknown epoch. Every cutoff command carries
the loss epoch control observed, at runtime and during rebuild. A later claim
does not change that recorded loss epoch. Without an observed epoch, leave the
slot unavailable rather than guess. Every still-unfenced worker must
acknowledge cutoff before loss recovery proceeds. A settled dead worker is
already fenced by its death cycle.

After store data loss, a new claim can start below surviving workers' cutoffs;
that slot cannot rejoin until those workers restart, an availability limit only.

**Enrollment and publication.** Keep bootstrap `ConfigureRelaySet` separate
from adding a slot while calls are live. For each worker/slot pair:

1. Under current control authority, check addresses and the epoch rule.
2. Register the worker's leg at the relay and wait for its acknowledgement.
3. Send additive enrollment with that epoch to the worker and wait for its
   acknowledgement. Existing slots and sessions stay in place.
4. Recheck authority, epoch and slot state. Publish this pair immediately; the
   first usable pair makes the slot joined. Placement, moves and recovery
   targets check the pair, not only the slot's state.

A failed pair does not block other pairs or revoke existing readiness. An
unknown result is not an acknowledgement: read back or retry the same epoch.
Epoch changes invalidate old relay acknowledgements; worker replacement
invalidates that worker's acknowledgements. Loss or drain racing enrollment
prevents placement. Keep network work outside registry locks.

A higher enrollment epoch does not reopen revoked local session paths or
captured senders. A new authenticated restart can establish the session's new
path. Section 6 still requires the call's
current or pending assignment, one output path and increasing call generations.
A relay cannot forward a call assigned only to another relay. Rejoin revives
no old credentials, calls or recovery outcomes.

**Rebuild, empty slots and rejoin.** Restore calls and saved episodes before
readiness. For calls found on a still-down slot, apply section 4: 2 s of
reachable store observation without lease renewal. Failed store reads add no
evidence. Cut off the slot, then recover capable calls on acknowledged joined
pairs. Calls without relay change follow the existing `relay_lost` end rule.
Saved episodes retain detection time, tried slots and deadline. With no saved
episode, detection starts one as today. Readiness need not wait for these calls
to recover or end. The 5 s loss target still needs an already running, joined
spare; admission never extends a saved recovery deadline.

Relay recovery after a worker dies on a lost relay is not provided.

For rejoin, **empty** means no live store assignment names the slot as current
or pending. A **completed drain** also has no open planned attempt whose stored
`From` names that slot. Planned attempts store `From` through supersession and
rebuild; recovery attempts leave it empty. Control checks these conditions
before admission. After completed drain, only an empty new instance rejoins
automatically; the same instance has no resume path. After loss, only an empty
replacement above the cutoff epoch can rejoin. Successful admission clears the
applicable mark for new placement. Neither path needs a control restart.

Relay drains are not persisted; control restart cancels an active relay drain,
and persisting it is outside this change.

**Scope and refusals.** The `-relay` list is fixed for one control run. Live
name or URL changes are outside scope. Dial-out relay-set enrollment is outside
scope; workers already refuse it (`pkg/mediaworker/relay_restart.go:139`).
There is no migration or mixed-version path. Refuse duplicate identities,
conflicting legs, changed addresses within an enrolled epoch, stale authority,
adds at or below cutoff, and unsupported workers. Keep affected pairs unavailable
and expose their state and failure in private status.

**Rejected alternatives.**

- Wait at startup until all relays answer: one down relay still blocks all calls.
- Publish before both acknowledgements: placement can choose an unusable path.
- Use a healthy token or a command counter to clear loss: neither stops a frozen
  holder that renews its revoked epoch after control restart.

**Admission tests.** `TestRelaySetBootstrapLeavesUnreachableSlotsPending`,
`TestPendingRelayJoinsWithoutControlRestart`,
`TestEmptyNewRelayInstanceRejoinsAfterCompletedDrain`, and
`TestControlRestartDuringRelayOutageKeepsEpochCutoff`. The last covers loss
during rebuild without the old token, same-epoch renewal after cutoff, and
rejoin at a higher epoch.

Regression coverage includes:
`TestRelaySetBootstrapLeavesUnreachableSlotsPending`,
`TestWorkerEnrollmentAddsRelaySlotAfterEnrollment`,
`TestConfigureRelaySetRefusesWithLiveCalls`, and
`TestDrainedOrLostRelaySlotWaitsForNewInstance`.

### Implementation note (2026-11-04): confirmation choices left open

These record choices the accepted text left open while building sections 5,
7 and 10. They do not change an accepted decision.

- **Capability.** The create request uses the header `Relais-Media-Progress:
  true` next to `Relais-Relay-Change: true`, as slice 1 did for `relay_change`.
  Control echoes each accepted capability as the same response header, after
  it has durably saved the mode. Without a relay set nothing is accepted,
  echoed or written, so default profiles keep writing store contract 1. A
  requested A also needs the selected worker's C contract; otherwise create
  is refused as `relay_unsupported`.
- **Durable record.** `relay_confirmation`, `relay_confirmation_state` and
  `relay_episode` live in the session hash. One script reads them with the
  assignment. Every write compares the full assignment and the full record,
  including the episode (store contract 3).
- **Switch versus retirement.** The worker's switch commit is a distinct store
  write that records `relay_switched` (generation and store time) atomically
  with the assignment. Clearing a pending slot any other way records
  `relay_retired`, so an aborted generation is retired atomically and never
  looks like a switch, even on the same slot.
- **Completion order.** Completion is one predicate over durable state: a
  recorded switch for the attempt, at or before its deadline, plus full
  evidence for the mode. An A write that supplies the last prerequisite
  records `confirmed` in the same write. When the commit is last, the durable
  state already satisfies the predicate. Expiry and abort writes compare the
  same assignment, record and switch fields, so they cannot land after
  completion.
- **Deadlines in one clock.** Control converts each deadline to the store
  clock (a store clock read minus the local time still remaining) and the store
  enforces it inside the atomic write. Each attempt saves its deadline and,
  once switched, its evidence bound in store-clock terms; every A and C write
  is clamped to the saved bound, never to a reconverted local time. Evidence
  after its bound, A after the control's authority ends, and a switch commit
  after the attempt's deadline never complete an attempt. Clocks of different
  hosts are never compared. *Assumption:* the saved store-clock values are
  authoritative; local times only trigger earlier local decisions. Store-clock
  continuity across a Redis failover is not guaranteed, so a failover that
  steps the store clock can shorten or lengthen a saved bound by that step
  (accepted by the owner 2026-11-04).
- **Commit time (accepted by the owner 2026-11-04).** The 3 s A bound
  starts when control first observes the commit, not at the store's commit
  time. It is saved once and
  never restarted.
- **C transport.** After the commit, control polls the owner's private
  `GET /sessions/{id}/relay-delivery?generation=g` every 100 ms and retains
  matching epoch, slot and generation reports. A worker without this route is
  treated as lacking C (`confirmation_unsupported`).
- **C test.** Only SRTCP from the current path (leg and caller address) counts.
  A report block must name a required track's SSRC, and its highest sequence
  must be after the last sequence sent before the switch (32-bit extended
  sequence, serial arithmetic). A resumed worker starts fresh boundaries.
- **Required MIDs (accepted by the owner 2026-11-04).** Control asks the
  owner before the event. The set is the negotiated tracks on which the worker has sent; a negotiated
  track that never sent is left out. It travels in the restart request.
  Worker-injected confirmation media (encoded silence, still frames) is not
  built; a source that pauses during an attempt fails that attempt.
  **Amended 2026-12-30 (#933):** for a call that leaves a TURN carrier, where every
  negotiated track is required, the worker sends Opus silence while a Go agent is
  silent. Other relay changes, model output and video still have no injected media.
- **Deadlines.** The event and reply deadline is the planned deadline or the
  episode deadline, never a per-attempt bound. A caller stall request after the
  commit fails the current attempt at once, in both modes.
- **Planned failures (fresh window accepted by the owner 2026-11-04).** A
  failure before the switch consumes the generation. One restart on the old slot follows in a
  fresh 10 s planned window, for callers that dropped the old pair; if that
  also fails before switching, the caller keeps its old pair. A committed but
  unconfirmed attempt rolls back within the remaining window. As soon as a
  call leaves its original path, control arms the stall episode with
  detection at the first planned deadline. A call not confirmed back
  (rollback unconfirmed, failed before switching, or out of time) continues
  in that episode. The fresh window can stretch the planned phase to 20 s, but
  an episode deadline is at most 10 s + 15 s = 25 s after the original event.
- **Episode decision (accepted by the owner 2026-11-04).** Each episode's
  outcome (`open`, then `completed` or `ended`) is saved in the session hash
  as `relay_episode` with a fresh token, a store-clock deadline and `seq`, a
  per-call counter of decisions. The first compare-and-set that writes an
  outcome wins, and every effect follows the stored winner.
  - The journal intent is only a proposal (token, `seq`, detection). Control
    reads `seq` at detection (an unreadable `seq` creates no proposal),
    reconciles the journal, journals the proposal, and only then starts the
    watcher that writes `begin`. `begin` needs `seq + 1`, no open episode, and
    no `ended` (ended is final for the live session). It retries until
    definite, past the deadline too; a refused proposal is re-proposed in the
    term while the call's slot is still lost.
  - `begin` binds the current attempt if it is pending or switched, owned by
    no episode, and aimed at a live slot (an in-flight switch to a live target
    counts); its bounds only move earlier. Historical confirmations are never
    adopted. New attempts carry the open token; a recovery attempt is written
    only while its own token is open, and its driver stops once that token
    completed.
    Clarification 2026-11-23 (#464): planned settlement does not propose an
    episode for its already-confirmed attempt; it reads that attempt and `seq`
    together, so later confirmation fences the proposal (covered by
    `TestPlannedSettlementAfterConfirmationKeepsCall` and
    `TestPlannedSettlementProposalKeepsObservedSequence`).
  - Success needs proof, an outcome that is not `ended` and, while an episode
    is open, an attempt owned by it; otherwise the call belongs to the episode
    (`ErrMoveInProgress`). Every success advances `seq` and completes the open
    episode in the same write, so a delayed proposal can never begin after it.
  - One `end` write serves the timeout (with a store-clock lower bound at the
    episode deadline) and immediate failures. It needs the token open and
    promotes proof owned by the episode instead of ending.
  - Every write is bounded by control authority in store clock, and a
    read-back after an uncertain write compares the whole record. An open or
    ended episode that no running watcher owns (for example a replaced
    watcher's `begin`) is adopted by the call's current episode. A watcher
    whose `end` finds another token stands down without publication or
    cleanup.
- **Publication (accepted by the owner 2026-11-04).** `ended` is published only
  after a definite end decision, never waiting for the call lock. One decision
  attempt (read, authority conversion, compare-and-set and read-back) shares
  one 2 s context; uncertain results fail closed and retry with backoff under
  authority. Restart reconciles each journal proposal with the session record,
  which is authoritative; calls without relay change (mode `none`) keep a
  detection-based watchdog that ends them directly.
- **One-slot sets.** An explicitly configured set of one slot accepts the
  confirmation contracts and supports same-slot recovery. Changing to another
  address needs a second slot.
- **Tried slots.** An episode never clears its tried set. This replaces the
  slice-2 retry of the only surviving slot.
- **Ended calls.** `media-progress` returns `410` for a call this control still
  knows as ended; an unknown call returns `404`.
- **#323 scope (accepted by the owner 2026-11-04).** Item 1 is closed for the
  stale watchdog's end write: it needs its own token open, which a successor's
  decision makes impossible. Epoch fencing of journal put/delete (#346, option
  B) and item 2 stay open; stale journal entries are made harmless by `seq`.

### Amendment 2026-12-12: TURN cold carrier (accepted 2026-12-12)

[ADR 0018](0018-turn-cold-carrier.md) adds a per-call carrier slot,
`turn:<call>`, to §1's assignment. It never belongs to the relay set and is
never a placement target. Control can accept both confirmation capabilities
on cold admission before a relay pair joins. This makes two exceptions to the
2026-11-24 late-admission amendment. Its startup rule permits a reserved carrier
create before any worker/relay pair joins. Its dial-out enrollment refusal is
lifted for a live carrier worker adding its first deployment relay (R1).
For §8, every worker uses the owner ID defined in ADR 0015's 2026-12-12 amendment.
R1 must authorize its observed route to that owner before the change.

For §3 step 6, a generation targeting the carrier runs full ICE, initially
controlled, with a genuine relay candidate. Early USE-CANDIDATE triggers an
outbound check. Neither that request nor incoming SRTP switches the path
before the pair passes outbound validation and nomination. A generation
targeting R1 uses the existing ICE-lite switch rule.

Extend §6 rule 1's Binding-response exception to allow the worker's own STUN
connectivity checks on the carrier, including a pending rollback while R1 is
current, and consent requests on the selected carrier pair. Only one path
sends application media. Keep the same TURN allocation through the R1 commit,
durable A on all required MIDs and a configurable release grace. Cut off the bridge
through its last write before release and export. Worker loss on the carrier
ends the call. After release the normal planned move and recovery rules apply.

For §7, only A-mode planned changes originating on TURN use the configurable
3 s pre-switch decision and 5 s outer deadline. Abort with fencing and
readback if unswitched with no authenticated pending check at 3 s. With a
check, allow the attempt up to the outer bound. Clip the post-commit A timer
to that bound. For a TURN-origin change, this replaces the §7 planned row's
option to do nothing after a pre-switch abort when the old pair still works.
Consume the aborted generation and confirm a fresh full-ICE generation on the
retained allocation even if the caller kept the old pair. Keep the single 15 s
recovery episode and retry R1 with backoff only after carrier confirmation.
Chrome and real-network measurements will inform the production default. See
[the bounds and spike evidence](0018-turn-cold-carrier.md#turn-origin-change-bounds).

## Measurement

Evidence comes from the in-process harness (Pion caller), `crash-run` and a new
headless Chrome driver with fake media. Every row reports how many events met
its target, out of how many, plus the median and max per call. Planned and unplanned results are reported separately. Report packet
delivery, decoded recovery and confirmation latency separately. Pion C-only
results do not establish the decoded-media target in section 9.

| # | Criterion | Method | Target |
| --- | --- | --- | --- |
| 1 | Planned change gap | Two slots; at least 20 changes with the Pion caller (smoke size), and 10 in Chrome; also 8 calls changed in one drain | Existing planned-move policy, pooled: per track, at most one gap in each full 20 changes above the lower of same-run baseline p95 + 50 ms and 150 ms; zero reconnects |
| 2 | Unplanned host loss | Kill the active **and** standby relay of a slot (SIGKILL), and drop all slot traffic in a network namespace; ten interleaved `crash-run` runs per mode; 8 live calls per run; Pion and Chrome | Every call recovers within 5 s; zero dropped calls |
| 3 | Frozen host | SIGSTOP both relay processes of a slot, recover on another slot, then SIGCONT | After the cut-off, zero packets from the old slot accepted by any worker; zero worker packets sent to it |
| 4 | Caller-stall path | Block the slot's public address only; its lease keeps renewing | Calls recover within 5 s through the caller trigger |
| 5 | Wrong relay-loss decision | Control loses its view of a live relay | Calls change relay; zero dropped calls; gap within the row 1 target |
| 6 | Failed restart | The worker refuses the restart offer; the target relay drops checks | Planned: rollback, call kept. Unplanned: retry, then `relay_change_failed` within 15 s; never a frozen "connected" call |
| 7 | Decryption | Worker SRTP and SRTCP authentication failures; Chrome `inbound-rtp` decrypt errors where exposed; Pion caller counters | Zero in every row |
| 8 | No duplicate media | Caller duplicate RTP count (existing standby metric); per-slot forwarded-packet counters for the call after switch plus 500 ms | Zero duplicates at the caller; zero worker-to-caller packets through the old slot after the switch |
| 9 | Existing relay guarantees | ADR 0004 standby, ADR 0003 route restore, planned-move and crash gates with one slot | Unchanged, same thresholds |

**CI evidence sources.** Rows 1 and 2 use `chrome-relay-change` for the real
Chrome planned-change and active/standby SIGKILL trials. Row 2 also uses the
`netns-crash-run` matrix's `relay-loss` lane: ten eight-call trials blackhole
both addresses of a live relay using the shared namespace topology. The
`relay-continuity` process lanes retain SIGKILL and SIGSTOP/SIGCONT evidence
for rows 2 and 3. Gap tables are in the job summaries and driver logs; rows 7
and 8 use the trials' decryption and duplicate checks. Chrome decryption
counters are reported only where exposed. The namespace caller remains
Pion; Chrome runs separately on loopback. Row 4's public-address-only fault
is not covered by these lanes. These are evidence locations, not new measured
results; the added CI lanes are NOT-RUN until their first completed run.

**Chrome success signal.** With `media_progress`, the driver applies section 5's
500 ms grace and sustained decode window on every required MID, then sends A.
Audio uses non-concealed sample progress; video uses new decoded frames. If a
caller cannot observe audio decode, it must use C mode and label the result as
packet delivery. Audio
`packetsReceived` and RTP timestamp progress alone do not prove decode. The
driver also records the selected candidate pair before and after (including the
remote address), `packetsSent`, received bytes and frames for 2 s after the
switch, and the stall length. Pair changes are evidence of the transition, not
of success. The Pion caller declares C-only until a real decoder is added; its
packet and complete-frame observations are not decode proof.

**Confirmation regressions.** Include a broken new return path with old buffered
media; concealment-only audio; a lost A reply; control restart after a full-set
`204`, before and after switch notification; superseded and aborted generations;
a silent source; and complete C with no A. Check the durable outcome, correct
retry slot, delivered detail and unchanged episode deadline in each case.

## Browser limits

- **Chrome:** tested this round, headless, with fake media.
- **Pion caller:** tested this round, in the harness and `crash-run`.
- **Safari and Firefox:** no automated test. A one-time test on 2026-12-31 moved
  VP8 calls three times between two relays with Safari 27.2 (macOS) and
  Firefox 161 (Linux) and 162 (macOS). Safari's stats have no remote address, so
  the page ties the new pair to the answer by its ICE username fragment.
- **Mobile browsers:** not tested and not claimed. They stay with
  [#98](https://github.com/relaishq/relais/issues/98).
- **Third-party WHIP clients** without the event stream: no planned relay change
  and no unplanned recovery. Their calls drop on relay loss.
- **Consent:** the new path starts fresh consent with the new credentials. A
  restart must finish before the 30 s consent limit on the old path.

## Assumptions

- *Assumed:* Chrome keeps the DTLS association and SRTP keys across an ICE
  restart, keeps sending media and consent checks on the old selected pair until
  a new pair is selected, and keeps the old pair if the new generation fails.
  The Chrome gate checks this. If the last point is false, rollback is always a
  new generation on the old slot (already the fallback in section 7).
- *Assumed:* signaling and control run on a different host from the lost relay.
  A shared failure of control and the relay is out of the 5 s target.
- *Assumed:* the 5 s target needs a second relay slot that is already running.
- *Assumed:* the defaults (2 s relay-loss threshold, 500 ms receive grace,
  10 s planned deadline, 15 s hard deadline, drain concurrency 8) are starting
  values. Each is a documented parameter and is tuned from the measurements.

## Alternatives considered

- **Floating address (Elastic IP and a movable network interface, ADR 0011
  phase B).** It keeps the caller's address, so no client change. Rejected as the
  general mechanism: it depends on one cloud, keeps one Availability Zone as the
  failure domain, its cloud fencing time is not measured, and a relay started on
  demand at a new address cannot use it. An operator may still use it with the
  same-host standby.
- **Two relay candidates in every answer.** Rejected. After nomination, a
  standard controlling agent needs an ICE restart to switch pairs (RFC 8445
  section 8.1.1). It also ties every call to a second relay from the start, which
  blocks relays that start later and adds consent traffic.
- **UDP load balancer or anycast in front of relays.** Rejected. It carries no
  routes, holds or rings, and health routing does not move established flows
  (ADR 0011).
- **The worker sends a new offer (server-started restart).** Rejected. It needs a
  server-to-caller channel anyway, offer generation in the worker, and glare
  handling. A caller-started restart gets the same result with the standard
  browser call.
- **Stop answering checks to make the browser restart.** Rejected as the main
  trigger. It is slow, it looks like an outage, and the page needs restart code
  anyway. A stalled call still triggers a restart (section 4).
- **Caller polls for relay changes.** Rejected. The poll interval adds to the
  5 s budget, and idle polling adds load. One event stream per call costs less.
- **WebSocket for the event stream.** Not chosen. Server-Sent Events only need
  the server to push, and they go through the existing HTTPS listener and
  `relais-signal` proxy with no new dependency.
- **WHIP ICE restart with an `application/trickle-ice-sdpfrag` PATCH.** Not
  chosen for this round. The client must rebuild its remote description by
  editing SDP. A full new offer uses only standard browser calls. It may be added
  later for WHIP clients.
- **A new peer connection (full reconnect) as the main path.** Rejected. It
  repeats the DTLS handshake, changes SRTP keys and is visible to the
  application. It remains the application's choice after an explicit end.
- **Waiting for the old relay to stop before switching.** Rejected. A relay on
  another host cannot be fenced by ADR 0004, and a partitioned relay keeps
  forwarding. The worker fence does not need the old relay to stop.

## Consequences

- Control holds one event stream per capable call through `relais-signal` and
  accepts authenticated decoded-media reports from A-capable callers.
- Workers report fresh receiver-report evidence per track. Control records
  packet delivery separately from decoded-media confirmation. A switch commit
  alone no longer completes recovery; old callers receive the weaker C result.
- Workers keep a leg to every slot. Relay set changes become a worker command.
- The session hash gains assignment and confirmation fields. Acknowledged A
  and completion require durable writes; a store failure cannot receive `204`.
  The relay owner lookup reads the assignment as before.
- Workers supply decodable silence or still frames on required tracks until
  confirmation. C-only browser report intervals need measurement before tuning.
- Relays become replaceable and can start on demand, which #280 needs.
- Private status and metrics add, per slot: calls, relay changes started,
  switched, delivered, decode-confirmed, rolled back and failed, relay-loss
  decisions, and per-call switch and confirmation times. Logs name the
  generation, both slots, the accepted mode, per-generation delivered state and
  missing MIDs. End details distinguish delivery confirmed without A from
  delivery still unconfirmed.
- The glossary gains "relay slot", "relay set" and "relay assignment" when this
  ADR is accepted.
