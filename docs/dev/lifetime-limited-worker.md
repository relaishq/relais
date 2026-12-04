# Lifetime-limited worker evidence

The offline judge reads one version 1 JSON document after collection ends. It writes one row for each planned trial, in plan order. Nanosecond values are integers. A successful process exit means the file was judged. Read the outcome fields for the results.

| Phase | Expected slots | Evidence |
| --- | --- | --- |
| Cold start | 20 attempts at each of 1,024 and 2,048 MiB | Caller-local time from invocation submission to the first identified, decrypted audio echo |
| Pacing | Three blocks, each with a host and both memory sizes | Packet times from two observation points in each 60 s audio window |
| Planned move | Ten calls per memory size | One caller measurement, control receipt, clock mapping and source deadline receipt per operation |

## Input

`runId` and `workerSha256` identify the run and the worker executable shared with the host. Each entry in `plan` gives the trial ID, phase, memory size, one-based block, target worker name and zero-based caller ordinal. Host pacing uses memory size zero. A move also names the intended successor. Use its trial ID when arming the caller operation.

Plan nine sequential 60 s windows. Each pacing trial declares its own RFC 3339 `scheduledStart`, one-based `position` and `durationNs` of 60000000000. Version 1 inputs can omit the last two fields. The block and memory size determine the position below, and every window lasts one minute. Windows may have gaps. The judge excludes both windows in an overlap or order conflict.

| Block | Position 1 | Position 2 | Position 3 |
| --- | --- | --- | --- |
| 1 | Host | 1,024 MiB | 2,048 MiB |
| 2 | 2,048 MiB | 1,024 MiB | Host |
| 3 | Host | 1,024 MiB | 2,048 MiB |

Each row in `receipts` binds the actual run, trial, worker and caller ordinal to its invocation, session and source ownership epoch. The host uses its process lifetime identifier for the invocation field. Successful observations include the observed memory size and executable hash. Both must agree with the plan. Record a timeout or failure even when no session or invocation ID came back. The judge checks the whole plan before scoring. A missing or repeated receipt remains visible at its original slot.

- For a cold attempt, record the initialization class and the initialization record's invocation ID. A cold sample needs a fresh process, invocation ordinal one and returned media. Call `lifetimejudge.MeasureColdMedia` in the caller process while both Go timestamps still contain monotonic readings. The helper uses the caller's dial start and first decrypted audio arrival. A report with unmatched audio cannot identify its first matched arrival from the aggregate count. Dial-to-audio and first decoded video are separate fields. Each cohort reports nearest-rank p50 and p95 over qualifying successes, with the denominator, status counts and completeness. An empty cohort has null observed percentiles. For the 2 s tolerance, use nearest rank on all 20 planned attempts. A recorded timeout or failure ranks at positive infinity. Two definite misses prove failure, including observed times above 2 s. Warm, unknown and missing evidence leaves the result inconclusive unless enough misses already prove failure. A size can pass only with complete cold observations. The spike’s `coldOutcome` passes if any size passes, fails if every size fails, and is inconclusive otherwise.
- For pacing, keep the extended RTP indices and the packet offsets from each local window start in capture order. Select successful live audio sends using their send timestamps and use decrypted packets at the caller. Both captures identify the same trial, session, epoch and audio SSRC. Each tap records its actual capture start, mapped to the shared run timeline, in `windowStart`. Both taps must cover their trial's full 60 s and start exactly at its `scheduledStart`. Supply the first and last expected extended indices, including missing events at the edges. Mark a partial capture or a clock step as discontinuous. The rows keep signed deviations from 20 ms, nearest-rank absolute deviations, the worst interval, boundary silence, missing events and loss. A lost packet stays in the spacing calculation through the interval it lengthened. A repeated index contributes one duplicate count and no spacing interval. Any duplicate makes the capture incomplete. Use two empty event arrays for a continuous capture with zero arrivals. Zero or one arrival gives no spacing percentile, but a complete capture still measures loss.

  Pair each memory size with the host in the same block. Each pair reports the worker’s p95 and p99 absolute spacing errors minus the host’s at egress and at the caller. The pair passes when both p99 deltas are at most 5 ms and `lostDelta` (worker loss minus host loss) is at most zero. A missing or invalid host capture, or a host with no intervals at either tap, makes the comparison inconclusive. Saturation or skipped frames on either side also makes the pair ineligible. Send lateness remains a required diagnostic with no separate numeric threshold. `pacingBySize` reports the eligible pair count in `pairedBlocks`. With at least two eligible blocks, it applies the same rule to their pooled intervals and summed losses. With fewer than two it reports inconclusive. A failing eligible pair contributes its measured intervals and loss.
- For moves, retain the caller's armed identity, durable control receipt, mapped event measurement and audio/video interval samples. Supply the caller's clock probes, drift bound and control offset interval. The judge remaps both control endpoints and checks them against the caller's recorded bounds. Record the confirmed successor invocation and owner, its higher epoch, the changes in move and takeover counts, the remaining source call count, and the remaining time read by the source after it received completion. A bound receipt with status `failed` and no move evidence records a planned handoff that did not complete before the deadline. It fails its cohort and the combined move result, including when a duplicate receipt is present. Its absent observation contributes no gap to the pool or trial to the mixed campaign. A missing receipt or timeout alone stays inconclusive.

## Output and replay

The move rows show both ten-move cohorts and their combined twenty moves. Each uses the distributed judge's per-track baseline and event-gap bounds, pause guard and caller window verdict. Before grading, an observed move's first-content verdicts get the label-only rule of the owner decision of 2026-11-14 ([move label at the event boundary](operator-gates.md#move-label-at-the-event-boundary)). An included row lists each settled metric and its fixed cause codes in `boundaryMetrics`, also when another cause keeps its window inconclusive. The observed pool remains available when a planned cohort is incomplete. The standard mixed campaign is judged separately on the admitted reports. On a clean move-only run it reports twenty moves and zero of ten required takeovers.

From the repository root, replay the stored synthetic capture and compare it with the independent reference rows.

```sh
gzip -dc internal/operatorevidence/lifetimejudge/testdata/complete.json.gz |
  go run ./cmd/lifetime-limited-worker-judge - > rows.json
go test -run '^TestOfflineReplay$' ./cmd/lifetime-limited-worker-judge
```

To replay against a local release that contains authenticated worker registration and predates the lifetime-limited worker judge, archive its exact commit into an empty directory. Set `release_src` to the absolute path of that directory. From the judge checkout, add the move-only view and its shared pool function to the release copy. The release's existing full-campaign entry point grades the mixed campaign in this build.

```sh
cp pkg/callharness/distributed_pool.go "$release_src/pkg/callharness/"
sed -n '/^func judgeDistributedPool(/,/^}/p' pkg/callharness/distributed.go >> "$release_src/pkg/callharness/distributed.go"
cp -R internal/operatorevidence/lifetimejudge "$release_src/internal/operatorevidence/"
cp -R cmd/lifetime-limited-worker-judge "$release_src/cmd/"
(cd "$release_src" && GOPROXY=off go build -trimpath ./cmd/lifetime-limited-worker-judge)
```

Use cached release dependencies and record both source revisions and the binary hash with the evidence.
