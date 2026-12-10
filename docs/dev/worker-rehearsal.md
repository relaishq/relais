# Worker replacement rehearsal

The `part-w` job runs the worker-loss procedure twice. Each runner gets its own two-member group, two relay hosts, control and signaling host, TLS store, and Pion audio/video caller. Both executions lose the owner of the first call in case A. In case B one group shuts down its chosen member through systemd and the other removes its member abruptly. The judge must observe the corresponding move or takeover. The caller uses ordinary placement for the third call in A.

**Simulated provider events.** The local group selects members from its own inventory. Its activities describe confirmed container creation and removal. Docker supplies a new writable root, container identity and interface on each launch. Group metadata and role-scoped secret delivery use local files. The creation signal on a later worker is refused. The template must read the simulated completed group state, then finish its real readiness check. All service hosts share the runner kernel clock and use a local time reference.

## Host parity

The template source commit covers the deployment document, user data, unit files and boot scripts. Rendering checks the embedded copies against the files in that same Git tree. Server release version, source commit and archive digests are separate pins in `internal/operatorrehearsal/part_w.go`. The container base is pinned in the rehearsal Dockerfile. The stock host image is an explicit deployment input and must be verified separately at paid setup.

| Role | Supplied by the stock host or service | Supplied by production boot | Rehearsal observation |
| --- | --- | --- | --- |
| Both relay hosts | Root for user data, Bash, Python 3, curl, SHA-256, package manager, account tools, sysctl, systemd, chrony, network and package access | Digest-checked relay, relay account and units, store credential, kernel settings, and nftables from the package manager | Check a clean root and absent nft before boot. Require working nft and both active relay units after boot. |
| Initial and replacement workers | Same stock commands, an assigned private address and a route to control | Address and name discovered by the boot script, verified worker binary, empty initial state, worker account and unit, store, snapshot and registration credentials | Require real metadata rendering and systemd readiness. After the creation window, require the failed signal and successful group-state read. |
| Control | Stock commands on the shared host, routes to both relay slots, worker callback addresses and store | Verified control binary, control account and unit, role environment with store and worker registration credentials | Require the active control unit. Read its private status, authenticated registration decisions and call leases. |
| Signaling | The same shared host, private route to control, and an HTTPS entry point for callers | Verified signaling binary, signaling account and unit, bearer token delivered by systemd with `LoadCredential` | Require the active signal unit and its credential source. Create and hang up real calls through authenticated HTTPS. |
| Store | Dedicated TLS endpoint, cluster slot coverage, role ACLs and credentials | Template declares the store and ACLs | Disposable single-node service on port 16453 with TLS and all slots. The worker ACL negative control must fail and recover. |
| Caller and management | A separate operator environment, CPU allocation, media decoder, trust roots and management transport | The caller and judge come from the tested operator revision | Runner CPUs are split between caller and services. FFmpeg checks identified video samples. A local TLS front and bounded container commands supply the test transports. |

Before a measured group mutation, two disposable workers attempt cold boot. One lacks the archive downloader. The other lacks access to the deployment registration credential. Each must fail at that dependency, take the closed-signal path and leave the worker unit inactive.

Part W pins the published v0.4.4 servers, which send worker handoffs to the call's own relay. After the boot controls pass, the rehearsal reads `private_http_contract` from the digest-verified archive’s `compatibility.json`. The pinned archive declares contract 16, so the rehearsal proceeds to the A/B worker-loss procedure. A contract-15 archive is refused with `release-lacks-control-receipts` before any fault. The adapter compares each worker’s `relay_pair_epochs` with the epochs read directly from both relays. For an orderly move, it reads `last_move_start` and `last_move` from the call whose control lease changed.

Control logs a single verified challenge digest after it authenticates a new worker. The rehearsal copies that digest into both the sent and answered challenge fields. The judge’s equality check therefore cannot detect a mismatch in this rehearsal. Registration evidence comes from control’s verification decision.

For an orderly handoff, control reports `last_move_kind=move`, the new worker lease and both move timestamps. The adapter checks that control’s rebuild start still matches the start observed under the original systemd invocation. Status has no per-move control process ID. The adapter uses that invocation for both the handoff’s control and its origin process, so the judge’s process-ID equality cannot independently verify which process initiated the move.

For owner loss in case A and abrupt zone return in case B, the group reads the caller generation’s monotonic clock immediately before and after a successful `docker kill` of the selected container ID. The default SIGKILL waits for container exit, by which time the worker process has ended. The group records this bracket with the retiring member’s verified process identity, before container removal and replacement boot. An orderly systemd shutdown produces no kill bracket.

The paid membership adapter must observe the abrupt end of the specific worker process and bound that observation on the caller generation’s clock. An accepted termination request alone supplies only the submission time. The procedure sets `worker-kill` on a takeover when the measured process matches the prior owner and the full bracket lies between submission start and the earliest control completion. If that evidence is unavailable, the judge keeps the wider takeover window.

Immediately before hangup, the caller reads each session’s current lease from control. After hangup, `Closed` requires ready control, a settled group and zero owners. It infers release only for sessions with an observed owner before hangup and a successful caller hangup. Control does not publish a per-session release receipt.

The optional `handoffRelays` diagnostic records the affected call’s assigned relay at the completed worker handoff. Slot 1 is the primary relay and slot 2 is the second relay. A missing or pending assignment leaves `assignedSlot` absent. Each case includes the relay epochs and cumulative counters in that same slot order. Compare the last settled read before the fault with the first settled read after recovery. In case A, both reads precede the third dial. Within the same relay epoch, an increase in `plannedReleases` or `replays` identifies where a planned hold or a takeover replay finished. An increase in `flowPromotions` counts routes confirmed by a worker’s answer to a caller binding request. These counters cover all calls on the relay. The judge uses its existing per-call evidence.

## Running on hosted Linux

Use three distinct workflow dispatches on refs pointing to the same operator commit. Each dispatch must finish both matrix jobs. Record both reports per run ID. The procedure has a 72-minute deadline within its 80-minute workflow step. If a case cannot fit its full budget, it refuses to start, leaving time for cleanup and the report. The caller discards Pion log text while its recorder counts SRTP decryption failures. Unexpected console output fails the step and sets `passed=false` and `outputFailure=unexpected-private-output` in the saved report. The public diagnostic contains only the fixed code. The report writer checks the typed per-call verdicts, pins and cleanup result against the deployment credentials and observed challenges before saving the artifact.

```sh
gh workflow run operator-rehearsal.yml --repo relaishq/relais --ref "$PIN_ALIAS" -f part_w=true
```

The privileged step on each runner uses the binary built from that checkout.

```sh
sudo -n ./bin/relais-gates rehearse -part-w="$SHUTDOWN" -prepared -trace-workers \
  -assets runtime/part-w-releases -output runtime/part-w-report \
  -commit="$GITHUB_SHA" -execution="$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
```

Admission requires three distinct run IDs, identical operator, template/boot and release pins, passing call rows, both shutdown paths, no latch and confirmed cleanup. Container observations cover the rehearsal only.

## Packet tracing

Part W dispatches enable tracing in the operator. The runner opens a filtered
Linux packet socket on its caller bridge and on each media host's service
interface. It arms both relays and both initial workers before dialing.
Replacement workers get a distinct collector between container creation and
service boot. The operator retains the sockets when a container exits and
finalizes capture before group cleanup. The published v0.4.4 release pins
and the delivery judge apply to both dispatch modes.

| Dispatch inputs | Expected evidence |
| --- | --- |
| `part_w_omit_echo=true` (either value of `part_w`) | One orderly job runs case A only. Call 3 loses one settled audio write after the protected handoff interval. Both neighboring payloads match. Its worker echo reaches caller interface ingress. The first absent receipt is the caller socket read. The rule counter is one. Case A passes with one fewer audio unit returned than settled and `budgetedLosses=1` on call 3. A successful diagnostic sets `diagnosticOmission.verified=true` and `passed=false`. |
| `part_w=true`, `part_w_omit_echo=false` | A normal traced dispatch runs both shutdown modes. Use three distinct dispatches on the same operator commit for qualification. |

The diagnostic installs one runner-local input rule for a future Opus echo
after two consecutive payload matches agree on its sequence and timestamp
progress. The rule matches the caller port, relay endpoint, SSRC, sequence and
timestamp. Its named counter is read separately before the table is removed.
The offline analyzer receives the ordinary delivery inventory and trace.
Only after analysis does the operator compare the finding with the chosen
ordinal and rule counter.

Each matrix artifact contains `report.json`, `trace.json.gz` and
`trace-manifest.json` once tracing starts. Compare the compressed file's
SHA-256 with `traceSha256` in the report and `sha256` in the manifest.
To reproduce the per-call findings offline, run:

```sh
go run ./cmd/relais-packettrace analyze trace.json.gz
```

For a normal run, the procedure, judge and cleanup determine `passed`.
Trace coverage and counts are diagnostic. A collector that cannot start
leaves an expected source missing. The other collectors and rehearsal continue.
The report's `trace` object and the manifest record `complete` for capture
coverage and `countsMatch` for agreement with every measured judge row.
An archive or manifest write failure sets `trace.artifactFailure` in the report.
The omission diagnostic requires complete coverage, matching counts and
successful publication in addition to its independent omission evidence.

The manifest lists settled writes, losses, localized losses and incomplete
coverage for each collected call. Call aliases 1–3 are case A calls 1–3.
Aliases 4–5 are case B calls 1–2. The archive groups numeric events in
chunks of at most 512 per source. Source 1 is the caller application, 2 is
its bridge, 3–4 are the relays, 5–6 are initial workers and 7 onward are
replacement incarnations. Each event carries the caller UDP port, a boundary
code and runner monotonic nanoseconds. Header receipts carry the RTP SSRC,
sequence and timestamp. Socket writes include requested length, actual byte
count and a fixed error code (OK, closed, timeout or other). The kernel filter selects Opus on the rehearsal's
IPv4 UDP legs and adjusts its capture length for the private caller address
family. The artifact stores numeric fields only.

A finding brackets a loss between two observations. A worker ingress/egress
gap includes the socket queues and worker processing. Inconclusive anchors,
unexplained worker egress between anchors, a conflicting echo timestamp,
replay, conflicting paths or an owner change across the missing write yield
`unlocalized`. The analyzer can establish a new mapping from adjacent
payload matches on the new owner. A missing final receipt on a retired worker can coexist with a finding on a
replacement. The analyzer reports the open tail in source-local nanoseconds.
Version 1 uses the shared runner clock and requires final, clean receipts on
the path between the two matched neighbors.

For hosts that can disappear before finalization, use
`packettrace.NewCheckpointJournal`. Call `Checkpoint(source, sequence)`
starting at one, and save each returned chunk before advancing the sequence.
On each timed poll, read through the first chunk with fewer than 512 events,
then wait for the next poll. This seals an interval even on a quiet socket.
The call returns detached data and supports retrying a sequence. Close the collector and fetch the remaining
chunks through the final receipt when possible. Preserve the expected source
inventory, sequence numbers, cumulative counters, call delivery cutoffs and
missing final receipts when assembling the version 2 archive. Each source can
contribute one full journal budget (128 MiB of uncompressed JSON). A quiet
checkpoint advances the last interval that survives loss of its host.

The application stream counts callbacks that arrive after each call's
delivery cutoff. The analyzer reports `lateApplicationEvents` for that call.
A late receipt that matches a lost packet or either mapping anchor withholds
the finding. If only its counter survives, every loss on that call remains
unlocalized.

Supply each remote stream's offset to the application journal and its maximum
uncertainty over capture. `Journal.Now()` reads the clock to calibrate.
A missing clock bound withholds localization. The analyzer widens each
loss window from the earliest packetization of the target and its two anchors
through delivery collection by that uncertainty.
Reordered echoes can arrive after both neighbors. Only continuous checkpoints
on the observed path can certify the entire window. Missing chunks, capture
drops, parse failures and cap hits leave their intervals uncovered.
Each packet socket requests a 32 MiB receive buffer before binding. Its stream
receipt records the kernel-reported effective size in `receiveBufferBytes`.
Compare the hosted step time with a clean baseline to measure the two-minute
overhead target. The manifest records arming and finalization time, peak
caller CPU per allocated core, peak interval p99 lateness, sent frames and
skipped ticks per case. Before the measured procedure, the dispatch checks
the Linux socket filter in a fresh loopback-only network namespace.
