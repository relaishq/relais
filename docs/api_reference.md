# Relais API Reference

> This page covers the lower-level media-worker and older echo-demo test APIs.
> To connect an application through the
> authenticated `relais-signal` frontend, use [Connect an app](connect-an-app.md).
> The production process worker uses a private API; this is not its public contract.

## Media Worker Signaling

The media worker (`pkg/mediaworker`) serves WHIP-style signaling; `cmd/echo-demo` mounts it next to the demo page.

```
POST /calls
Body: SDP offer (Content-Type: application/sdp)
201 Created with the SDP answer; Location: /calls/{id}

DELETE /calls/{id}
Hang up
```

See `SignalingHandler` in `pkg/mediaworker/signaling.go` for the current contract. Workers that share a UDP socket use `Socket.SignalingHandler` instead, which sends a hangup to whichever worker owns the call.

The echo demo adds two endpoints for its two workers:

```
POST /calls/{id}/move
Hand the live call over to the other worker; 200 with the move (timings, state size, held packets), 409 if it failed

GET /calls/{id}
The current owner, the move log and the owner's count of the caller's packets it could not decrypt
```

The control plane API (`/api/v1/sessions`) and the WebSocket signaling endpoint (`/ws/signaling`) were served by the retired `relais-core` server and no longer exist.

## Planned relay change signaling

Control and the authenticated `relais-signal` frontend support relay changes
for callers that opt in on `POST /calls` with the header
`Relais-Relay-Change: true`. The create body remains the full SDP offer with
`Content-Type: application/sdp`. This implementation uses a header rather than
ADR 0016's proposed create field `relay_change`, so existing SDP clients keep
their request format. Updating that ADR wording is a follow-up; the ADR is not
changed here. A single-relay deployment needs no opt-in or ICE restart.

For a first call on a cold deployment, configure the caller with the provider's
STUN URL. The worker owns the TURN allocation. Send the gathered SDP when ICE
gathering completes, 100 ms after the first server-reflexive candidate, or after
1 s of gathering, whichever comes first. Carrier admission requires a usable
public IPv4 UDP candidate and both capability requests. The usable candidates may
name at most 8 distinct addresses. The caller must see
both echoes on the 201 response.
An ordinary host answer can have no capability echoes. A carrier answer with
either echo missing must be deleted. See the [create retry rules](#cold-call-fallback)
for nomination failure.

After creation, an opted-in caller opens `GET /calls/{id}/events` using the same
bearer authorization as call deletion. It returns `text/event-stream` with
`relay-change` events whose JSON data contains `generation` and an absolute UTC
`deadline`. A reconnect receives the current pending event again; callers
should deduplicate by generation. Comment keepalives arrive every five seconds.
An `ended` event with a `reason` closes the stream on any terminal call outcome.
A stream that closes without `ended` does not mean that the call ended.
Any call can open the stream; a call without relay change gets no `relay-change`
event. A call has one stream at a time; a second one gets `409`.

A call with a [model bridge](adr/0021-realtime-model-bridge.md) gets a
`model_unavailable` event when its realtime model is gone for good:

```text
event: model_unavailable
data: {"failure_class":"spend_budget"}
```

`failure_class` is `auth`, `codec_unsupported`, `content`, `rejected` or
`spend_budget` (the call needed a new model session, and its budget was used: by
retries, or already when a healthy call moved to another worker). The caller
stays connected in a silent call. End it with `DELETE /calls/{id}`, or keep it.
Each stream sends the event once, and a new stream sends it again, so act on the
first one. The stream's client must pass the event on if another part of the
application ends calls.

A capable caller also posts a full restart offer to `POST /calls/{id}/ice-restart`
without a `generation` query when ICE disconnects/fails, or inbound RTP/RTCP
stops for two seconds during live media. Control restarts the live current slot
first, then tries another live, untried slot. Retries share one journaled
15-second loss episode deadline; a slot is never retried within one episode.
This requires a configured relay set. Without one, the request returns 400
and does not start a recovery episode.

On `relay-change`, the caller creates an ICE restart offer on the same peer
connection and sends the full SDP to
`POST /calls/{id}/ice-restart?generation={generation}`, with the same bearer
authorization and `Content-Type: application/sdp`. A successful response is
`200` with the SDP answer. It changes ICE credentials and advertises the target
relay as the only candidate; DTLS and media keys continue. A stale generation
returns `409` (`relay_conflict`), and a changed media identity returns `409`
(`restart_mismatch`). The caller must process higher-generation recovery events
even after a failed offer. A planned change that cannot switch, or switches
without confirmation, rolls back to the old slot with a higher generation,
confirmed under the same mode.

### Planned relay drain (private control API)

`POST /relays/{id}/drain` marks the slot draining, excluding it from new
placement. At most eight calls change relay at once. After three failed planned
attempts, the call is reported as not movable. Control picks a target again for
each retry. A caller without relay-change support or a worker without C is
reported immediately. Sleeping calls release capacity, so other calls can
start. Before each retry, control reads the current assignment and recovery
episode. A call already off the draining slot is reported moved only after
durable media confirmation and episode settlement. An open recovery episode settles before
another planned attempt; observing a busy operation does not consume a retry.
No target, a target lost or draining after selection, and lease loss before the
pending assignment is saved also retry without consuming that allowance.
Control re-reads call state and re-picks the target. These waits advance through
1 s, 2 s and 4 s, then stay at 4 s until the drain deadline. With no intervening
waits, three failed planned attempts have only the 1 s and 2 s delays. A call that
never starts an attempt still reports the context error without `not_movable`.
Only failed planned attempts whose pending assignment was accepted and which
leave the call on the draining slot count toward exhaustion. Change, rollback and
episode bounds apply. A switched call still missing delivery at the 10 s planned
limit makes one rollback attempt to the original live slot, even while that slot
is draining. During an episode, rollback uses the remaining episode time unless
another live, untried, non-draining relay is available. Only then is its window
clipped to 4 s to leave time for recovery, without passing the episode deadline.
A-mode confirmation ends at the earlier of commit time + 3 s and the rollback
window end. If rollback does not confirm, recovery receives both slots as tried
and can select a third relay.
This does not extend the 10 s + 15 s bound. Once rollback confirms, the failed
planned attempt counts toward the three-failure allowance and the call stays
live on its original slot.
One two-minute budget covers the whole drain, including
queued calls, backoff and waits for a target or ownership. An earlier request
deadline wins. Expiry stops planned attempts and reports `context deadline exceeded`.
An in-flight change still completes its bounded rollback or recovery before
returning the report; expiry does not abandon a call between paths.

A completed report returns HTTP `200`, including partial drains and cancellation:

```json
{"moves":[{"id":"call-a","from":"r1","to":"r2"},{"id":"call-b","from":"r1","not_movable":true,"error":"controlplane: confirmation_unsupported"}],"not_movable":1}
```

`to` names the successful destination, including a recovery move observed
between attempts. Per-call `not_movable` is true only for exhausted planned
attempts or unsupported contracts. The top-level `not_movable` is their count.
If a confirmed move fails to clean up the old relay, its result includes both
`to` and `error`; control does not repeat the media move.
Cancellation and ended/unknown calls instead have `error` without
`not_movable`, and do not store a status reason. They stop without another
attempt once observed. For example, cancellation can return:

```json
{"moves":[{"id":"call-a","from":"r1","error":"context canceled"}],"not_movable":0}
```

Other pre-attempt read failures report an error without `not_movable`. An empty drain returns `{"moves":[],"not_movable":0}`.
Request-level failures use the error response: an unknown slot returns `404`, control not ready returns `503`, and
an assignment read failure before work starts uses its existing error status.
The in-process `DrainRelay` API still returns the joined per-call errors.

For a call still on its old slot, private `GET /status` adds the optional reason
string `relay.not_movable`, for example
`{"slot":"r1","generation":1,"confirmation":"delivery","not_movable":"controlplane: confirmation_unsupported"}`.
It records the last drain report for that slot in this control process. A new
drain clears the old report. Any successful `ChangeRelay` also clears it, so
returning to an old slot does not revive a stale reason. This operator report
is not persisted across control restarts.

### Relay change confirmation (ADR 0016 sections 5, 7, 10)

A switch commit alone never completes a relay change. A caller may also send
`Relais-Media-Progress: true` on `POST /calls` (it needs `Relais-Relay-Change`).
Control echoes each accepted capability as the same response header and fixes
the call's mode: `decode` (A) with both, `delivery` (C) with relay change only.
Without a configured relay set nothing is echoed and the call is ordinary; a
set of one slot accepts both capabilities and supports same-slot restarts. If
the selected worker lacks the C contract, a request for A is refused with `409`
`relay_unsupported`. A caller that requested A and sees only the relay-change
echo must delete the call and report `relay_unsupported`.

- **C (delivery).** The owning worker reads the caller's SRTCP receiver
  reports on the new path. Every required track must report a sequence sent
  after the switch. C completes a `delivery` call; it is diagnostic for `decode`.
- **A (decode).** After applying the answer and selecting the new pair (Safari's
  stats have no remote `address`; there, compare the remote candidate's
  `usernameFragment` with the answer's `a=ice-ufrag`), the
  caller discards 500 ms, then observes at least 500 ms of new decoded output
  on each required MID (non-concealed audio samples, new decoded video frames).
  It posts `POST /calls/{id}/media-progress` with `Content-Type:
  application/json` and `{"generation": 3, "decoded_mids": ["0", "1"]}`.
  Replies: `204` retained (or already confirmed); `409` stale, expired,
  unknown generation or a MID outside the required set; `400` malformed or a
  call without A; `410` ended; `413` over 4 KiB; `429` with `Retry-After: 1`
  above one request per second (burst 2); `503` retention uncertain or control
  not holding authority. A retired (aborted) or expired generation returns
  `409`. Only `204` is an acknowledgement.

Every successful `ice-restart` reply adds `Relais-Relay-Generation`,
`Relais-Relay-Deadline` (RFC 3339 UTC), `Relais-Required-Mids` (JSON array) and
`Relais-Relay-Confirmation` (`decode` or `delivery`). `relay-change` events add
`required_mids` and `confirmation`; the deadline is the planned or loss-episode
deadline and never grows. An unconfirmed planned change rolls back to the old
slot with a higher generation; if it is still unconfirmed at the 10 s planned
deadline, it becomes a 15 s stall episode. An episode that ends unconfirmed
sends `ended` with `reason: relay_change_failed` and `detail`
`delivered_decode_unconfirmed`, `delivery_unconfirmed` or
`confirmation_unsupported`, plus `generation`, `slot`, `confirmation` and
`missing_mids`.

With a configured relay set, each call in private control `GET /status` adds
`relay`: the assignment (`slot`, `pending`, `generation`), the accepted mode
`confirmation` (`none`, `delivery` or `decode`) and, once a change has started,
the current `attempt`: `generation`, `slot`, `kind` (`planned` or `recovery`),
`phase` (`pending`, `switched`, `confirmed`, `expired` or `aborted`),
`required_mids`, `delivered_mids`, `decoded_mids` and `delivered`. `delivered`
is true only when C covers every required MID of that generation; it proves
packet delivery, not decode. Rollback to the original slot remains `planned`,
including while an episode owns its deadline. Attempts issued by the recovery
hand-off after rollback fails are `recovery`. A new generation starts
undelivered. The phase follows the durable completion predicate, so a switch
commit that supplies the last prerequisite already reads `confirmed`. The
sanitized `relais-signal` status does not include these fields.

With a configured relay set, private control `/metrics` adds per-slot relay
change metrics (no call or session labels; `slot` is a configured slot ID):

- `relais_control_relay_changes_total{slot,event}` counts attempts (one per
  generation) on their target slot. `started`: the attempt is saved before its
  event. `switched`: control saved its first observation of the switch commit.
  `delivered`: C covers every required MID (packet delivery). `decode_confirmed`:
  A covers every required MID (decoded media). `confirmed`: the attempt met the
  completion predicate; a rollback attempt counts here on the original slot.
  `rolled_back`: a planned change was confirmed back on its original slot,
  counted on the slot it left. `failed`: a loss episode ended the call with
  `relay_change_failed`, counted on the slot of the episode's attempt, or on the
  call's slot when it had none. An attempt that expires, is retired or is
  superseded counts only as `started` (and `switched` or `delivered` if
  reached).
- `relais_control_relay_loss_decisions_total{slot}` counts decisions that a
  slot is lost; retries keep the first decision.
- `relais_control_relay_switch_seconds{slot}` is a histogram, per attempt, from
  saving the attempt to control's first observation of its switch commit.
- `relais_control_relay_confirmation_seconds{slot,confirmation}` is a histogram,
  per attempt, from that observation to the saved confirmation;
  `confirmation` is `delivery` or `decode`. It is 0 when the confirming write
  also first records the switch.

Confirmation events are recorded by the control whose store write makes the
transition, so a retry or a restarted control that finds the decision saved
records nothing. Only an acknowledged write counts: a write whose reply is lost
is not counted, even when a read-back proves the record, because an identical
record can be another writer's (a rare under-count, never a double count).
Times are taken when each write is sent, on this control's own clock. A
confirmation whose write is acknowledged before the switch write's reply is
still timed once, when that reply arrives. A restarted control does not time an
attempt whose start or switch another control observed. Counters reset when
control restarts.

## Fixed-pool admission and telemetry

Control `POST /calls` counts live store leases plus incoming reservations against
`-worker-call-cap` on each ready worker. Zero (the default) is unlimited.
Planned moves and drain destinations use the same budget. A move also holds a
separate source rollback slot until its synchronous coordination settles.
Only placement load includes the rollback slot. A create consumes one slot
from admission until its lease ends. Once the lease is visible, it covers the
reservation even while the worker's reply is pending. A failed create that
rolls back its lease and settles its reservation frees the slot.
A full destination leaves the call on its source and returns typed `at_capacity`. A drain that
cannot reserve its destinations makes no moves. Crash takeover prefers the
least-loaded survivor and may exceed the cap to preserve live calls. Recovery
of an already-exported planned move uses the same overflow rule.

| Admission outcome | HTTP status | Body | Retry-After |
| --- | --- | --- | --- |
| Ready destinations are full, or Signal has reached its cold activation quota | 503 | JSON `{"code":"at_capacity","message":...}` | `1` |
| Activation disabled and no eligible worker or ready relay for the first attempt | 503 | JSON `startup_unavailable` | `1` |
| Create journal full (1,024 entries per deployment, independent of the 64 cold wake reservations and 1,024 control safety records) | 503 | JSON `at_capacity` | `1` |
| Activation enabled and no eligible placement by the single 10 s first-call deadline | 503 | JSON `startup_unavailable` and a `Relais-Request-ID` response header for an undispatched first request | `1` |

Signal preserves the 503 `at_capacity` code and fixed `Retry-After: 1`.
Without activation, an initial keyed request that cannot reach ready control
returns 503 `startup_unavailable`. With activation, a new request waits for
readiness until its deadline. Retry `startup_unavailable`
with the same offer and request ID. If dispatch is uncertain, Signal returns
503 `pending` with the request ID.

### Calls while control starts

While control restarts, it does not listen or it refuses requests as not ready.
A create then gets the `startup_unavailable` answer above. `DELETE /calls/{id}`
gets 503 with JSON `control_not_ready` and `Retry-After: 1`: the hangup is not
confirmed, so repeat it. The repeat can return 404 when the call has already
ended. Any other failure of a hangup, such as a lost response, keeps the
"operation outcome may be uncertain" text.

Private control `GET /status` adds `ready` and one coherent `pool` observation:
`demand` (live calls plus incoming reservations still counted toward capacity), `worker_call_cap`, `ready_workers`,
`draining_workers`, `unreachable_workers`, `pending_workers`,
`never_answered_workers` (configured workers whose address is still unknown), `reservations`,
`refusals` (lifetime create counters by `at_capacity` / `no_target`),
`over_cap_calls` (live calls above each worker's cap), `sampled_at`,
`age_seconds`, and `stale`. Worker state counts are disjoint; pending includes
configured workers not yet registered and workers awaiting relay registration.
Initial readiness requires relay registration and at least one ready registered
worker. A failed relay poll preserves that readiness; an observed new relay
instance gates creates until its allowlist is restored;
a full ready pool remains ready and refuses new calls with `at_capacity`.

Control refreshes this observation during status requests and its ownership
reconciliation loop (at most 1.5 seconds between scheduled reconciliations).
Store reads run outside the registry lock; a registry/reservation change
invalidates the reads. All observation fields publish together under one lock. Refusal counters are
read live under that lock, independently of the cached observation.
Failed refreshes keep the previous timestamp and demand and mark it stale.
If ownership reads fail too, `/status` retains its error HTTP status and returns
JSON `ready: false`, the cached `pool`, and `error`; it does not claim empty calls.
An observation older than five seconds is stale. Before a complete successful
observation, `demand` is null, including when a configured worker's address is
still unknown. This is unavailable demand, not zero. Zero is valid only with a
complete successful observation. Consumers must check validity and freshness.

`store_requirements` has control's startup check of the store: a guarantee `level`,
`checked_at`, and a `state` and `detail` for `eviction`, `primary_role` and `durability`. See
[Store check at control startup](dev/session-store.md#store-check-at-control-startup).

Private `/metrics` adds `relais_control_pool_demand`,
`relais_control_worker_call_cap`, `relais_control_pool_workers{state="ready|draining|unreachable|pending"}`,
`relais_control_pool_reservations`, `relais_control_refusals_total{reason="at_capacity|no_target"}`,
`relais_control_pool_over_cap_calls`, `relais_control_pool_never_answered_workers`,
`relais_control_pool_sample_timestamp_seconds`,
`relais_control_pool_sample_age_seconds`, `relais_control_pool_sample_valid`, and
`relais_control_pool_sample_stale`, alongside `relais_control_active_calls`.
Before the first observation, all sample-derived metrics (demand, workers,
reservations, over-cap calls, never-answered workers, timestamp and age) are
omitted. Configuration and live refusal counters remain available.
Missing demand omits the demand metric and sets valid=0, stale=1. Cached demand
retains its value with stale=1 on failure or age expiry; scrapes do not relabel an
old observation with the current timestamp.

With the store-backed control lease, private `/metrics` also serves
`relais_control_store_lease_healthy`. It is 0 from the first failed lease
request of a store outage (the `control_store_unavailable` failure class) until
the store acknowledges control's lease again, then 1. It does not depend on
failure reporting. Before control's first lease reply, and without a lease
store, the metric is omitted: read its absence as unknown, never as healthy.

`relais_control_call_setups_total{outcome="answered|failed"}` counts public
call setups (warm `POST /calls` and reserved signal creates) once each, at a
terminal outcome. `answered` counts when the caller really gets the answer,
after any cold carrier handoff commits. `failed` counts only a refusal stored as
the call's outcome, such as `create_failed`, `relay_unsupported` or a stored
worker refusal, or a warm call that control ends before answering. Retryable
refusals are not setup failures: `startup_unavailable`, no target and capacity
refusals ask the caller to retry with the same ID, and the placeable-worker and
control health signals cover them. A pending result is not counted until it is
known. Control learns it from the worker without a retry by the caller, usually
within a second, and counts a failure then. A replay of the same request ID is not
counted again, also not by a restarted control. Control rather misses a failure than
counts it twice; only a change of the control lease during the setup or its
replay can make two controls count the same one. It does not count a setup when it stopped between storing the
failure and counting it, when it could not confirm the create in the store, or
when a restarted control finds that no worker got the create. A create whose reply
was lost and that no worker got is counted only after its key expires and the worker lease time plus
the store index grace pass (more than six minutes by default), and not at all if
the caller hung up first. A caller that hangs up before control sends its create
to the worker is not counted either, unless it comes back with the same request
ID and gets the failure; nor is an answer that no caller came back for.
`relais_control_calls_total` and `relais_control_call_errors_total` count
internal creates instead; a create that the public path then ends is a created
call there. With the cold carrier on, signaling repeats the create of a call that
waits for the media host. These repeats are in neither these counters nor
`relais_control_refusals_total`, and make no failure report. The worker's failed
create before the wait counts once in `relais_control_call_errors_total`. `relais_control_start_time_seconds` is the Unix time the control
process started; a new value means every control counter restarted from zero.

## Worker read-loop metric

A worker's private `/metrics` serves `relais_worker_*` counters and gauges, such
as `relais_worker_packets_in_total` and `relais_worker_active_sessions`
(`pkg/mediaworker/metrics.go`). They have no session labels.

`relais_worker_read_burst_drain_seconds` is a histogram with no labels. It is
a heuristic: each observation is the approximate length of one busy period of
the worker's single UDP read loop (issue #139). A period runs from reading its
first packet to finishing its last, while no wait for the next packet is longer
than 100 µs. A lone packet is a period of its own.

- A period is not packet waiting time. It includes the short waits between
  packets. For example, packets 90 µs apart, each finished in 10 µs, form one
  long period although nothing queues.
- A stall longer than 100 µs between packets ends a period, even a stall in
  scheduling or inside the read system call. A long burst can then appear as
  several shorter periods.
- A period is recorded when the next packet arrives, or when the read loop
  stops.

Long periods suggest that bursts kept the loop busy. For example, watch
`histogram_quantile(0.99, rate(relais_worker_read_burst_drain_seconds_bucket[5m]))`.
The ratio
`rate(relais_worker_read_burst_drain_seconds_sum[5m]) / rate(relais_worker_packets_in_total[5m])`
is the elapsed busy-period time per counted packet. It is not the processing
cost per packet: it includes the short waits, and the packet counter excludes
a few packets the loop reads and drops.
The metric costs two clock reads per packet and one histogram update per busy
period. It allocates nothing and takes no lock. `BenchmarkReadLoopBurst` in
`pkg/mediaworker` is the matching burst fixture.

## Private worker placement fence

```text
POST /private/workers/{name}/mark-draining
204 No Content (including repeated marks)
404 JSON {code:"not_found",message:...} for an unknown registration
```

This control-process endpoint marks only the named registration draining.
Placement excludes it and `/status` reports `draining`; heartbeats do not clear
it. It moves no calls, waits for no incoming reservations, and acquires no call
lock or drain slot. The request needs the same worker signature as a heartbeat
(403 without it). Do not expose it through the public signal frontend. It grants
no new public control authority.
`POST /workers/{name}/drain` also marks the worker and then runs planned moves. It
needs no signature: with a valid worker signature the mark is the worker's own
and ends when another process of that worker joins; without one it is an
operator's and stays. See [how a draining mark ends](deploy.md#how-a-draining-mark-ends).

After the worker acknowledges the mark, it refuses raced `POST /sessions`
creates with HTTP **409** and typed `worker_draining`. This private refusal is
definite only after any unregistered claim has been released: no session, call
or lease remains. Failed claim cleanup returns an uncertain outcome and is not
retried. Control retries a definite refusal on another
non-draining worker, excluding every worker that refused. Retries are bounded by
the number of registered workers at the start of placement. An initially pinned
create can use another worker after this refusal. Control never retries a lost
reply, timeout, cancellation or unknown create failure.

Public create responses stay unchanged. If no worker is left, control returns
**409**, `Content-Type: text/plain; charset=utf-8`, with the existing body
`controlplane: no non-draining target worker` followed by a newline. The signal
frontend keeps its existing sanitized text response. No placement-specific JSON
or `Retry-After` mapping is added. `worker_draining` is placement-only and cannot
be returned by the Control route. See [worker shutdown](deploy.md#worker-shutdown).

## Routed agent Control

The authenticated `relais-signal` frontend accepts:

```text
POST /calls/{id}/agent/control
Content-Type: application/json
Authorization: Bearer <existing deployment token>
{"id":"press-1","sequence":1,"name":"ptt.start","data":"AP8="}
```

`data` is optional base64 binary data, at most 1 KiB decoded. IDs and names are
nonempty UTF-8, at most 128 bytes. New messages use contiguous per-call sequences
starting at 1 and unique IDs. Retries preserve the whole message across moves,
takeovers and lost responses. No query parameters or private target are accepted.

- **202**: locally accepted callback/state/receipt; crash loss is possible.
- **200**: an acknowledged checkpoint records acceptance.
- Both return `{id,sequence,event_id,checkpointed}`; only `checkpointed` changes
  when the same retained receipt becomes durable.
- **409**, with a typed JSON `code`: `control_conflict` (retained ID/sequence
  collision), `control_stale` (durably accepted and compacted sequence; stop retrying your original message), `control_order` (future
  sequence), `control_invalid`, `control_unsupported` (legacy agent or insufficient registration limits),
  `agent_capacity`, or an existing route/store/uncertain outcome.
- **400**: malformed JSON or refused query; **401**: existing bearer auth failure;
  **413**: frontend request bound; **502**: uncertain upstream transport failure.

The trusted control endpoint has the same call path. It resolves live store
ownership under the move/takeover lock and forwards to the owning worker's private
`POST /sessions/{id}/agent/control`. Never expose private worker/control APIs.
A planned move carries the exact accepted state and dedup window. A crash can
redeliver a 202-only message on the new owner with the same EventID. Checkpointed
old prefixes compact after one newer sequence position; late duplicates then
return `control_stale`. Since sequences are contiguous and only checkpointed
prefixes compact, this proves durable acceptance for a retry of your own message:
stop retrying even though its detailed receipt has expired. Control receipts use
fixed-size digests and a separate measured sub-budget (at most one third of host
pending metadata; two unacknowledged records at default limits). A full budget
returns retryable `agent_capacity` before consuming the sequence and preserves
timer/task refusal headroom. Only actual held receipt bytes count toward other
event admission; Control-bearing snapshots use compact versioned task refusals.
Insufficient registration limits return definite `control_unsupported` instead of
retryable capacity. The decoded 1 KiB data also counts by its real encoded size.
Before Started is accepted, retryable `control_not_ready` refuses admission.
After quarantine and successful Restore, a Control Handle error/deadline outside
Save returns retryable `control_rejected`, consumes no sequence and keeps the
call alive. Save/Restore and invalid-effect failures remain terminal.
Move/Drain wait a bounded time for Control with operator priority; each Control
route hold is capped at 500 ms and takeover may cancel it. Routing/transport
uncertainty still requires an identical retry. Malformed JSON, unknown fields,
invalid base64 and wrong types return definite 400 `control_invalid`.
See [the agent guide](build-an-agent.md#routed-control) for pending byte accounting,
retry rules, and the unchanged deployment/authentication limits.


Warm and cold creates return a `Relais-Request-ID` and an absolute RFC 3339
`Relais-Retry-Deadline`. Most clients can simply POST their offer.

To recover if the entire first response is lost, add `prepare=true` to the
authenticated POST query. Its 204 response gives you the ID and deadline
before any reservation, activation or call. Each signaling process holds up to
1,024 unused prepared IDs. When full, it refuses a new preparation with
503 `at_capacity`, `Retry-After: 1`, and no request ID or retry deadline.

Remove the preparation parameter and send the ID with the offer to create the
call. Its first use can receive a definite startup or capacity refusal. After
signaling restarts, if control is unreachable and activation cannot read the
create journal, even an unused prepared ID can return `pending` until it expires.
Signaling checks the ID binding using a separate key derived with the label
`relais create-id v1`. Control checks the stored request binding before it can
disclose a result or dispatch a worker.

### Cold call fallback

Retry an uncertain create with the same bearer credential, exact SDP bytes, worker selection and
requested capabilities. The request ID also binds `Relais-Cold-Carrier: off`,
which asks control to wait for a ready deployment relay. An eligible cold
call requests both `Relais-Relay-Change: true` and
`Relais-Media-Progress: true` and offers a public IPv4 UDP candidate.
If the carrier cannot nominate a pair in its 4 s budget, the call ends.
The event stream delivers the saved terminal reason to late subscribers
during the terminal receipt retention window.

```text
event: ended
data: {"reason":"cold_path_unreachable"}
```

Close the ended peer connection. For this reason, make one new `POST /calls`
with a fresh offer and `Relais-Cold-Carrier: off`. Omit `Relais-Request-ID`
so signaling issues a new ID, or prepare a fresh ID for that exact request.
Use the new call's Location and answer. A replay with the original ID and
original parameters returns the original create outcome. Changing the carrier
header on the original ID returns 409 `create_conflict`. Other terminal reasons
end the call without this automatic fallback.

After the one-minute retry window, 409 `create_expired` means the outcome may
be unknown. Each HTTP attempt has a single ten-second deadline. On `pending`,
retain the ID and retry with bounded backoff. On an initial `startup_unavailable`,
activation could not dispatch the call. Retry it in the same way. A deployment whose
[media host is off](dev/session-store.md#media-host-that-can-be-off) answers
with these codes while the host boots. Repeat the create with the same ID until
the retry deadline, and do not replace the ID because time passed. A completed retry returns the original
status, Location, content type, answer and negotiated headers. If capability
persistence failed and control ended the call, the retry returns that failure.

| Class | Keyed call creation | Other codes | Client action |
| --- | --- | --- | --- |
| retryable | `startup_unavailable`, `pending`, `create_pending`, `carrier_unavailable` | `worker_link_unavailable`, `worker_command_not_sent`, `stale_tenure`, `agent_backpressure`, `agent_capacity`, `barrier_timeout`, `canceled`, `checkpoint_clock`, `closed`, `control_not_ready`, `control_rejected`, `deadline`, `export_not_flushed`, `held`, `hold_expired`, `hold_limit`, `lease_lost`, `move_in_progress`, `no_target`, `at_capacity`, `not_established`, `replay_in_progress`, `replay_not_ready`, `replay_target_changed`, `session_exists`, `stale_move`, `transient`, `unknown_session` | Retry the identical message with bounded backoff and a deadline. |
| definite | `control_admission_required`, `create_absent`, `create_capacity`, `create_conflict`, `create_expired`, `create_failed` | `carrier_checked`, `relay_switched`, `relay_change_rolled_back`, `restart_mismatch`, `relay_unsupported`, `relay_conflict`, `move_budget`, `agent_incompatible`, `agent_oversize`, `agent_restore`, `agent_save`, `agent_version`, `buffer_disabled`, `bridge_revoked`, `control_conflict`, `control_invalid`, `control_order`, `control_stale`, `control_unsupported`, `ended`, `export_incompatible`, `not_found`, `sequence_budget`, `srtcp_exhausted`, `dtls_exhausted`, `unknown_call`, `unsupported_offer` | Stop automatic retries; resolve ordering, registration, limits or call state. For control_stale, acceptance is durable. bridge_revoked requires a replacement generation; pending activation uses retryable export_not_flushed. |
| uncertain | — | `internal`, `uncertain` | Acceptance is unknown; retry the identical message. Internal is exposed as uncertain. |

For a worker `create_pending` result, signaling returns public `pending`
and the request ID. A worker `create_capacity` refusal is retained for that
key. Back off and omit the request ID to start a new attempt. For `create_expired`, stop automatic
retries. The call may exist even though its answer is unavailable.

`stale_move` means the relay refused a call route move because a newer move
already applied to the call; the call stays where the newer move put it. Route
moves are ordered only by a non-zero lease epoch. A move from a released
control plane carries epoch zero and is applied unordered.

`control_order` is retryable while an earlier sequence from this controller is
unconfirmed (neither a checkpointed 200 nor `control_stale`). A takeover can
lose a 202-only start/stop pair and receive the stop retry first. Retry both
identical messages until the gap closes. With no earlier unconfirmed message,
`control_order` is definite. After a 202, allow at least the 30 s outage budget
plus an acknowledgement margin (the demo allows 45 s). If all responses were
nonaccepting `agent_capacity`, `control_not_ready`, `control_rejected`, or
`agent_backpressure` refusals, the demo reports "not accepted" and reuses the
sequence. Any uncertain response prevents that reuse.


`move_budget` is definite for Control: exceeding move-memory admission fails
closed under the existing host contract. `agent_incompatible` is definite because the registration, state or callback effects need a software
or operator fix; replaying the same message does not repair them. `closed` means
retry on the live route. Unknown/missing codes are uncertain on every status,
including 409. Only a non-envelope 400 (private JSON decoding failure) becomes
`control_invalid`; an unfamiliar JSON error envelope remains uncertain.
