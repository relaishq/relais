# Operator session core

`relais-gates session -config FILE [-spool DIR] [-timing-evidence FILE] [-coverage-adapter FILE]` accepts one init and runs the
public `RunSequence` over JSON Lines on stdin/stdout. Stdout contains protocol
frames only. The private JSON configuration supplies `parameters` (the existing
process endpoints), two release `pins`, clock `bounds`, `architecture`,
caller `endpoints` and `token`, and an absolute `judgeBinary` path.
Optional `callerIdBase` allocates caller identities after setup callers.
Optional `clockTiming` states the clock poll period and the host read latency;
see [Timing budget for slow host reads](#timing-budget-for-slow-host-reads).
The binary is checked against Init's judge SHA-256 before resource requests;
release pins are bound to Init's scenario. No release build or download occurs
inside a gate. `-spool` binds an agreed local blob directory without putting its
path in artifacts. Configuration and the spool are local inputs, not public
reports. `relais-gates version` emits the unchanged protocol-v1 hello.

Paid runs build the caller (`relais-load`) and judge from the same public
operator source commit G. G may differ from the deployed release A and its
upgrade target B. The session verifies the judge binary hash and requires
`scenario.caller.sourceCommit == scenario.judge.sourceCommit`. Caller manifests,
registrations and pooled evidence must use that same source; mixed caller
sources or a different registration source refuse qualification.
The session does not check `scenario.caller.sha256` against the running caller.
The caller echoes `PublicSHA` from its manifest, so proof that the caller binary
is the operator-source build rests on the operator's build binding.

Server identities remain A/B. `scenario.releaseA` and `scenario.releaseB` bind
the runtime release pins. Fresh host inventories independently prove each
server's release before effects and evidence collection. The deployed source
is never rewritten to G. The scenario digest and measured clock receipt bind
all these identities. A source change requires new caller/judge builds and
new bound evidence; this rule alone does not establish paid readiness.
The main rehearsal may retain the release caller and judge. Its head-caller
diagnostic keeps the release plan/judge and separately records the head build;
it does not prove the G/G-on-A/B tuple. `TestSessionOperatorCallerReachesJudge`
exercises that tuple with synthetic resource replies and a local judge probe.

Numeric timing diagnostics are written as JSON Lines to stderr by default.
`-timing-evidence FILE` requires an absolute path and writes a new local file
with mode 0600; an existing file is never overwritten. Place this file outside
any temporary state directory that the launcher deletes. The operator owns
persistence of this output. Rehearsal uses the same recorder in its diagnostic
log. A write error prints `operator-timing-evidence-incomplete` to stderr after
the session. It does not change the session exit code or final result.

Each `numeric-timing` record is a **cumulative** pool snapshot with a sequence
number. Use the final snapshot (`final: true`) for totals. Phase, call and move
are zero-based indexes in that snapshot. Event is the scheduled event index;
-1 means that no unique join exists. These are never deployment identities. Every event
retains mapped start/end lower/upper/width in nanoseconds since caller start,
available metric duration bounds, and audio/video gap and baseline bounds.
The optional version-1 `timing_evidence` caller section records the original
mapping before planned-move correlation, host offset bounds, drift ppm, probe
residual intervals, four probe timestamps, signed event-age intervals and the
anchor distance and per-side drift allowance used for each mapping. The probes
that set the intersection endpoints are identified by their numeric indexes.
Both binding-probe indexes are -1 when mapping fails.
The planned-move section records raw span, host allowance per side, rate input
and the resulting span bounds, including the existing zero clamp.

Content candidate rows retain each distinct label/trust/failure state for
`first_content` and `first_new_content`. Each state also retains its minimum
and maximum evaluated start and end. These optional ranges are absent in earlier
version-1 records. Representative start/end, packet-resume,
source-send, prior-receipt, keyframe-request and decoded-frame times, plus branch
membership flags and explicit witness-change flags show which boundary changed
when labels disagree. Change flags compare with the first row for that metric.
They are representative cells, not a full replay history. `host-clocks` records retain
error/rate measurements and measurement times for each actual four-host refresh;
raw tracking text is removed. Clock evidence now writes `version: 2` (the
previous unversioned shape is version 1). Version 2 covers recorded diagnostics,
including optional frontend clock falsification records.
Protocol, result, numeric media timing and judge input formats are unchanged.
Only fixed host slots and content labels survive this projection. No deployment
identities or addresses are included.

The clock check takes the frontend host from the inventory component `signal`.
It takes the control host from the inventory component `control`.
A missing or duplicate component means missing independent clock evidence.
Inventory that has not been read also means missing clock evidence.
All four slots (`relay`, `w1`, `w2`, `shared`) must still have a clock row.
The control bound is the sum of the frontend and control host errors.
The worker bound is the frontend error plus the larger worker error.
The drift bound is the frontend rate error plus the largest rate error among
the control host and both workers. If frontend and control share a host,
the check still adds both errors.

Each host sample also retains `trackingLog`: newly read rows, a cursor, the
session's armed time (`runStartUnixMs`) and break records. A session keeps each
host's live cursor and sends it on the next read. The cursor binds device/inode,
byte position, a trailing-content hash, daemon boot/PID/start identity, the
previous row and wall/monotonic read brackets. The first read returns recent
complete rows from at most 64 KiB of log history. A read without a cursor records
an initial `cursor-gap` only with an armed run start (`runStartUnixMs > 0`).
The gap runs from the run start second to the first kept row if that row is
in-run. If it keeps no row and the read occurs after the run start, the gap ends
at the read time. A first kept row before the run creates no initial gap.
Later reads resume at the cursor and read through EOF up to 64 KiB. An additional
encoded-size budget keeps rows and breaks below the host unpack limit. These two
limits create no additional break; the next read resumes at the cursor. A batch exceeding
the existing compressed wire limit drops its rows and records a gap instead of
failing the clock read; the cursor still advances, so those rows are not read
again. The replacement gap preserves the earliest start of all in-run breaks.
Partial final lines wait for the next read. An oversized line
records one loss break and is discarded through its newline or the current EOF;
the cursor remembers whether later bytes still belong to that discarded line.

Continuity uses row timestamp gaps greater than 60 s, inode, anchor and size
checks. Time between host reads alone does not create a break. Rotation, loss,
restart, wall steps, source changes, non-Normal leap status and inconsistent
bounds also produce recorded breaks. Wall steps use the change in realtime
minus monotonic time, allowing both read widths plus 1 us for read resolution.
Public rows omit `reference` entirely; a source change is retained as a break.
Only byte position and a hashed anchor survive from the private cursor.

Chrony's `chrony.conf(5)`, `log tracking` format has 14 whitespace-separated
columns: UTC date, UTC time, reference (server IPv4/IPv6 address or refclock
name), stratum, frequency (ppm), skew (ppm), offset (s), leap letter, combined
source count, offset standard deviation (s), remaining correction (s), root
delay (s), root dispersion (s), and maximum error (s). Repeated banners and
column headers are skipped. There is no residual-frequency column. Column 14
is chrony's error bound since the preceding update, including remaining
correction and frequency uncertainty. Self-consistency records a break when
`abs(offset_k) > maxerror_k`; the reader does not age a previous row or parse
`maxclockerror` from configuration. The rehearsal config enables `log tracking`
in `/var/log/chrony`, sets `maxclockerror 1`, and retains `chronyd -x`.
The AWS preview template sets the same tracking log and `maxclockerror 1` with
an 8 s poll, about 15 updates per 120 s
([time sync](../../deploy/aws/README.md#time-sync-for-clock-admission)).

Rows and breaks have `beforeRun`: true only when the row's entire timestamp
second, or a break's entire interval, precedes the session armed time. A second
that straddles that time counts as in-run. Breaks overlapping the run count as
in-run even if they start earlier. Undated loss records conservatively count
in-run. Historical rows and breaks remain recorded; rehearsal acceptance counts
only breaks with `beforeRun: false` and checks coverage of in-run timestamps.

Receipt-bound lease admission protects faults. Retained timelines qualify event
windows, as described below. Attempted refreshes
with a failing host also retain a
non-zero `At` and available host timelines, including in batch mode. Such
failed refreshes count toward the recorder's 256-refresh cap, but do not enter
the runtime's successful sample cache or make a failed gate succeed.
For rehearsal acceptance, inspect all four slots in `host-clocks` JSONL or
report `clocks`: require version 2, usable per-host cursors, a continuous row
timeline covering the run including its tail, no in-run breaks, and zero
`omitted_refreshes`. An empty batch or a non-zero `At` alone proves no coverage.
Coverage uses the receipt bounds, as described below.

## Clock selection and binding

`relais-gates clock-select -evidence admission.json -policy policy.json` writes
a version-1 receipt and its SHA-256 digest to stdout. Refusal exits 1 and writes
a fixed reason to stderr; it emits no receipt. The command performs no host,
caller or judge operations. Production resource runs require this receipt and its
evidence in Init. `BindClock` recomputes both digests, validates launcher policy,
run, roles, caller flags and drift, and independently reads the frozen rows.
It runs before media in calibration, the resource sequence and the head phase.
A missing receipt refuses; bound/drift disagreement returns
`gate-caller-bounds-differ`. Unbound sessions are for setup only.

### `relais-gates clock-admit`

`clock-admit` runs the whole admission for a launcher: it seeds tracking
cursors, starts the probe helpers, collects for the 150 s admission
deadline (first selection at 123 s; longer for a slow transport, see below), selects bounds with the supplied policy and
binds the receipt to the plan. The rehearsal runs the same Go path
(`operatorrehearsal.ClockAdmission`, `collectClockSelection`,
`BindClockAdmission`); it additionally cross-checks the `clock-select` CLI.

```bash
relais-gates clock-admit -plan plan.json -policy policy.json \
  -host-command /abs/host-command -output /abs/admission
```

All four flags are required. `-output` must be an existing directory.
`-host-read-latency-ms MS` and `-poll-seconds S` are optional; see
[Helper setup budget and admission window](#helper-setup-budget-and-admission-window).
`policy.json` is the launcher policy shown below; there is no default.
`plan.json` is a closed schema that holds only values known before measurement:

```json
{
  "runId": "run-1",
  "frontendSlot": "shared",
  "controlSlot": "shared",
  "callerLeapMode": "unsmeared",
  "helpersUntilUnixMs": "1792890000000",
  "addresses": {"relay": "192.0.2.1", "shared": "192.0.2.2", "w1": "192.0.2.3", "w2": "192.0.2.4"},
  "scenario": {"schemaVersion": 1, "digest": "<plan identity>", "gates": ["rollout"], "template": {}, "releaseA": {}, "releaseB": {}, "judge": {}, "caller": {}}
}
```

`addresses` are the private IPv4 addresses the probe helpers listen on and
probe; they never reach an output file. `helpersUntilUnixMs` is the session
deadline: helpers stay available until then. `scenario` is the unbound plan.

The host command is the launcher's own executable. The gate calls it as
`PROGRAM SLOT run ARG...` (run `ARG...` on that host with the given stdin, print
its stdout, exit with its status) and `PROGRAM SLOT detach ARG...` (start
`ARG...` on that host and return at once). The gate sends only its fixed lease
reader (`sh -eu` with a script on stdin) and the embedded `clock_probe.py`
helper. Host stderr is discarded.

Plan identity and runtime binding are separate:

- `operator.PlanIdentity(scenario)` is the scenario digest with no clock
  receipt. Every input is known before a host exists, so a readiness check can
  compare it before deployment. `plan.json` must carry it as `scenario.digest`.
- `operator.BindRuntime(scenario, receiptSha256)` returns the same
  `planIdentity` plus the bound scenario: the plan with `clockReceiptSha256`
  added and `digest` recomputed over both. A different receipt changes the
  bound digest and never the plan identity
  (`TestRuntimeBindingKeepsPlanIdentity`). Init carries the bound scenario;
  `BindClock` recomputes its digest from the receipt as before.

Outputs, all in `-output`:

| File | Content |
| --- | --- |
| `clock-selection.json` | The receipt and its `sha256`, as `clock-select` prints it. |
| `clock-binding.json` | `planIdentity`, the bound `scenario`, and `clockBinding` (the `operator.ClockBindingArtifacts` for Init). Written only on exit 0. |
| `clock-selection-status.json` | The rehearsal status record: `cause`, bounds, update counts, digests, `failedWindows` for refused rehearsal windows, and `leaseRefusal` on `clock-lease-expired`. |
| `clock-admission-evidence.json`, `clock-selection-policy.json` | The sanitized selector inputs. |

| Exit | Meaning |
| --- | --- |
| 0 | Admitted. Receipt and binding are written. |
| 1 | Admission ran and refused. Stderr is one fixed cause; the status file records a selection refusal, but not a binding refusal (see below). |
| 2 | Refused before any host command; nothing is written. Stderr is the usage line, `clock-admit-input` (unreadable or invalid plan or policy file, no output directory, a latency outside 0–150000 ms or a poll period outside 0–300 s), `clock-admit-poll` (tracking rows too sparse for the selector; see below), `clock-admit-budget` (the derived seed and admission window exceed 300 s; see below), `clock-select-policy` (the policy fails `clocks.CheckPolicy`, the selector's own rule, or its `windowSeconds` is not 120, the only window collection builds) or `clock-binding-digest-differ` (the scenario is already bound, or its digest is not its plan identity). |

`clock-selection-status.json` describes selection only. A binding refusal
exits 1 with its cause on stderr while the status file keeps `cause` `""` and
the selected bounds. Callers must check the exit status and stderr, and must
not treat an admitted status file as a usable binding; only
`clock-binding.json` is.

Both pre-host rules are shared code, not CLI copies.
`operator.BindRuntime` itself refuses a scenario that is already bound or that
changed after its digest was fixed (`operator.CheckPlan`,
`TestRuntimeBindingRefusesUnapprovedPlan`), so the rehearsal gets the same
`clock-binding-digest-differ` refusal (`TestBindAdmission`). A host command is
killed at its deadline and its pipes are closed one second later, so a child
that keeps stdout open cannot hold admission past its deadline
(`TestClockAdmitHostReadEndsWithDeadline`).

#### Helper setup budget and admission window

Admission starts the probe helpers with eight host commands, one after
another: each slot writes its helper, then starts it. Two optional flags size
the seed, helper setup and the admission window:

- `-host-read-latency-ms MS` (L): the p99 latency of one host command, as
  `clockTiming.hostReadLatencyMs`.
- `-poll-seconds S` (P): the hosts' tracking-row period, as
  `clockTiming.pollSeconds`; 0 is one second. P is configured, not measured.

| Value | Derivation | No flags | L = 2.5 s, P = 8 s | L = 4 s, P = 8 s | L = P = 10 s |
|---|---|---|---|---|---|
| Seed | max(10 s, 2L + 5 s) | 10 s | 10 s | 13 s | 25 s |
| Helper setup | max(10 s, 8L + 2 s) | 10 s | 22 s | 34 s | 82 s |
| Admission window | max(150 s, setup + 122 s + P + 2L) | 150 s | 157 s | 172 s | 234 s |

The seed drains old tracking history before setup. An oversized history takes
one read that skips it and one that completes, with the 2 s retry pause
between them and the 2 s seed pause after; one second is left for the rest.

Probes start only after setup, and the selector accepts a first probe at most
2 s after its window start. The 120 s window therefore starts at setup − 2 s
at the earliest. It ends one second before a tracking row, which can come up
to P later. Attempts start at 123 s and repeat after each read and a 2 s
pause, so an attempt that just misses that row is followed by the pause and
one more read of L. One second is left for selection. Without flags the
values stay 10 s, 10 s and 150 s; the first selection stays at 123 s.
Hosted rehearsal explicitly supplies P = 8 s and L = 400 ms. Its seed,
setup and admission window also remain 10 s, 10 s and 150 s.

Two timings are refused before any host command:

- `clock-admit-poll`: P × `clocks.SelectionMinimumUpdates` (10) exceeds the
  120 s window, so a host could have fewer tracking updates in the window
  than the selector requires. P must be at most 12 s.
- `clock-admit-budget`: seed plus admission window exceeds 300 s. A timing
  that admission can select (P ≤ 12 s) and that the session timing budget
  accepts (L ≤ P and 2P + 4L ≤ 60 s) needs at most 259 s, at L = P = 10 s, so
  every such timing fits.

`TestClockAdmissionTiming` checks the table and both refusals.
`TestClockAdmissionDerivedWindow` runs admission on a virtual clock whose
timeouts fire on virtual time: every host command takes L, the four reads of
an attempt are issued together and see the tracking log at issue time, rows
come every P at each phase, and probes start when the frontend helper's
start command returns. L = 2.5 s and L = 4 s with P = 8 s, and L = 9 s and
L = 10 s with P = 10 s, all admit inside their windows; at L = 2.5 s the
latest admission is at 152.5 s, past the fixed 150 s, and at L = 9 s a fixed
10 s seed would end during the seed pause. `TestClockAdmissionFixedSetupBudget`
shows that without flags the fixed 10 s setup still stops 2.5 s helper
commands at the fourth.

Exit 1 causes keep their existing meanings: the selector's `clock-select-*`
causes, `clock-lease-missing` and `clock-lease-expired` from admission reads,
`clock-selection-read` (a host command failed), `clock-selection-helper` (a
helper did not start), `clock-selection-artifact` (an output file could not be
written), `clock-selection-unavailable` (no complete read before the deadline),
`clock-binding-missing` (the admitted receipt or its evidence is no longer in
the output directory) and `clock-binding-invalid` (the receipt cannot be decoded
or packed for Init). `TestClockAdmitWritesReceiptAndBinding`,
`TestClockAdmitRefusesWithNamedCause`, `TestClockAdmitRefusesUnboundReceipt` and
`TestClockAdmitRefusesBeforeHostCommands` cover the command with a fake host
command and a virtual clock. The other `clock-binding-*` causes are still raised
by `BindClock` when the session starts.

The launcher supplies `clocks.SelectionEvidence`: a run ID, inventory-resolved
`frontendSlot` and `controlSlot`, `callerLeapMode`, admission start/end in Unix
seconds, four `hosts` (`relay`, `shared`, `w1`, `w2`), and frontend
`falsification` evidence. Each host supplies its slot, leap mode, complete
tracking log and lease observation. All five leap modes must agree, either
`smeared` or `unsmeared`; every covering tracking row must be Normal (`N`).
There is no default launcher policy. For example, a rehearsal can use:

```json
{
  "windowSeconds": 120,
  "floorNs": 50000,
  "scaleNumerator": 2,
  "scaleDenominator": 1,
  "allowanceNs": 10000,
  "signalReserveNs": 50000,
  "controlCeilingNs": 250000,
  "workerCeilingNs": 350000,
  "maxDispersionGrowthPpm": "5"
}
```

These are rehearsal targets, not measured deployment guarantees. The declared
dispersion-growth maximum must cover the measured total rate, including clock
frequency uncertainty. It is not chrony's `maxclockerror` setting alone.

The admission window lasts at least 120 seconds. Its end must equal the oldest
latest retained server update minus one second; its start is that end minus
`windowSeconds`. This admits only the trailing common window. Each server
needs at least ten distinct updates within it, predecessor/closing coverage
with one-second timestamp margins, no interval longer than 60 seconds and no
overlapping tracking break (also allowing the break's one-second margin).
Identical repeated rows do not count again; distinct equal-second updates do.
Refuse any break from the start margin through the latest host state, even after
the common window. Leap/reference checks continue through every host's last row.
Expired leases refuse selection. Lease measurements must lie within the inclusive
interval from one second before to 60 seconds after that host's latest retained
row; otherwise selection refuses with `clock-select-stale`.
Warm-up rows remain in evidence outside the window. Startup, a scheduled leap,
loss or a source change cannot be hidden by counting later good rows.

Falsification evidence must be enabled, have no losses or sticky falsification,
and contain checked records for control and both workers throughout admission.
The selector checks the raw four timestamps against the padded tracking
envelopes again. At the one-Hz cadence, each target's endpoints must be within
two seconds of the window endpoints and successive records at most two seconds
apart. Missing, unchecked or contradicted observations refuse selection.

Column 14 is retained as `maxErrorDecimal` by the explicit diagnostic reader.
Chrony prints it with four significant digits (`%.3e`). Add half its last
printed unit before taking each host's maximum: `4.244e-02` represents at most
`0.042445` seconds. Old numeric-only rows cannot supply this receipt evidence.
The selector does not infer missing precision from a binary float.

For each host maximum M, compute `H(M) = ceil_ns(max(f, s*M) + A)` using exact
rational arithmetic, then `B_control = H(M_frontend) + H(M_control)` and
`B_worker = H(M_frontend) + H(max(M_w1, M_w2)) + K`. Each host rounds outward
before the sum; K is added once. Co-located frontend and control still count
twice. Above either ceiling, refuse rather than clip. Caller drift stays
100 ppm. No pass threshold or trial population changes.

The receipt records the formula, run, interval, roles, all five modes, policy,
per-server update counts/padded maxima, declared and measured growth rates,
recorded lease values, selected bounds and evidence digest. Digest the compact
UTF-8 JSON from the Go receipt schema, excluding the enclosing `sha256` member
and output newline. Host arrays are sorted by slot; rows must already be in
timestamp order, preserving equal-second input order. The evidence digest covers normalized falsification records from
`Falsification.MarshalJSON`, not original log or JSON bytes, and excludes opaque
cursors. Input whitespace and JSON member order are accepted; recompute receipt
bytes to compare digests.
The receipt exposes fixed slots and numeric values, not source addresses.
In slice 5b, binding will additionally compare evidence with the session's own
pre-run rows, so recomputation alone is not proof of observation.

`host.ClockWithLease` opts into `read_clock(..., lease=True)`. Existing
`Clock`/`ClockWithProbes` reads remain unchanged, including command count and
output. The diagnostic reader takes two bounded `chronyc -c tracking` reads,
separated by 0.2 seconds, requiring the same reference update and identity.
It reads the selected source's runtime Poll exponent from `chronyc -c sources`;
refclock `dpoll` and the configured maxpoll limit are not that field. It never
parses chrony configuration.

At report time, `E = abs(System time) + RootDelay/2 + RootDispersion`. Add 2 ns
for the printed nine-decimal values before rounding outward. Record
the two dispersion values and the minimum possible elapsed interval (second
request-send minus first completion). The Go recorder adds one nanosecond for
the two printed dispersion rounding errors and calculates an outward bound on
the total dispersion-growth rate. That measured total replaces the summed
residual/skew/maxclockerror slope; residual and skew remain recorded and are
not added again. Selection refuses a rate above the declared maximum.

In 5a, `hostElapsedNs` records only monotonic time inside the host reader.
`RecordLease` uses this host-only age and records an outward bound and remaining
lifetime until the last update plus two runtime polls. Repeated reads do not renew an update. Changed
updates, read failures, malformed optional lease data and wire pressure record
unavailable evidence; they do not alter existing scalar admission. In 5b the
gate must add its monotonic elapsed time from request-send, including transport;
the host-only age in 5a does not prove this full age. The new
lease fields are optional recorded data. No existing fault path checks them.

Slice 5b will bind Init/config/caller/coverage to the receipt, enforce fault-path
leases, preserve restoration, and drain coverage before the final judge.

The opt-in frontend clock prober writes an append-only run-local file, capped
at 4 MiB including one capacity marker. Each complete ASCII line is exactly
84 bytes: `T FFFFFFFFFFFFFFFFFFF HHHHHHHHHHHHHHHHHHH SSSSSSSSSSSSSSSSSSS RRRRRRRRRRRRRRRRRRR C`
followed by LF, with one space between fields. `T` is `0` (control), `1` (w1)
or `2` (w2); the four zero-padded 19-digit decimal fields are frontend send,
host receive, host send and frontend receive wall-clock Unix nanoseconds. `C`
is `0` (valid sample), `1` (request failure) or `2` (invalid sample); unavailable
host timestamps are zero. Frontend send is sampled after connection setup and
is zero when no connection became ready. The capacity marker has `T=3`, `C=3` and four zero
timestamps; it is file-wide, not a pre-run sample. Later lost-attempt counts
are unknown; the marker stops further probing. Restarts append, completing
a partial capacity marker or terminating another partial tail as one malformed
line. Readers wait at an unfinished last line without advancing its cursor;
the Go reference parser is `internal/clockprobe.ParseLine`. The Python reader
uses this same format. Pinned rehearsal services receive no new flags.

Set the private process parameter `clockProbeFile` to collect that run-local
file. An empty value disables probe collection and omits `falsification`.
The existing host inventory identifies the one host with component `signal`.
Only that host reads the file. The same inventory maps `control`, `w1` and
`w2` to clock slots. A missing or duplicate component has no fallback. It
records unavailable evidence. The existing clock admission check is unchanged.

Each existing clock refresh reads complete lines with a separate file cursor.
The reader uses the existing 64 KiB read window. It packs the tracking baseline
first, including its existing wire fallback. It then adds a probe
prefix that fits 23998 bytes of base64(gzip) and 256000 unpacked bytes. Deferred
lines keep their cursor position. An unfinished last line waits for the next
read. File loss, replacement or an invalid anchor records a cursor gap and
resumes at the current file end; it does not replay old attempts. File errors
and invalid optional payloads only add diagnostic counts. They do not change
tracking rows, measured error/rate, read success, admission, causes or verdicts.
Concurrent refreshes do not wait for a probe reader. They keep their normal
tracking reads. A skipped probe collection is not a read failure.
The startup read excludes attempts ending more than one second before arm.

Prefix packing uses at most 13 compression checks per read. A failure diagnostic
can add one check. The baseline and final output each use one more compression.
Packing can defer a fitting prefix instead of finding the largest prefix.
Deferred lines keep their cursor position for the next read. The probe path
must be absolute and must not contain a NUL or newline. The reader opens only a
direct regular file. It rejects symlinks and uses a nonblocking open so a FIFO
cannot delay the clock read.

Version 2 adds optional `falsification`: `frontendSlot`, `records`,
`countsByStatus`, `countsByReason`, `rttHistogram` and `lossCounts`. Each record
has `target`, `fSendUnixNs`, `hRecvUnixNs`, `hSendUnixNs`, `fRecvUnixNs`, `status`
and `reason`. Checked intervals also have `lowerNs`, `upperNs`, `pairErrorNs`
and `rttNs` where available. Absolute nanoseconds are decimal strings. Status
is `falsified`, `not-falsified` or `unchecked`; there is no pass status. Reasons
are `disjoint`, `intersects`, `no-coverage`, `tracking-break`,
`inventory-unavailable`, `request-failed` and `invalid-sample`. Probe cursors,
file paths, addresses and raw errors never enter the public projection.

For each probe, widen frontend `[f_send,f_recv]` and host `[h_recv,h_send]` by
one second on each side. Use each host's own wall times. Both spans need a
preceding tracking row and a closing row. Row k's `maxErrorSeconds` covers
`(t[k-1],t[k]]`. Take its maximum over all intersecting spans, including touching
boundaries and equal-second rows. Missing coverage, gaps over 60 seconds,
overlapping breaks or non-Normal leap status leave the probe unchecked. Break
intervals also receive a one-second margin. Do not age or extrapolate a row.
Round each host maximum up to nanoseconds, then add them to get `B`.
With `L=h_send-f_recv` and `U=h_recv-f_send`, a probe is falsified only when
`L > B` or `U < -B`. Equality intersects. Zero/invalid timestamps, failed
requests and negative RTT stay unchecked. Probes never narrow a clock bound.

Counts and histograms are cumulative snapshots; replace earlier totals instead
of adding them. `records` contains new or revised details. Match a revision by
its target and four timestamps. Later closing rows can resolve an unchecked
record. At most 32768 details, including revisions, are emitted per session;
this same quota bounds retained attempts. Omitted details are counted. No final
drain runs in this slice. A tail with no closing rows stays unchecked and is
counted. Rehearsal probe acceptance waits for release pins with the prober.

`rttHistogram` has `upperBoundsNs` and `countsByTarget` for control, w1 and w2.
Its nine disjoint buckets end at 0.1, 0.25, 0.5, 1, 2, 5, 10 and 50 ms; the
last bucket has no upper limit. It includes valid RTTs even without tracking
coverage. `lossCounts` has `readFailures`, `malformedLines`, `cursorGaps`,
`capacityEvents` and `omittedRecords`. Missing optional metadata from an
attempted probe read counts as a read failure. Missing inventory and skipped
concurrent probe reads do not count as read failures. Keep the last successful
inventory when a refresh fails; the topology is fixed for the session. A capacity
event or cursor gap means the number of missing attempts is unknown. A
falsified record sets the sticky coverage trust latch described below. The pass
rule stays unchanged.

Each event retains at most two gap rows and eight probes per endpoint (the
first six plus the binding probes) and 16 candidate states shared across `first_content` and
`first_new_content`. Each snapshot retains the latest rows in pool traversal
order, up to 128 events and 1 MiB of event JSON payload. Earlier rows are evicted
when either limit is reached. A session writes at most 15 intermediate snapshots
plus the latest final snapshot, and 256 clock refreshes. The final snapshot is
always written on completion, even after the intermediate snapshot cap is
reached; omitted earlier snapshots are counted. Omitted gap rows, probes,
candidate observations, events, snapshots and refreshes have explicit counters. A malformed caller stream has
an `unavailable_streams` count. Older caller evidence can omit the optional
section; mapping/duration fields already present are still projected. No
protocol or result schema changes come from this optional media timing section.
It is not used by classifier agreement, thresholds or pooled policy.
`TimingEvidence.Version` owns its inner schema. Version 1 fields stay fixed;
future additions must use version-aware optionality so older evidence does not
become incomplete.

The optional result `diagnostics` array retains each gate's procedure completion
and fixed reason code, media counters, pooled counters, pending qualification
and caller-stop confirmation. Media and pool diagnostics also retain indexed
undecided metric names and causes, phase inclusion/exclusion causes, safe evidence
field paths, and included/dropped phase, excluded event and saturation counts.
These use the same fixed label allow-lists as rehearsal reports. Each media/pool
projection is capped at 12 KiB to fit the unchanged final frame. Phase causes take
priority; `omittedUndecidedMetrics` and `omittedPhaseDiagnostics` count any rows
that do not fit, while total counters stay unchanged. Each list stops at its
first row that does not fit. It contains no resource output. Inconclusive
diagnostics have a reason even when procedure execution completed. Legacy gate
reasons remain unchanged. Failover and load count
successful observation/measurement callbacks and confirmed product steps; load also counts
the confirmed survivor stop and independent idle check. Observation polling makes
`completedSteps` timing-dependent; do not compare this count across runs.
Completion does not imply
media qualification. The first measurement error is retained as a fixed
`measurement.errorReason` and procedure reason, alongside existing counters.
These diagnostic codes never supply an operational stop reason. A telemetry
cutoff can end polling while the collector finishes within its reserved window.
For load, the procedure diagnostic retains the survivor's first error before the
boundary's; a later boundary outcome can independently own the gate reason.
A refused synchronous-primary observation identifies the first failed condition
in this order: `durability`, `availability`, `primary`. Raw store values and
callback text are never retained in these codes. These additive fields keep
result schema version 1. Preparation consumes the caller's original
window; procedure and restoration leave two minutes each for collection and stop.

The resource-backed runner owns preparation, gate admission, process/release
procedures, caller brokers, the evidence pool and the pinned judge. Host steps
use `host.execute`; all caller and mailbox access uses the same session's
requests, deadlines and latch. Failover's optional store boundary uses
`store.observe` and `store.failover`. Missing required capabilities refuse
preparation before the first resource request with `precondition-failed`;
there is no fabricated operation or unknown effect for that refusal.

Load additionally requires the optional `caller.admission` capability marker.
The free adapter does not offer it or either store capability. This is an
additive protocol-v1 negotiation value, not a new effect request: the existing
caller/mailbox operations carry their already-defined `admission-boundary`
manifest phase. Old peers omit the marker and are refused before effects.
Private configuration must supply `admission.survivorSeconds` and
`admission.boundarySeconds`. The combined media duration plus the existing
seven-minute campaign reserve must fit the separate 20-minute load admission cap. The separate
caller maximum is 33 minutes; no deadline is renewed. Boundary fit is checked
after the actual survivor stop and idle wait, then again after boundary startup.

`PrepareCallers` proves both setups before survivor begin. The public
`RunAdmission` then collects the survivor, confirms its one reserved stop,
proves control, local workers and store ownership idle, and calls `BeginBoundary`.
The latter requires terminal survivor evidence and the same confirmed stop.
The two-call boundary runs the existing load measurement definition and owns a
separate collection and stop reservation. Its raw JSONL remains in the resource
mailbox and is retained separately in `ResourceResult.BoundaryJSONL`; it never
enters the survivor pool. Known boundary decryption, ICE or loss failures remain
failures even when other evidence is incomplete. Native admission/measurement
verdicts remain conservative and inconclusive; no new passing policy or pinned
judge threshold was introduced.

`TestSessionBinaryOwnsAdmission` exercises both phases through a built command,
missing admission/store capabilities, unknown launch/stop and known boundary
failure against a fake resource server. Its synthetic evidence proves lifecycle
and fencing only, not a paid media pass. `TestResourceStoreFailoverRequests`
pins request-backed observe/failover/observe and unknown fencing.

Effect request operations are unchanged. Caller operations have an
explicit payload contract: Args is `{"manifest": <operatorcaller.Manifest>}`.
The public session allocates that immutable manifest. The resource server
configures its fixed launcher from it. A zero-exit readiness reply carries
`{"ready":true}`; start carries `{"start":"started"}`; stop carries
`{"inactive":true}`. Only a proved `notSubmitted` refusal can establish that
a start was not submitted. Transport `unknown` dominates every payload and
cannot supply operation classifications, including a refusal. Positive product
failures from confirmed transport remain separate from refusal classifications.

Mailbox Args and payloads reuse `operatorcaller.MailboxArgs` and
`MailboxValue`: read requires explicit `found`; create returns `committed`
or `conflict`. Unknown reads never become absence. Writes remain create-only.
Large read values use the existing reply blob envelope and agreed spool.
The bounded decoded value may contain up to `MaxBlobBytes` of JSON, including
base64 data; it is not restricted to a small host observation.

Sequence sessions stream traces as trace frames. Final's `trace` contains only
new terminal entries published after streaming (normally it is empty), avoiding
a duplicate trace that could exceed the unchanged 256 KiB frame limit. Clients
append that terminal tail to the streamed trace.
Request and result traces include allow-listed operation, target and action
labels. Every gate wait that polls control, worker, relay or store status emits
a fixed wait-purpose label on each poll, without retaining status payloads.
Loops that read clocks are excluded: clock lease refresh, the fault quiet gap
and coverage drain. The named purposes are `trial-takeover`, `trial-settled`,
`trial-ready`, `worker-settled`, `worker-alive`, `control-reconstructed`,
`control-reconstructed-degraded`, `restart-takeover`, `release-worker-settled`,
`release-worker-alive`, `release-call-restored`, `relay-rejoined`,
`relay-continuity`, `worker-empty`, `restore-worker-settled`,
`restore-worker-alive`, `calls-settled`, `failover-primary-recovered`,
`collection-complete` and `boundary-idle`.

When the gate budget ends a wait (the gate end passes, the host-submission
floor refuses its next read, or the gate context's deadline ends a read or
sleep), or a `worker-empty`, restoration or
`calls-settled` wait runs out its own window, process evidence records
`expiredWait` for the latest such wait (measurement gates carry it on their
measure result; admission keeps the boundary, idle or survivor one): the
purpose, `waitedMs`, `polls` (completed reads) and `last`, the fixed state codes
of the last read. Control codes are `control-ready`/`control-not-ready`,
`calls-none`/`calls-one`/`calls-many`, `call-owner-w1`/`w2`/`other`, and one of
`absent`, `recovering`, `dead-with-calls`, `dead`, `address-differs`,
`liveness-unknown`, `draining` or `live` per worker slot (`w1-live`). Relay
codes compare the inspection with the one before the restart. Store codes
(`store-available`, `store-primary-same`/`changed`/`none`, `store-sync`)
compare with the primary before failover; the boundary idle wait adds
`w1-local-idle`/`busy`/`unknown` and `store-ownership-idle`/`busy`/`unknown`.
`unobserved`
means no read completed. This is a diagnostic only: verdicts, reasons,
categories and latching are unchanged, so a wait that the submission floor
ends still reports `precondition-failed:deadline-before-submission`. The
rehearsal report replaces any purpose or code outside the fixed set with
`unavailable`. The process-evidence projection refuses an `expiredWait` that
is incomplete, has a negative count or uses any code outside the fixed set.
The session request bound is 32,768: half-second caller polling can exceed the
old 4,096 bound within a real campaign. Pending timeouts still have deterministic
request order. Concurrent caller collection and host requests serialize through
one exchange owner and share the session's locked fatal state. Admission to that
owner is cancellable: queue time consumes the supplied context and absolute
request budget, and an expired waiter never submits a request.

`testdata/resource-session.json` is a language-neutral negative boundary
fixture. Its inventories reuse frozen observation values with the documented
target-OS translation. `TestSessionBinaryUsesResourceSequence` builds the real
command and checks requests through caller start, unknown/no-retry behavior,
definite refusal and missing-capability refusal against a fake resource server.
It does not claim a completed media campaign.

The engine owns request identities, deadlines and the fatal latch. An adapter
serves requests; it does not choose a gate verdict or repair an unknown effect.
The public operations are host execution, caller readiness/start/stop, mailbox
read/create and optional store observe/failover. Arguments and payloads are
operation-specific JSON. No generic shell-command adapter is provided.

Request IDs and Unix milliseconds are decimal strings. Init supplies the
original armed time and absolute end, at most 105 minutes apart. The engine maps
remaining time to its elapsed clock once. Gate windows are at most 31 minutes;
mutation windows end at minute 103 and final pooling ends by minute 105. Wall
clock changes do not extend these bounds. Each request carries its absolute end
and remaining milliseconds. The adapter must clamp its wait to both. Each active gate fixes its cutoff once;
every request and wait is clamped to that cutoff. Adapter execution must call
`operatortransport.RequestContext` once at admission and retain the returned
context through execution and polling. Expired queued requests receive a proved
`deadline-before-submission` refusal from the pipe adapter boundary.

`host.execute` and optional `host.read-batch` require at least `operator.HostSubmissionMinimum` (30 seconds)
remaining at submission, including read-only host observations. The public
exchange checks this after queueing and deadline clamping, before sending;
adapters must recheck before remote submission because transit consumes time.
Adapters may require more than 30 seconds. The adapter rounds the remaining
budget down to whole seconds after transit; the public floor does not guarantee
admission at the adapter.
The floor does not apply to caller or mailbox requests. A local refusal follows
the same proved `notSubmitted` result path as an adapter refusal. The additive
result `refusals` array retains the request ID, operation, public target/action,
original absolute deadline and remaining milliseconds, and fixed refusal code.
The first 64 refusal rows are retained, and `omittedRefusals` counts later
refusals. Every refusal still reaches terminal request accounting and its result
trace retains the fixed code. Refusals never become unknown effects
or successful steps. These additive diagnostics keep protocol and result schema
version 1; the gate, caller and session maxima and collection/stop reserves are unchanged.

Adapters can advertise optional `host.read-batch` to collect the four
independent inventory reads or the four independent clock reads in one exchange.
Without it, the session keeps the serial `host.execute` path. A batch carries
`HostReadBatchArgs` in `Request.Args`, action `inventory` or `clock`, target
`hosts`, and no outer script. Its four `reads` use the fixed order `relay`,
`w1`, `w2`, `shared`. Each carries the original host script. The adapter validates
all children before submission, keeps the original deadline, rechecks the host
floor for each submission, and collects all results without retry. The local
rehearsal adapter executes children one at a time because its containers share
the service CPUs; simultaneous probes can disturb the pre-fault media baseline.
This still uses one batch exchange for inventory and one for clocks. An adapter
for independent hosts may execute children concurrently.
Whenever any child ran, the adapter must return outer `Transport: Succeeded`
with exit code 0, even if a child failed or timed out. Children carry their own
results in `HostReadBatchOutput.replies`, including host certainty, exit status
and bounded `HostOutput`; child IDs are the corresponding host slots. An outer
`notSubmitted` refusal is valid only when no child was submitted. Outside
adapters with a failed/nonzero outer reply still have their complete child
results classified: definite failures remain failed reads, and unknown or
unreadable child results latch. An outer failure can never authorize a pass.
The batch path is stricter than serial reads for outside adapters: a submitted
`Failed` child without an exit code or a decodable `HostOutput` latches. Serial
pure-read transport failures can remain definite failures without that evidence.
Unknown-child diagnostics retain the fixed host slot and allow-listed reason
alongside the batch uncertainty. Batch unknowns and outer refusals emit the
existing precondition-check diagnostic; an outer-only failure has no proven
child slot. Missing, duplicate, malformed or unknown child results latch the
session. A definite
failure cannot hide another host's unknown result. Batches never include
mutations or control status. Every mutation still waits for fresh four-host
inventory and the existing clock freshness check.

`TestProcedureRoundTripCounts` and `TestMeasurementRoundTripCounts` pin these
host exchange counts in a deterministic immediate-readiness model. They exclude
caller setup, mailbox traffic, evidence collection and variable polling. The
load row is one observation; each additional measurement observation costs
seven exchanges. These counts are transport evidence, not a completed media gate.

| Procedure | Serial adapter | Batch adapter |
| --- | ---: | ---: |
| rollout | 197 | 92 |
| control-restart | 232 | 109 |
| upgrade-rollback | 332 | 152 |
| failover | 63 | 39 |
| relay-deploy | 22 | 10 |
| load observation | 7 | 7 |

Process and release procedures reserve `RestoreReserve` (60 seconds) inside
their original procedure window. Restoration uses that window's full cutoff
and attempts unfreeze before worker recovery waits. Four inventory reads and
up to four clock reads precede unfreeze; a batch adapter uses one exchange per
read set. The reserve and proof checks are unchanged. At 3.05 seconds per read, the reserve
leaves 35.6 seconds for submission, above the 30-second floor plus a one-second
rounding/transit margin. `TestProcedureReservesUnfreezeAdmission` checks this
latency model. Slower reads can still refuse restoration. Failed restoration
sets `restore-failed`, blocks pool qualification and stops successor gates;
the final read-only pool still runs. Known failures remain failures.
`TestFailedRestorationCannotQualifyForPool`,
`TestPoolPromotionRequiresCompletedProcedure` and
`TestRestorationFailureStopsSuccessors` check these verdict and fence rules.
Measure gates use the same `restore-failed` reason and session latch when worker
restoration fails. Known call loss remains a failure. Rehearsal reports retain
`restore-failed` after sanitization. `TestMeasureRestorationFailureStopsSuccessors`
checks the successor fence and final read-only pool. Missing samples alone do not latch.

Each effect is submitted once. Its ID is recorded before writing. A timeout
retains its pending identity. Unknown completion latches before returning to
gate code; late success cannot erase it. Duplicate/mismatched replies are
protocol errors. Fatal-event publication and actual request writes share one
admission lock; a queued fatal event fences submission before the engine reads
it. Duplicate inbound requests are never delivered to the adapter. Already queued
requests must also pass fatal-state admission before delivery. `Peer.Finish`
serializes the final builder and write with fault publication, propagates any
fault into the session latch and rejects an unlatched or passing final artifact. Writer admission rechecks cancellation and deadlines after encoding. No further request can pass the latch, including restore,
caller start/stop and mailbox writes. Resource teardown belongs to its separate
owner. Transport completion and operation evidence remain separate: exit zero
does not prove a valid receipt, and a nonzero mutating exit can still be unknown.
Control status is effectful. The fixed store/worker/relay, inventory and clock
read allowlist is pure. A confirmed pure-read failure can end a gate without
implying mutation. Inventory and clock host replies put `operator.HostOutput`
(`{"stdout":"..."}`) in `Reply.Payload`; certainty and exit status stay on the
reply. Session observation methods validate and decode stdout before accepting
the result. Unknown or malformed replies fence later effects through the same latch.

Control status stays effectful everywhere. Its exception still reports an
unknown result and latches. The one exception is the failover gate's
`failover-primary-recovered` wait. Only that wait opts in through
`host.RecoveryStatus`. Its script differs only in the exception branch. That
branch reports a definite failed read with a fixed code. The wait counts that
read as a missing sample and in the process evidence `failedStatusReads`. It
keeps the 5-second poll until the gate deadline. The failed read alone does not
make the procedure incomplete: a later successful read that shows a new
synchronous primary and no call loss completes recovery. A store observation
error in the same wait still makes the procedure incomplete. Unknown, malformed
and transport results still latch. A failed read can still have reconciled a
loss that the store already decided. The wait counts recovery only after a
later successful read. That read exposes `lost_count`, and a nonzero count
fails the gate as known call loss. The judge does not read process evidence.
`TestFailoverRecoveryFailedStatusReadIsMissingSample`,
`TestFailoverRecoveryFailedStatusReadsUntilDeadline`,
`TestFailoverRecoveryFailedStatusReadThenLossFails`,
`TestFailoverRecoveryStatusOutcomesUnchanged`,
`TestStatusFailedEnvelopeNeedsRecoveryOptIn`,
`TestProcessEvidenceFailedStatusReads`, `TestFailoverRecoveryMeasurementError`,
`TestControlStatusFailureStaysUnknown` and `TestRecoveryStatusReportsFailedRead`
check this rule.

Control frames are limited to 256 KiB, scripts to 64 KiB, and host output to
23,999 bytes at the host decoder. Larger payloads use a bounded blob reference
with an opaque name, exact size and SHA-256. `operatortransport.ReadBlob` verifies
an agreed local spool root before returning bytes. `Exchange` validates and
resolves every blob before calling an operation classifier. Inline payload and
blob evidence are mutually exclusive. Spool paths and payloads do
not enter public traces. Subprocess adapters use absolute executable paths and
structured argv, with a minimal environment and discarded stderr.

Public categories use an explicit allowlist of complete fixed strings. Resource
names, arbitrary class names and arbitrary category suffixes become
`unclassified`. Initialization requires a lowercase SHA-256 scenario digest;
final artifacts use only that stored identity. This is an intentional privacy
tightening of the original permissive category syntax. Frozen oracle categories
retain their original results. Timeout traces have a deterministic request order.

## Frozen replay coverage

`internal/operatorgates/testdata/transcripts` contains the exact frozen gzip
archive and checksum manifest. Loading verifies compressed, decompressed and
logical member hashes and resolves nested content-addressed blobs. Expected
results are never generated from Go.

`testdata/coverage.json` inventories all 165 scenarios. P1 checks deadline and
sanitized-category projections (430 assertions in 34 scenarios), plus classified
certainty/fencing seams from three scenarios. Object key ordering is canonical;
request/effect order is preserved. Original nested invocation IDs are joined
before allocating the session's own monotonic request IDs. These are projections,
not complete gate, caller, host-script or media replay. P2 adds 179 inventory/clock
function replays and 13 typed observation projections across 20 scenarios. Only
the standalone signal-bracket scenario is fully replayed; other full scenarios
remain pending. Live pipe protocol cases have independent
expectations because the original oracle predates this protocol.

`testdata/mutation-coverage.json` accounts for all 414 original mutation IDs:
160 public mutants are owned and killed, 41 are retired with explicit successor
contracts, and 213 remain assigned to private owners. The 175 additional native
mutants are counted separately. These are accounting categories, not claims that
private code was tested.
The late-start projection retains pending/readiness/outcome order while replacing
the removed multi-launch policy with one pending start. The public mutation edits and additional mutants are in
`scripts/ci/gate-mutation/cases.json`. Four additional resource-session mutants cover retry on unknown, unknown as
failure, fabricated capability and rehearsal bypass. Two further mutants cover
the host submission floor and refusal metadata retention. Two restoration mutants
cover failed restoration qualification and incomplete-procedure pool promotion.
Two additional measure-gate mutants cover the worker restoration latch and known call loss.
Three more mutants cover uncertain transport classification, refusal promotion with an unknown exit status, and queued exchange deadlines. Several old dispatch/mailbox guards converge
on one session guard; each original ledger ID is still applied and killed
separately. `go run ./scripts/ci/gate-mutation` copies source, excluding Git,
secret environment files and build outputs, into a temporary tree and uses an isolated cache with offline, read-only
modules. A kill requires the named baseline test to pass and its mutant to fail
at the named assertion. Build errors, missing tests, panics and timeouts are
invalid. New protocol mutants are counted separately from the 414 original IDs.
Other ledger cases are never included in the killed count.

`make test-operator` runs operator packages, process/caller/evidence composition
tests, both pinned-release comparisons and owned mutants. It is included in
`make check`. Real container rehearsal runs only in its GitHub workflow. See
[operator observations](operator-observations.md) for the typed boundaries and relocation proof.

## Public four-gate rehearsal

The command calls `operatorgates.CheckReadiness()` before release reads or host
effects. Incomplete replay or mutation accounting refuses with the specific
`operator-readiness` reason. This accounting check does not establish rehearsal
or calibration success. `TestRehearseRefusesIncompleteReadiness` pins the refusal.

On a disposable Linux runner with systemd, Docker, ffmpeg, chrony and at least
four allowed logical CPUs, build with `make operator-rehearsal-build`, then run
`make operator-rehearsal-run OPERATOR_REHEARSAL_RUNNER='sudo -n'`
(`make operator-rehearsal` builds and runs in one step). The command uses
v0.3.4 and v0.3.5 linux_amd64 archives with fixed SHA-256 pins. It reads the
current checkout's template, stages both releases before media, builds both
release-specific judges offline, and uses the v0.3.4 caller binary
from its verified archive for every pinned gate. Cache the release commits' Go
modules before running.

After the pinned sequence, a diagnostic head-caller phase repeats rollout once
with the `relais-load` that `make operator-rehearsal-build` builds from the
checkout (`bin/relais-load`, beside `relais-gates`). It runs in its own session,
spool and judge copy, saves `head-caller-evidence.json` (with
`headCaller.commit` and `headCaller.callerSha256`) and writes only the
report's `headCaller` section. `Evaluate` never reads that section, so the pinned
verdict is unchanged. The phase is skipped when the pinned session latched. It
shares the deployment and teardown: an unconfirmed head-caller stop still fails
`cleanup`. It adds about 30 minutes. `callerTiming`, at the top level for pinned
phases and in `headCaller`, lists per call the probe count, probe-capacity
invalidation, gaps over 30 s between probe sends (frontend restarts leave about
140 s in rollout and upgrade-rollback), and per move or takeover the nearest
probe, probes within 300 ms and the `timing_evidence` binding probes' age and
drift. These rows are diagnostics, not gate inputs.

Release staging copies each archive to `/opt/relais/relais-stage-<version>.tar.gz`
and passes that exact `file://` path to the template downloader. It verifies
SHA-256 before extraction, then writes the receipt under
`/opt/relais/preview/<version>`. Both upgrade and rollback consume these staged
directories. Container `/tmp` mounts can differ between archive-copy and running
process views. Staging failures name the runner source, copy destination and
downloader source paths.

The workflow separates release reads from execution. Only its release-read step
receives `RELAIS_RELEASE_TOKEN`; it invokes `relais-gates rehearse -prepare-only`.
The execution target uses `OPERATOR_REHEARSAL_FLAGS=-prepared`. The token stays
inside the scoped public release reader and never reaches child processes.

Both stages use the same binaries. The workflow builds `relais-gates` and
`relais-load` once with `make operator-rehearsal-reproducible`, records their
SHA-256 values, and the execution step checks those values before
`make operator-rehearsal-run`, which never rebuilds. The build stamps the commit
time as `buildinfo.Date` and disables Go VCS stamping, so builds of one commit
are byte-identical; the target rebuilds 1 s later into `bin/rebuild` and fails
on any byte difference. The `buildinfo.Version` from `git describe` still changes
if a tag is later added at that commit.

The actual allowed CPU mask determines the layout. Two CPUs belong to the
caller unit, its Go bridge and decoder (`GOMAXPROCS=2`); the remaining CPUs serve
the driver and containers. Before gate faults, a separate 180-second caller
measures send lateness, CPU pressure and decoder counters with the topology
idle. The report keeps the peak p99, maximum lateness and time-weighted flagged
intervals. This check does not replace the pinned judges' event-window guards.
Rejections retain named `causes` and numeric `checks` (rule, observed value and
limit) in the report and `calibration-rejected` log, including partial evidence.
The percentage is computed on every exit from the accepted sample prefix.
Calibration invokes the same hash-verified judge binary as the gates, built
against the pinned release's product types. Its generator entry calls the same
`applySaturation` path: collected sample checks, cadence and cumulative clock
validation, `callerWindow`, `sampleSpan`, interval flags and saturation budget.
There is no separate minimum packet/sample count, media duration or GOMAXPROCS
rule in calibration. The launcher still enforces the declared two-CPU profile.
The first and final intervals may be partial for cadence validation. All
intervals, including the first, are flagged above 1.025 s. A final zero-packet
row is allowed and still participates in timestamp and span validation. Flagged
intervals are clipped to first-video-send through hangup and merged before the
1% budget is computed; time before media and after hangup contributes nothing.
Intervals above 85% CPU per GOMAXPROCS are flagged. The TypeScript runner retains every
stats row; its early-abort window does not replace the final judge's policy.
The A/B pinned-build tests compare calibration with the ordinary generator path
for phased-first/empty-final evidence and rejected CPU/budget controls.

Generator event coverage follows each measurement's baseline, recovery and
freshness horizons, with one sampler period of end padding. It does not require
stats during pre-media registration or an extra period after hangup. Incomplete
measurements still use their conservative observation horizon. The separate
media-span check requires stats through hangup, including the final partial row.
`TestGeneratorCoverageUsesEventHorizon` checks the normal pre-media delay, final
partial interval, uncovered event edges and incomplete-measurement fallback.

The shared session runs rollout, control restart, A→B→A, then relay deploy.
After setup, controls and calibration, the container adapter becomes a resource
server on JSON pipes. It serves the same `ServeSequence` and `ResourceRunner`
used by the session command. The rehearsal no longer supplies its own gate
sequence or direct caller/mailbox procedure ports. This uses in-process pipes
to retain the existing typed report and evidence sinks without adding private
report frames to the protocol. `TestRehearsalUsesSessionResourceRequests`
requires actual resource requests through this entry; bypassing it is a killed
mutant. The unchanged GitHub workflow's prepared execution invokes this path,
including the real container, systemd caller, create-only mailbox, blob spool and
both pinned-release preparation steps. The container run itself remains
workflow-only verification.

Owner decision, 2026-10-28: the free rehearsal proves that the operator procedures
complete and that the media evidence contains no known failure. A shared runner
cannot provide the scheduling isolation needed to settle every media timing
measurement. Media timing is judged strictly only in the paid run. The pinned
judge, its thresholds and the paid-run pass rule remain unchanged.

A free rehearsal passes only when every covered procedure completed, every
caller stopped, calibration passed and cleanup was verified. Any unknown command
result, session latch, precondition failure, driver error or interrupt blocks it.
The judge must report zero failed metrics, lost calls, decryption failures, ICE
restarts, excluded events and dropped or invalid phases. All four phases must be
included, with complete caller and generator evidence. Duplicate packets still
block, and the two existing relay exemptions, `relayLocalTiming` and
`relayConnectionInvariants`, apply exactly as before.

The strict `pooledMedia.status`, qualified move/takeover counts and timing
verdicts remain in the report. They are not rewritten to a media pass. Only
inconclusive `first_content`, `first_new_content` and `distributed_window` metrics
are non-blocking for the free rehearsal. Every row appears in `timingUndecided`
with its gate, zero-based phase and event indexes, metric and sanitized cause
codes. The list must account for every inconclusive metric; a missing row,
unknown metric or missing cause blocks eligibility. `procedureCompleted` records
procedure completion separately from the strict media result. The judge's
`completeMedia`, `lostCalls`, phase diagnostics and `undecidedMetrics` retain the
evidence used by this decision. Timing uncertainty may reduce the strict
qualified counts below 20 moves or 10 takeovers without blocking the free run;
the paid judge still enforces those counts.

`TestRehearsalAllowsUndecidedTiming`, `TestRehearsalTimingDoesNotHideFailures` and
`TestRehearsalReportsEveryUndecidedTiming` pin this distinction. Mutants that
accept failed metrics or dropped phases, or reject allowed timing uncertainty,
must be killed. `TestPaidMediaTimingRemainsStrict` and
`TestPaidSummaryRejectsUndecidedTiming` retain the strict paid rule.

Relay deploy contributes one completed caller and zero events or trial metrics.
Its call must complete with valid caller and generator evidence and no known
media failures. The pool records `relayCalls: 1` separately and applies the
unchanged trial judge only to the other phases. Other gates without trial
collections remain excluded. `TestRelayCompletedCallContributesNoTrials` and
`TestRelayPoolKeepsTrialPopulationUnchanged` pin these populations via `TestPinnedReleaseJudgesMatchFrozenEvidence`, once,
against the byte-identical executable both release commits build.
`TestFrozenRelayProcedureHasNoTrialReceipts` checks the frozen relay procedure
fixtures; their media callbacks are canned summaries, so the raw zero-event
caller case uses synthetic product reports.

The scenario digest is created after binary preparation and before container
boot. Reports without a valid digest are refused; an earlier preparation failure
retains diagnostics without emitting an unidentified report. The one exception
is a release-read failure, which happens before any scenario exists. It prints
`release-read-failed` and `release-refusal: <code>`, and saves a failing
`report.json` whose `errors` hold only those two fixed codes. An unknown code
becomes `unclassified`; refusal detail text is never printed or saved. The two fixed
release pins have identical Go sources, module locks and embedded media; only
release compatibility JSON differs. Their deterministic judge binaries therefore
share a hash. Source commit checks still distinguish the pins.

Negative controls log their input paths, expected refusal, unit state and exit
statuses, without file contents. A `Type=simple` start job can succeed before
credential setup fails; qualification requires `ExecMainStatus=243`, a failed
unit and no process. `TestCredentialControlObservesAsynchronousRefusal` and
`TestCredentialControlRejectsOtherOutcomesAndRestores` pin this distinction.
Every changed file is restored byte-for-byte, affected units must run again,
and the restored clock must pass the same source check. The ACL control restores
exact template rules and repeats its positive authenticated probe even after a
failed negative observation. All hosts are verified again before gates start.

**2026-11-24, #540:** The 2026-10-28 decision above remains unchanged for the
pinned comparison. The added relay-host-loss procedure grades its per-call
gaps strictly against 5 s, including on the free shared runner.

The free run also requires the separate tested-head relay-host-loss procedure.
It reuses the namespace blackhole from #537 with eight live audio/video calls.
Both traffic directions on one relay host are dropped, including private paths;
the surviving relay stays up. `report.json` includes `relayLoss` with all eight
call gaps and recovery observations. `recoveryGapNs` records a conservative
upper bound from the last caller media before loss to both decodable video and
advancing audio RTP after the observed commit, when recovery is observed. `gapNs` is the maximum of the recovery gap and the worst observed
media gap on either track, including trailing silence at procedure completion.
This maximum must be at most 5 s; a later stall cannot hide behind fast initial
recovery. A failed run records a fixed `failedPhase` code in the report and host
diagnostics (`setup`, `baseline`, `fault`, `recovery`, `restore`, `observation`,
`completion`, or `unavailable`). `unavailable` means no usable child report was
received, so no more specific phase is known. The driver has a 10 s recovery
observation limit and a 3-minute outer limit; these are
operational margins, not relaxed product thresholds. A missing report, unknown
completion, missing call or over-budget call fails the free run. Its measurements
are outside the pinned four-phase media pool. See the
[procedure and limits](../../deploy/aws/README.md#free-relay-host-loss-rehearsal).
The existing 180-minute job limit is unchanged; the new child can consume at
most 3 minutes of its remaining reserve. These are configured bounds, not a
measured CI duration. The summary shows each call's gap even when the procedure
fails. Local unit tests cover grading; live namespace and AWS execution remain
separate evidence.

The workflow uploads `runtime/operator-report/report.json`,
`runtime/operator-report/host-diagnostics.log`,
`runtime/operator-report/media-evidence.json` and
`runtime/operator-report/head-caller-evidence.json`. It records the tested commit
(the merge commit for a PR), the separate PR head, template and binary hashes,
release pins, clock samples, CPU masks and phase evidence. Raw mailboxes,
credentials, generated keys and unit environments are not artifacts. Cleanup
runs after partial boot, cancellation and gate failure using deployment-owned
container IDs and caller units. Images remain reusable build cache.
The media artifact retains the judge pool's per-phase caller JSONL, events,
receipts and registration probes, plus the release commit and judge binary hash.
It replaces opaque identities/text with consistent aliases and shifts all
nonzero timestamps by one common offset to a synthetic epoch. Missing, null and
duplicate members and exact known-field number tokens remain intact; unknown
extension values are scrubbed. Replay tests compare every summary field before
and after sanitization for passing, failing and invalid evidence, including
every timing cause family. Recognized product timing reasons retain only fixed,
privacy-safe classifier prefixes. Dynamic text is removed; identities and
unrecognized reasons stay hashed. This preserves `undecidedMetrics.causes`
without changing judge policy or the event coverage window.
To rejudge offline, extract the artifact's `pool` object as the judge input.
Build the pinned judge with `operatorevidence.BuildPinned` from `sourceCommit`
and this checkout's embedded judge sources, verify `judgeSha256`, then invoke
that binary with the input file. Neither caller manifests nor credentials are
needed. Evidence is saved before judgment, including when the judge fails.
Every invalid phase reports a sanitized `issue.path` and fixed `issue.reason`
and prints them in a `media-phase` diagnostic. Each phase qualifies independently;
an invalid sibling keeps the whole pool incomplete but does not suppress other
phases or erase known failures.
Caller failures capture unit state and the last 60 journal lines before cleanup,
with scoped secrets redacted. Unit state includes user, filesystem protection,
working directory, affinity and runtime limit. Loader stderr and file failure
paths remain visible without credential contents.
The fixed caller launcher accepts exactly one mailbox mode. Directory mode
retains its existing scripts and rehearsal arguments. Adapter mode supplies an
absolute executable path and lowercase SHA-256; an optional absolute spool
path supports protocol blobs. The start script copies the adapter into the
identity's fresh work directory, checks the staged hash before execution and
sets mode 0700, as it does for the bridge and loader. A mismatch refuses launch.
It passes only the staged adapter path, optional spool and absolute runtime
deadline. The command refuses adapter mode when the deadline is omitted or
empty. Directory mode refuses an orphan `-spool`, including an explicit empty
value. The adapter receives no extra arguments and keeps the transport's fixed
environment; credentials are not forwarded in arguments or environment.
After manifest validation, the protocol mailbox permanently keeps the earlier
of its runtime cutoff and the manifest deadline. Every request also observes
the active context and the ten-second request bound. Stop and final publication
cannot renew the cutoff when they remove cancellation or use a separate grace
context. Unknown results still latch the mailbox without retry; writes remain
create-only and judge policy is unchanged.

The operator must provide a trusted work root and trusted ancestor directories.
The launcher does not validate their ownership or permissions. Fresh-directory
creation and staged hashes protect the copied bytes; protection from replacement
between verification and execution depends on that trusted ancestry.

`TestDirectoryLaunchScriptsStayUnchanged` compares both directory scripts
byte-for-byte with pre-adapter fixtures. `TestStartScriptStagesMailboxAdapter`
executes staging, quoted flags and hash refusal. Its copy-boundary controls
replace the source during copy, including restoring the original source while
leaving changed staged bytes. Mutants cover source-only and pre-copy hashing.
`TestCallerRequiresAdapterDeadlineBeforeStart` covers omitted and empty deadlines
without starting an adapter. `TestBridgeCapsCleanupToManifest` enters the same
post-validation lifecycle used by `RunBridge`, runs a real child with an invalid
stream, and checks the actual stop, report and finished mailbox requests against
both earlier and later runtime cutoffs. It uses a synthetic host observation;
it does not qualify the Linux host profile. `TestMailboxAdapterSubprocess`
checks real subprocess requests, create conflicts and unknown fencing on all
platforms. `TestCallerBinaryUsesMailboxAdapter` runs the generated script and
built caller with a fake subprocess adapter on Linux through setup and a
confirmed conductor stop, plus an unknown-create control. It proves mailbox
wiring and lifecycle only; it does not run media or systemd.

The launcher waits for executable startup with `Type=exec`; the existing mailbox
handshake still proves caller readiness. Signaling probe failures retain TLS or
HTTP failure codes, and missing completion evidence retains the underlying error.
The preliminary signaling burst remains optional; the required registration
burst still supplies the final caller clock and proximity proof.
Calibration and gate callers share the same start function and P4 launcher.
After calibration stops, fresh inventories and product status must prove zero
control calls and reservations, plus two live, non-draining, locally empty
workers, before the first gate. Precondition diagnostics identify the host,
observation and fixed failure code; reports retain those categories. A caller
proved never submitted needs no stop, while unknown starts still require proof.
Each negative-control restore requires that same health proof before the next
control. The missing-unit restore uses P3's `GatePrecondition` repair to prove
empty, stop, replace and start the worker, clearing control's draining mark.
After a confirmed stop, repair waits for control's settled-death proof even if
its last heartbeat still says alive. Confirmed repair steps are logged before
the final running-process inventory and full health check.
Sanitized control-status lines record the flags and counts before repair, after
every restore and after calibration. The boot-time ACL control's full deployment
check runs once all hosts exist; no store management credential is retained.
Calibration reserves two minutes for preparation: the unchanged loader supplies
one initial clock probe and one every ten seconds, so ten-probe registration
needs at least ninety seconds after loader startup. The media calibration runs
for 180 seconds so a 1.25-second phased first interval stays below the judge's
1% budget, within a six-minute caller runtime limit.
The pinned rehearsal sequence gets a fresh Init after negative controls, clock
selection, calibration and the final idle check. Setup keeps its own bounded
session. The new Init retains the selected clock receipt and scenario identity;
it starts the unchanged 103-minute mutation and 105-minute session windows once.
A setup latch or uncertainty refuses the sequence. Clock helpers have a finite
180-minute lifetime to cover both setup and the fresh window; container teardown
owns their cleanup. The host helper accepts 1–10,800 seconds, matching
`rehearsalHelperMaximum`. `TestRehearsalHelpersCoverFreshGateWindow` executes the
embedded Python with each captured background command, with serving and time
mocked, so a Go/Python lifetime mismatch fails locally. The paid path still
supplies its existing session deadline. At three 84-byte records per second,
180 minutes produces about 2.72 MB, below the unchanged 4 MiB probe-file cap.
The head-caller Init also starts a fresh session after the
pinned sequence and head idle check. It keeps the same clock receipt, replaces
only its scenario identity for the head caller, and rejects a prior latch or
uncertainty. The paid path is unchanged.
Caller preparation, including the ten-probe registration, precedes each fresh
31-minute gate window. Campaign admission uses one elapsed-clock snapshot.
Part A media lasts 1,500 seconds, with a 1,800-second campaign minimum: one
minute for startup and two minutes each for collection and stop. Relay deploy
keeps 600 seconds of media; failover and load keep their existing media plans.
Before launch, the separate 33-minute manifest includes startup and must fit
media plus the unchanged 120-second manifest guard; both windows stay
clamped to the original session cutoff, with mutations ending by minute 103.
Procedure/restoration ends at least four minutes before the caller cutoff,
collection ends two minutes before it, and stop stays within that cutoff.
The archived 21-minute manifest rejection in `26b5fb0694a332d7.json`, event 7,
retains its original bytes. `TestOracleCallerManifests` explicitly checks that
case under the 33-minute policy; native manifest tests also reject a window
one millisecond above the new maximum.
Their UDP bind uses the runner's route source for the relay, with port zero;
the loader rejects wildcard bind addresses. The bridge checks the staged loader
hash, executable bit, certificate readability and ffmpeg inside the caller unit.
Unknown outcomes emit structured `command-result-unknown` diagnostics and remain
in the report's `uncertainties` array. Each includes the operation kind, request
ID, logical target or caller ID, action, deadline and remaining milliseconds,
and the fixed certainty rule. Payloads, raw mailbox keys and error strings are
excluded. Diagnostics never clear the fatal latch or authorize a retry. Caller
journals are collected on unknown outcomes even when the unit remains active.

Host exceptions keep their existing certainty. An effectful step still emits
`kind: unknown`; pure observations and the failover-only `RecoveryStatus` opt-in
still emit `kind: failed`. Unknown host envelopes additionally carry `code` from
`read_failure()` and `elapsedMs` from the host's monotonic clock, measured from
script start and reset immediately before `execute`. A move includes `phase: status` during its control pre-read or
`phase: post` during its move POST. When the failing request got a definite
HTTP error reply (urllib `HTTPError`), the envelope also carries `httpStatus` and
`codes`: up to four entries from the reply body's `codes` list that match
`^[a-z][a-z0-9-]{0,39}$`; other entries are dropped. The step stays unknown,
because control may have acted before it replied with an error. No exception
message or reply text leaves this envelope.
The existing uncertainty row retains these fields without a second request or
a second uncertainty. `Public()` admits only codes matching
`^[a-z][a-z0-9-]{0,39}$`, move phases `status` and `post`, and elapsed milliseconds
in `[0, stepDeadlineMs]`, `httpStatus` in `[100, 599]`, and at most four
`codes` of that same shape. `stepDeadlineMs` retains the original request budget
so saved reports can check that bound again; `remainingMs` keeps its existing
meaning at failure. Invalid optional fields are omitted. These additions leave
protocol and result schema versions unchanged.

The fixed pure-read host operation `service-journals` is available through
`host.Process("service-journals", struct{}{}, nil)` and the embedded Python
`execute("service-journals", {})`. It reads `journalctl --unit=relais-*.service
--lines=300 --no-pager --output=short-iso`, keeping the final 12,000 bytes with a
five-second host deadline. Its private `data` contains `tail` and `truncated`;
the cap can discard an initial partial UTF-8 character. Read failures use the
usual `kind: failed` and fixed `code`. The operation performs no service changes.
`TestServiceJournalsWrapperIsPureRead` and the offline Python journal tests
cover the read classification, byte cap, reader failure and timeout cleanup.

Paid-run journal retention requires the private runner, outside this repository:

1. When the session latches unknown, and in its final cleanup path before host
   termination, invoke this operation once per distinct service host from the
   captured topology (`relay`, `w1`, `w2`, `shared`, deduplicated by host).
2. Use the runner's diagnostic host-command path with a bounded cleanup budget.
   Do not send these reads through the latched session or replay the failed
   effectful command. At final cleanup, collect a new tail if an earlier unknown
   collection ran; retain at most those two snapshots per host.
3. Decode the normal bounded host-output envelope. Retain each host slot,
   collection trigger, `tail`, `truncated`, and collection failure code in a
   private `serviceDiagnostics` output beside its existing store/caller
   diagnostics. A collection failure records missing diagnostics and does not
   change the session outcome or prevent teardown.
4. Persist that private output before terminating hosts. Exclude these tails
   from public reports, sanitized session fields, public artifacts and routine
   stdout/stderr logging. They can contain private addresses and call details.

The public session has no journal payload field and does not collect these
tails itself. Private paid-run collection and retention remain NOT-RUN here.

PR checks and one complete execution are not initial profile qualification.
Keep three declared complete executions at the same code/profile/bounds; all
three must meet the strict rule, without discarding failures. This rehearsal
covers a local TLS proxy, local time reference and shared runner clock. It does
not cover managed store failover, load admission, independent host clocks,
arm64 execution or cloud resource lifecycle and billing.

NOT-RUN — The command assembly and report policy have offline tests. Real
Docker execution and free-runner calibration require the workflow artifact.

The shared numeric contract accepts exactly `-1` for
`callharness.MoveReport.From` and `.To`: distributed/external callers cannot map
worker names to local indexes. These are value exceptions in
`EvidenceNumericSentinels`, with release-source locations, rather than optional
fields. Other negative values and out-of-range indexes remain invalid.
`TestDistributedMoveUnknownWorkerIndex` checks both boundaries;
`TestDistributedCallerWorkerSentinelsQualify` checks the complete judge path.

### Enforced event clock coverage (slices 4a and 4b)

Clock evidence stays version 2. The judge now makes uncovered event windows
undecided. It does not change the pass rule or make a passing window fail.
Independent failures remain failures. Control and worker bounds come from the
validated receipt; caller drift stays 100 ppm. Prospective leases protect faults
and retrospective timelines qualify evidence. There is no freeze-gap rule.

A session retains every clock read attempt, including successful slots in a
failed batch. Those slots can already have advanced their tracking cursors.
Dropping their rows would lose acknowledged evidence. A failed read alone does
not create a coverage gap: the next successful cursor/anchor read can recover
all intervening rows. Real log loss and tracking breaks remain recorded. The
successful pre-fault cache is separate and still contains successful checks
only. Policy history keeps its earliest 256 attempts; drain history has its own
64-attempt budget. `omittedAttempts`, `omittedDrainAttempts` and
`omittedBrackets` are separate counters. Overflow preserves the retained prefix.
Per-slot `missingIntervals` bound omitted evidence, so a later drain cannot
bridge omitted rows; dropping an exact replay creates no loss interval.
`report.clocks` retains successful lease-aged Control/Worker and observed Drift
values. Attempts and drain samples live only under coverage.

One optional `clockCoverage` object belongs to the run-level media `Pool`, not
individual phases. It contains `version`, inventory-derived `frontendSlot` and
`controlSlot`, receipt `bounds` and digest, cursor-free numeric policy `attempts`, separate
`drainAttempts`, omission counters and per-slot `missingIntervals`,
`killBrackets`, `windows`, diagnostic `results` and `drainComplete`. Each window
uses zero-based `phase` and `event` indexes and preserves its receipt's start,
end, kind and affected worker slot. Brackets retain worker slot and decimal
Before/After/midpoint nanoseconds, without operation or session identities.
Results contain sorted, unique causes. Before transport, the collector evaluates
the retained evidence with the validated receipt bounds. Binding disagreement
refuses. It sends one compact `clockCoverage` object with receipt digest, bounds,
`results` and the `falsified` latch. It does not send tracking rows.
The existing total judge input limit still applies. Each pinned release first
runs its own `r.Judge()`. The added qualification then marks matching windows
undecided and removes trust from their metrics. Trusted failures stay trusted.
The same release judge rebuilds the yardstick, distributed result and run
outcome. This applies to every phase and to the final pool. Gap populations and
trial counts stay unchanged.
Rehearsal reports also retain
this projection, including the separate head-caller sequence. Public projection
removes tracking source labels, raw output and private cursor members. Retained
media artifacts keep the existing fields byte-identical with and without
coverage. Coverage uses a whole-second origin to preserve tracking-log seconds;
`mediaTimeOffsetNs` records coverage time minus legacy media time. Subtract that
offset to compare coverage endpoints with caller timestamps. Coverage's own
rows, breaks and endpoints always share one shift.

The standard-library-only `observe` evaluator is deterministic and reads no
clock. It checks control Start–End continuously for planned moves; for takeovers
it checks the entire killed-worker signal bracket and control completion End.
It expands host spans by one second for log resolution and frontend spans by
the fixed pair bound plus one second. Breaks receive a separate one-second margin, so
span and break padding intentionally permit overlap across two seconds of
separation in total. Every required interval needs a preceding
and closing tracking row. The envelope is the upward-rounded maximum column-14
error over every intersecting interval, including touching boundaries and
updates in the same second. Source slots come from unique inventory components;
signal and control on the same slot still contribute both error terms. Decimal
nanosecond conversion precedes ceiling: `1.230e-04` is exactly 123000 ns, while
true sub-nanosecond digits still round outward.

The enforced causes are:

- `clock-coverage-missing`: missing endpoints/tail, invalid evidence, a row gap
  above 60 seconds, overlapping cursor gap, log rotation or log loss, or no valid
  covering lease (`clock-lease-*` and lease `clock-config-differ`).
- `clock-coverage-bound`: frontend maximum plus host maximum exceeds the fixed
  control or worker bound. Equality is accepted.
- `clock-coverage-break`: an overlapping step, restart, source change,
  non-Normal leap status or self-consistency break. Break intervals also receive
  a one-second margin.
- `clock-coverage-kill-bracket`: missing, duplicate, invalid or reversed signal
  bracket, or its rounded-up half-width plus frontend and killed-worker error
  exceeds the worker bound.
- `clock-coverage-kill-excluded`: a well-formed bracket that the gate recorded as
  wider than the selected worker bound (`leaseExcluded`), and that the evaluator
  confirms is too wide: its rounded-up half-width plus frontend and killed-worker
  error exceeds the worker bound. Half-width alone does not decide it. A
  recorded bracket that fits gets no kill cause, and its takeover is judged like
  any other. See "Wide kill brackets" below. The worker, frontend and control
  timelines of that takeover are still checked, and any of their causes is added
  beside it. When a timeline cause stops the width recheck, the gate's exclusion
  is kept beside that cause.

- `clock-coverage-falsified`: any falsified probe record, or a positive cumulative
  falsification count, removes clock trust from every window judged from then on
  in the run.

The rehearsal owns the forward-sticky latch for the whole run ID. Each later
sequence, including the head caller, seeds its new Session from that latch. A
pool judged before the falsification is not judged again. Later clean reads
cannot clear the latch. It is set
before retention limits can drop an attempt. A disabled prober cannot set it.
The free rehearsal timing exception cannot waive a clock coverage cause.
It does not change the session's transport safety latch or admit a fault.
A frontend caller-probe outage adds no special cause. Existing caller mapping
still applies 100 ppm drift.

New runs without coverage evidence get `clock-coverage-missing`. Historical
archives may opt into `preCoverageEvidence: true` to retain their frozen verdicts.
This explicit path supplies no measured coverage. Live `ReadPool` never sets it.
An absent or null coverage field uses historical policy only with that marker.
A supplied coverage object always takes precedence, including an invalid object. Tests
check both paths at both pinned releases. The synthetic coverage fixture is
`internal/operatorevidence/judge-src/testdata/clock-coverage.json`; it is test
input, not a reconstruction of measurements missing from an archive.

`EvidenceRuntime.Media` only snapshots retained coverage on each phase judgment;
it does no host reads or waiting. After final pool preparation, each gate's
original cumulative media population is judged again with the same final
coverage snapshot. Later phases do not enter that gate's population. A failed
or unavailable judgment cannot become a pass. Final pool preparation drains
tracking tails before constructing the final judge input, within the original
pool collection cutoff, leaving 110 seconds of the existing two-minute pool
budget shared by the pool judgment and every gate refresh. A late refresh
leaves a gate Inconclusive; lateness never creates Failure. A proved independent
failure remains Failure. All judgments share the original pool deadline.
Each refresh writes a `gate-media-refresh` host diagnostic with its gate,
`durationNs` and the fixed `media-refresh-unavailable` reason on error. The gate
diagnostic also retains this reason; raw judge error text is never published.
When less time remains, drain stops at that reserve or is skipped.
Falsification observed during drainage adds `clock-coverage-falsified` to the final judge input and fails closed.
A clean closing tail can remove `clock-coverage-missing` qualification;
unclosed tails remain undecided. Independent failures and refusals stay intact.
`FinalizeDiagnostics` still runs only after the pool deadline decision. It retains
diagnostics on pool decoding failure when no final judge ran. The final report
and judge input share the drained snapshot when final judging succeeds.
An optional isolated `ClockCoverageReader` can drain tracking evidence outside
`Session.Exchange`, whose unknown replies must still latch policy requests.
The rehearsal adapter provides this isolated reader. `relais-gates session`
provides it when `-coverage-adapter` names a second adapter executable.
Without one, an uncovered tail stays incomplete; no unsafe transport fallback
is used.
Diagnostic cursors do not acknowledge the policy reader's cursor, so later
policy reads may repeat rows; duplicate intervals do not narrow the maximum.

For #251's 0.94 ms acceptance, `TestTakeover094msClockBoundary` in
`pkg/callharness/clock_boundary_acceptance_test.go` checks synthetic first-return
boundaries on both sides of the kill midpoint. Fixed 2/3 ms bounds leave the
content classification undecided; receipt-bound 120/170 µs bounds decide the
correct side. Pair this test with a free rehearsal using selected bounds and
no `clock-coverage-*` cause. The historical 0.94 ms case remains unproven;
stored media cannot be judged again with different bounds.

Drain stops when every required slot has a closing row stamped at least
`ceil(last-required-end + applicable-bound + 1s)` and its latest read consumed
its entire file snapshot. The bound is zero for host-local endpoints and the
pair bound for frontend endpoints. The additive tracking-log `readComplete`
field distinguishes a complete read from a capped prefix or partial final
line. It is false when absent in older evidence. Collection repeats bounded
reads with one-second waits only while that condition is unmet. It uses at most
ten seconds within the original collection context and elapsed cutoff, before
the final judge; it cannot extend the pool or session budget. Windows with missing
receipts/brackets or invalid timestamps are not drain-resolvable and do not
hold the stop condition open. Their diagnostic causes remain. `drainComplete`
means no resolvable tail remains, rather than that every event is covered.
Timeout, missing adapter
or backlog produces incomplete diagnostics, never a media error or a pass.

For offline inspection, use stored files in the same clock domain:

```sh
go run ./scripts/dev/clock-coverage -report report.json -pool media-evidence.json \
  -frontend-slot shared -control-slot shared
```

The tool accepts a direct Pool or the retained artifact's `pool` envelope. New
reports already contain their windows and slots, so `-pool` and slot overrides
are optional. Add `-head-caller` when using `head-caller-evidence.json` to select
the report's separate head sequence. Old reports without event inputs explicitly report that limit.
When the 4a field is absent, the tool reconstructs timelines from stored
`clocks[*].Clocks.<slot>.trackingLog` samples. It merges repeated seconds using
the largest error and any non-Normal leap status, and deduplicates breaks.
Historical boot rows remain available as predecessors; only intervals that
intersect the required span can contribute a leap break or error bound.

Older sanitized pools use a 2000 timestamp origin while report clocks retain
real UTC. The tool aligns them by intersecting the millisecond start-time
buckets in matching `callerTiming` events across the run. It preserves the
remaining uncertainty in `timestampUncertaintyNs` and widens each checked
endpoint by that amount through the shared evaluator. Worker slots come from
event worker numbers, since retained receipt identities are aliases. Ambiguous
or inconsistent alignment is refused. The former
`report-and-pool-must-share-clock-domain` note described this real mismatch but
did not correct it; aligned replays now report the alignment explicitly.

Historical reports lack kill brackets. Their coverage, bound and break checks
still run through the shared evaluator. Kill results carry
`killBracketRule: "unavailable"` and a diagnostic note, not an invented cause.
`covered` counts the available rules; it does not prove the unavailable bracket
rule or establish a judge verdict. Synthetic or missing coverage must not be
substituted for stored measurements. Old verdict fixtures retain an explicit
pre-coverage path. The coverage fixture is generated deliberately. Named tests
cover `repair-gap-with-later-sample`, `omit-frontend-error` and
`omit-final-coverage`. Mutation tests reject use of the latest error, endpoint-only
coverage, omission of the break margin and a falsification latch that can clear.

## Rehearsal admission receipt (slice 5c)

Any launcher can deploy `internal/operatorgates/host/clock_probe.py`. Start each
endpoint with `python3 clock_probe.py --listen PRIVATE_IPV4:PORT --seconds 150`.
The frontend also needs `--output RUN_LOCAL_FILE` and all three
`--peer control=http://PRIVATE_IPV4:PORT`, `--peer w1=...`, `--peer w2=...`.
Use an isolated private network: this unauthenticated helper accepts private IPv4,
bypasses proxies, timestamps after TCP connect, and probes at 1 Hz (750 ms socket
timeout) into the existing 4 MiB capped format. Lifetime is bounded to 1–10,800 s and the launcher
passes `--until-unix-ns` to preserve the original run deadline. Shutdown is
cooperative; stalled peers can delay exit beyond that deadline.

Hosted rehearsal configures every host with `minpoll 3 maxpoll 3`: P = 8 s,
the same poll as paid runs. Rehearsal selects a **240 s window**, twice the
paid 120 s window, to allow for skipped polls without lowering the minimum ten
tracking updates. This gives about 30 updates at 8 s spacing or 15 at 16 s
spacing. These counts are sizing estimates, not a pass-rate measurement.
The local TimeIP reference allows the disposable subnet and has no reply rate
limit, so it can serve the 8 s polls and initial `iburst`. Both admission and
the pinned and head-caller sessions explicitly use P = 8 s and the existing
local-read reference L = 400 ms. The zero-value session reference remains
P = 1 s, L = 400 ms; it is not the hosted rehearsal configuration.

After negative controls restore, rehearsal establishes/drains cursors before
starting helpers or the admission timer, without reading the probe file. The
derived seed budget remains ten seconds; the two-second guard keeps overflow
breaks outside the selector's margin. It then waits up to **ten minutes** for
every host's latest tracking interval (including the opening boundary row) to
fit the existing `B(host)` formula and the combined 250/350 µs ceilings. This
uses exact column-14 rounding, current five-poll leases and the unchanged 5 ppm
growth limit. Reads run in parallel and retry after two seconds. `waitsync`
alone does not establish this readiness after the wrong-time-source restore.
Startup history remains recorded. Helpers and the admission timer start only
after convergence, so selection must collect a **fresh full 240 s trailing
window**. A timeout keeps the last fixed selection cause, such as
`clock-select-ceiling`, rather than reporting a generic timeout or read failure.
The standalone `clock-admit` launcher keeps its existing admission flow.
The opening starts no earlier than helper setup completion. Setup has ten
seconds inside the derived **320 s admission deadline**. The first admitting
read starts 243 s after the opening: at most 253 s into the attempt, leaving
67 s before its deadline (66.6 s after the 400 ms read). The eight-second
row/read/pause model needs at most 262.8 s, leaving 57.2 s. With skipped polls
and sixteen-second updates, it needs at most 270.8 s, leaving **49.2 s**.
That exceeds twice the 17 s uncovered opening span described below. The
selector's two-second first-probe allowance stays unchanged. Helpers remain
available through the hosted job's original 180-minute deadline for run-long
falsification observations.

Hosted run 44042292271 refused the window 1794902338..1794902578 with
29/28/29/28 updates on relay/shared/w1/w2 and no probe truncation or loss.
Nine in-window w1/w2 probes at opening +0.9 s through +4.9 s were
`unchecked/no-coverage`. Convergence had consumed their old tracking rows
before the probe timelines saw them. `probeTimeline.cover` needs a row at or
before probe minus one second; later rows cannot repair that missing
predecessor. At a sixteen-second update cadence this prefix can last 17 s.
The rehearsal keeps sliding the trailing window until its opening clears this
prefix and the unchanged selector admits every in-window probe. It retains the
unchecked warm-up records and all falsifications. The extra 50 s attempt
allowance funds this recovery; it does not change probe trust or clock ceilings.
If and only if selection returns `clock-select-updates` or
`clock-select-ceiling`, rehearsal can collect at most **two extra fresh
windows** and select again. Both causes count toward the same two-extra-window
limit. Each new window starts
collection after the failed selection and keeps the full 240 s duration.
Tracking history and cursors stay intact so the selector checks the real
predecessor row. The admission start check excludes failed-window updates
from the next selection.
Helpers start once, and probe falsifications remain sticky across retries.
`clock-select-probes` keeps re-reading within the same attempt until its
deadline; it does not start a fresh window. A falsification stays sticky and
still refuses selection. Every other selector cause, including growth, break,
leap, coverage and stale failures, stops selection at once. A window that fails
on updates does not evaluate the ceiling. The final `wrong-time-source` negative
control restarts chronyd on `shared`; a larger settling interval can exceed the
control ceiling because `shared` counts twice in that bound. A fresh window
allows that interval to age out without changing the ceiling or selector policy.
The standalone paid `clock-admit` path does not gain these retries.

Each attempt has a derived 320 s admission deadline at hosted inputs: the paid
150 s allowance, 120 s of extra selection time, and 50 s for probe recovery.
Seed and helper setup stay at ten seconds each. Retries use **unused convergence
time**, within a combined bound of ten minutes plus one 320 s admission attempt
after seeding.
A retry starts only if its full derived admission allowance remains. A late
convergence can therefore leave no room for retries. Three failed windows refuse
binding and retain the last cause; all failed windows remain in `failedWindows`.
The minimum ten updates, selector, ceilings, eight-second poll
and five-poll lease remain unchanged.
Non-cancelled exits wait through the final attempted deadline +2 s before calibration
(at most 932 s including seed, convergence and any retries). Parent cancellation skips that wait and returns promptly;
deployment cleanup removes the helpers with their containers. Generated chrony
configuration declares hosts and caller unsmeared.

At these hosted inputs, seed plus one rehearsal attempt is 330 s. The
standalone paid launcher keeps its 120 s policy, 123 s first read, 150 s
attempt and 300 s timing-reference limit. Rehearsal's combined post-seed bound
is **920 s**. Early update or ceiling failures can fund up to two fresh
attempts, but three full 320 s attempts cannot extend that bound. A later
convergence allows fewer retries. Including the ten-second seed and two-second
exit guard gives a maximum of **15 min 32 s** for this admission phase.

The modeled setup allowance is now **21 min 10 s**: the measured 8 min 20 s
setup reference, the full ten-minute convergence allowance, two extra minutes
of selection time and 50 s of probe recovery. The 180-minute job limit has
these margins:

| Timing model | Total | Job margin |
| --- | --- | --- |
| Planned pinned and head execution, including pooling and teardown | 149 min 26 s | 30 min 34 s |
| Planned pinned execution; full 33-minute head caller plus one-minute release reserve | 156 min 34 s | 23 min 26 s |
| Full 105-minute pinned session; full head caller, release reserve, pooling and teardown | 167 min 10 s | 12 min 50 s |

`TestHeadCampaignFitsAfterPinnedSequence` pins the planned and session-maximum
bounds, including both retries. `TestRehearsalClockSelectionRetriesFitCombinedBudget`
pins refusal when the remaining allowance cannot fund a fresh window.
Convergence, selection and calibration precede fresh pinned arming. The unchanged
105-minute session still has a 103-minute mutation window: modeled pinned work
uses 92 min 24 s, leaving 10 min 36 s before mutation cutoff and the same margin
after the two-minute pool reserve. The head session also arms afresh and uses at
most the existing 33-minute caller allowance. These are budget estimates, not
new hosted-run results.

The 17.6 s drain leaves 102.4 s of the 120 s pool reserve for judging, above
its 60 s minimum. Four restoration reads plus submission and rounding need
32.6 s of the existing 60 s restore reserve. The 120 s binding deadline,
31-minute gate limit, 105-minute session limit, 180-minute helper lifetime
and workflow timeout stay unchanged. No product threshold increases.
`TestRehearsalClockTiming`, `TestRehearsalPollAdmission`,
`TestHostedPollTimingBudget` and `TestWorkflowUsesPublicRunnerAndNarrowArtifacts`
pin the wiring, all eight normal tracking phases, derived budgets and helper/job limit.
`TestRehearsalAdmissionWithSkippedPolls` checks a real 240 s selection at every
phase of 16 s updates, while the configured poll remains 8 s.

The 5 ppm growth policy uses runs 42302414107/42330487259: their maximum
successful-read residual-plus-skew was 0.251/0.147 ppm. Adding the configured
1 ppm allowance and 0.005 ppm printing pad at 200 ms gives about 1.256 ppm.
Selection still checks each measured growth rate. This shared-kernel data does
not characterize independent hosts; changed reference updates can refuse leases.

The real CLI archives `clock-selection.json`, `clock-admission-evidence.json`,
`clock-selection-policy.json` and `clock-selection-status.json`. Report
`clockSelection` and logs print digests, bounds and counts or the fixed refusal
cause. Rehearsal also records each failed window in `failedWindows`, in both
the status artifact and report: start/end Unix seconds, fixed `cause` and distinct
in-window update counts for all four hosts. These records survive a later success;
the selector input artifact holds the final attempted window. Transient probe
refusals that recover within the window do not count as failed windows. The
run-page summary shows the failed-window count and each window's cause.
`TestRehearsalClockSelectionRetriesFreshWindow` checks the fresh window, retained
history, second-window success and retained failure report.
`TestRehearsalClockSelectionThreeUpdateFailures` and
`TestRehearsalClockSelectionThreeCeilingFailures` pin exhaustion.
`TestRehearsalClockSelectionCeilingRetries` pins ceiling recovery and the
shared two-extra-window limit.
`TestRehearsalClockSelectionExactlyOneRetryFits` checks the retry deadline and
combined limit; `TestRehearsalClockSelectionTransientProbesRecover` and
`TestRehearsalClockSelectionFalsificationStaysSticky` check probe recovery and
sticky refusal. `TestRehearsalClockSelectionHostedOpeningRecovers` uses the
hosted row and probe-send timing fixture to reproduce all nine unchecked
opening probes. It fails against the exact #494 collector. The sixteen-second
variant, `TestRehearsalClockSelectionOpeningRecoveryBudget`, fails with the
270 s deadline and passes at 320 s while retaining at least twice the 17 s
opening span for recovery. `test_rehearsal_summary.py` checks the failed-window
summary.
A `clock-lease-expired` refusal also records `leaseRefusal`: the first
expired slot, its aged lease age (reference age plus host elapsed time) and the
5-poll budget, all taken from the sanitized evidence. Archives omit addresses, source labels and opaque cursors. Rehearsal refuses
before calibration without an admitted receipt. Selected bounds reach both pinned
caller manifests and external coverage qualification. Pinned product bytes and
judge policies remain unchanged; stored classifications cannot be re-bounded.
Reports preserve `clock-select-ceiling` and `clock-binding-missing` as public
codes. A missing binding after refused selection retains the original cause in
`clockSelection.cause`.
`TestClockSelectionAdmissionArtifacts` exercises the real reader with oversized
logs, a transient read failure and the real CLI. PR admission is a separate gate.

Admission now re-measures an expired lease for at most ten current poll periods
before invoking the selector. It requires a newer reference update and retains
tracking pages/cursors even when the lease is omitted. A failed refresh records
`clock-lease-expired`; admission retries until its existing deadline. This
adds no time to the admission or session deadline.

`LeaseGuard`, `Session.ReadLeases`, `StepWithLeases` and
`FailoverWithLeases` enforce faults in bound runs. They age
from monotonic request-send (including transport), never renew the same update's
five-poll expiry, and check control pairs against B_control and worker pairs
against B_worker−K. Checks repeat after arm and after the exchange lock. Start,
unfreeze, replenish, required rollback and explicit recovery replacement bypass
clock/arm hooks while retaining inventory and unknown-result latches. Refusals
are `clock-lease-missing`, `clock-lease-expired`, `clock-lease-bound` and
`clock-config-differ`. A successful rollback move with an expired cache gets one
post-operation lease read, capped at the existing 1.8-second attempt and outer
deadline. It leaves a further 60-second `RestoreReserve` below its step
deadline for subsequent restoration; in the normal release path that deadline
already excludes one reserve, so 120 seconds remain. The caller context must
also leave one reserve. Otherwise the
optional read is skipped and timing stays uncovered. Unknown reads retain the
normal fatal latch because transport reuse is unproven. A fresh endpoint lease
and continuous, bounded tracking rows from the previous endpoint can certify
the completed media event retrospectively. This
does not renew the old lease or admit a fault. An incomplete lease accept
invalidates the historical checkpoint: session cursors may have consumed rows
that it did not store. A later complete accept establishes a new checkpoint,
without certifying the lost interval. Final coverage must still close
the event's padded interval; the read does not waive an open tail. Missing,
invalid or over-bound endpoints, a broken tracking chain, or insufficient time
leave the move uncovered. Restoration itself still runs, including when that
read refuses; an unknown read still latches. Missing intervals use nonzero,
ordered media receipt times, falling back to the command envelope if none
exist, and public evidence preserves the fixed lease refusal name
instead of calling lease expiry log loss. Judge pins and policy are unchanged.
The recorder conservatively merges each slot’s
unleased rollback spans; distant spans also exclude the interval between them.
A reference lease expires after five poll periods (5P), including host reference
age and gate transport age. Its measured error growth still ages through the
entire interval. Rereading the same reference may shorten its expiry, never renew it.
The refresh window is 10P, twice validity: at a one-second poll this accommodates
the observed four-second update gap plus two 1.8-second attempts and polling.
It is always capped by the existing run, pool, collection and caller context
limits. No outer deadline, selected bound, reserve, ceiling or drift changes.
The host retries one reference change across its 200 ms dispersion pair, using
the new report as a baseline; rates never bridge two reference updates. A second
change or invalid data still refuses. Fixed unavailable reason codes survive
parsing and public sanitization; arbitrary host text remains `invalid-evidence`.
`host.lease-read` and `host.lease-read-batch` carry typed cursor inputs;
the adapter generates the fixed lease reader and rejects scripts or unknown
arguments. A nonempty probe path must match trusted local per-slot configuration
(the session's frontend inventory and probe file; the adapter's `LeaseProbeFiles`).
These observations use the original short refresh deadline, including transport;
arbitrary host execution and batch scripts retain their 30 s floor.
Lease batches run their four fixed host reads concurrently and join every child;
ordinary inventory/script batches stay serial. Every batch child's lease is anchored
to the gate's own monotonic request-send time after the send lock. Adapter timing
claims cannot move that anchor. Parallel collection still charges the entire batch
round trip (about 0.33 s warm) to every lease. Serial exchanges use their own gate
send times. Every child's certainty is retained; unknown children latch, and a
reread of the same reference cannot extend its expiry.
Each whole observation (serial or batch) has a 1.8 s attempt timeout,
including queue and transport. A retry that cannot fit that timeout within the
original 10P deadline ends with `clock-lease-expired`; the send lock rechecks the
remaining budget and the attempt context. A single read needs 550 ms after
queueing (covering measured 300–390 ms warm reads and a 526 ms first-process
read); a four-host
batch still reserves 1.6 s after queueing. The wire deadline is capped to the attempt deadline. Serial
children consume the same attempt rather than each reserving another whole
attempt. An unsent queued timeout is definite. Submitted read uncertainty still
latches. Two 1.8 s attempts and two 100 ms polls fit inside 10P for a 1 s poll;
no run, collection or refresh deadline grows. A container-free adapter/session
benchmark measured warm four-host reads at 1.20–1.32 s and first reads at
1.48–1.57 s; these are local measurements, not runner timing guarantees.
The rehearsal records `clock-lease-read` duration/budget and `clock-lease-exec`
duration per slot, including failures, to measure actual exec and cold costs.
A container-free parallel replay measured 320–347 ms warm batches and a
610 ms first batch; actual runner exec costs still need measurement.
These diagnostics do not enter verdict inputs. No warm-up read is added.

### Timing budget for slow host reads

The lease and drain times above are the reference timing: a one-second poll
(P) and local host reads. A remote command transport can take seconds for each
host action. The private configuration then states both numbers once:

```json
"clockTiming": {"pollSeconds": 8, "hostReadLatencyMs": 4000}
```

`hostReadLatencyMs` (L) is the p99 latency of one host read action, single or
batch. Without `clockTiming` the session uses the reference timing, P = 1 s and
L = 400 ms, and every value below equals the earlier fixed constant
(`TestTimingBudgetDerivation`).

| Time | Derivation | Reference | Hosted P = 8 s, L = 400 ms | P = 8 s, L = 4 s |
|---|---|---|---|---|
| Single lease read, after queueing | L + 150 ms process start | 550 ms | 550 ms | 4.15 s |
| Lease batch, after queueing | 4L | 1.6 s | 1.6 s | 16 s |
| Whole lease observation (attempt) | 4L + P/5 | 1.8 s | 3.2 s | 17.6 s |
| Trailing coverage drain limit | max(10 s, 2P + 4L) | 10 s | 17.6 s | 32 s |
| Judge reserve | 120 s pool reserve − drain limit | 110 s | 102.4 s | 88 s |

Lease validity (5P) and the refresh window (10P) still come from each host's
own reported poll period: 40 s and 80 s at the hosted 8 s poll. The optional
restoration proof retries for at most 5P (40 s) with P/10 (800 ms) spacing,
inside its original reserve cutoff. The ordinary 100 ms lease refresh retry
poll and the one-second drain wait do not change.

An 8 s poll can make selection wait longer for the next tracking row and can
delay a stale-clock refusal within the existing outer deadlines. The drain
can take 7.6 s longer per session, leaving 7.6 s less judge reserve. Older
reference updates can remain leased, but error growth, selected bounds,
coverage rules and judge policy still apply unchanged.

A configuration that cannot fit the existing deadlines is refused with a named
cause. `relais-gates session` checks it after it reads the configuration and
exits with status 2 and `operator-config-refused: <cause>` on stderr, before
hello. The runner checks it again with the adapter's capabilities, before the
first host request; every gate is then `not_run` with that cause.

| Cause | Rule |
|---|---|
| `clock-timing-invalid` | P and L are both positive and at most 120 s |
| `clock-timing-lease-validity` | 5P ≥ 5L: a lease outlasts five reads |
| `clock-timing-judge-reserve` | the drain limit leaves the judge at least 60 s |
| `clock-timing-restore-reserve` | the inventory reads before a restoration command, plus the 30 s host floor and 1 s, fit the 60 s `RestoreReserve` |

Restoration reads inventory and no leases. The rule counts one read for an
adapter with `host.read-batch` and four for a serial adapter. The check before
hello assumes a batch read. A serial adapter therefore fits up to L = 7.25 s.

These rules do not check that a gate's whole procedure fits its window at the
configured latency. Every host action costs L, not only lease reads, so a
latency that passes these rules can still end a gate at its deadline.

An unknown or late lease read still latches the session; the budget only
changes when a reply is late. `TestSlowHostReadsGateSequence` runs a rollout
with the rollout target of seven moves and seven takeovers on a fake transport
at P = 8 s and four seconds
for each action, with no `clock-lease-*` or `clock-coverage-*` cause. This is a
fake-clock test, not a measurement of a remote transport. It gives the
procedure the whole 31 minutes.

`-coverage-adapter FILE` starts a second adapter process (absolute path, no
arguments, the fixed adapter environment) for the trailing coverage drain. Each
read is one typed `host.lease-read` `clock` request on that process, with
session `clock-coverage` and its own request numbers. The adapter generates
the fixed reader from the cursor and run start, as for a session lease read.
`host.execute` is not used: its 30 s admission floor is longer than what
remains after the first read of a drain. A read is not sent when less than the
single lease-read minimum remains of the drain limit, and each request carries
what remains as its deadline. The gate session's pipe, request identities and
latch are not involved. A lost, late or uncorrelated reply
closes the reader; a definite host failure fails only that read. In both cases
the tail stays incomplete.
Every bound preparation refusal retains its fixed `clock-lease-missing`,
`clock-lease-expired`, `clock-lease-bound` or `clock-config-differ` cause in the
gate reason and `precondition-check` diagnostics, including head-caller reports.
`clock-lease-observation` JSON records retain sanitized lease observations and
gate-owned `sentNs`/`receivedNs` for successful and refused guard reads, within
the existing 256-refresh diagnostic cap. This allows replay of leases at read receipt;
normalized coverage rows alone cannot reconstruct reference ages or expiry.

`operator.ClockBindingArtifacts` carries receipt and evidence in Init, compressed
separately with an 8 MiB decoded limit each and a half-frame combined wire limit.
Head Init retains the receipt and original armed/end times. Gate-owned historical
paging uses a separate current read boundary and preserves exact column-14 tokens;
it checks the frozen interval without moving the trailing admission window.
The precision reader needs a later timestamp after the frozen closing row to
prove that second complete. If that update has not arrived, binding retries
the definite `clock-history-incomplete` refusal at 100 ms intervals within its
original deadline. Other failures and unknown transport results are not retried.
Rehearsal preserves `clock-binding-failed` and `clock-history-incomplete` in
diagnostics and saved reports. `TestBindingClosingUpdate` covers an 8 s wait;
`TestBindingHistoryRetryLimits` covers deadline, cancellation and latch boundaries.
Live cursors start at the independently read tail; there is no freeze-gap rule.
Coverage, padding, Check and both pinned judge summaries use the same bound proof.
The pre-judge drain retains its 110-second judge reserve and only marks coverage
prepared when an actual drain attempt ran.

### Wide kill brackets

Owner decision, 2026-11-10 (#430, option 1): a replacement kill. A well-formed
wide signal bracket counts the kill as executed and never latches. Its coverage
cause is `clock-coverage-kill-excluded`. Missing, malformed and reversed brackets
retain the unknown-result latch. Well-formed timestamps must satisfy the coverage
range and lie inside the host operation envelope before width can exclude timing
alone.

The excluded takeover stays in its phase. Each phase verdict still judges it, so
a lost call or failed window on it fails the run. Before the pooled judgment, the
judge overlay drops each takeover whose only clock cause is
`clock-coverage-kill-excluded`, with its caller moves. Any other cause, or
falsification, keeps the takeover in the pool as undecided. Final drainage also
waits for an excluded takeover's tracking tails. The pool reports
`excludedKills` separately from generator `excludedEvents`. Its `eventCount`
omits dropped kills, while each phase diagnostic keeps them, and undecided rows
keep their original phase and event indexes. The pool minimum of 20 moves and
10 takeovers is unchanged.

Owner decision, 2026-11-11 (#444): report each excluded takeover and gate a
strict pass on its non-timing checks. When `excludedKills` is nonzero, the
summary (and the gate's media status) carries an `excluded` object:

- `takeovers`: one row per excluded takeover, with its phase and event, each
  matching call's `windowOutcome`, `killToLive` bounds and `eventGaps` bounds
  per track, and every yardstick metric's outcome for that event.
  `nonTimingPassed` is true when every metric other than the kill-timed
  metrics passed. For an excluded row the kill-timed set is the rehearsal's
  timing metrics (`first_content`, `first_new_content`, `distributed_window`)
  plus `resume` and `first_live`, which are durations measured from the kill
  time. The wide bracket is exactly what leaves the kill time unknown, so these
  checks are excluded with it and neither block nor support a strict pass.
- `countedBackIn`: the pooled status when the excluded takeovers are judged
  again with their brackets trusted (their sole cause waived). The rows above
  come from that judgment. It is a sensitivity verdict only.

Every outcome and bound in an excluded row is conditional on the trusted
bracket. The pass treats the bracket midpoint as the kill time within the
selected worker bound, while the takeover's real uncertainty is wider. The
content metrics sweep the event start over that narrower interval, so a
row's `pass` (including the remaining non-timing metrics) and its
`killToLive` and `eventGaps` bounds may not hold under the real uncertainty.
- `ownerSignOff`: true when the pool would pass but an excluded takeover's
  non-timing checks did not all pass. The status is then `inconclusive`, not
  `passed`; the owner decides from the rows whether to accept the run.

A failure on an excluded takeover still fails the run, as above. Timing results
of an excluded takeover never change the strict status. Runs with no excluded
takeover keep the same summary bytes, with no `excluded` member
(`TestNoExcludedTakeoverKeepsSummaryBytes`). In the free rehearsal, a status
held for owner sign-off is not eligible.

The gate owes one replacement takeover for each excluded armed takeover: a trial
kill, or control restart's `restart-takeover`. The unarmed degraded-restart kill
owes none. After its regular takeovers, the trial loop runs each owed replacement
when both conditions hold. Upgrade-rollback defers every owed replacement until
both release phases and their trials are done, so a replacement owed in
stable-to never takes time the rollback needs; it then runs as
`stable-replacement-takeover-N` under the same conditions:

- the run has used fewer than two replacements (`MaxKillReplacements`), counted
  across every gate of the run; and
- the longest measured takeover cycle in this gate, plus one more 60-second
  post-event window, ends before both the procedure end and the caller's media
  end (media start plus the fixed campaign duration).

Otherwise the replacement is skipped and the pool stays short and inconclusive.
Process evidence records `excludedKills`, `killReplacements` and
`killReplacementSkipped` (`replacement-budget` or `replacement-time`). A
replacement kill uses the same `worker-down` path, including the fault quiet gap.
The session, gate and media durations never grow. In the free rehearsal, an
excluded kill that leaves `trial-count-insufficient` still fails eligibility.
Selected bounds can decide the former fixed-bound first-content near-tie. A wide
bracket, expired lease or invalid binding can remove qualification or refuse a run.

### Takeover label at the kill boundary

Owner decision, 2026-11-11 (#446, option C): verdict invariance. A takeover's
first decoded content gets a label, for example `cache` when the caller
received that content before the kill. This comparison uses a caller time and
the kill time, which comes from another clock. A frame in flight at the kill
can land inside the kill-time interval. Then no clock bound decides the label.
A narrow enough interval that does not contain the receipt still decides it,
and the rule below does not apply.

The pinned caller already evaluates every kill time in the clock interval
(at most 4096 start, end and baseline combinations for each event). It reports
`first_content` or `first_new_content` as undecided when the trust, the result
or the label differs between them, even if every one passes. The judge overlay
now reads that record before the product judge runs:

- The rule applies to `first_content` and `first_new_content` only. No other
  verdict carries a label. Since 2026-11-14 it applies to planned moves too
  (see the next section).
- A verdict passes when its only reasons are
  `classification-varies-with-clock-interval` and, optionally,
  `duration-bounds-uncertain`. The caller joins the reasons of every kill time
  that fails or is untrusted, and a passing kill time has no reason. So these
  reasons alone prove that every kill time passes and only the label differs.
  Any other reason keeps the verdict undecided.
- The takeover window passes again only when every content verdict is then
  trusted and the window has no cause but those two. A failed window, a lost
  call, a gap cause or an uncertain receipt stays as it is.
- Clock coverage qualification runs afterwards and still removes trust.
- The label stays in the report. The summary (and the gate's media status)
  lists each such verdict in `boundaryMetrics`, with its phase, event, metric
  and those cause codes. The member is absent when there is none.
- An excluded takeover (wide kill bracket) is settled only in the
  counted-back-in judgment. Its rows are copied from that judgment with its
  own phase and event, so a passing excluded row keeps its label.

The judge cannot tell which comparison changed the label. The pinned release
records no label for each kill time, so every label-only difference passes,
not only `cache`. The judge evaluates nothing again: the cost is one pass over
the moves. Option A (a caller-local boundary) is deferred, and option B (a
one-sided guard band) is rejected.

A pool with no such takeover keeps the same summary bytes
(`TestNoExcludedTakeoverKeepsSummaryBytes`,
`TestNoBoundaryTakeoverKeepsSummaryBytes`). Sanitized evidence gives the same
result, because the rule reads the fixed reason codes. The reason shape that
the rule depends on is fixed by `TestFrameInFlightAtKillLeavesOnlyIntervalReasons`
and `TestFrameInFlightAtKillKeepsAFailingKillTimeReason` in `pkg/callharness`.
The change alters the judge executable hash.

### Move label at the event boundary

Owner decision, 2026-11-14 (#251 slice 6, option A). A planned move labels its
first decoded content in the same way. The comparison uses caller times and
the move's start and end times, which come from the control clock. A frame
that the caller receives inside the move's start interval has no decided
label. An operator run had 8 of its 20 pooled moves undecided for this reason
alone, with intervals of 3.8 to 15.5 ms, so every gate stayed inconclusive.

The rule above now applies to moves, without other changes:

- The pinned caller classifies a move with the same code as a takeover. It
  evaluates every start, end, floor and baseline combination in the move's
  interval (`classifyDistributedEventWithBudget` in
  `pkg/callharness/distributed_classification.go`). The same agreement step
  joins the reasons of each combination that fails or is untrusted, and a
  passing combination has no reason (`measureEvent` in
  `pkg/callharness/yardstick.go` sets a reason with every failure and every
  loss of trust). So the same two reasons prove that every combination passes
  and only the label differs.
- A label-only verdict on a move passes, and its row is listed in
  `boundaryMetrics` with the move's phase and event. The label itself stays
  undetermined.
- A verdict disagreement stays undecided: any other reason, including an
  interval evaluation over the budget, keeps the verdict undecided. A window
  cause of its own keeps the window undecided, a failed window stays failed,
  and clock coverage still removes trust afterwards. Failure criteria do not
  change.
- The counted-back-in judgment of an excluded takeover settles moves too. Only
  the excluded takeover's rows come from it, so a move row is listed once.

A pool with no label-only move or takeover verdict keeps the same summary
bytes (`TestNoBoundaryTakeoverKeepsSummaryBytes` now freezes three move
scenarios). `TestFrameInFlightAtMoveStartLeavesOnlyIntervalReasons` and
`TestFrameInFlightAtMoveStartKeepsAFailingReason` in `pkg/callharness` fix the
move's reason shape. The change is in the judge overlay only. The release pins
do not change, and the judge executable hash does.

Signal brackets optionally retain `signalDiagnostics`: helper CPU IDs before/after,
thread involuntary/voluntary context-switch deltas, thread CPU time, and priority.
`threadCPUTimeNs` comes from `ru_utime`/`ru_stime` at microsecond resolution.
Usage deltas include the adjacent `getrusage` calls; CPU reads are outside them.
The one-shot helper attempts nice −20 around the signal, restores its original
priority before any subprocess or exit polling, and records `unchanged` if denied.
A restoration error records `nice--20-restore-failed`; the helper remains finite.
These fields never qualify evidence or change a verdict. Missing/malformed
optional diagnostics are ignored; existing bracket timestamps remain authoritative.


### Part A trial margin

The regular rollout, control-restart and upgrade-rollback targets are 7/7,
7/6 and 6/3 moves/takeovers. Together they supply 20 moves and 16 takeovers.
Six excluded kills can leave the required ten qualified takeovers without
using replacements, provided all other trials qualify. Moves have no spare
trials. The pooled qualification thresholds remain 20 moves and 10 takeovers.
The replacement cap remains two per run. Upgrade replacements still wait until
rollback completes, and the measured-cycle time guard remains unchanged.
`TestPartATrialMargin` runs each regular population with two excluded kills and
the replacement budget exhausted. `TestReleaseReplacementWaitsForRollback` and
`TestReplacementSkippedWhenTimeShort` retain the scheduling guards.

Three maximum A gate windows total 93 minutes, below the unchanged 103-minute
mutation window and 105-minute session maximum. Preparation and other work also
consume the session. Paid Part A keeps its existing arming: reach the first
gate's preparation within about 17 minutes of arming to leave room for the
remaining gates. The reported A3 run reached its first media start about two
minutes after the session's first host read; that read is not the arm timestamp.

The rehearsal excludes controls, clock selection and calibration from the pinned
sequence's budget. Runs 43751193751, 43743583263 and 43702549913 supplied during
review measured 7m37s–8m19s from the earlier setup arming to rollout preparation,
and about 111 seconds between each media phase and the next. The campaign test
uses the 21m10s setup allowance derived above, the 1,500-second A media phases (the former 1,020 seconds
plus 480 seconds), 600 seconds for relay deploy, and 111 seconds per gate for
caller preparation and trailing work. All four gates finish in about 92m24s
from the fresh arming. That leaves 10m36s before mutation cutoff, and the same
margin after allowing the full two-minute pool reserve before session end.
`TestCampaignsFitAfterCalibrationAndCallerPreparation`, `TestPinnedInitExcludesSetup`
and `TestRehearsalUsesSessionResourceRequests` pin this separation and margin.

The job limit stays 180 minutes. With the full convergence allowance and wider
selection, the timing model places the head phase after 21m10s setup, 92m24s
pinned execution, two minutes of pinned pooling and a two-minute head idle check:
117m34s from the earlier setup arming. Its fresh Init admits one rollout with
25 minutes of media and 111 seconds of overhead. Two minutes of head pooling
and three minutes of teardown give a conservative 149m26s bound. Allowing the
full 33-minute head caller plus one-minute release reserve gives 156m34s. Allowing
the pinned session to consume its entire 105 minutes instead gives 167m10s,
leaving 12m50s for earlier preparation and artifact handling. The admission receipt
section above lists all three margins. These are budget estimates, not a new
hosted-run result.

`TestHeadCampaignFitsAfterPinnedSequence` starts after the modelled pinned run,
including pooling and head idle time. It requires head preparation and rollout
to run, and checks that the head phase, pooling and teardown fit inside the
helpers' finite 180-minute lifetime even if helpers started at the earlier
setup arm. The actual clock-selection start is later. This test fails with
`gate-deadline` when head Init reuses the pre-setup timestamps.

Clock-coverage requests use each fresh Init's arming as `RunStartUnixMS`.
Earlier calibration or pinned-period tracking is marked as before that run;
historical rows can still be read for receipt binding and remain in retained
tracking timelines. The later sequence qualifies its own fault windows, not
calibration as another trial. The selected clock receipt and the forward-sticky
clock-falsification state still cross the sequence boundary; fresh arming does
not restore lost clock trust.

Part B has two gates: their 62-minute combined maximum also fits. Load admission
validity keeps its separate 20-minute cap, including the seven-minute reserve;
survivor and boundary media together remain limited to 13 minutes. Each phase
also retains its 1,200-second ceiling. The doubled collection and stop reserves
use four minutes of the existing seven-minute load reserve.

Caller plans accept up to 1,680 seconds (28 minutes). The 33-minute caller
maximum leaves five minutes for startup, collection and stop at that ceiling.
`TestCallerPlanDurationCeiling`, `TestResourceDeadlineArithmetic` and
`TestCallerWindowPreservesCampaignFitReserve` pin these limits. An excluded kill
that leaves `trial-count-insufficient` remains a rehearsal failure, as checked
by `TestRehearsalExcludedKillCounts`.

## Optional second relay host and bounded isolation

Clock admission, helper startup and receipt binding use the scenario host set.
The four-host receipt bytes remain unchanged. A scenario can set `relayTwo: true` to require `relay-two` after the default
`relay`, `w1`, `w2`, `shared` slots. Its inventory contains one participant,
`relay-two`, with role `relay` and unit `relais-relay.service`. The `relay` slot
still contains `relay-primary` and `relay-standby`. The scenario identity binds
this choice. Missing second-host inventory or clock evidence refuses admission.
Parts A, B and M omit this option and retain the four-host inventory, clock
reads and procedures. The A/B/M container comparison still strips the second relay. The separate
part R rehearsal retains both relay hosts.

Process parameters carry `relay` and optional `relayTwo` private HTTP endpoints.
Private relay, control and store endpoints refuse ports 443 and 53 so call
traffic cannot use the management or DNS exceptions.
The second endpoint is required for a scenario with the second host. Existing
single-relay callers omit it. Part R uses this opt-in foundation; its relay-host-loss gate is described below.

`relay-status` selects the corresponding endpoint. The fixed `relay-isolate`
and `relay-restore` steps target `relay` or the opted-in
`relay-two` slot. `isolationSeconds` defaults to 120 seconds, accepts integer
values from 1 through 300, and cannot be extended by repeating isolation while
the dedicated table exists. This gives a 60-second procedure twice its expected
fault duration. Restore is idempotent and follows the existing restoration
admission path, with fresh inventory but without a clock refresh or quiet gap.

Isolation requires `nft` on the relay host. The step checks for it
before mutation and refuses if absent; it does not install packages or modify
an existing firewall. Template boot installs `nftables` on relay hosts with
SSM enabled, including both rehearsal relays; see the boot prerequisite below.
The selected image and kernel must support the timed `nf_proto` set used here;
the Linux container proof checks the executable rules, rather than inferring
support from the image family. No iptables fallback is used.

One dedicated `inet relais_gate_isolation` table drops call input and output
for both IP families. It keeps loopback, outbound TCP destination port 443,
and its established reply-direction traffic. DNS keeps outbound UDP/TCP port
53 and its reply-direction traffic. IPv4 link-local `169.254.0.0/16`, IPv6
link-local `fe80::/10` and ICMPv6 neighbour discovery types 133–136 stay reachable
for time, metadata, credentials and address discovery.
It does not permit arbitrary established traffic: existing media, private HTTP
and store connections must also stop. The rules use no deployment addresses or
call ports. The supplied endpoint parameters remain the source of probe targets.

The nft transaction creates the table, then adds the set with its generation
comment, chains and rules explicitly in the same atomic batch. Set comments
remain visible in JSON on nft 1.0.4; table comments do not. It does not rely
on nested declarations inside `create table` to install child objects.

Before applying the table atomically, the step arms a transient host-owned
systemd timer. The timer matches the generation on the `isolated` set and
deletes only the table generation it owns, even if the operator process has
exited. Explicit restore deletes the dedicated table under the same lock,
whatever its generation, so a table left by a failed timer can always be cleared.
Kernel set elements also expire after the supplied duration, so packet drops
end within that duration even if timer dispatch is
late. Timer cleanup normally removes the empty table within about one more
second; a delayed or failed timer can leave an inert table. Early restore deletes
only the dedicated table. An old timer cannot delete a later isolation attempt.
A host reboot also removes this nonpersistent table.

`TestContainerTemplateBoot` runs the actual isolation code against the booted
relay and its private peers. It checks UDP, private HTTP and store isolation,
management-port egress, loopback, explicit restore, repeated restore and expiry
after the operator process exits. It validates the installed nft JSON
semantically: table flags and scope, set generation, chain scope, each allowed
path, protocol/direction/state, and the final timed drops. Prefix, range and set
forms are normalized to the same address space. Missing or
over-broad rules fail. Existing HTTP and UDP flows must also stop. A failure
prints the exact JSON readback and a fresh table dump for diagnosis. This proof
needs Linux, privileged disposable containers and a pinned release archive.

The rehearsal image does not install `nftables` and refuses to build if `nft`
is already present. Rehearsal resolves `EnableSessionManager=true`, including
for both relay hosts, and runs the template's user-data unchanged. Relay boot
therefore installs `nftables` through the same bounded `dnf install -y nftables`
step as a deployed operator host and checks `nft --version` before services
start. Install or version-check failure fails boot and its creation signal.
The rehearsal's Docker bridge is not internal-only; boot needs outbound access
to the image's package repositories. There is no package-manager shim or cached
pre-install. Container execution must confirm repository access in CI; it does
not prove deployed package-repository or security-group reachability.

The `template-boot` job in `operator-rehearsal.yml` runs this test on operator
path PRs, matching main pushes, the schedule and `workflow_dispatch`. It builds
a native archive from the tested checkout, supplies its archive digest and
opts into both relay hosts. This preserves systemd/template boot evidence for
head server binaries. The separate part R job supplies published v0.4.1 evidence.
A proof failure fails that job. The existing manual target remains available.

The job budget is 25 minutes: cached images 5 minutes, archive build 5 minutes,
proof step 14 minutes and Go test 12 minutes. The test reserves two minutes for cleanup.
The existing measured 8 min 20 s setup reference above remains the initial
basis. Five-host execution has not yet shown a need to extend these limits;
CI must confirm them. Local macOS checks are NOT-RUN for container execution
and do not establish deployed management-agent or production-network behavior.

## Partner agent lane

The `partner-agent` job in `operator-rehearsal.yml` is the free rehearsal for
partner acceptance ([#665](https://github.com/relaishq/relais/issues/665)). It
runs only on a manual dispatch with `partner_agent=true`:

```sh
gh workflow run operator-rehearsal.yml --ref <branch> -f partner_agent=true
```

A dispatch also starts the other dispatch-enabled jobs of this workflow.

By default the job uses the same tested commit for every input:

1. `scripts/ci/build-rehearsal-archive.sh` builds the 0.5.0 release-candidate
   archive, as in the `template-boot` job.
2. `scripts/ci/build-partner-agent.sh` copies `examples/delayed-loopback` into a
   separate module, `example.com/partner-agent`. That module imports only the
   public SDK of the checkout, as a partner's own agent does. It builds one
   Linux worker executable with `CGO_ENABLED=0` and `noasm`.
3. `TestContainerPartnerAgent` boots the head template with
   `WorkerArtifactURL`, `WorkerArtifactSHA256` and
   `WorkerAgent=delayed-loopback/v1`. The template therefore selects one relay
   host. A local container serves the executable over HTTPS at
   `https://artifacts.rehearsal.test/relais-worker`, with a certificate from the
   rehearsal CA that the hosts trust. Worker boot downloads the executable,
   checks its digest and runs the template's smoke call on each worker.

Then one caller connects through the public signaling front and the relay
address. It sends audio for the whole call and runs these steps in order:

| Step | Action | Pass |
| --- | --- | --- |
| `answer` | Place the call | The owning worker reports `delayed-loopback/v1` for this session. The first returned audio arrives at least 2.3 s after sending starts. Every returned payload matches a sent payload. |
| `move` | Planned move to the other worker through private control | Control reports the new owner. |
| `worker-crash` | `SIGKILL` of the owning worker unit | Control reports a takeover to the other worker. |
| `drain` | Drain the owner after the killed worker restarts | Control reports the call on the restarted worker. |

After each step, at least five audio packets must return within 10 s. These
bounds come from `TestLocalCustomAgentCall`; the lane adds no new threshold.
At hangup, the caller report must show one offer/answer exchange, a connection
that stayed connected, no renegotiation or ICE restart, zero decryption
failures (also after each resume), no unmatched payload, and the move, the
drain and the takeover without error. The echo audio gap and freshness gates do not apply
to a custom agent. A relay host loss ends calls in this profile; the lane does
not test it.

The job uploads `operator-partner-<run>-<attempt>` with `evidence.json`. It
records the tested commit, template and boot-file digests, release version and
the digest of each archive member, the agent name, URL, digest and build, the
store shape (Valkey 9.0, cluster mode, TLS required, ACL user names), the relay
count, worker names, each step's result and the caller counts. It contains no
secret. A failed step stops the sequence; `cause` names the step and its reason.
This local run is not a deployed AWS proof: the store is a single local Valkey
node (`store.source` is `local single-node container`) and the signaling front
is a local TLS proxy.

### Published-release mode

A deployed partner run installs the published release and an agent built on
that release's SDK. The free rehearsal for it must use the same bytes, so the
job has a second mode:

```sh
gh workflow run operator-rehearsal.yml --ref <branch> \
  -f partner_agent=true -f partner_published=true
```

In this mode the job changes only its two inputs:

1. It downloads `relais_0.5.0_linux_amd64.tar.gz` and `checksums.txt` from
   the public v0.5.0 release without a token. The archive's line in
   `checksums.txt` must exist once and match, or the job fails.
2. It extracts the `v0.5.0` tag's tree with `git archive` and runs
   `scripts/ci/build-partner-agent.sh OUT SDK` on it. The separate module
   therefore imports the v0.5.0 SDK, and the example sources are those of the
   tag.

The template, the boot and the caller steps are those of the tested commit,
as in the default mode. The evidence records `release.source` as `published`
(the default mode records `archive built from the tested commit`) and
`agent.build` names the v0.5.0 SDK.

Both modes upload `operator-partner-agent-<run>-<attempt>` with the
`agent/relais-worker` executable, `agent/relais-worker.sha256` and, in
published mode, `sdk-commit`. The workflow never creates a tag or release.
A deployed run installs the agent from a public HTTPS URL that serves exactly
these bytes; the owner publishes them from this artifact.

Only a passing published-mode run qualifies a deployed (paid) partner run: its
`release.archiveSha256` is the published archive's digest and its agent digest
is the digest the deployed run pins. A default-mode pass proves the tested
commit only.

The caller procedure and `Evaluate` depend only on the `PartnerTarget`
interface in `internal/operatorrehearsal/partner.go`: the control address, a
private HTTP client, the public caller and a worker kill. The local container
topology implements it here; a deployed driver implements it for its own
deployment and builds this package at the pinned commit, so both run the same
steps and the same verdict. `TestPartnerProcedureRunsOnAnyTarget` runs the
procedure on an in-memory target.

## Part R: relay host loss

Part R is an explicit scenario: `relayTwo: true`, with `gates` equal to
`["relay-host-loss"]` only. It requires both named relay slots from the pinned
boot template (`preview` on `relay`, `preview-two` on `relay-two`). It runs four
lean video calls, two on each worker, with caller relay-change evidence enabled.
R's media plan has a 600-second limit. This exceeds twice the capped 280-second path
to the finish feed: 30 seconds of warmup, four 60-second steps (two relay reads,
one control read and isolation), and twice the relay-loss budget for observation.
The existing caller-window admission includes this longer duration.
It does not send `/arm-event` feeds. Parts A, B and M keep their existing plans,
scenario encodings, receipts and pinned judge path.

Build the caller and its bridge from the final public caller commit. Build the
separate R judge with `operatorevidence.BuildRelayLossPinned`, and use
`RelayLossJudge.BindScenario` before binding the clock receipt. The scenario's
existing judge identity binds the R executable's SHA256. The R build archives
the caller commit and overlays only R judge sources; it neither copies
`judge-src` nor replaces `observe`. The executable's bytes are checked at each
invocation. The ordinary pinned release judges remain unchanged.

After warmup, one control `/status` read supplies exactly four registered call
assignments, including each relay slot and generation. Generation zero is valid.
The gate selects the host carrying the most calls; a tie selects `relay` first.
Fewer than four unique registered calls is missing
evidence, rather than target-insufficient. Unknown assignments, pending changes,
extra calls or unhealthy relays refuse the fault. The survivor's public endpoint and the
relays' epochs come from independent host status reads.

The gate runs `relay-isolate` once on the selected host and waits `2*relayloss.Budget`
after the confirmed fault receipt. That receipt bounds the procedure; it is not
a media timing anchor. An R-only graceful finish feed stops the senders and
lets the ordinary hangup and report paths finish normally. The gate collects
those reports before `relay-restore`. The bridge separately publishes the
existing stats samples in `relay-loss-stats.json`; R compares them with the
inline samples. Terminal abort remains a different, nonqualifying outcome.

The isolation duration is computed, not an adapter choice: 60 seconds for the
isolate step, twice the product budget (10 seconds), 30 seconds for bounded
caller collection, 60 seconds for restore admission/command, and 10 seconds
of safety margin: **170 seconds**, below the host maximum of 300. Collection
is included because it must finish while old-path output remains blocked.
Service startup and rejoin waits run after firewall removal. Expiry is a safety
backstop; known completion always performs explicit restore. Unknown effects
keep the existing latch: no repeated isolation or unauthorized restoration.

### Caller evidence and media order

All media times use each caller's clock. L is the last decrypted arrival before
the first restart attempt's start. Applied is when the new-generation answer is
applied. V is the first non-repeated decodable video frame after application;
A is the first advancing audio after application. Each affected call must have
one episode at preflight generation plus one, with the answer candidate equal
to the survivor endpoint. Unaffected calls must have no restart episodes or
ICE restarts. A restart on an unaffected call is inconclusive, with cause
`relay-loss-unaffected-restart`. Its gap checks still fail real disruptions
that exceed the budget.

Affected calls with zero or multiple recorded episodes report
`relay-loss-episode-count`. A single episode without a positive ICE restart
counter reports `relay-loss-ice-restart-missing`. The separate numeric
`episodeCount` and `iceRestarts` fields are included for affected and unaffected
calls; unavailable or invalid counters are omitted. These are nonnegative
integers in the safe JSON range, with no caller identity. The ICE state counter
is not a substitute for episode cardinality. An outstanding, unapplied offer's
retry retains its first episode; a fresh restart after application or after an
episode freezes remains a separate episode. Multiple applied generations in
one control recovery do not relax R's exactly-one-episode criterion.

The per-run invariant is: **no media arrives on any track in (L, Applied]**.
The isolation drops all old relay output. The ordering assumption is that packets
already in flight arrive before the two-second stall detection starts the
restart. Survivor media needs the new answer's ICE candidate. Any early media
is counted and rejected, rather than inferred away. The judge checks
`L < restartStart <= Applied <= V,A` and requires exactly one explicit arrival
count per received track, matched by kind and SSRC. Nonzero counts produce
`relay-loss-media-order-violated`, inconclusive. Absent, null, duplicate or
incomplete counts are missing evidence. The recorder leaves counts unset if
retained history starts after L. No TTL self-fence premise is used.

The recovery gap is `max(V,A)-L`. Each call's final gap is the maximum of that
qualified recovery gap, each track's existing `MediaGap`, and each trailing gap
`HungUpAt-LastArrival`. The judge uses the shared `relayloss.Budget` (5 seconds):
a gap at the limit passes, and a valid larger gap fails as `relay-loss-slow`,
even when other evidence is missing. Complete evidence with no recovery and
`HungUpAt-L >= 2*Budget` fails as `relay-loss-unrecovered`. Otherwise recovery
is missing and inconclusive. Unaffected calls have separate rows and the same
gap ceiling. Positive call-loss, decryption and duplication evidence remains a
failure. Missing evidence cannot turn it into a pass. The existing generator
cadence, saturation and event-overlap checks also qualify R.

Unit tests characterize the anchors, in-flight and early arrivals, history
retention, judgment and procedure ordering. They do not prove real network
ordering. That proof belongs to the #560 container rehearsal and the paid run.

### Restoration by host

A store outage does not make an active relay fence at lease expiry. With no
successor, renewal can restore the same holder and epoch. With a successor, the
renewal CAS returns lease loss; `OnLost` fences packet forwarding and cancels
the process. Separately, control persists a cutoff and refuses rejoining at or
below that epoch. Thus a process that kept forwarding internally during the
partition can still require replacement after the firewall heals.

On `relay`, the primary and standby share the isolated host. After explicit
network restore the gate inspects the active service. A standby that already
claimed a higher epoch stays active. If the old epoch remains, the R-only
`relay-loss-stop` stops that confirmed active service; the waiting standby
claims the next epoch. The step receives the inspected unit and its main PID.
It never stops by unit name: an on-failure unit may already run a new waiting
relay under that name. It pins the inspected PID with a pidfd, checks again
that the PID is the unit's main process and owns the listener, and only then
sends that process SIGTERM. If a successor already fenced that PID, even
between the checks and the signal, the step confirms only that the inspected
PID exited. The gate never starts a second non-standby relay on the
public port. It waits for a higher target epoch with both workers registered
and for both relays to be joined and healthy in control `/status`. It then uses
`relay-replenish` to restore the inactive unit as a fresh standby. Definite failed
control reads are missing samples in the bounded rejoin wait. Known call loss
still fails the run, but does not skip restoration or replenishing the standby.

`relay-two` installs and enables a primary and a standby unit, like `relay`.
Both relay units use `Restart=on-failure` with a five-second delay (#669), but
an isolated relay process stays alive and does not exit, so nothing restarts it.
**A lost relay-two does not come back on its own after the network heals.**
Either unit may hold the cut-off epoch. The R-only `relay-start` therefore
stops both units, which also cancels a pending restart, and confirms MainPID
zero and the exit of each predecessor. It configures the pinned binary and
starts the primary, which claims a new epoch, then the standby, which waits.
Both units are `Type=simple`, so a successful start proves only a fork. The
step waits up to 30 seconds until the primary's PID owns the listener and its
`/status` reports an epoch, and only then starts the standby. It waits up to
15 seconds for a running standby PID whose wait lines all name the
`preview-two` lease: `STANDBY_WAIT` (the only line of the pinned Part R
release) or `RELAY_LEASE_WAIT` with the primary as holder. It finally requires
both PIDs unchanged with the primary still on the listener. An observation
that completes after its deadline does not count. A definite failure completes
the step with `restored: false`, and the gate records
`relay-loss-restore-failed`; only an ambiguous effect is unknown. After success
the gate requires the same higher-epoch and control rejoin checks. Before any
step, the inventory preflight reviews the binary, manifest, unit start and
overrides of both relay-two units, as on `relay`. On every relay host both
relay units must load exactly the reviewed environment files and no hook
commands (`ExecStartPre`, `ExecStop` and similar).
The rejoin wait is bounded at 60 seconds. Known restoration failures produce
`relay-loss-restore-failed`, with every call row retained. Unknown step results
remain inconclusive and fenced; they do not authorize another service action.

If a collection error or an unknown result latches the run, the gate skips
further restoration. The firewall heals by expiry, but `relay-two` can remain
stopped and the primary host can remain without a standby. The operator must
then perform the required `relay-restore`, `relay-start` or `relay-replenish`
steps by hand. Expiry restores network reachability; it does not restore services.

These restoration choices follow the lease, cutoff and unit code and are tested
with memory-store/control tests and offline host transcripts. Actual host/service
recovery and management transport timing remain #560 and paid-run evidence.

### Free part R rehearsal

`relais-gates rehearse -part-r` runs only part R in disposable runner
containers. `-prepare-only -part-r` reads one published release:
v0.4.1, linux_amd64, commit
`85a6ebc154feadd1db6a9c74eafd3ad84b09aea3`, archive SHA256
`d3b5fc74af1f1d5d470d824c996e55970894f96bec06e372562d565069f4a4c4`.
It has no upgrade pair. Every server host uses that release. The caller and
bridge use the tested checkout. The separate R judge is built with
`BuildRelayLossPinned` from the tested checkout and bound before clock admission.
Both server identity fields in R's scenario name the same single release;
A/B/M still require two distinct pinned releases.

The workflow's independent `part-r` job runs for all existing triggers,
including `workflow_dispatch`. It leaves the existing A/B/M job and its
0.3.4/0.3.5 pair unchanged. The split avoids adding setup, clock admission and
R's media window to that job's reported busy-day 2 h 15 min duration.
The initial R budget is 80 minutes, with a 60-minute execution step and
bounded 10-minute build and prerequisite steps and a 5-minute release read.
The execution step allows twice an estimated 30-minute path: the existing 8 min 20 s
boot reference, clock convergence/admission, preparation and the 600-second
caller ceiling. This is a sizing estimate, not a measured R runtime. The first
three passes on one commit must confirm the duration and the real container
behavior; they remain NOT-RUN until CI records them.

R uses five-host clock admission and the public resource sequence. It does not
run the A/B/M calibration or pool judge. The R judge applies its generator,
media order and 5-second per-call rules without the comparison's timing
exemptions. R samples first at its seeded phase (a partial first interval),
then every second on that same phase. Its short run therefore avoids a
deliberate first interval longer than 1.025 seconds consuming the unchanged
1% generator budget. All startup work is still sampled. Ordinary A/B/M callers
keep their original first interval of one second plus the seeded phase.
The sanitized `report.json` sets `partR: true` and records the
version, server commit and archive digest, template digest, caller and judge
hashes, gate verdict, completion and caller stop proof, and all four calls'
gaps and causes in `gates[].process.relayLoss`. Run and session labels are
removed. Causes have a fixed allowlist. The same object has a shared-process
`generator` diagnosis: sample and inline sample counts, media and flagged time
in ns, flagged percent, maximum cumulative clock excursion in ns, and `checks`.
Each check has an allow-listed rule, observed value, limit, violation count,
and `eventOverlaps` (the count of violating samples that intersect any padded
event window, including their maximum-lateness reach). Timing checks use ns;
CPU, skips and the weighted budget use percent; other checks use counts.
`generator-event-overlaps-max` or `generator-flagged-percent-max` refuses
otherwise valid samples. Individual sample violations outside event windows
can still qualify within the unchanged 1% time-weighted budget. Cadence, clock,
coverage or sample-join refusal stops qualification at its named check. These
numbers contain no wall-clock, process, address or session identity. All four
calls share this caller-process qualification; a generator cause on four rows
does not mean four independent generator failures. The run-page summary shows each call's
role, episode count, ICE restart count, gap, verdict and causes. End-coverage
diagnostics report the missing ns as observed and zero as the limit; minimum
rules retain their smallest observed value. The R job also uploads `host-diagnostics.log`.
Host command streams retain the existing secret redaction and suppression of
incomplete output. R captures the whole log outside the upload directory, then
projects it after cleanup: generated secrets, URLs, host names, numeric
addresses and encoded chrony reference addresses are removed. Packed host
replies retain only their fixed envelope kind and error code, so encoded
endpoints cannot bypass the projection. Fixed public
service IDs and failure details remain. A projection failure fails the run;
raw diagnostic bytes never enter the upload file. Raw caller records are not
uploaded.
