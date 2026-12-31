# ADR 0018: TURN cold carrier

Status: **Accepted** 2026-12-12 by the project lead (proposed 2026-12-12).
Acceptance of this ADR is pending. Part of [#684](https://github.com/relaishq/relais/issues/684)
and [#683](https://github.com/relaishq/relais/issues/683).

## Decision

A caller can start a call while the deployment's media host boots. A short-lived
function worker answers through one TURN allocation dedicated to that call (the
**carrier**). The worker terminates DTLS and SRTP. TURN receives no DTLS/SRTP key material.
The provider can observe peer addresses, timing, packet sizes and clear headers.

| Phase | Media path and transition |
| --- | --- |
| Cold admission | Caller ↔ TURN ↔ function worker. The carrier slot `turn:<call>` is private to this assignment. It never joins the relay set and is never a placement target. |
| Deployment relay (R1) joins | When the function worker and R1 acknowledge their route, control requests an ICE restart on the same peer connection. The worker keeps its lease epoch, DTLS association and SRTP state. It retains the TURN allocation for rollback. |
| R1 confirmed | After a fenced switch commit and durable caller confirmation for every required media track, wait the configurable release grace (500 ms in the spike), cut off the carrier, release it and persist the acknowledgement. Then use R1's normal planned move to transfer the call to a worker on the media host. |

The function serves only this cold phase. A snapshot cannot restore its live
allocation. While on the carrier, a worker crash ends the call with a typed
outcome. Control permits neither a planned move nor crash takeover on TURN.
If R1 never becomes ready, end with a typed reason 60 s before the function's
maximum lifetime. After release, ordinary worker takeover and relay-loss rules
apply. With a single relay, losing that host can still end the call.

## Caller and admission

1. Start the media host on wake. Prefer an eligible worker on a ready relay.
   Otherwise, carrier admission requires mutation-ready control, a configured
   provider, a link-ready cold worker or launcher, and an eligible offer. The
   ordinary worker/relay readiness check still governs ordinary placement.
   Agent-v2 sessions keep the same agent during the ICE restart and rollback.
   The planned move after TURN release transfers the exact agent state, including
   buffered input. In split checkpoints, the relay path and current ICE
   credentials live in the mutable transport component (version 12). The
   immutable setup, working state and conversation history keep their v10
   component formats. A single-blob agent snapshot with a relay path uses
   version 12. Workers must support these formats before taking such calls.
2. The caller configures STUN-only ICE servers. Send the offer 100 ms after
   the first server-reflexive candidate, or at 1 s, whichever comes first.
   To qualify for the carrier, the offer must contain a usable public IPv4 UDP candidate.
   The usable candidates may name at most 8 distinct addresses, because each address needs a permission.
3. The worker classifies the offered candidates. It creates one TURN permission
   per eligible IP and keeps distinct IP/port pairs in the ICE checklist. Empty,
   mDNS-only and IPv6-only offers use host-wait. A changed peer port can be
   discovered on a permitted IP. A different public IP can prevent nomination.
4. The caller requests `Relais-Relay-Change: true` and
   `Relais-Media-Progress: true` and checks that both are echoed. Only callers
   that can report fresh decoded output for every required MID (media track
   identifier) qualify. This is ADR 0016's A mode. A delivery-only caller uses
   host-wait. The caller can also request host-wait on a cold create with
   `Relais-Cold-Carrier: off`.
5. Key the function launch to the wake reservation. Control lists the name
   for one call before invoking the function. Each invocation generates its
   own process nonce. Mint the worker's short-lived
   credential in parallel and deliver it in memory over the authenticated
   command link. A duplicate function from an uncertain invoke exits without
   allocating. A launch or mint failure uses host-wait, and so does a worker
   that gets no TURN allocation. The worker asks from up to three local ports,
   500 ms each for the first two and 2 s in all: a TURN service can ignore one
   port and answer the next. An allocation that the service makes after the worker
   left its port stays unused until its lifetime ends. Persist the lease,
   assignment, accepted mode and carrier record before handing the answer to
   signaling.
6. Start the nomination budget at that handoff. Initially allow 4 s, subject
   to browser and real-network measurement. If the carrier never nominates,
   release the allocation and persist the typed end `cold_path_unreachable`.
   A caller opening `GET /calls/{id}/events` late still receives it. Replaying
   the original create with the same `Relais-Request-ID` returns the original
   outcome. For fallback, send a **new create** with a **new request ID** and
   `Relais-Cold-Carrier: off`. Include this flag in the wake-request digest.

Keep the provider minting secret with authorized ingress control/activation.
Signal and the media host have no access. Keep the account token operator-only.
Both providers require standalone Redis. For a fixed worker, select its listed
dial-out name with `-cold-carrier-worker`.

- For static TURN, set `-cold-carrier-server` to its UDP4 address and
  `RELAIS_TURN_SHARED_SECRET` in the control environment. The credential lasts 30 min.
- For Cloudflare, set `-cold-carrier-provider=cloudflare`, supply
  `CF_TURN_KEY_ID` and `CF_TURN_API_TOKEN` in the control environment, and set
  `-cold-carrier-max-lifetime` to the deployment's enforced upper bound on worker
  lifetime. Control requests a TTL of at least 30 min and at least that bound
  plus the 1 min create retry window. The worker uses the UDP endpoint on port 3478.

For the local function runtime, pass `-cold-carrier-process` the absolute path
of the built `relais-worker` and set `-cold-carrier-worker` to a name prefix
(up to 31 characters). Configure the wake generation's service to start the
media host asynchronously. For example, give the systemd control template a
`Wants=` dependency on the media-host service and allow both services to start
together. The activation driver queues the generation with `--no-block`.
Once control holds its lease it can invoke the function while the host boots.

Each cold call has its own function worker. `-cold-carrier-max-calls` limits how
many run at once (default and maximum 64). Control counts the registered function
workers, also those that an earlier control process started, and the launches in
progress. A call over the limit uses host-wait. The limit guards resources, not
safety. For a short time after control restarts, more calls than the limit can
run. Control does not count a function whose first link was not finished before
the restart, or whose first link after the restart broke, until it links again.
Such a function can still take its own call.

If the TURN server refuses the credential or does not answer, the caller waits for
the media host with the same request ID, and control does not try the carrier again
for that request. The worker logs `session create failed reason=carrier` after a
refusal, or `reason=carrier_timeout` without an answer. Control logs
`cold call has no carrier and waits for the media host` with the worker's name.

Set `RELAIS_RELAY_LEG` and `RELAIS_RELAY_MEDIA` to the deployment relay's UDP
endpoints in the local control environment. Use port zero for the worker's
local bind so simultaneous functions have distinct sockets. The child is a
dial-out worker with control's store profile, the invocation's
`-function-started-at` and the matching `-function-lifetime`. It receives
the worker credential and store settings. It runs the echo agent unless
[an agent is set](#agents-on-the-function-worker). Control delivers the minted TURN
credential only when dispatching the admitted create.

#### Function workers as systemd units

**Added 2026-12-30 (#936).** With `-cold-carrier-process` the function is a child
of control. On a host with systemd, a crash of control then also ends each live
cold call, the function has control's user, and it uses control's memory limit.
There, pass `-cold-carrier-unit=relais-function@` instead. Control then runs
`systemctl start --no-block relais-function@NAME.service` with a limit of 2 s and only
`LC_ALL=C` in its environment. The two flags exclude each other. `-cold-carrier-arg` and
`-cold-carrier-env` have no effect on a unit, so control refuses them with it.

Install these files on control's host:

| File | Purpose |
| --- | --- |
| [`relais-function@.service`](../../deploy/local/relais-function@.service) | One function worker, with its own user and limits |
| [`system-relaisfunction.slice`](../../deploy/local/system-relaisfunction.slice) | The CPU weight and memory limit of all function workers together |
| [`relais-function.rules`](../../deploy/local/relais-function.rules) | polkit rule for `/etc/polkit-1/rules.d`. Control's user `relais-control` may start instances for `-cold-carrier-worker=function`, and nothing else |

The unit owns the settings. Put these in `/etc/relais/function.conf`, with mode
0600: the Redis settings, `RELAIS_SESSIONSTORE_KEY`, `RELAIS_WORKER_CREDENTIAL`,
`RELAIS_CONTROL_URL`, `RELAIS_RELAY_LEG`, `RELAIS_RELAY_MEDIA`, and
`RELAIS_WORKER_MEDIA` with port zero if loopback does not reach the TURN server.
`RELAIS_FUNCTION_FLAGS` takes the agent's flags, and a model key is one more variable.
Give control's own settings file mode 0600 too. Never put the TURN provider's secret
in `function.conf`.

Control passes only the name. The function therefore counts its lifetime from the
start of its process, and it reports that age, so control's limits and the function's
own deadline use the same start. systemd can start the process late: the
[launch budget](#agents-on-the-function-worker) limits its first link, not its start.
The unit's `-function-lifetime` must equal `-cold-carrier-max-lifetime`: control cannot
see a difference. `RuntimeMaxSec` is 30 s longer and only stops a process that hangs.

| Event | Result |
| --- | --- |
| systemd refuses the start (`systemctl` exits with 3 to 6, or cannot run) | The caller waits for the media host, and the call leaves the limit at once |
| The start has no clear answer | One retry with the same name, then a wait for the link until the launch budget ends. The call counts in the limit until then. A missing polkit rule usually ends here: `systemctl` exits with 1, "interactive authentication required" |
| The unit exits before its link | The same wait. The call leaves the limit when the launch budget ends |
| The instance already runs | systemd does nothing |
| The unit starts after an idle commit | It holds nothing in the store. It tries to reach control until its own lifetime ends, or until the next control answers `function_gone` |
| Control is killed | The unit and its call continue, and the function links to the next control |

Control logs `function unit start failed` with the reason. A function that exits
early has it in its own journal. The `systemd idle stop` job makes one cold call with
these files, kills control during it and requires a clean end of the unit.
`TestFunctionUnitStart` covers the answers of `systemctl`.

#### Agents on the function worker

**Added 2026-12-30 (#933).** The function worker runs the same agent as the media
host. With a [unit](#function-workers-as-systemd-units), its settings are in the
unit. Otherwise the operator states them on control, which passes them on without
reading them:

- `-cold-carrier-arg` is one `relais-worker` flag, such as
  `-cold-carrier-arg=-agent=demo`. Repeat it for each flag. Control's own flags
  come after these and win. Other users of the host can read a command line.
- `-cold-carrier-env` is the **name** of one variable in control's environment,
  such as `OPENAI_API_KEY`. The function also gets that variable. Control refuses
  to start if the variable is not set, or if an entry holds a value; the error
  does not repeat the entry. The function never gets the TURN provider's secrets.

A worker reports its agent as a name and a digest: the agent's name, task kinds,
limits, split checkpoints, the snapshot and move budgets, and the build. A program
built from a clean module version is known by its package path and version. Any other build,
such as `(devel)` or one with local changes, is known by the SHA-256 of its executable,
so both workers then need the same file. The comparison covers the agent, its settings
and the build. It does not show that a provider key works, or that the two workers
have the same key.

Control stores the agent of each media host with the host's process, because the hosts
are off at a cold call and control itself can be new. It takes both from the status
that admits the process, so `-cold-carrier-worker` needs `-scale-to-zero-store`.
Before it creates the session on the carrier, it compares the two agents. If they
differ, or if no host has reported an agent and the function's agent is not echo, the
function ends and the caller waits for the media host. Control logs
`cold call waits for the media host` with both agents. So the first call after an
installation or an agent change waits for the host.

The comparison skips a host under an operator's drain (`POST /workers/{name}/drain`),
which takes no calls. A host that is gone for good but was not drained keeps its record,
and its old agent can make each cold call wait. Drain it. A restart of the worker or
of control does not end the drain; see
[how a draining mark ends](../deploy.md#how-a-draining-mark-ends).

The move of the released call makes the same comparison with the running host. With no
host for the agent, or if the host refuses the call, the function keeps the call and
control tries again after 1 to 8 seconds.

| Agent | On the function worker |
| --- | --- |
| Echo, and Go agents on `pkg/workerapp`, such as `examples/voice-agent` | Yes |
| Remote or Python agent (`-bridge-url`) | No. Its runner dials the worker at a fixed loopback address. The worker refuses to start. |
| Realtime model bridge (ADR 0021) | No. A silent model sends no audio, and the change to the relay needs audio to confirm. The worker refuses to start. |

A Go agent can be silent when the call changes to the relay. The worker then sends
Opus silence until the carrier has its cutoff (ADR 0016).

Control derives the name suffix from the generation, request ID and attempt.
The invoke, its single retry after an uncertain reply, and the wait for a link
share one launch budget: 10 s from attempt start, or less if the deadline of the
request that launched the function is earlier. Control answers a later first link
with `function_gone`. If an earlier request made the wake reservation, it can end
before that budget. A function that links in between has no call and ends after
about 60 s. The retry keeps the name and lifetime.
The first signed link binds the process nonce. A second process receives a terminal
`function_gone` welcome and exits before allocation. A reconnect of the winner
uses the stored identity. Control and dial-out workers must use worker link v8
for this profile. Each fresh reservation gets its own name. General
dynamic worker discovery can stay disabled. A definite launch failure leaves
the receipt available for host placement. The local TURN allocation tests are
`TestFunctionLauncherAmbiguousInvoke` and `TestFunctionLauncherFailureWaitsForHost`.

With a function launcher, ordinary placement and handover exclude names formed
from the configured prefix and the 32-character lowercase hex reservation suffix.
Other carrier-capable dial-out workers can serve as ordinary hosts once their
relay routes are ready.

Control ends a function worker when its one request can no longer use it:

- The create row of that request has a final outcome, on the function or on a
  host. A live call keeps its function until the call ends or moves to a host.
- Or the request key has expired, 60 s after the function started. This covers a
  function whose credential mint failed.

The control that launched the function also waits until the launch budget is
over. After a restart, control does not know that budget and does not wait for it:
a repeated request gets the result of its final create row, not the function.

Control checks every 1.5 s at most. It keeps the worker while a lease,
reservation, create, unfinished create row, unresolved create receipt, move or
control intent names it, or while the worker reports a session. A read that fails also keeps it. Placement and
retirement claim the worker under one lock, and control reads this evidence again
after it has the claim. A create that comes at the same moment therefore either
keeps the worker or does not use it.

Control then deletes the registration and closes the command link. The next link
gets the `function_gone` welcome, and a worker process without a session exits.
If a control stops before the deletion, the next control repeats the check. The
function lifetime remains the last limit: `CarrierMaxLifetime` from invocation
start. A fixed worker named by `-cold-carrier-worker` is never ended. A function
from before this rule loses its registration, but its process runs until its
lifetime ends. `TestFunctionRetires*` and `TestFunctionRetirement*` cover these
rules, and `TestCarrierCallsStartAndStopMediaHost` covers the idle stop.

Configure the deployment relay as one named control slot, for example
`-relay r1=http://relay:7006`. Give the relay matching `-relay-lease r1`
and `-relay-slot r1` flags. The carrier worker binds its observed route
before control enrolls the R1 leg. Control's `-cold-carrier-pre-switch`,
`-cold-carrier-change-limit` and `-cold-carrier-release-grace` default to
3 s, 5 s and 500 ms. Set `-cold-carrier-max-lifetime` to the function limit.
Static TURN defaults to 15 min. Control refuses any other value of 70 s or less at
startup, because a cold call needs more than 60 s before the limit plus a 10 s
first-call budget. When a fixed worker has no more time left than that, it does not
take the call. Control logs a warning that names the worker, and the call gets the
result of ordinary placement. A function that starts the worker after
invocation passes the invocation start to the worker with `-function-started-at`
(RFC 3339). Otherwise the worker measures from startup. At the function
limit minus 60 s, a call still waiting for R1 ends with the durable reason
`cold_carrier_function_limit`.

Control reserves the 60 s margin and the 10 s first-call request budget before
placing a new call. It measures the remaining time from the age reported in the
authenticated worker hello. A function with less time sends new calls to
host-wait. Joining R1 makes the function eligible to hand over its existing call.
Ordinary placement still requires a media-host worker.

At a terminal deadline, control saves the reason and releases the original
session lease even if the end command fails. With the store reachable, the
worker fences itself and closes the allocation on its next renewal (default
1 s interval and a 2 s store-operation timeout). Closing sends a TURN Refresh
with zero lifetime. If that packet is lost, the provider expires the allocation
at the end of its last granted lifetime (10 minutes by default on local Pion
TURN). A store partition delays observation of lease loss until connectivity
returns or the function exits. The terminal record alone cannot prove when the
provider deleted the allocation.

A live allocation needs the issued credential to renew its peer permissions.
Release on call end, abandon or shutdown. TURN Refresh can renew
the default 600 s allocation lifetime. Credential expiry and the function's
maximum lifetime backstop cleanup. Select a provider whose terms permit the
workload. Confirm web voice-agent use before choosing a production default.
Exclude telecom and PSTN traffic through any provider whose terms forbid it.

## ICE and the media send fence

The worker's bridge owns the allocation across ICE generations. On the carrier,
the worker runs full ICE, initially controlled. The answer omits `a=ice-lite`
and advertises one genuine `typ relay` candidate with the related address from
Allocate. Check up to four ordinary pairs in priority order at 50 ms pacing.
Support triggered checks, retransmissions, transaction and tuple matching,
peer-reflexive discovery, valid pairs and role conflict in either direction.
An authenticated early USE-CANDIDATE triggers an outbound check. Nomination
waits for successful validation of that pair.

On the selected carrier pair, send a fresh authenticated STUN Binding request
every 4–6 s. Only an authenticated success to a live worker transaction on the
same generation, leg and peer renews the 30 s send deadline. Stop sending media
when it expires, even if the caller's checks still arrive and receive answers.
This applies to the old carrier while the R1 restart is pending. Sending the
worker's checks also maintains the TURN peer permission.

The worker answers the caller's restart onto R1 with ICE-lite. A rollback starts full ICE again
on the **same allocation**, at a higher generation with fresh credentials,
transactions, checklist, nomination and consent. Retire outstanding old
transactions. Creating a new allocation on restart would lose the rollback
address that the caller can already reach.

Both legs feed the worker's single ordered packet reader so R1's drain barrier
remains ordered with media. The worker sends application data on one path.
Each worker-to-bridge datagram carries a random 16-byte generation token.
Under the session lock, check the token, exact peer tuple, current path,
cutoff and send consent through the final TURN write. Bound and join
outstanding writes before acknowledging cutoff. Finish cutoff before export.
This also fences queued packets after a rollback or reuse of a local port.

## Owner ID and relay routes

Every worker's **owner ID** combines its name and ADR 0015 §4's worker
instance ID (the random nonce for that worker process). Reconnecting to
control preserves the ID for that process. Inbound and dial-out workers use
one lease format for claims, renewals and transfers. The per-worker index,
heartbeats and death detection use the same owner ID. Planned moves work in
both directions between the two modes on an authorized relay route.

| Worker mode | How control authorizes the route at each relay |
| --- | --- |
| Inbound | The owner ID uses the configured worker name and its instance ID. Control registers the worker's observed private address through the fenced private `POST /workers/inbound`. This endpoint accepts only inbound owner IDs. The general `POST /workers` requires a bound leg token. |
| Dial-out | The signed hello authenticates the worker name and instance ID. Control can welcome the worker without a leg token for its reserved carrier call. To install a relay route, the relay also requires the `ExpectWorker` leg token bound to this owner, worker instance ID, current control authority epoch and observed IP/port. That tuple can differ from the worker's local socket address. |

In both modes, require the expected relay instance and epoch. Fence install
and delete by owner ID, control authority epoch and relay instance/epoch.
An identical install retry
returns 204. Reject stale requests and a tuple already bound to another owner.
If a live owner appears at a second tuple on that relay, use the existing
drain/refusal rule. After relay restart, require fresh route evidence before forwarding or
restoring flows. Use this mapping for owner lookup, reverse media admission,
holds and replay. This is the identity half of [#554](https://github.com/relaishq/relais/issues/554).
Migration of the old record format is out of scope because there are no users.

## Durable carrier record and control recovery

Write one record per call in the same fenced update as its lease and assignment,
before returning the cold answer. Record the call ID, owner ID, lease epoch,
worker instance ID, allocation nonce, carrier slot ID, public and private
endpoints, slot epoch, attempt generation, absolute store-clock pre-switch and
outer deadlines, release status and release-after time. ADR 0016 owns the
durable switch, per-MID A evidence and its store-clock bound.

Every carrier update compares control tenure, owner lease, assignment, generation
and the previous record in one compare-and-set. Keep the Redis record in the
session's `{sess:ID}` hash slot and enforce current control authority as for
other control-fenced writes. Redis Cluster fencing still needs implementation
and testing. On reconnect the worker reports its carrier inventory over the
authenticated link. Reconcile that inventory with the record and read back
uncertain writes before acting.

| Durable state at control restart | Successor action |
| --- | --- |
| TURN current, R1 pending | Fence and read back the abort, consume the pending generation, then confirm a higher generation on the original allocation even if the caller kept its old pair. If the switch won, reconcile the committed state below. |
| R1 committed, full A missing | Honor the saved A bound. If A expires, roll back to the retained allocation at a higher generation. |
| R1 committed with durable A, release intent unwritten | Derive the release intent from the confirmation, observe the release-after grace, cut off and release, then persist the worker's ACK. |
| Worker released the allocation, ACK lost | Redeliver the identical release and persist its idempotent ACK. |
| Owner or allocation confirmed gone (unmeasured) | Persist a typed end if the call still uses the carrier. If already on R1, mark the carrier released and apply ordinary R1 recovery to the call. |

Bind release and ACK to the call, owner tenure, allocation and generation.
A delayed release or ACK for R1 generation 1 cannot retire an allocation
reused by TURN generation 2.

## TURN-origin change bounds

For A-mode changes **starting on a carrier slot only**, measure two configurable
bounds from publication of the planned change event. At 3 s, if the generation
is unswitched and the worker has seen no authenticated check for that pending
generation, request a fenced abort and read back the result. Serialize switch
and abort under the worker's session lock. An authenticated pending check
allows nomination to continue up to the 5 s outer deadline. After commit,
ADR 0016's saved 3 s A bound is clipped to that outer deadline. Restart of
control never resets these stored times.

The 5 s ends the original attempt. Rollback and fresh confirmation take time
on top of it. Preserve ADR 0016's single 15 s recovery episode. A failed
rollback can take about 20 s from the original event to a decision, longer
with uncertain store writes. This case is unmeasured. Retry R1 with backoff
only after confirming the carrier healthy again. Ordinary relay-origin changes
keep their existing deadlines. The owner will choose production bounds after
Chrome and real-network trials measure healthy false aborts and per-track gaps,
including silent and paused tracks.

## Local spike evidence

Source: **local Pion loopback spike, 2026-12**. The advisory Chrome job runs
the tagged cold-call prototype and the carrier-to-R1 change and rollback
trials. Its per-call browser observations are recorded separately from the
Pion results in this table. See the [Chrome fixture and artifacts](../dev/netns-topology.md#chrome-carrier-change-and-rollback).

The spike used loopback UDP4 and a local TURN server. Its change reporter
used decrypted packet progress as a proxy for A. Change and rollback times
below start just before publication of the original change event.

| Spike observation | Result |
| --- | --- |
| Cold media and directional consent | A 61.5 s call returned 3,050 audio and 2,027 video packets, decoded 61 VP8 keyframes and recorded zero decryption failures. With replies to worker checks suppressed, the peer saw the last worker media at +29.995 s from the last authenticated success despite 14 incoming caller checks. |
| Clean change to R1 | 20/20 calls confirmed in 1.21 s. Per-call maximum packet-gap p95 was 32/39 ms (audio/video), against a same-call baseline of 32/42 ms. |
| Impaired change | Under independently seeded 2% loss and 0–50 ms delay in each media-path direction, 20/20 confirmed in 1.22–1.48 s. There were zero false aborts in this sample. Packet-gap p95 was 171/231 ms. |
| Retained allocation | Dropped R1 checks, dropped return media and a delayed answer with missing A led to confirmed rollback at 6.021, 6.031 and 8.031 s respectively. The largest track gap was 5.067 s. A healthy but late nomination committed at 3.315 s and confirmed on R1 at 4.420 s. |
| Control and route fencing | The first four recovery-table cuts used a surviving worker and the memory store, with one allocation per call. The TURN tap observed zero old sends after cutoff, including 22 stale replays on a reused port. The signed command-link experiment enrolled an exact-match route and refused a translated port. |

## Alternatives considered

- Labeling the allocated address as a host candidate let a Pion caller nominate
  it on loopback. TURN Allocate produces a relay candidate, so the worker must
  advertise it as such and run full ICE on that path.
- Calling `pion/ice` v4.4.2's `Restart` in the spike dropped the only
  allocation. That version exposes no public API to inject a retained
  allocation into a new agent. A worker-owned bridge keeps the address live
  while each generation starts fresh ICE state.
- A new agent and allocation per generation would require the caller to reach
  a new address during rollback. Revisit that fallback only if Chrome cannot
  use the retained-allocation design.

## Deferred

| Work | Decision or evidence needed |
| --- | --- |
| Live NAT route replacement | Keep the existing drain/refusal behavior on rebinding. Translated owner-ID routing still needs proof. |
| Carrier crash takeover and function-to-function moves | A checkpoint cannot recreate the allocation. The first version ends the call on owner loss or at the function cutoff if R1 never readies. |
| IPv6 and TURN over TCP/TLS | Start with UDP4. IPv6-only and UDP-blocked callers use host-wait. Qualify other transports separately. |
| Keeping the old pair active until the new pair works | Measure Chrome during change and rollback before optimizing. Browser trials on real networks must also measure false aborts and rendered silence. |
| Additional TURN providers and telecom use | Qualify providers as needed. SIP/PSTN requires a provider whose terms permit that workload. |
| Placement during a retirement lease | Defer this optimization to the host-retirement work in [#609](https://github.com/relaishq/relais/issues/609). |
| Failure and long-idle trials | Rehearse store, worker and host loss on the carrier. Measure provider behavior, function launch and the full cold-call path after 24 hours and seven days idle. [#616](https://github.com/relaishq/relais/issues/616) |

## Consequences

An eligible caller can receive media while the host boots. It must support
the event stream, restart and per-track decode reports, and handle a fresh
create if initial nomination fails. Operators need a permitted TURN service,
worker UDP egress and credential delivery while the host is stopped.

Control must reconcile carrier inventory, lease, confirmation and release
after restart. The worker keeps the allocation and its consent checks alive
while the carrier is selected, then completes cutoff before export. The probe
covered four control-restart cuts with a live worker and an in-memory store.
Redis recovery, Chrome decode and the end-to-end cloud path await qualification
under [#683](https://github.com/relaishq/relais/issues/683).
