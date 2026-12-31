# Redis session store

For the ownership contract and implementation details, see
[`Store`](../../pkg/sessionstore/owners.go) and
[`Redis`, `RedisOptions`, and `TransientError`](../../pkg/sessionstore/redis.go).
The store owns its client; close it after the workers, control plane and relay.

## Configuration

```go
store, err := sessionstore.NewRedis(ctx,
    storage.RedisConfig{Addr: "127.0.0.1:PORT", Prefix: "deployment:"},
    key, sessionstore.RedisOptions{Retention: 5 * time.Minute, KeyID: 2,
        OldKeys: map[byte][]byte{1: previousKey}, IndexGrace: 5 * time.Minute})
```

Supply a 32-byte master key, or pass nil to read `RELAIS_SESSIONSTORE_KEY`
(standard base64). Generate a key with `openssl rand -base64 32` and keep it
outside source control. Empty addresses are rejected. Every process sharing a
prefix needs the same key ring. For rotation, distribute both keys to every
worker and control process first, then select the new KeyID for encryption.
Retire an old decrypt key only after a complete, current inventory across all
primaries reports zero published references to that ID **and** no old-key
writer or uncertain/draining command can still commit. Lease expiry alone is
not sufficient. Failed or stale inventory is not evidence of zero references. Never reuse a key ID
while ciphertext under its former key remains. Per-session subkeys reduce
fleet-wide nonce usage; operators still need to rotate keys before any single
session approaches the AES-GCM random-nonce usage limit.

Retention defaults to five minutes. Set it longer than the maximum lifetime
of an in-flight command, including stalled connections and failover queues.
Metadata and worker indexes expire, while the single global epoch counter is
retained. Do not reset that counter or reuse a cleared namespace with old
workers or commands still alive. Persistence, eviction and failover durability
belong to the deployment. Control does a [limited check](#store-check-at-control-startup)
of them when it starts.

IndexGrace also defaults to five minutes and must exceed the two-second
transition command limit. Index entries use Redis-clock publication scores;
listing keeps young uncommitted candidates and settles older ones before
pruning. Epoch rejection is a definite non-commit and permits at most three
attempts, each publishing a fresh epoch. Set grace above any deployment-side
queue or delayed-command lifetime too. Post-commit index repairs run in at
most 32 background jobs, each bounded to two seconds; Close drains them. Workers also extend index
expiry once per renewal tick through a non-droppable operation, alongside the
lease renewals, so maintenance saturation cannot hide live calls.

PutState intentionally uses two scripts. The first reserves an ordered sequence
under the lease fence. The client then encrypts with that sequence in GCM's
associated data; the second script atomically checks the fence, rejects older
sequences, and stores the ciphertext. Redis cannot perform the client-side
AES-GCM encryption, and one round trip cannot return the sequence before the
ciphertext is sealed. Combining them would weaken cross-client ordering or
sequence authentication. A failed reservation simply leaves a harmless gap.

Minimum server version: **Redis 5**, whose effects replication permits writes
following `TIME` inside Lua. Integration tests use **Redis 7** for `PEXPIRETIME`
assertions. Session scripts share a hash tag; worker listing uses a pipeline
that Redis Cluster routes by node. Cluster MOVED/ASK/TRYAGAIN/CLUSTERDOWN/BUSY
responses and failed dials (`*net.OpError` with `Op == "dial"`: no connection,
so no command bytes were sent) are classified as definite-not-run. That includes
a dial that times out, although Go's dial timeout also matches
`context.DeadlineExceeded`; each dial attempt is bounded at 500 ms, so it fails
inside the command limit. Writes retry
the cluster kinds at most three times. For MOVED, each of these attempts already
includes one slot-map reload (at most 250 ms) and one repeat. A failed dial instead retries with delays
of 20, 40, 80, 160 and then 200 ms while the two-second command limit leaves
time for the next wait, because the slot-map reload it requests runs in the
background and can outlast three quick refusals. Either may still surface as
transient if routing remains unavailable. TLS handshake failures and errors on
an established connection stay uncertain and are not retried by writes. SDK network
retries stay disabled. Local Redis 7 Cluster tests cover NOSCRIPT reload,
legacy slot migration during a component write (liveness only), and process
SIGKILL takeover. These are not managed-store durability or latency evidence.

Drive `controlplane.Run` with the application lifetime context. It retains and
retries uncertain planned exports as well as crash takeovers; an exact candidate
lease can be adopted, and only settlement proves a transition did not commit.
Redis unavailability can delay a call until recovery or lease expiry.

`GET /status` never waits for a key-inventory scan. It reports
`not_yet_scanned` until a sample is available. Scans run only while
`controlplane.Run` is active and are canceled when that lifetime ends.

## Ownership work visible at restart

### Managed membership transitions

Store script contract 11 and Redis key contract 5 add the bounded deployment
hash `control:{control}:live`. All transitions check the current control lease.

- `controlLeaseLua` writes the keyed dispatch record and an empty
  `pending:<create key>` field together. `wakeLua` does the same for warm
  public and wake-bound dispatch, including the cold wake mark when present.
- A definite worker admission consumes that field and writes
  `live:<decimal epoch>:<sessionID>` with the worker address and port as its
  value. A definite refusal consumes only the pending field. Public signaling
  couples promotion to its durable answer or decision to end the call.
- After the session slot commits a move, takeover or rollback,
  `controlLeaseLua` compares the exact old field and worker before replacing
  them. A multi-hop transfer saves its immediate source in the session intent.
  When the source claim still has pending membership, control first uses its
  create key to promote the exact source under the control lease. Only then
  can transfer remove the key from the session slot. An interrupted intent
  supplies the same binding to rebuild before it settles the candidate.
  A pending candidate, export or relay confirmation retains membership.
- Confirmed End and terminal loss exchange the live field for
  `cleanup:observed:<epoch>:<sessionID>` in `control:{control}:cleanups`.
  The cleanup receipt records its exact tenure, relay targets and pending frame
  deletion. Takeover and relay loss publish the handoff before counting the
  loss. An uncertain handoff retains its source and retries the decision.
  Conditional cleanup and acknowledgment can run in a later term.
- Rebuild loads cleanup and membership under its own lease. It settles
  candidates against session ownership, compares claims by exact tenure and
  reconciles missing or reused IDs. No script includes both slots.

Managed control generates a scoped key for each one-shot dispatch, including
dial-out commands. Retriable requests keep their caller's key. Both use the
existing worker receipt bound to the key, request digest and process instance.
The unkeyed reservation path remains only for protected recovery of old rows.
Managed restart refuses placement on workers without keyed-create support. An
unmanaged embedded plane can still use its legacy admission path. A definite
undispatched decision can remain in the create hash until key expiry to fence
a delayed reservation write. It occupies no membership field.

Before this change a lost one-shot reply followed by worker-side end lost the
cleanup obligation even without ID reuse. The worker index had dropped the
claim and the reservation contained no exact tenure. The keyed receipt survives
End within the worker's retry window. Private HTTP contract 22 allows an
expired lookup to request only the exact tenure while the worker still holds
the receipt. Rebuild uses it to restore membership or hand off exact cleanup.
The signaling answer expires at the original deadline.

If the original instance has retired or reports its receipt absent, control
waits until key expiry plus the configured worker lease TTL and store index
grace (five minutes by default). It then reads the original worker's complete
index and the session-slot intents, including transfer sources and candidates.
New intents retain the existing create key from their source tenure. A blocked
operation with a different key can proceed independently. An older unlabelled
reference that cannot be identified stays protected until its operation settles.
An unreadable index, a possibly related intent, or a matching claim preserves
the reservation. Once the evidence is clear, the fenced journal settlement
releases membership and wake capacity with the typed outcome `not_admitted`.
Expired replay rows can then be pruned. A different process answering pending
is insufficient on its own. Rebuild verifies replacement identity and inventory.

A worker with no registration in this control gives no lookup and no death
observation. An example is a cold function worker that never relinks after a
control restart. Its row, and any wake slot it holds, uses the same window and
index read as a retired instance. A retired or absent instance also gives
positive evidence: the detector declared it dead, or it reports the receipt
absent. An unregistered worker gives none, so its settlement rests on time.

That settlement assumes the following. The worker refuses the key once its own
clock passes expiry. Before it admits, it reads the dispatch row under the
dispatching control lease. It indexes a claim before it commits the claim. The
worker's clock lag, plus any pause between its expiry check and its index
write, plus the lead of the control clock, must stay under the worker lease TTL
plus the index grace (about 5.5 minutes by default). After the window, the
complete index read finds a committed claim, refuses while a recent
uncommitted entry exists, or fences the epoch of an older entry so that its
claim fails. A non-carrier claim has no lease check when it commits. A carrier
claim checks the dispatching control lease when it commits, so it fails after
a control restart. Within one control tenure, that check gives no protection.
A worker that relinks before settlement is observed through its original
receipt, also after key expiry.

Rebuild registers no dial-out worker without a leg address, so ordinary
retirement never sees its saved record, and that record blocks the idle commit.
Control retires such a dynamic record after the ordinary retirement grace with
no link in this tenure. The complete read of the worker's index must find no
claim and no recent uncommitted entry. No control intent or unfinished create
row may name the worker, and no launch for it may be pending. Control holds
the worker's link admission while it deletes the record. A later link joins as a new, empty
worker, as after ordinary retirement. A function worker without a pending
launch is told that its function is gone.

A connected function worker does not wait for that grace. Control retires it when
its request is settled and nothing names it. [ADR 0018](../adr/0018-turn-cold-carrier.md)
lists the checks. The idle proof refuses every registered function worker, so
this retirement comes before the idle proposal.

`TestUnregisteredWakeCreateSettlesAfterAbsenceWindow` and
`TestUnlinkedWorkerRecordRetiresAndRelinks` cover the window, the record
retirement, the idle proof and a later link on both stores.
`TestUnlinkedWorkerRecordKeptWhileStoreNamesWorker`,
`TestUnlinkedRetirementYieldsToConcurrentLink`,
`TestUnlinkedRetirementBeatsConcurrentLink` and
`TestUnlinkedFunctionWorkerIsToldGone` cover the record checks, both link
races and a function worker.
`TestUnregisteredWakeCreateWaitsForYoungIndexEntry` covers a recent uncommitted
entry on Redis. `TestUnregisteredWakeWorkerRelinksAfterKeyExpiry` covers a
relink after key expiry on the memory store.

`RebuildStatus.pending_reservations` counts outstanding create reservations
known to this controller. `unmatched_reservations` counts those whose last
worker-index observation found no matching claim. `settled_reservations`
counts bounded `not_admitted` settlements acknowledged by this controller.
`unmatched_live_members` counts ambiguous rows in the last complete membership
scan. Each retains its live field. Rebuild logs the ambiguity and continues
with the remaining calls.
An attempt whose dispatch record started after key expiry cannot have reached
the worker. Control checks the recorded start and the current time before
sending the command. Rebuild can settle that attempt on the original worker's
expiry response. It does not send another create.

`MaxLiveRecords` bounds pending and live fields together at 4,096. Reservation
also checks that each occupied field can still become one of the 8,192 cleanup
rows. Legacy cleanup writes cannot consume that reserved room. Exhaustion
returns `at_capacity` before the worker command. A blocked cleanup leaves room
for new calls up to those limits.

| Producer | Durable evidence before the effect | How control settles it after restart |
| --- | --- | --- |
| One-shot inbound or dial-out create | Control writes the generated key, digest, worker instance and pending field before dispatch. | A definite reply exchanges pending for live or clears the refusal. A lost reply retains the reservation. Rebuild looks up the original exact receipt. |
| Keyed create, warm public create, cold public create | The keyed dispatch reserves membership. Cold dispatch marks the wake in the same write. | A separate replay row can outlive the call. Public negotiation retains the reservation until the answer or decision to end is durable. |
| Dynamic HTTP registration, dial-out hello and reconnect | First dynamic joins must show an empty inventory. Control journals worker identity and address. Link sequence, death cycle, rebind target and drain records cover replacement and rejoin. | Saved registration permits observation. Control checks current ownership, inventory and rejoin before using the worker. Registration itself grants no session tenure. Fixed discovery and restored registrations can find existing calls. |
| Unmanaged plane or worker without keyed create and receipt lookup | Excluded. Profile startup requires managed restart and checks every existing worker. Later registrations and replacements must also satisfy the check. | A fixed or restored inbound worker reports its admission mode through authenticated status. Dial-out checks the signed hello before accepting the command link. |
| Direct worker signaling and embedded unkeyed create | Excluded. Worker signaling returns HTTP 403. Direct create methods return `ErrControlAdmission` before allocating a session. | No claim or cleanup is created. Send offers and hangups to control. |
| Private worker create, including dial-out commands | An unreserved request is refused. For a new keyed effect the worker checks the current control lease, dispatch record and pending field. It matches the worker instance, target address, relay slot, request binding and offer digest. | A caller-supplied key cannot publish a new session. A repeated valid command uses the original worker receipt. |
| Rebuild and crash takeover | A lost create reply may leave only a pending field. The session intent records the source and its create key. Control promotes that claim before transferring it. | Control verifies the committed tenure before replacing membership. Worker indexes, routes and inventory also discover legacy calls. |
| Move, export, rollback and drain | The deployment drain flag fences placement. The session intent covers export. Before transferring a keyed source, control consumes any pending reservation into live membership. The session slot records the transfer candidate. A planned move does both before the relay holds the caller (see [Planned move store work](#planned-move-store-work)). | An observed transfer replaces the exact old live field. Rebuild settles an interrupted candidate before resume or route repair. |
| Explicit end | A live field and session-slot End intent precede the worker command. | Confirmed End hands membership to exact cleanup. Rebuild settles the source or candidate and preserves an independently reclaimed ID. |
| Relay change and confirmation | Relay assignment, pending generation and confirmation decisions live in the session slot. Recovery episodes also write a proposal intent. Relay loss records a deployment cutoff. | Control restores open episodes and evaluates their durable decisions. A cutoff identifies a relay event, not the complete set of affected calls. |
| Observed worker-side end or ownership expiry | The live field retains the last published tenure when the worker disappears or releases its lease. | Control replaces observed membership with an exact cleanup receipt. Route and frame retries remain independent of later admissions. |

`TestInterruptedEndPreservesReusedID` exercises End recovery on memory and
Redis after another call reuses the ID. `TestReclaimedCallSurvivesEndCleanupAfterRelease`
covers a new claim during route cleanup. End recovery deletes frames when the
cache supports conditional deletion. Other caches retain frames until their TTL
expires, and rebuild can finish. Managed End retains the cleanup row when a relay is unavailable. Legacy End
recovery retains its intent. A public End decision from an earlier version
can contain only the session ID. Control looks up the original keyed receipt
before sending that End to a worker.

### Enable producer coverage

Enable the profile on a **fresh store namespace**. Set `-scale-to-zero-store`
on control and every worker in that namespace. In-place migration of an existing
deployment is unsupported. Embedded control calls `EnableRestart` then `EnableStoreProfile`
before serving, starts `RunManaged`, and waits for the returned channel or a
startup error. Embedded relay-backed workers set `mediaworker.Config.StoreProfile`.
The profile requires exact-tenure relay cleanup and conditional deletion for
each configured frame cache. Control refuses demo and test registration flags.

Control checks configured and restored workers before serving HTTP. A
previously verified registration can retain its recovery identity while down.
On first start, HTTP stays closed while control retries an unavailable fixed
inbound worker. With a cold carrier configured, control serves without that
worker, because its host can still be off. The worker takes no call until its
first authenticated status shows profile coverage. An authenticated status that
lacks profile coverage causes startup to fail. After startup, control logs it
and does not register the worker. Each dial-out process must pass hello on its
first connection and every reconnect. A newly announced HTTP worker must pass
its authenticated inventory check. Use one deployment credential for the pool.

On subsequent starts in the same profile namespace, control can recover a
pending keyed admission or an interrupted transfer with covered source membership.
The startup check enables producer coverage. The idle decision also requires
the other conditions in ADR 0017 §3.

Private HTTP contract 23 adds worker coverage to status and the dispatching
control lease to a reserved create. A refused unreserved private create returns
HTTP 409 with code `control_admission_required`. Worker and control use the same
process instance for dial-out hello and keyed receipts. The verification reads
use the existing deployment slot. Session claims still use the session slot.

`TestStoreProfileControlStartupRefusal`, `TestStoreProfileRefusesUncoveredProducers`
and `TestStoreProfileRefusesUncoveredRestartWork` exercise startup refusal.
`TestStoreProfileExcludesDirectAdmission` and `TestStoreProfileManagedCreate`
exercise the worker boundary and both command transports.
`TestControlRestartAcrossWorkerExport` and `TestControlRestartAcrossRelayConfirmation`
exercise a fresh controller on either side of each operation with an independent
cleanup still owed. `TestRebuildPublishesCommittedTransferMembership` checks the
same cleanup across move, takeover and rollback. `TestTransferredPendingCreateStaysVisible`
checks profile startup with an outstanding create and transfer candidate.

### Read the call peak while control is stopped

In a fresh managed store profile, control sets the UTC reporting window on
its first claim. The `-usage-window` flag takes a fixed duration in whole
milliseconds and defaults to 24 hours. A non-default value requires
`-scale-to-zero-store`. Windows align to the Unix epoch.
Subsequent controllers must use the same configuration.

Store script contract 12 and key contract 6 add
`control:{control}:usage` in the deployment slot. Promoting pending membership
appends an admission fact. Exchanging a live tenure for its cleanup receipt
appends a terminal fact. A move transfers the incarnation to the successor.
The event ID combines the fact kind with the opaque identity of the first
admitted tenure. Each fact also records the sequence, store time, preceding
decision time and window start. Signaling answers and cleanup payloads stay in
their existing journals.

Run `relais-control usage` with the normal Redis address, prefix and TLS
settings. Supply a dedicated reader through `RELAIS_REDIS_USERNAME` and
`RELAIS_REDIS_PASSWORD`. For standalone Redis its ACL needs `+ping +eval_ro
+time +hgetall` and access to the exact prefixed usage key. Cluster readers
also need topology discovery with `+cluster|slots +command`. The command
reads one primary snapshot and its clock, then prints JSON. It can run with
all media and control processes stopped.

Pass `-durable-store` only when every acknowledged write has survived since
the deployment's usage origin. Losing an earlier terminal write can leave a
call counted as active in later windows. The JSON field `origin` gives the
store time when the deployment initialized usage. The reader omits it if the
origin is unknown. The `durability` field is `"operator_asserted"` when the
flag is set and `"unverified"` otherwise. Without the assertion both windows
are incomplete.

Each window includes its start, exclusive end, peak and last covered sequence.
An incomplete peak is JSON `null`. The current window covers decisions through
`observed_at`. If the window configuration is missing, the reader omits both
windows’ unknown start and end times.

When the store clock steps backward between decisions, a window that overlaps
the reversed time span is incomplete. Later windows can be complete once
their start passes the previous clock high. If the facts for a reversal are
missing, the reader uses the retained high to bound the uncertainty.

The store retains the most recent 4,096 decisions in a fixed ring and one
binding per admitted tenure. A full ring overwrites its oldest fact in the
same write. The reader replays from the empty deployment, or walks back from
current membership through a contiguous suffix. A gap that prevents proof
leaves the affected window incomplete. An idle window can report zero after
the last call ends, even across long periods with no store writes.
`TestUsageCountsOnlyCommittedMembershipEdges`, `TestUsageRolloverAndIdleEvidence`,
`TestUsageReadsOrderedFactsAcrossMissingEvidence` and
`TestUsageCommandReadsStoppedDeploymentWithRestrictedACL` exercise these paths.

### Export retained usage on wake

Set `-usage-sink=https://receiver.example/usage` on managed control to
enable delivery. Use HTTPS outside loopback. The receiver cannot authenticate
control yet. Add receiver-side authentication of control before usage feeds billing.
Use one logical receiver per deployment and retain its deduplication state
when changing its address.

Control starts a background pass after local admission opens. Each pass checks
the journal head and delivery receipt on the primary. If the cursor is caught up,
the pass ends there. With pending facts, control reads a full snapshot and
sends up to four sequential JSON POSTs with at most 64 facts per POST. Each
request has a five-second timeout.
When all four batches succeed, control starts the next pass immediately.
After a shorter pass, a failed send, or a failed receipt write, control waits
one minute. Each pass checks admission readiness and resumes
from the stored cursor. Shutdown cancels delivery and its timer. Pending
delivery has no activation route.

A batch includes the deployment's `origin`, the exclusive starting cursor
`after`, the inclusive end `through`, and `durability`. Control's
`-durable-store` flag sets this claim under the same condition as the usage
query. Within the batch, an optional inclusive `gap` precedes ordered
`events`. Each fact's `event` field is its stable ID. The receiver must
persist the facts and gap before returning HTTP 204, deduplicate facts by
event ID within the deployment, and merge overlapping gap ranges on replay.
A gap identifies sequences the store can no longer supply. The receiver treats
a sequence as missing only when it holds no event with that sequence. This
includes replayed gaps that overlap events already accepted by the receiver.
Other responses, including redirects, leave the cursor in place.

At the snapshot's store time, delivery covers the newest 4,096 journal facts
that are less than seven days old. Older evidence in the ring remains available
to the peak calculation. Overwritten or expired unacknowledged sequences
produce an exact gap, including when every fact has expired. Control advances
the cursor across that gap only when the receiver acknowledges the batch.
Store script 14 and key contract 8 add one bounded receipt field in the
deployment usage hash. Reporting consumes no wake, create, membership,
cleanup, or session lease slots.

The offline usage query includes `delivery.acknowledged`,
`oldest_retained` (zero if none), the next `pending_gap` when the prefix
is missing, and the most recent `last_acknowledged_gap`. A missing or
invalid journal boundary leaves delivery status unavailable.
`TestUsageDeliveryOverflowPreservesAuthority` and
`TestUsageDeliveryExpiresAcrossIdle` cover both stores.
`TestUsageExportReplaysLostAcknowledgementOnNextWake` exercises a lost
HTTP response and exporter process exit.
`TestColdFirstCallWithBlockedUsageSink` checks returned media and the
stored peak with a full ring and an unresponsive destination.

### Idle proposals

Set a positive `-idle-quiet-interval` on control with `-scale-to-zero-store`
to enable proposals. Zero disables the timer. Embedded control uses
`Config.IdleQuietInterval`. Rebuild installs or recovers the desired service
generation before opening admission.

Store script contract 13 and key contract 7 use the existing
`control:{control}:wake` hash. The gate records the desired generation, a
mutation sequence and whether control has proposed retirement at that sequence. After
two clear observations separated by the quiet interval, control proposes idle
by comparing its lease, generation and sequence. The primary checks the local
authority cutoff and rechecks wake, pending/live membership and exact cleanup
in the same operation. Admission of a new wake, warm public create or keyed
create advances the sequence and clears the proposal before dispatch. The
supervisor continues to see the same desired generation throughout.

Control checks worker identity and complete inventories, incoming assignments,
worker lease indexes, routes, session intents, create outcomes and relay work.
An incomplete scan restarts the quiet interval. A fresh controller checks
an outstanding proposal against current evidence. New requests can invalidate
it while control is down. A proposal keeps the deployment runnable.

With store script contract 15 and key contract 9, control records a pending
worker retirement in the deployment slot before sending the stop. The record
identifies the proposal, worker name, address, process instance and death cycle.
The worker settles previously dispatched commands, checks the durable proposal
and its empty inventory, then stops background work. Control revokes that
instance's relay leg and records confirmation only on a matching receipt.
The worker keeps its command path open for the receipt acknowledgement, then
exits. If that reply window expires, the worker exits and an unconfirmed
retirement stays fenced. The runtime can explicitly prepare a relay slot for
retirement. The final deployment stop decision belongs to the idle coordinator.

After a request withdraws the proposal, control checks the active generation and challenges
the returning process over its command and heartbeat paths. Placement waits
for an empty inventory, a matching rejoin acknowledgement, relay enrollment
and capacity. Dial-out enrollment uses a fresh authenticated hello and relay
leg token. These worker transitions do not append usage facts.

`TestIdleProposalOrdersEveryReservation` and
`TestDelayedWorkerCreateAcrossIdleProposal` exercise the admission boundary.
`TestPublicCallAfterDialOutIdleCommit` and `TestPublicCallAfterMixedPoolIdleCommit`
repeat the commit and the next call with dial-out workers.
`TestCommittedIdleStaysQuiet` watches a real process deployment after the commit,
on one host with one inbound worker and one relay pair. Only activation and
signaling run. Activation must stop its polls of the desired generation within about
10 s. Once it is silent, 40 s must pass without a connection or
packet to the addresses that the stopped processes kept, without a store command
with the deployment's prefix, and without a connection or command from activation.
Then `relais-control usage` still reads the peak, and the next call connects.

#### Relay slot retirement

The runtime owns the slot roster and serializes launches, replacements and
retirement. Start every eligible relay with its usual lease and address flags,
plus `-runtime-generation GENERATION -runtime-socket PATH`. Use a separate Unix
socket for each member in a mode-0700 directory owned by the relay's effective
user. The relay rejects symlinks at the directory, socket or lock file. Before
probing the socket, it takes an exclusive lock on `PATH.lock` and holds it until
the runtime listener closes. A competing launch fails immediately. Leave the
lock file in place across restarts. The relay can reclaim a socket left by a
dead process if a dial returns `ECONNREFUSED`. A live listener keeps its path.
Connecting returns a JSON line with the slot, fresh process instance and generation.
Record the instance and socket for **each configured member** at launch. An
unreachable member stays in the inventory. Replacing an instance requires
reconciling the roster before another attempt.

The coordinator explicitly invokes the relay stage against a quiet-interval
proposal. That proposal is advisory. A deployment runs the
[slot stop program](#slot-stop-program), which does this for every proposal.
To run one stage by hand on the relay host, use
`relais-control stop-relay-slot -inventory FILE` with the
deployment Redis settings. Its credential needs the fenced idle
observation, roster freeze and completion operations, and exact relay tenure
read and release. In Redis, `observe_idle` can initialize
the wake gate and prune expired reservations. The relay-host credential can
also invoke other wake-script operations permitted by its Redis ACL. The
command uses no session snapshot key.
The runtime supplies the full inventory as a JSON array
of `{"instance":"...","socket":"..."}` entries. On standard input pass the
proposal and the active tenure captured for this attempt, for example

```json
{"slot":"r1","generation":"generation-id","sequence":12,"control":{"holder":"controller-instance","epoch":3},"forwarder":"relay-instance","epoch":5}
```

Store script contract 16 and key contract 10 add the persistent deployment
hash `control:{control}:idle-relays`. Before sending the first stop, the
command checks the control lease, current proposal and exact forwarding tenure.
It freezes every configured instance for the slot, including unreachable ones.
A retry can reorder members. Changing an instance, role, epoch or member count
under the same proposal is a conflict.

| Hash field | Value |
| --- | --- |
| `generation`, `sequence` | Exact deployment proposal. The first freeze under a new proposal replaces stale rows. |
| `roster:<slot>` | Canonical JSON object from process instance to decimal epoch string. An observer has `"0"`. The single forwarder has its exact nonzero epoch. |
| `state:<slot>` | JSON object with a `joined` map from instance to `true` and a separate `released` boolean. |

The hash holds up to 64 slots per proposal and 64 members per slot. Slot,
generation and instance IDs are UTF-8 strings of at most 256 bytes. Each
operation checks the wake gate on its primary. Freezing, checking all receipts,
marking a stop for delivery and marking a slot released also check the control
lease on the store clock.
A proposal change invalidates the old receipts immediately.

The same-host runtime socket triggers each observer before the forwarder.
Each relay checks its frozen identity before it accepts a stop. Once its own
role has joined, the relay records its receipt with a separate two-second
store deadline, then acknowledges on the socket. A standby that wins an
in-flight claim cannot attest an observer stop. The forwarder closes its
listeners and joins packet, lookup and renewal work before recording its epoch.
A joined process keeps its socket for exact retries. A disconnect or unknown
store result vetoes the attempt. A retry can confirm the same receipt while
the proposal is current. A joined process checks its receipt against the gate
every 250 ms. Once a request withdraws the proposal, it exits with status 0 so
the runtime can relaunch that socket.

In addition to normal forwarding permissions, a runtime-enabled relay needs
`EVAL`/`EVALSHA` over the wake and idle-relays hashes, `HMGET` on both,
and `HGET`/`HSET` on idle-relays. The pre-stop check also uses
`HGET`/`HSET` on the retirement hash described below. Relaunch evidence uses
`HMGET` and `HSET` on the retirement hash. The same-host coordinator also needs
`HLEN` and `DEL` on idle-relays to enforce capacity and replace stale rows.
The member operation uses the relay's keyless owners client. It takes the
instance and role from the local relay.

After collecting every socket reply, the runtime verifies the complete set
of stored receipts and rechecks the proposal and relay tenure. It releases
the exact forwarder, then marks the slot released in the deployment hash and
returns the receipts on stdout. If release fails before taking effect, the
same plan can release the joined forwarder even after its lease expires. If
the release reply is lost, the runtime can settle it by reading the empty
tenure at the same epoch from the primary. A successor epoch vetoes settlement.
Relay tenure stays in its own Redis Cluster slot.

#### Slot stop program

`relais-control idle-relay-stop` runs on the relay host and stops one slot each
time control proposes an idle stop. It uses the stage above and adds no other
stop protocol. Give it the slot, the runtime socket of every configured member
and the deployment Redis settings. It needs no session snapshot key. Run it as
the relay's user, because the socket directory has mode 0700.

```bash
relais-control idle-relay-stop -slot default \
  -member /var/lib/relais-relay/a.sock -member /var/lib/relais-relay/b.sock
```

It polls once per second while the deployment has a generation:

1. It reads the wake gate. With no generation, it exits with status 0. With no
   open proposal, it waits. An open proposal without a generation is an
   interrupted commit: the program logs an error and reads again.
2. It reads the frozen roster. If the slot is already released, it waits.
3. It reads the retirement and control hashes for the control tenure and the
   workers. Every saved worker and every recorded worker stop target needs a
   confirmed stop for this proposal, as in the idle commit. If one has none,
   it waits.
4. It reads the instance of every member from its socket. It takes the
   forwarder and its epoch from the frozen roster, or from the relay lease
   before the first freeze.
5. It runs the relay stage.

The wait in step 3 matters. Control confirms a worker's stop only after the
relay removes that worker's leg. A relay that stops first leaves the worker
unconfirmed, and control then cannot commit under that proposal.

The program keeps no state. After a failure it logs the error once and tries
again one second later. This covers these cases:

| Event | What happens |
|---|---|
| A call withdraws the proposal during the stage | The store refuses the next step. Members that joined or are recorded as targets exit and relaunch. The others keep serving. |
| The program stops at any point, also with status 0 | systemd restarts it after a failure. Activation starts it again in every case, also under an open proposal. It reads the same members and receipts and continues. After the tenure's release, only the frozen roster still names the forwarder. |
| The program does not return before a call withdraws the proposal | Recorded targets exit and relaunch without it. |
| Control restarts | The old tenure is refused. The next attempt reads the new tenure. |
| A member does not answer | Nothing more is stopped. The next call withdraws the proposal. Without a call, control withdraws it when the stop made no progress for five quiet intervals plus 30 s, and the stopped members relaunch. |

The gate read is one store command per second, 1% of the 100 commands that the
[scale-to-zero budget](../guarantees.md#scale-to-zero) allows for one
call. While a proposal waits, each poll uses at most five commands. One attempt
for two members uses about 17. After the commit the program reads the gate once
more and exits, so a stopped deployment has no store traffic. If a call reserves
a new generation before that last read, the program keeps running and serves it.
A start that activation sent just before the commit can run the program once
more. It reads the gate once and exits.

On one Redis server the program needs these permissions. `C` is `<prefix>control:{control}`.
`L` is `<prefix>relay:{relay:<slot in unpadded base64url>}`.

| Commands | Keys |
|---|---|
| `PING`, `TIME`, `EVAL`, `EVALSHA`, `HGET`, `HMGET`, `HGETALL`, `HLEN` | `C`, `C:wake`, `C:idle-relays`, `C:retirement`, `C:live`, `C:cleanups`, `L` |
| `HDEL` | `C:wake`, to remove expired reservations |
| `HSET`, `DEL` | `C:idle-relays` |
| `HSET` | `C:retirement`, `L` |

Give each write row its own Redis ACL selector (Redis 7 or later). `EVAL` needs
read and write access to its keys, so the first row uses `~` patterns. The
program then cannot write `C`, which holds the control lease and the worker
stop records. `TestIdleRelayStopWithRestrictedStoreAccess` stops a slot with
exactly these permissions. It checks that this user cannot claim control and
that Redis refuses its direct writes to `C`.

On Redis Cluster the program also needs `+cluster|slots` and `+command`, which
use no key. Without `+cluster|slots` it cannot reach the store. Without
`+command` it works, but the client logs a refused `COMMAND` read. Create the user on
every node, replicas included. `C` and `L` are in different hash slots, and a
failover can move either one to another node.
`TestClusterIdleRelayStopWithRestrictedStoreAccess` makes the same checks on a
cluster where every node has this user. It does not cover a failover.

#### Dispatch during interrupted retirement

Store script contract 17 and key contract 11 add the deployment hash
`control:{control}:retirement`. Any field in this hash closes dispatch, except
to a [cold carrier](#cold-carrier-during-retirement).
All keys used for a dispatch decision share the deployment slot.

| Field | Written before the stop | Evidence kept after withdrawal |
| --- | --- | --- |
| `worker:<name>` | The worker retirement CAS writes the proposal sequence and the exact worker record atomically. | The control record retains the target instance, address, generation, sequence and rejoin identity. |
| `relay:<slot>` | Before each socket exchange the coordinator adds the exact instance and its decimal role epoch to a JSON object. The member also records its target during its pre-stop check. | The frozen roster and proposal header remain in `idle-relays`. The target remains recorded even when the socket never replies. A joined receipt is separate. |

A winning request reserves its key and offer binding, withdraws the proposal
and keeps the desired generation. The restricted ingress still uses its existing
wake-hash permissions. Control checks the dispatch fence in both create journal
writers and in the stand-alone dispatch mark. A blocked begin writes neither a
pending membership nor a worker intent. Previously dispatched requests can
still read and settle their own outcome. A retry can return `pending` while
participants are unavailable. An undispatched reservation still expires at most
10 s after it commits: activation caps its lifetime at the 10 s request deadline.
Expiry, withdrawal and control turnover leave the stop evidence intact.

For worker-only retirement, control clears the worker's idle record, which blocks
dispatch, under its current lease after the worker rejoins with an empty inventory and a
fresh usable relay path. One paired, non-draining slot suffices for ordinary
placement. When a replacement rejoins after a lost stop reply, the existing
route cleanup journal retains any deferred predecessor deletion. The relay
poller settles it before enrolling workers on that slot. A fresh incarnation
can also clear the confirmed form of the same
target when the previous confirmation reply and readback were both lost.

Control reports admission, status and health as unready while **any** worker
or relay target fences dispatch. When idle is enabled, those observations read
`HLEN` on the primary retirement hash. A managed control starting with idle
disabled checks for prior idle use (`sequence` in the wake hash) during rebuild.
A deployment that has never used idle keeps local readiness probes.
The wake hash keeps `sequence` after the first idle use. Such a deployment
keeps one fence read per readiness probe, even after idle is turned off.
The create transaction still rechecks the fence. Private HTTP v31 reports
`retirement_pending` for a queued, undispatched request. Signal with activation
retries the same key within the original deadline. A create with an unknown
worker effect keeps its existing retry response.

`TestPublicCallAfterIdleWorkerExit` and `TestPublicCallAfterDialOutWorkerExit`
exercise inbound and dial-out workers through public signaling, activation,
control and relay processes with a local systemd test double. After a worker
exits, a delayed start under the proposal exits too. The next public call
starts a new process on the retained addresses and verifies returned audio.
`TestPublicCallAfterIdleStandbyRelayStop` and
`TestPublicCallAfterIdleForwardingRelayStop` stop the worker and then the
standby, or both relay members, under the proposal. The next public call
relaunches each stopped member at its retained runtime socket and addresses.
Control clears the relay fence, and the call returns decrypted audio.

#### Cold carrier during retirement

A create that control admits to a cold carrier runs on its own function worker
and TURN allocation. It uses no stopped participant, so it passes the retirement
fields. Every other create is refused as described above.

- `create_record` lets the request continue only with a live cold reservation.
  `begin_create` decides: the journal row must say `carrier`, and its worker must
  have no `worker:<name>` field. A warm create never passes.
- The reservation already withdrew the proposal. The begin checks the exact
  generation and attempt, and adds a pending membership. An idle commit or a new
  proposal is therefore refused while the call exists. After a commit, a create
  with the retired generation is refused as expired.
- If no function starts, the reservation stays and the request waits for the
  host. The host's create meets the ordinary fence.
- If the function worker gets no TURN allocation, it has claimed no session. It
  says so with `carrier_unavailable`. Control then stores the row as `not_sent`,
  which ends the reservation, and answers `pending`. The caller repeats the
  request with the same request ID and gets a new reservation, which keeps the
  media host starting. While the row exists, no control starts a function or
  mints a credential for this request. If the worker's reply is lost, the row
  stays unfinished and the request waits for that worker's answer.
- The host's `begin_create` names the exact bytes of the failed row. One script
  call replaces that row, dispatches the new reservation and adds the pending
  membership. If the key has any other row, or the begin is fenced, nothing
  changes. A key can so have two attempts, one after the other. Recovery acts on
  the attempt that it read (worker, instance and start time) and leaves another
  one alone. A control that regains its lease drops its local record of an attempt
  that another control has replaced, while the row of the new attempt exists.
  At the key's expiry, control first makes the
  failed row final (`expired`) with a compare, and then deletes it.
- Control changes the call to a relay slot only when that slot has no
  `relay:<slot>` field. It moves the call only to a worker that has rejoined,
  which clears `worker:<name>` first.

The field `agent` in a media host's `worker:<name>` record is the agent that the host
reported ([ADR 0018](../adr/0018-turn-cold-carrier.md#agents-on-the-function-worker)).
Control writes it only with a cold carrier, in the same write as the instance, and echo
has no field. An earlier release ignores it, and removes it when it writes the record;
the next cold call then waits for the media host once. Private HTTP contract 38 adds
`agent` to a worker's status. The heartbeat does not have it: an earlier control refuses
a heartbeat with an unknown field, and an upgrade replaces the workers first.

A split checkpoint has room for 64 bytes of worker ID, which is
`base64(name).base64(instance)`. A longer ID is stored as its SHA-1 digest. This applies
to each function worker and to an ordinary worker with a long name: more than 12 bytes
for a dial-out worker, or more than 21 bytes for a worker with an HTTP endpoint. Before
this release, the calls of such a worker ended at their first split checkpoint. An
earlier control or reader cannot verify such a call while its owner and epoch are the
same; it can continue it after a takeover or a move. So put every control and every
worker on this release before such a worker takes calls with split checkpoints.

The cold carrier is experimental. Its function worker must be the same release as
control. To turn the function launcher off, or to roll control back to an earlier
release:

1. Stop new calls and let the carrier calls end. Keep the launcher on, because it
   retires the function workers.
2. Wait until the control hash has no field `record:worker:<prefix>-*`, where
   `<prefix>` is the value of `-cold-carrier-worker`. Without the launcher,
   control refuses to start while it finds such a registration (`saved worker ...
   missing from -worker`), unless it accepts dynamic workers. v0.9.0 does the same.
3. Turn the launcher off, and then roll back.

A row of a failed carrier attempt needs no action. An earlier control reads
`not_sent` as a definite refusal, so that request fails when its caller repeats
it. The row goes when its key expires.

`TestCarrierCreatePassesRetirement`, `TestCarrierCreateAfterIdleStop`,
`TestFencedHostAttemptKeepsCarrierFailure`, `TestReplaceWakeCreate`,
`TestFunctionLauncherFailureAfterIdleStop` and
`TestCarrierChangeWaitsForStoppedRelay` cover these rules.

#### Relaunch after an interrupted relay stop

Store script contract 21 adds the field `relay-rejoin:<slot>` to the
retirement hash. It is a JSON object from a stopped target instance to the
fresh instance that replaced it at the same runtime socket.

`PATH.lock` lists the current holder first, then every earlier holder whose
relaunch the store has not settled, up to 16 names. Each runtime-enabled relay
reads that list after it takes the lock, then puts its own instance first.
Holding the lock proves every listed process has exited. The new member
records `previous -> current` for each listed name. The store records it only
if that name is a target in `relay:<slot>`, the generation matches and no
proposal is open, and ignores any other name. A transient failure retries
every 250 ms. A name leaves the list only after the store settles its record.
A start that exits at the launch gate, or fails before its record lands,
therefore keeps the stopped target for the next start. A start that exits at
the gate also removes its own name again. A process crash during the
lock-file write can leave extra names, which the store ignores. A power loss
during that write can damage the list.

Keep the socket directory on a disk that survives a reboot, as the unit template
does. The relay syncs the list to the disk before it serves. An earlier unit
template kept the lock files in `/run/relais-relay`. If `relais-control
stop-relay-slot` has stopped relays that ran with it, move the files while the
members are stopped, before you use the new template:

```bash
sudo install -d -o relais -g relais -m 0700 /var/lib/relais-relay
sudo sh -c 'mv /run/relais-relay/*.lock /var/lib/relais-relay/'
```

If the list is lost while a stopped target is in the store, for example because
`/run` is empty after a poweroff, no process can settle that target and dispatch
stays closed.
[A lost list](#a-lost-relay-list) has the repair.

Control clears a slot's fence in its relay poll, after enrolling workers on
that relay. All of these must hold:

- Every target has relaunch evidence.
- The slot's relay lease is unexpired and active, and its forwarder is the
  relay control polled, at the epoch it reported.
- That epoch is later than every stopped forwarder's epoch.

The clear deletes `relay:<slot>` and `relay-rejoin:<slot>` only if both still
hold the exact bytes control read. It also checks the control lease and
generation, and that no proposal is open. A retry after a lost reply finds
both fields absent and succeeds. Control keeps no local latch.

A target that never accepted its stop still runs. Its command was lost or
refused, or the coordinator stopped after it recorded the target. Every
runtime-enabled relay therefore reads its own target once per second. If it is
a target and no proposal is open, it exits with status 0. Activation starts it
again, and the new process records the evidence. A relay with a runtime socket
therefore needs activation, or another supervisor that starts it again after
status 0. A v0.8.0 relay does not make this read: upgrade every slot member
before you enable the slot stop unit. The fence keeps new calls
pending until then. While a relay runs, this read is one store command per
second. A stopped relay makes none.

This exit cannot end a call while the store keeps its acknowledged writes. A
failover that loses the target is the limit that
[ADR 0017](../adr/0017-scale-to-zero-store-and-control.md) accepts for a store
with the weaker guarantee level.

- The store records a target only under the open proposal. A proposal opens
  only with no reservation, membership or unfinished cleanup. A create whose
  reply was lost keeps its pending membership, so it prevents the proposal.
- An admission withdraws the proposal in the same script that records it. After
  that the store refuses to record a target.
- The target closes dispatch for the whole deployment, except to a cold carrier.
  A standby that takes over the slot after that gets no call either. Control does
  not change a carrier call to a slot that still has a target.
- Only evidence from a later process at the same socket clears the target, and
  that process first needs the lock that a running target holds. A relay that
  still reads its own target therefore never served a call after the record.
- The target also prevents a new proposal, so the proposal read after it cannot
  belong to an earlier stop.

`TestWithdrawnStopTargetRelaunches` covers both members, a takeover by the
standby and the closed dispatch before and after the exit.

`TestDispatchAfterParticipantsJoinProcesses` interrupts retirement after the
worker exits and the standby and forwarder have joined. It exercises all three
journal paths before release. `TestUnansweredFirstRelayStopFencesDispatch`
covers a missing first socket reply. `TestCreateDuringParticipantRetirement`
exercises stale and unavailable placement in control.

`TestRuntimeStopsConfiguredObserversBeforeForwarderAndWakes` exercises two
standbys, delayed delivery, skipped route restoration and fresh dial-out enrollment.
Managed dispatch remains pending while one stopped standby has not relaunched.
`TestRestartedRelayAdmitsFreshDialOutMedia` verifies a real call after a
relay restart outside retirement.
`TestJoinedRelayPersistsReceiptBeforeReply` checks primary readback, lost
store and socket replies, an omitted member, and lost-release settlement.
`TestStandbyWinningInFlightClaimCannotSignObserverStop` checks that a winning
standby leaves its observer receipt absent.
`TestIdleRequiresCompleteQuietInventory` and
`TestIdleProposalSurvivesControllerCrash` cover reconciliation and restart.

#### Committed idle stop

Store script contract 22 adds the wake-hash field `proposer`, the control
epoch that last proposed or adopted the open proposal, and the
`commit_idle` operation. Control requests the commit when every worker has a
confirmed stop and every configured relay is in a released slot of the
proposal. A relay in a frozen slot is stopping: control skips its status and
lease checks instead of withdrawing the proposal. An unnamed relay maps to
the slot whose frozen forwarder is the instance control last saw serving.
A successor adopts an inherited proposal after its own complete check. If the only
relay already stopped for that proposal, the check cannot finish. The successor
then withdraws the proposal, the relay returns, and a later quiet interval can
propose again. A tenure with idle disabled never adopts, so it cannot commit an
old proposal.

Control then refuses new mutations, joins its managed work and rereads the
gate. Only if the proposal is still open with no admitted work does it wait
for one renewal under the 5 s retirement lease. It rereads the gate, withholds the
clock margin (`-idle-clock-margin`, default and minimum 1 s) from its local
authority and sends a primary-clock cutoff. The commit checks the evidence
listed in [ADR 0017 §3](../adr/0017-scale-to-zero-store-and-control.md#3-zero-calls-is-a-proof-not-a-sampled-metric),
deletes `generation`, advances `sequence` and releases the exact tenure. A
refusal returns control to ordinary operation with the 1 s lease, and
control logs it and waits at least the retirement lease before the next
attempt. After a lost reply, control stays in retirement until its local
deadline for the attempt has passed the cutoff, then rereads `generation`
from the primary. The reread is bounded to four renew intervals (1 s). If the
outcome is still unknown, control declines and returns to the 1 s lease. If
the commit did apply, it released the tenure, so the next renewal is refused
and control claims again. Meanwhile a create may have reserved a new
generation. The rebuild after the claim therefore compares the desired
generation with the one this control runs: `-generation`, the unit instance,
which control requires with `-idle-quiet-interval`. Only a commit changes the
desired generation, so on any difference control releases its claim and exits
with status 0. The new generation's own control then starts. A `-generation`
control also reads the desired generation once before it binds its HTTP
listener, and exits with status 0 if it differs. A create sent to that address
is then refused, not accepted and reset, so the signal frontend keeps waiting
for the current control instead of answering `pending`.
`TestRetiredGenerationControlNeverListens` covers this check. A renewal reply
that arrives after the commit restores no authority.

After a commit, control exits with status 0 and the activation supervisor
sleeps. Joined relay members find their proposal gone and exit. The slot stop
program finds no generation and exits. A delayed
worker or relay start finds no generation and exits without binding. So
does a restarted control, before it claims. The
retirement and `idle-relays` hashes, worker stop records, epoch history,
ended markers and usage facts remain. The next reservation installs a new
generation. Activation then starts control and the configured members, which
relaunch at their retained addresses and clear the fences as described above.
A start for the retired generation cannot record relaunch evidence.

`TestIdleCommitRetiresGenerationAndReleasesTenure`,
`TestIdleCommitRequiresEveryCondition` and
`TestIdleCommitRequiresProposingTenure` cover the operation on both stores.
`TestIdleCommitEndsManagedControl` and
`TestIdleCommitDeclinesWhenMarginEatsAuthority` use the production lease
values. `TestPublicCallAfterIdleCommit` stops control, the worker and both
relay members, then connects the next public call in a new generation.
`TestIdleCommitBoundsUnknownOutcome` covers the bounded reread.

The process tests in `cmd/relais-signal` race a public create against each
stop boundary with real processes. A proxy on control's Redis connection
holds or cuts the commit script, so each race is placed without sleeps. The
shipped [slot stop program](#slot-stop-program) stops the relays in every
committed case. Only the standby and the unreleased-slot rows use a test
coordinator, which stops at a place where the program would continue.

| Boundary | Test | Outcome |
|---|---|---|
| Worker stopped | `TestPublicCallAfterIdleWorkerExit` | Same generation; worker relaunched |
| Standby relay stopped | `TestPublicCallAfterIdleStandbyRelayStop` | Same generation; standby relaunched |
| All participants stopped, slot not marked released | `TestPublicCallAfterIdleForwardingRelayStop` | Same generation; both members relaunched |
| Standby stopped by the stop program, create reserves before the forwarder is recorded as a target | `TestPublicCreateDuringRelayStop` | Same generation; the forwarder keeps its process, only the standby is relaunched |
| Forwarder recorded as a target, create reserves before its stop command | `TestPublicCreateBetweenRelayTargetAndStop` | Same generation; the forwarder refuses the command, exits by itself and both members are relaunched |
| Forwarder recorded as a target, create reserves, stop program killed before it sends the command | `TestRelayStopCrashBetweenRelayTargetAndStop` | Same generation; the forwarder exits by itself and both members are relaunched |
| Stop program ends with status 0 under the open proposal | `TestRelayStopTerminatedUnderProposal` | Activation starts it again; it stops the slot; idle commits |
| Stop program killed before its first store change | `TestRelayStopCrashBeforeRelaysStop` | The restarted program stops the slot; idle commits |
| Stop program killed after both relays stopped, slot not marked released | `TestRelayStopCrashAfterRelaysStop` | The restarted program finishes the stop; idle commits |
| Create reserves while the commit waits | `TestPublicCreateWinsImmediatelyBeforeIdleCommit` | Commit refused; control keeps its tenure |
| Create reserves before control gets the commit reply | `TestPublicCreateImmediatelyAfterIdleCommit` | New generation and control |
| Commit reply lost | `TestIdleCommitReplyLost` | Control rereads, exits; next call starts a new generation |
| Control killed with the commit unsent | `TestControlCrashBeforeIdleCommit` | Restarted control serves after the retirement lease |
| Control killed after the commit, before its reply | `TestControlCrashAfterIdleCommit` | Generation retired; next call starts a new generation |
| Commit applied, outcome stays unknown, create reserves a new generation | `TestIdleCommitUnknownOutcomeYieldsToNewGeneration` | Old control reclaims, finds the new generation and exits; the new control serves |
| Killed after the commit; old unit restarted after a new reservation | `TestRestartedControlRefusesNewGeneration` | Restarted `-generation` control exits with status 0 before it binds or claims; the new control serves without a `pending` retry |
| Create reserves while the commit waits; signal killed with the create in flight | `TestSignalCrashBeforeIdleCommit` | Commit refused; after signal restarts the next create connects in the same generation |
| Commit applied; create reserves a new generation; signal killed before it reaches the new control | `TestSignalCrashAfterIdleCommit` | After signal restarts the next create connects in the new generation |

Each case checks the control epoch: a refused commit keeps the tenure, and
every other case ends with exactly one serving tenure after the expected
claims. After the last caller hangs up, every idle case also checks that no
session lease, membership or unfinished cleanup remains, that each connected
call left exactly one create record and one ended session, and that a create
abandoned by a signal crash published no call. Only
`TestPublicCreateImmediatelyAfterIdleCommit` and
`TestIdleCommitUnknownOutcomeYieldsToNewGeneration` retry a `pending` reply:
there the old control is still running when it receives the create and can
exit before serving it. Each commit case then sends a late stop for every retired relay member
to the successor that owns its runtime socket. The successor's identity check
refuses it with `wrong_identity`, and media still decrypts. This is a relay
identity check, not commit evidence.

Every idle case with an inbound worker also sends the retired worker's
`POST /idle-retirement` stop, and then its close, to the relaunched worker at
the same name and addresses, with the authority control held when it stopped
the old one. The worker compares the target instance with its own before it
consults any authority or the store. The new process has a new instance, so
it refuses both with `stale_tenure` and keeps serving the call.

### Planned move store work

On a durable store each write waits for the disk, and a read can wait behind
another client's write. Store round trips while the relay holds the caller
therefore add to the media gap. A planned move does the work that grants
nothing before the hold: it checks the pending create, allocates the next
epoch, saves the transfer candidate in the session intent and indexes the
candidate (`TransferPreparer`). The source keeps its lease until the transfer.

The hold then covers the export, the atomic transfer, the live membership
update, the route change and the target's adoption. Adoption renews the lease,
reads the stored checkpoint position and writes the first checkpoint.

A saved candidate does not prove that an export ran. If control dies after
preparing, rebuild settles the candidate, which fences its epoch. The call
stays with its owner if that worker still reports it. If the candidate is settled before the transfer, the
transfer allocates a new one. Rollback and crash takeover still do all the
transfer work in one step.

### Observed terminal cleanup

Store script contract 10 and Redis key contract 4 add
`control:{control}:cleanups`. Control uses it when managed restart is enabled,
the store implements `CleanupJournal`, every configured relay implements
`TenureCleanupRelay`, and the optional frame cache implements
`ConditionalDeleteStore` if installed. The observation must have an exact
tenure and no outstanding ownership intent. Embedded adapters that lack these
capabilities keep their existing terminal cleanup path.

Each hash field identifies an epoch and a session ID. The journal uses the
logical key `cleanup:observed:<epoch>:<sessionID>`. An ended marker supplies
the terminal tenure. If control last saw an earlier epoch, one row retains
both tenures and their possible relay targets. The row also records whether
control owes frame eviction.

The journal holds up to `MaxCleanupRecords` (8,192) rows independently of
registration and create/replay capacity. Rebuild reads them from the deployment
slot under the control lease. A blocked relay can delay cleanup while other
calls are admitted. Private HTTP contract 21 adds cleanup status fields.
`RebuildStatus.pending_cleanups` includes all observed
cleanup awaiting settlement. `stuck_cleanups` counts those whose last attempt
failed. `cleanup_error` identifies one such session, epoch and cause. A
missing relay slot remains owed until the target is restored and cleanup succeeds.

On a transient journal write failure, control retries before touching the
route or frames. For a legacy call without membership, a definitive `ErrControlLimit` runs the same
tenure-checked cleanup without a journal receipt. When the detached retry set
reaches 8,192 entries, control retries new observations on the original
call records. This bounds the separate retry queue. Reacquiring control can
also load up to 8,192 current store rows alongside locally retained work.
A failed fallback keeps its call record until the target recovers. The number
of retained call records can grow if new admissions continue throughout a
sustained fallback outage. Failed fallback work is process-local. A control
exit can lose a legacy observation whose journal write never succeeded.
Managed admissions retain their durable source field until the cleanup write commits.

Control retries conditional release and relay cleanup using the old tenure.
Frame eviction watches the frame hash while checking session ownership.
A successor write invalidates the deletion. Memory checks the session object
and its write count. Control acknowledges the row under its own lease only
after these operations settle.

`TestObservedTerminalRebuildPreservesReclaimedCall` exercises an end and an
expiry followed by blocked cleanup, a second admission with the same session
ID and rebuild. `TestConditionalFrameDeletionPreservesConcurrentAppend`
covers an append during the ownership check on both frame caches.

## Cold first-call creation

Store script contract 9 links cold wake reservations to the separate create journal.
The private activation service supervises the desired control generation. It must
stay reachable while control is stopped. Its Redis credential needs access to
the deployment's wake hash and a field-existence check on the create journal.
The public signaling process needs neither a Redis credential nor a snapshot key.
See [ADR 0017 §2](../adr/0017-scale-to-zero-store-and-control.md#2-first-signaling-owns-wake-control-owns-admission).

Trusted signaling issues a key with `mediaworker.NewCreateKey()` before the
first activation RPC so it can return the identity even after a lost reply.
The private activation process passes `input.WakeRequest(key)` to
`ReserveWake`. The digest binds the authenticated
caller, offer bytes, placement and requested capabilities. After control is
ready, signaling sends the receipt to `POST /private/reserved-calls`.
Admission verifies the receipt and digest under the control lease and writes
the worker locator in the same transaction that marks the attempt dispatched.

If a worker reply is lost, recovery looks up that key on the original worker
instance. A definite result updates the journal and releases the wake slot in
one transaction. During the one-minute key lifetime, a repeated reservation for
a settled request uses the retained locator to recover the original answer.
The worker holds the private create receipt. The journal holds the digest and locator.
`TestDispatchedWakeRecoversAnswerAndSettlesOnControlRestart` covers that retry.
`TestReservedCreateReturnsDecryptedAudio` exercises the controller seam with a
Pion caller and a test signaling adapter.

Public signaling retains the dispatched reservation through capability
negotiation. Under the control lease, an exact journal comparison chooses the
final outcome. Success publishes the call ID and accepted mode with the
encrypted SDP answer and releases the wake slot. Redis keeps the answer under
`<prefix>control:{control}:answer:<create-key>` until the immutable retry
deadline. Each answer is at most 64 KiB. The separate create hash
`<prefix>control:{control}:creates` holds at most 1,024 entries. Filling it
leaves all 1,024 control-record slots available for worker, drain and relay state.
A persistence failure records the decision to end before invoking End. A
successor finishes any pending end and retains the final failure for retries.
`TestPublicCreateCrashThroughSignal` covers two worker successes across a
control process exit, exact HTTPS replay and capability persistence failure.

### Local runtime setup

Run `relais-control activate -socket /run/relais-wake/activate.sock` beside the
local systemd manager. Give it the deployment Redis address, prefix, TLS
settings and a dedicated ACL username and password. Scope the wake commands to
`<prefix>control:{control}:wake`. Add a separate Redis ACL selector
`(+hexists ~<prefix>control:{control}:creates)` for the cold retry check. It
returns one bit and grants no access to the journal contents or SDP. See
`TestRedisWakeIngressReservesWithOnlyWakeHashAccess`. Use a supervisor-owned
runtime directory accessible only to activation and signaling. For systemd,
set `RuntimeDirectory=relais-wake` and `RuntimeDirectoryMode=0750` on the
activation service so a restart cleans up a stale socket. Set
`Restart=on-failure` on activation. The socket uses mode 0660. Give activation
and signaling access to the socket group. If activation cannot bind the socket,
it logs the error and retries the socket each second. It continues supervising
the desired generation while the socket is unavailable.

Configure one systemd template, `relais-control@.service`, with the deployment's
normal control command, fixed private HTTP address, worker and relay
registrations, and control credentials. Set `Restart=on-failure` for prompt
crash recovery. Give activation permission to start instances of this template.
The instance name is the store's desired generation. With
`-idle-quiet-interval`, pass it to control as `-generation=%i`; control refuses
to start with one flag and not the other. A restarted instance of a retired
generation then exits with status 0 instead of running the next generation.
Set `StartLimitIntervalSec=0` in `[Unit]`. A new generation's instance fails to
bind the shared address until the old process exits, which can take several
restarts. With systemd's default start limit (5 starts in 10 s), the unit
would enter the failed state and delay the next call by about 10 s. Use the
template as the deployment's only control unit. The service manager
coalesces repeated starts.

For local worker relaunch, install the [worker unit template](../../deploy/local/relais-worker@.service)
on the activation host. Give activation start permission for each configured
worker unit. For example, pair control's `-worker blue=http://127.0.0.1:18110`
with `relais-control activate -socket /run/relais-wake/activate.sock -idle-worker blue`.
Repeat `-idle-worker` for each fixed worker. Leave the worker units disabled at
boot. Activation starts them on demand.

For a local relay slot, install the [relay unit template](../../deploy/local/relais-relay@.service)
and pass `-idle-relay NAME` once per slot member. Put the member's
`RELAIS_RELAY_MEDIA`, `RELAIS_RELAY_LEG`, `RELAIS_RELAY_HTTP`, `RELAIS_HOST_ID`
and Redis settings in `/etc/relais/relays/NAME.conf`. Every member of the slot
uses the same fixed addresses. Set `RELAIS_RELAY_ROLE=-standby` for each
standby. The unit runs `relais-relay -idle-managed` with the runtime socket
`/var/lib/relais-relay/NAME.sock`. A managed relay takes its socket lock, then
reads the generation from the wake hash with `HMGET`. A start that finds no
generation or an open proposal exits with status 0 and binds nothing. Activation
starts relay units before worker units.

Install the [slot stop unit template](../../deploy/local/relais-relay-stop@.service)
beside the relay units and pass `-idle-relay-stop SLOT` to activation. The unit
instance is the slot name, which is the relay's `-relay-lease`, `default` unless
you set it. Put the Redis settings and one line with every member's socket in
`/etc/relais/relay-slots/SLOT.conf`:

```ini
RELAIS_RELAY_MEMBERS=-member=/var/lib/relais-relay/a.sock -member=/var/lib/relais-relay/b.sock
```

List every configured member. The program does not stop a member that is
missing here. Without `-idle-relay-stop` the relays never stop, and the
deployment never becomes idle. If you pass it but do not install the unit,
activation logs the error and refuses each call that has to wake the deployment.
`scripts/ci/idle_stop_systemd.sh` contains a complete set of units and settings.
The `systemd idle stop` job runs
it with the real systemd: a call connects and ends, every participant stops, and
the next call starts them again. It does this for one host, and then for the
[two-host layout](#media-host-that-can-be-off).

While a generation exists, activation starts control and every configured slot
stop unit again about once per second. An open idle proposal does not prevent
this, because the stop program works under one. While no proposal is open, it
also starts every configured worker and relay unit again. This undoes a manual
`systemctl stop relais-worker@NAME`. To stop a worker for maintenance, first
remove its `-idle-worker NAME` flag from the activation command and restart
the activation service. Then stop the worker unit. Restore the flag and
restart activation when the worker returns to service. While activation
restarts, the wake socket is briefly unavailable to signaling.

The service manager owns each name's launch configuration in
`/etc/relais/workers/NAME.conf`. Supply the worker's normal Redis endpoint,
prefix, credentials, snapshot key and registration credential there. Set
`RELAIS_CONTROL_URL`, `RELAIS_RELAY_LEG`, `RELAIS_RELAY_MEDIA` and a fixed
`RELAIS_WORKER_MEDIA`. For inbound workers set the matching fixed
`RELAIS_WORKER_HTTP`. For dial-out workers set `RELAIS_WORKER_CONNECT=dial-out`
and use `-worker NAME=dial-out` on control. `RELAIS_WORKER_FLAGS` adds flags, such
as `-agent=NAME`. The unit supplies `-name=%i` on every start, even after its
original process is gone.

The manager runs one service per worker name across generations. Activation
requests worker starts only for the current generation with no open idle
proposal. Every `-idle-managed` worker repeats that primary read after its
predecessor exits and before binding its sockets. The read needs `HMGET` on
the wake hash. A delayed start during a proposal exits cleanly. If the caller
beats the old worker's exit, the next supervision pass retries the same unit.

A dynamic registration has no fixed launch configuration. Control waits for
ordinary dynamic retirement to remove it before proposing deployment idle.
For a stop target inherited from an older build, supply the recorded worker
name to the local runtime so a replacement can complete rejoin. Loss of a host
or passage of time alone cannot authorize deleting its target.

On startup, activation reads the desired generation once. If ingress died
after reserving a generation, the restarted activation service starts control
without another caller. An empty read puts supervision to sleep. A local wake
request resumes it after the reservation attempt, including when the store reply
was lost. An idle activation service sends no periodic store commands.

On a failed dial, wake ingress retries the script once within its original
deadline. In cluster mode it refreshes the slot map first. On a Redis Cluster
`MOVED` reply, the store client itself refreshes the map and repeats the refused
command once.
During slot migration, an `ASK` reply returns retryable `startup_unavailable` to the caller.
If the connection loses the script reply, the caller receives an error.

While a generation exists, activation asks the driver to start it and rechecks
one second after each attempt. The read also reclaims expired undispatched
reservations using the primary's clock. Dispatched reservations need control
to settle them. An unknown read retries after one second. Each read and start
share a two-second deadline.

The first reservation installs the generation. It remains through startup,
live calls and a clean control exit. Only a committed idle decision may retire
it (see [Committed idle stop](#committed-idle-stop)). A replacement must acquire the control
lease and finish rebuilding before it opens admission.

For a public `startup_unavailable` response, check the activation service log.
Reservation and supervision failures report the store error kind. Direct and
supervised launch failures report the systemctl exit status and up to 1024
bytes of escaped stderr when systemctl exits with an error. A launch that
fails without an exit status, such as the driver's read of the launch
generation, reports the store error kind.

When a dependency is unavailable during a cold wake, the caller gets a typed,
retryable 503 within the 10 s request deadline. Activation caps a
reservation's lifetime at that same 10 s deadline, so an undispatched
reservation, even one that commits late, expires at most 10 s after it
commits and is then reclaimed. The process tests in `cmd/relais-signal` cover three cases:

| Unavailable dependency | Test | Caller outcome | Afterwards |
|---|---|---|---|
| Store blocked for activation past the request deadline | `TestColdCreateWhileStoreBlocked` | `startup_unavailable` when the store call times out, within the 3 s read timeout | The held reservation commits late, expires undispatched within 10 s and is reclaimed |
| Store blocked for activation and control right after the reservation | `TestColdCreateWhileStoreBlocksDuringStartup` | `pending`: activation cannot read the generation or abandon its reservation | Control starts once the store returns; the caller's retry with the same `Relais-Request-ID` creates the call once |
| Control unit start fails | `TestColdCreateWhileUnitStartFails` | `startup_unavailable` at once; activation abandons the reservation | Supervision retries the start each second |

In each case the next create connects once the dependency returns. The worker
then still retires on idle, so the failed request kept nothing awake.

On the signaling process, set `-activation-socket /run/relais-wake/activate.sock`
and retain the usual `-control` origin. Use the `wake` signal profile for
compatibility checks. This local driver requires signaling to reach the Unix socket.
A validated offer checks private admission. Ready control journals
the request directly in the create journal on the warm path, without a cold wake slot.
When admission is closed, activation reserves the digest and starts the unit.
Signaling forwards the receipt and offer to private control. Only control can mark dispatch or settle a dispatched request. A failed
launcher can cancel its exact undispatched receipt. A retry carrying `Relais-Request-ID`
always follows keyed admission. Both the local in-flight limit and the store's
deployment limit are 64. Cold retries can check one journal field through
`POST /private/wake-status` even when all launch slots are occupied. Up to
64 concurrent checks can run at each service. This read cannot start the
runtime. A signaling process retains up to 1,024 unsubmitted preparations
until their one-minute deadlines. If signaling restarts, cold admission can
use the journal existence check to distinguish first use from retry. If
neither the issuing process nor the journal can establish first use, a
supplied ID gets a conservative `pending` until authority returns or the key
expires. Signaling `/health` can read `GET /private/wake-health` when control
cannot serve. That route reports a committed idle stop or a refused unit start and
changes nothing. Status, heartbeats, usage and raw media have no activation route.

`TestColdFirstCallThroughPublicSignal` exercises HTTPS, a restricted activation Redis ACL,
the activation and control executables, and decrypted media using a test service
manager. `TestSimultaneousColdFirstCalls` repeats it with eight callers at once and
one control start. `TestSimultaneousCallsAfterIdleCommit` does the same after
every participant has stopped. `TestActivationCrashDuringIdleCommit` kills activation while the idle commit is in flight. `TestConcurrentColdOffersShareOneRuntimeStart` covers simultaneous
offers and a lost start reply. `TestSupervisedControlProcesses` kills ingress
before launch, kills starting and active controllers, and observes returned
audio after the replacement detects and takes over a failed worker's call.
`TestSupervisedControlInterruptedOperationsProcesses` covers a lost create
reply on a dead worker, a lost transfer or resume reply, interrupted end and
partial drain. `TestSupervisedLaunchersRaceProcesses` checks that two starts
for one generation produce a single lease holder with open admission.

### Media host that can be off

The relays and workers can run on a host of their own that is off while nobody
calls. The first call starts it. After the last call it powers itself off.

| Host | Programs | State |
|---|---|---|
| Ingress | Signaling, activation, control | Always on |
| Media | `relais-control idle-host`, both relay members, the slot stop program, the workers | Off while nobody calls |

There is one media host. It must keep its addresses, its disk and its
`RELAIS_HOST_ID` while it is off. Control on the ingress host uses the fixed
private addresses of the relay and the workers, and the workers use control's.
Private HTTP listeners accept only loopback unless you allow more. Set
`RELAIS_PRIVATE_NETS` to the private CIDRs of these addresses for control, both
relay members and each inbound worker. These APIs have no authentication: see
[Other hosts and security](../deploy.md#other-hosts-and-security).

**Ingress host.** Give activation `-idle-host NAME` instead of the member flags.
For every generation it starts control first and then `relais-host@NAME.service`,
again about once per second. It does not wait for that unit. A slow, refused or
lost host start delays neither control nor the reservation, and it does not make
activation refuse calls.

Install the [host start unit](../../deploy/local/relais-host@.service) and supply
the program `/usr/local/libexec/relais-start-host`. It gets NAME, asks for the
start of that host and returns: status 0 if the host starts or already runs, and
another status if the start is refused. Relais has no cloud client. Only the
unit's user, `relais-host`, needs the permission to start the host. Nothing needs
a permission to stop it. systemd joins repeated starts to the running one and the
unit waits 5 s after each run, so the program runs at most once in 5 s. It also
runs while the host is up. Activation sees only whether the unit could be
started. The result of the program is in the unit's journal. Give activation
permission to start `relais-host@NAME.service`, as for its control unit. If it
does not run as root, a polkit rule can allow its user the action
`org.freedesktop.systemd1.manage-units` with the verb `start` for this unit;
`relais-idle-host.rules` below shows the form.

**Media host.** Install the relay, slot stop and worker units as for one host,
and these three files:

| File | Purpose |
|---|---|
| [`relais-idle-host.service`](../../deploy/local/relais-idle-host.service) | Runs `relais-control idle-host` as the user `relais-idle-host`. Enable this unit at boot, and no member unit |
| [`relais-poweroff.service`](../../deploy/local/relais-poweroff.service) | Runs `systemctl poweroff` as root, and stays active from a successful request until the shutdown begins |
| [`relais-idle-host.rules`](../../deploy/local/relais-idle-host.rules) | polkit rule for `/etc/polkit-1/rules.d`. It lets `relais-idle-host` start every instance of the relay, slot stop and worker units, also one that is not in its flags, and the poweroff unit. It allows no other unit, and no stop or restart |

Put the Redis settings and one line of flags in `/etc/relais/idle-host.conf`:

```ini
RELAIS_IDLE_HOST_FLAGS=-idle-relay=a -idle-relay=b -idle-relay-stop=default -idle-worker=blue
```

Name every relay member, slot and worker of this host. On one Redis server the
program needs only `PING` and `HMGET` on `<prefix>control:{control}:wake`. On Redis
Cluster it also needs `+cluster|slots` and `+command` on every node, like the
[slot stop program](#slot-stop-program). It reads the wake gate once per second:

| Read | Action |
|---|---|
| A generation, no open proposal | Start every member unit again |
| A generation with an open proposal | Start only the slot stop units |
| No generation: the gate was never used, or a committed stop closed it | Wait for the linger time, then start `relais-poweroff.service` after a read that began later |
| The read fails, or the gate is in any other state | Start nothing and never power off. The linger time continues, but only a successful read can end it |

A call can arrive after the poweroff request and before the shutdown, and it must
not use this host. Before each of these reads the program therefore asks systemd
for the state of `relais-poweroff.service`:

| State | Action |
|---|---|
| `inactive` or `failed`: no request, or a refused one | Read the gate as above |
| Any other, or no answer: the poweroff is requested or its state is unknown | Start nothing, do not read the store, and log this once |

systemd keeps the state when the program restarts, and the shutdown can begin as
late as it needs. Once it began, systemd refuses every start on this host. After a refused request the unit is `failed`, so the host serves the
next call about a second later. It asks for the poweroff again only after another
linger time without a generation. A request that gets no answer fails after 30 s.
The request also fails while another shutdown of this host is already scheduled.
If an accepted poweroff is cancelled or fails later, the host stays on and starts
nothing. Then run `systemctl stop relais-poweroff.service` and
`systemctl start relais-idle-host.service`, or power the host off.

`-linger` is 10 minutes unless you set it. A generation starts it again, and so
does a restart of the program. Keep it above 30 s: a host start that was requested
just before the idle commit can run some seconds after it, and would start a host
that is already off again.

After the media host is off, no process on either host sends a store command by
itself. A request to signaling can cause one: a `/health` request reads the wake
gate while control is stopped, and so does a load balancer that polls it.

**Caller during a boot.** The caller gets 503 `pending` or `startup_unavailable`
after at most 10 s, without a promise that the host will come up. It repeats the
identical create with the same `Relais-Request-ID`, for example each second, until
it gets another status. All these attempts make at most one call. The ID expires
60 s after it was issued. The rest of a shutdown, the boot, the member start and
the rejoin must fit in that time.
After 409 `create_expired`, stop and tell the user. Do not send a create without
the ID because time passed: that is a second call. See the
[API reference](../api_reference.md#cold-call-fallback).

| Case | What happens |
|---|---|
| The host start is refused | The caller gets `create_expired`. The generation remains, so activation keeps asking. When the host starts later without a call, control commits an idle stop and the host powers off |
| A call arrives during the linger time | The running host serves it. The linger time starts again after that call |
| A call arrives after the last read | The host starts nothing and still powers off. Activation asks again until the host is off and can start |
| The host boots without a call | It waits the linger time and powers off |
| The host loses power | The calls on it end. There is no other host to take them over. The generation remains, so activation starts the host again |
| The host loses power during an idle stop, before every relay slot is released | It starts again and stays on under the open proposal. The next call withdraws that proposal, or control does when the stop made no progress for five quiet intervals plus 30 s |
| The host loses power after every relay slot is released | The store has all the evidence, so control commits the stop without a new call. If the host was already asked to start, it waits the linger time and powers off |

**Maintenance.** `systemctl stop relais-idle-host.service` keeps the host on. Add
`systemctl disable` if the host will reboot. If the host is off, start it from
outside and stop the unit within the linger time. Nothing starts the members during
the hold, so a new call fails if they have stopped. Start and enable the unit to
end the hold.

#### A lost relay list

A media host with a new disk has no list of the stopped relays, and every create
ends with `create_expired`. First make sure that the old relays do not run: the
old host is off or deleted. Read the names from the store. Stop
`relais-idle-host.service` and one member, because a running member can truncate
its file. Append each name on a line of its own to the lock file of that member,
and start `relais-idle-host.service` again. It starts the member. The file must
belong to the relay's user and have mode 0600. The command below also creates it
so. It needs the directory `/var/lib/relais-relay`, which the first start of a
relay unit makes. A file keeps at most 15 earlier names, and the names that are
already in it count. Put more names into the file of another member.

```bash
redis-cli hget '<prefix>control:{control}:retirement' relay:default
# {"<instance>":"<epoch>", ...}: append each <instance>
sudo systemctl stop relais-idle-host.service relais-relay@b.service
printf '\n%s' '<instance>' |
  sudo -u relais sh -c 'umask 077; cat >>/var/lib/relais-relay/b.sock.lock'
sudo systemctl start relais-idle-host.service
```

These tests in `cmd/relais-signal` run both roles with real processes. The service
managers, the start command and the machine are test code.

| Test | Covers |
|---|---|
| `TestCallsStartAndStopMediaHost` | `relais-load check -cold-start` with a boot of 12 s, several attempts and one call; poweroff; a quiet store; the next boot |
| `TestCheckEndsWhenMediaHostNeverStarts` | The same check with a boot that never ends |
| `TestControlStartsBesideFailedHostStart` | A refused start, a lost reply and a start command that hangs |
| `TestCallDuringMediaHostLinger` | A call during the linger time |
| `TestCallDuringMediaHostShutdown` | A call after the last read; a new idle host program after the poweroff request; a shutdown that begins 15 s later |
| `TestCallAfterFailedPoweroff` | A refused poweroff: the next call uses the running host, and the next request waits a linger time |
| `TestStoreOutageKeepsMediaHostOn` | A boot without a call; refused and unanswered reads |
| `TestCallAfterMediaHostPowerLoss` | Power loss during a call and after a relay was recorded as a stop target |
| `TestMediaHostWithoutRelayNames` | Closed dispatch without the list, and the repair |

A hosted start, a real poweroff and the time of a real boot are not measured.

## Component checkpoints (v10)

`relais-worker -agent-split-checkpoints` opts new calls into v10; it is off by
default. Every worker and control process must support v10 before enabling it.
An adopted v10 call keeps that format with the flag off. Older binaries cannot
restore v10; end all v10 calls before rolling back. v8/v9 calls retain their
legacy state key and encoding. This is the ADR 0012 **bridge release**: it can
read, write, renew, transfer, and release live v10 calls with new-call split
admission off. First roll **all** state-reading/mutating participants (workers,
control, cleanup and listing paths) to the bridge, with common keys and compatible
registrations. Verify that no old participants remain. Enable admission per
pool only after #197 (default crash proof), #198 (traffic and capacity), and ADR
0012 slice G (separately approved paid managed-store acceptance) pass. For
rollback, turn admission off first and retain a full v10 writer and
lifecycle implementation until every v10 call ends or drains. Only then return to
v0.2. A reader-only build is never a safe rollback target. There is no
history truncation, downconversion, or legacy shadow write.

New v10 custom sessions use 3,072 raw working bytes and 8,192 raw SDK History bytes
when limits are zero. Save/Restore cover both fields as one accepted pair. Legacy
v8/v9 zero limits keep the 1,024-byte working-only profile; v1 keeps its 8,192-byte
working ceiling. Explicit settings keep their meaning. The working ceiling is
configurable up to 64 KiB; larger components require actual encoded-size and rate
admission. Split captures use a 6,144-byte hot cap, a separate 2,048-byte
host allowance and separate move memory. No state is truncated.

Split rate/burst defaults are 70,000 B/s and 40,960 B, independently of legacy
81,920 B/s and 28,672 B. The hot reservation is `10*6,144+6,144 = 67,584 B/s`,
not the whole transaction times cadence. Cold history and key rotation share
spare tokens. Intent writes and active history holds preserve one hot checkpoint.
Required adoption and transport writes without a hold can spend their full
carried quota. A store-chosen rotation during such a write can consume that
reserve; 70,000 B/s refills one maximum hot checkpoint within 100 ms. A separate
rotation budget needs a store API change and is outside this slice.
Zero cap/rate/burst flags select the session profile; explicit values keep their
meaning in either layout. Legacy cap/rate/burst stay 7,168 B / 81,920 B/s / 28,672 B.
Split startup refuses infeasible cadence in either profile and registration fit
failures in the split profile. A legacy registration-fit failure only logs one
warning per registration, naming its shortfall and the restriction on legacy
adoption. For example, a 6,144 B explicit cap at 70,000 B/s starts with a warning
that a default v2 registration needs 6,932 B in legacy format (788 B short).
An explicit 3,072 B working / 8,192 B history declaration starts at split
defaults, but its legacy encoding needs 9,660 B (2,492 B above 7,168 B).
Only split workers check legacy-mode restore/adoption size in `ResumeSession`.
They compare the actual encoded durable snapshot plus the existing 42 B envelope
reserve with their legacy-resolved cap, excluding separately bounded move-only
payloads. The declared-fit startup warning is conservative. An oversized snapshot
returns typed IncompatibleAgent/Restore before application construction, callbacks,
lease renewal, transport resume or checkpoint writes. Factory-only embedders get
the same check; provide named Registrations for startup warnings. Legacy workers
retain their existing restore behavior. A rollback source admitted that session
under its own cap, so this check normally permits its restore; it refuses only if
the session's state grew past that cap since its last admitted capture. Ownership
Transfer precedes target resume: planned moves roll back to the source on a
definitive refusal; takeover excludes that target and retries within the existing
sequence/attempt budget. Incompatibility refusals consume that budget: several
incompatible targets can cause loss before a compatible target is tried
([#241](https://github.com/relaishq/relais/issues/241)); this slice does not change that behavior.
During a mixed rollout, keep each split worker's legacy
profile able to fit your registrations (zero/default declarations fit the default
profile) so legacy calls can move there. No state is truncated to fit.
The real codec test `TestSplitFullSizeCallFitsHotCap` encodes 5,984 B hot (160 B
headroom): a 1:1 two-track call with fixture IDs, IPv6, maximal counters,
3,072 B working state and the full 2,048 B host allowance. It does not bound
arbitrary negotiated text or SSRC growth. Actual encoded admission refuses
larger Saves. `TestSplitTransportGrowthRefusesSaveWithoutLosingCall` verifies
typed Capacity delivery, rollback and continued input/checkpoints.
**Pending:** the revised-default full-size hosted run. Keep split admission off
until whole-window and worst contiguous 10-full-second phase means both fit
131,072 B request+reply per call-second; churn needs at least ten full bins.

History admission checks the candidate
transaction plus that hot reserve before acceptance, with a maximum transaction
also reserved for an unresolved writer. An admitted pair holds a byte reservation
until a matching acknowledgement; older captures and rotation cannot spend it.
Refusals restore the pair and report typed
Capacity before acceptance. Local tests cover continued transport checkpoints
after refusals and near-limit move/drain adoption; loaded timing acceptance
remains with #198. Successful debits include changed
ciphertexts and published metadata/field bytes. Exact moves preserve quota and
reserve one maximum in-flight transaction. Transport stays on its 100 ms clock
and side effects retain forced checkpoint barriers. Store failure is not app
Capacity.

A bridge using explicit legacy-only budgets can start for legacy calls but
refuses v10 adoption with typed Capacity when its burst cannot hold two maximum
v10 transactions. For example, an explicit 28,672-byte burst cannot adopt v10
at the default transaction bound. Keep compatible split budgets across every
pool participant, even when its new-call admission flag is off. No state is
truncated or converted to fit a smaller target.

The additive `sessionstore.ComponentStore` API saves a complete capture with
`CommitComponents` and restores it with one primary `ReadComponents` script.
The returned tuple includes the lease, authenticated components, publication
metadata and store-clock sample. Missing, corrupt or mismatched components
fail closed through recovery loss; history is never replaced with an empty
value, another bank or legacy state. The private v10 restore/export envelope
contains component bytes, never Redis pointers.

All session keys use the existing escaped `{sess:ID}` hash tag. V10 has eleven
keys: the five ownership metadata keys, `setup:T`, `checkpoint:T`,
`work:T:0/1` and `history:T:0/1`. The legacy `state:T` is outside this set;
there is no dual-write. `setup` is a hash with two precreated banks. Both app
banks are also precreated. After the existing fenced sequence reservation,
one commit script checks ownership, epoch, expiry, ordering, expected checkpoint
and app root, setup identity, key types and bounds before any component write.
It overwrites inactive banks, installs expiry, then publishes `b`, `m` and `t`
in one final checkpoint `HSET`. Progress commits retain unchanged setup,
working and history ciphertext. Setup changes are refused. Renew and Transfer
extend every existing key to the same absolute lease expiry; Release, pruning
and fresh Claim remove preparations as well as published values. Lease length
remains 34 seconds and metadata retention defaults to five minutes.

Every changing capture passes encoded-size admission; a refusal is typed and
never truncates bytes. Hot captures use the existing cadence. Unknown commit
replies are settled against the exact published tuple before another capture
can be acknowledged, so a lost reply does not double-debit the write quota.
The durable quota includes the selected commit's actual component write charge.

Components use versioned AES-GCM/HKDF domains and keyed digests. On the first
commit with a new active master key, setup and every referenced old-key part
are re-encrypted into inactive banks before publication. If only rotation's
extra bytes exceed the session write budget, the ordinary commit continues
using old-key references and rotation is retried later. Unreferenced old banks
do not need their keys to restore a published tuple.

Worker and control binaries configure their key rings **only through the
environment**, never key flags or command-line values:

- `RELAIS_SESSIONSTORE_KEY`: active 32-byte key, hex or standard base64.
- `RELAIS_SESSIONSTORE_KEY_ID`: active decimal ID, 0–255; default 0.
- `RELAIS_SESSIONSTORE_OLD_KEYS`: JSON object mapping decimal IDs to hex or
  base64 32-byte decrypt keys, for example `{"1":"<previous-key>"}`. It must
  exclude the active ID. Keep this value in the same protected secret source.

Control `GET /status` exposes `session_store_keys` with `state`, `counts` by
key ID, `unverifiable` record count and `observed_at`. An authenticated partial
scan has state `unverifiable`; its counts remain usable but cannot establish
that a key is safe to retire. One corrupt record or retired decrypt key does
not suppress the other counts. Checkpoint AEAD authenticates the reference IDs
without opening setup/work/history payloads. Inventory scans all primaries and counts only
published references (five for a v10 tuple, one for legacy state). A current
empty count is meaningful only with the retirement conditions above. Stale or
failed scans are labeled and retain their last counts/time; counts are null
before the first successful scan. The cache refresh interval is five seconds,
with each scan bounded to one second. This is a sampled retirement aid, not
a cross-primary transaction. See [ADR 0012 section 1](../adr/0012-agent-state-store-schema.md#1-schema-and-commit-protocol).

## Harness and tests

`callharness.Options.SessionStore` chooses the store; nil selects Memory. The
caller owns its lifetime. `RELAIS_TEST_REDIS_ADDR` enables Redis tests under a
fresh random prefix, removed by SCAN/DEL at cleanup. An absent or unavailable
explicit endpoint skips local Redis tests. Set `RELAIS_TEST_REDIS_REQUIRE=1` to
fail when the endpoint is missing or unreachable. PR race unit tests require
Redis. Tests that start their own standalone Redis require
`RELAIS_TEST_REDIS_REQUIRE=1` or `RELAIS_TEST_REDIS_CLUSTER=1`; an endpoint alone
is not permission to launch a local server. With either switch they strictly
require `redis-server` and a generated `en_US.UTF-8` locale. Without either
switch they skip before checking tools or locales. The PR call-harness job
starts Redis from the Ubuntu package and waits for its PING reply. Its short step
clears the Redis address and disables required mode; a separate race step runs `TestRelayUncertainTransferSurvives`
with Redis required. Full-matrix race and timing steps require Redis for all
Redis harness scenarios.

Use a dedicated throwaway loopback Redis with persistence disabled. Never use
another Redis instance or flush shared data. Storage stream/group tests and
storage benchmarks skip before constructing a
client when `RELAIS_TEST_REDIS_ADDR` is unset, unless required mode is enabled.
Required mode fails on a missing or unreachable endpoint. Benchmarks use random
prefixes and delete only their own keys during cleanup. For an optional skip
check, unset the test address and requirement; there is no test default to 6379.

```sh
RELAIS_TEST_REDIS_ADDR=127.0.0.1:PORT go test -race -count=1 ./pkg/... ./internal/...
RELAIS_TEST_REDIS_ADDR=127.0.0.1:PORT go test -race -count=30 ./pkg/sessionstore
RELAIS_TEST_REDIS_ADDR=127.0.0.1:PORT RELAIS_HARNESS_REQUIRE_FFMPEG=1 make test-harness
RELAIS_TEST_REDIS_ADDR=127.0.0.1:PORT RELAIS_HARNESS_REQUIRE_FFMPEG=1 make test-harness-timing
```

The shared suite covers both stores; media scenarios cover planned moves,
ten-call drains, twenty hard kills, stale snapshots and interrupted keyframes.
Fault tests cover dropped replies, failed settlement, delayed commands and
snapshot replay. Encryption tests scan all keys for synthetic DTLS/SRTP secret
fixtures in raw and base64 forms. `TestLeaseOperationLatency` logs local p50/p99
API latency from 100 samples; these are not production network measurements.

### Store check at control startup

At each start, control asks every primary for `INFO`, `CONFIG GET maxmemory-policy` and
`CONFIG GET *append*`, within one second in total. It logs one `store guarantee level=` line and shows the result as
`store_requirements` in private `GET /status`. The levels follow
[ADR 0017](../adr/0017-scale-to-zero-store-and-control.md#required-at-both-levels).

| `level` | Meaning |
| --- | --- |
| `no-known-gap` | The settings show no eviction, a primary, every write synced to disk, and no connected replica. This is not proof of the full guarantee. |
| `weaker-during-failover` | A crash or failover of the store can lose acknowledged writes. Calls with a move, takeover or create at that moment can glitch or drop. |
| `unsupported` | The store evicts state, or the address is a replica. Control **refuses to start** when eviction is on. |
| `unverified` | The store refused or hid a setting. Ask the provider, or use its own API. |

Each of `eviction`, `primary_role` and `durability` has a `state` (`met`, `not-met` or `unverified`)
and a `detail`. The worst primary decides. A refused read is never
`met`, and a known gap decides before a hidden setting, also for the `level`.

The check reads settings once, so it does not see a later change. At every level these
points stay open: that a proxy sends each command to the primary, that a disconnected
replica is not promoted, the clock skew across a failover, and latency under load. A service can have a durability that Redis settings do not show; its
state is then `not-met` or `unverified`.

### Qualify the reference store

Redis and Valkey must use `maxmemory-policy=noeviction` to preserve Relais
state under memory pressure. The AWS preview binds this policy in the template.
After deployment, acceptance requires each store member's applied parameter
group to report `noeviction` through ElastiCache. See the
[preview store acceptance check](../../deploy/aws/README.md#store-acls-and-durability).

Select `STORE_PROFILE=redis-reference` to exercise the standalone Redis adapter
and encrypted Redis frame cache on one isolated primary. This matches the
process settings `-redis=<primary-host:port> -redis-cluster=false` with the
worker frame cache enabled. For qualification, start a dedicated Redis from
the repository root. Set `PORT` to an unused loopback port other than 6379 and
use an empty data directory on a filesystem that supports fsync.

```sh
redis-server scripts/dev/store-profile/redis-reference.conf \
  --port "$PORT" --dir "$(mktemp -d)"
```

Run the qualification from the repository root in another terminal with the same port.

```sh
RELAIS_TEST_REDIS_ADDR="127.0.0.1:$PORT" \
  make qualify-store STORE_PROFILE=redis-reference > qualification.json
```

The runner checks the primary role, standalone topology, AOF status,
`appendfsync always`, fsync during rewrites and `noeviction` before exercising
the store. It then runs both complete test packages under the race detector with
a 20-minute timeout per package. The shared fixtures declare their backends.
New tests run automatically. The delayed-write fixture must also report a pass
from the selected Redis endpoint.

After the run, stop the dedicated server with `redis-cli -p "$PORT" shutdown nosave`.
Go test output goes to stderr. The JSON on stdout includes total wall time in
seconds and terminal case results grouped by backend. The `local` group covers
offline fixtures such as script goldens, key-slot audits and simulated peers.
Passing grouping parents are omitted from the counts.

Cluster cases and the two standalone subtests that start another Redis appear
as `not-selected`. Each has a reason in `not_selected_reasons`. An unexpected
skip, a missing backend result, a failed test or unreadable Go test output
makes the command exit nonzero. A failed endpoint check stops the run before
the package fixtures write. ADR 0017 requires separate evidence for deployment
failover durability, clock skew and latency under load.

### Measure the local reference under load

With the dedicated reference primary above running, use a freshly started
primary for the study so the first arm includes cold script loads. Only that
first arm (echo) pays the cold-load cost; later arms run with warm scripts. From
the repository root run

```sh
RELAIS_TEST_REDIS_ADDR="127.0.0.1:$PORT" make measure-store-load
```

The driver checks the live role, AOF and eviction settings before admitting
calls. Five arms share the primary and its script cache. Each uses a separate
key prefix of equal length. Each arm starts fresh relay, control, worker and
caller processes. Control and all workers run with `-scale-to-zero-store`.
The operator retains ownership of Redis and stops it after
the run. Allow about six minutes plus build time.

Use a quiet machine. On a busy one the callers send late, and the move and
takeover times say nothing about the store. The verdict is then often
inconclusive, but it can also be a failure. `scale-to-zero-gates.yml` runs the
study every night, each time on a fresh GitHub-hosted Ubuntu runner with the
append file in memory, because a runner disk can stall. To include a real disk,
put the Redis directory on it and start Redis with
`--latency-monitor-threshold 20`; `redis-cli latency history aof-fsync-always`
then shows the stalls.

The offered load is two concurrent callers, one per generator process. All
arms use the same seeded Opus and VP8 input, media rates and 30-second media
window. The first three arms move one call at six seconds. They use stock
echo, the 3,072-byte working state / 8,192-byte history agent, and its churn
fixture. The agent requests a forced intent checkpoint every 250 inputs.
Starting at input 400, the churn fixture changes history on every audio input
and counts the typed capacity refusal after rollback. The churn measurement
begins at nine seconds. The final two arms place both calls on one worker to
measure crash takeover followed by a move, and a drain. Generator validity
applies independently to each arm.

The command prints the path to `raw.verdict.json` beside `raw.json`. A pass
exits zero. A measured failure exits nonzero and takes precedence over
incomplete evidence. An inconclusive result also exits nonzero. Keep the raw
caller and diagnostic records locally. To grade the same bytes again, run
`python3 scripts/ci/store_load_report.py path/to/raw.json`.

- The verdict records the Git revision and dirty flag of the driver, all five
  executable digests, Redis settings, fixture, sample cadence, call count,
  generator limits and verdict, and digests of the raw report and grading code.
- `ages` records nearest-rank p99, maximum and coverage across per-call 100 ms
  samples. Checkpoint age starts at the last successful write. Snapshot age
  starts at capture of the corresponding media counters. Both p99 limits are
  550 ms. The individual takeover decisions retain their own safety verdict,
  ages, loss cause and session ID. Per-arm results include moves, drains, live
  and lost calls, decryption and cleanup.
- `traffic.totals` compares exact command, request-byte and reply-byte sums
  across all phases and all one-second bins. Phase boundaries use elapsed
  seconds on the observer clock. On macOS, each arm's raw
  `measurement.store.host_load` records the one-minute `vm.loadavg` at setup,
  each phase change, and the end of cleanup. A missing sample means the
  host load was unavailable. The grader does not read it; it lets a move-gap
  failure be told apart from host load (see #633). Setup, hangup and cleanup count toward
  lifecycle traffic per **media call-second**. The whole media window includes
  the scheduled events. Steady and churn rates and each measured phase's
  worst contiguous ten full seconds are graded separately. No window crosses
  a phase boundary. Limits are 100 commands and 131,072 request plus reply
  bytes per call-second. Every wire attempt counts, including retries,
  NOSCRIPT replies and script reloads. Driver probes bypass the wire observer.

A hosted deployment needs a separate run record tied to its own revision,
builds, settings and topology. Before running it, privately record the owner's
approval, cost cap, workload, repetitions, time limit, abort triggers, retained
resources and cleanup owner. Apply the same age and traffic ceilings to
that deployment's raw measurements. The shared `trace_totals`,
`validate_phase_tiling` and `rolling_phase` functions in
`scripts/ci/split_capacity_report.py` accept the phase and second-bin records
described above. Keep observed billing units in the private run record.
Local load evidence covers this primary on this machine. A1 covers integrated
store outages.

#### Local measurement, 2026-12-05

One run of the uncommitted measurement driver on base
`b86b5175e09afa8fd077cd17a93a1915db8e4446` used Redis 7.0.11 and took
341 seconds of observation. The raw report has SHA-256 digest
`3ef5db011b2e28d4b0401c8a92875e275d9266acb6b06dce7aaeb8e65f82aeea`.
The raw report records the five executable digests for this dirty build.
All five two-call generators were valid and all phase totals reconciled.

| Arm | Checkpoint p99 / max (ms) | Snapshot p99 / max (ms) | Lifecycle commands / call-s | Lifecycle bytes / call-s | Worst main-phase 10 s bytes / call-s |
| --- | ---: | ---: | ---: | ---: | ---: |
| Echo | 32.8 / 36.0 | 42.1 / 45.9 | 91.98 | 69,286 | 60,828 |
| Steady agent | 122.2 / 127.4 | 131.6 / 137.7 | 89.75 | 104,638 | 97,176 |
| History churn | 125.1 / 133.8 | 139.2 / 151.3 | 93.23 | 127,784 | 128,180 |
| Crash takeover and move | 123.9 / 136.0 | 134.2 / 146.9 | 89.58 | 104,378 | 96,544 |
| Drain | 133.1 / 141.8 | 142.6 / 156.7 | 89.62 | 104,134 | 95,916 |

**Overall verdict — fail.** All five arms met the store limits. During churn,
the observer counted 161 history writes, 80.52 commands and 127,412 bytes per
call-second. The agent recorded 1,789 capacity refusals. All ten forced
checkpoints in the steady arm succeeded. Both crash takeovers succeeded.
Every arm ended with zero lost calls, zero observed decryption failures and a
passing cleanup check. Echo, steady agent, crash takeover/move and drain
failed the existing video move-gap threshold. These results apply to this
single local run.

#### Planned move gap, 2026-12-27

One run each, on one machine with Redis 7.0.11, before (`6ca99831`) and after
the transfer was prepared ahead of the hold. The video gap limit is the
baseline p95 plus 50 ms, about 85 ms.

| Move | Pause before / after (ms) | Video gap before / after (ms) |
| --- | ---: | ---: |
| Echo | 57.6 / 38.5 | 88.4 / 54.4 |
| Steady agent | 64.4 / 42.5 | 96.5 / 56.2 |
| History churn | 60.5 / 43.4 | 61.8 / 62.1 |
| After a crash takeover | 46.4 / 43.4 | 57.9 / 53.5 |
| Drain, two calls at once | 83.9, 93.6 / 62.3, 62.4 | 100.8, 109.7 / 79.0, 94.9 |

The drain arm still fails its gap limit. Most of its remaining pause is the
target's adoption (44.7 ms). One durable write took about 4 ms on this machine
(macOS); other disks differ.

Each new profile create adds two control-slot reads to the admission budget, one for the dispatch record and one for pending membership.
