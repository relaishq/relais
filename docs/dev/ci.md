# CI jobs

This page details the jobs in `.github/workflows/ci.yml`. For the contributor
summary, see [PR and full checks](../../CONTRIBUTING.md#pr-and-full-checks); for
local Redis setup, see [Redis and tests](../../CONTRIBUTING.md#redis-and-tests).
`make check` runs the PR `quality` and `unit-tests` jobs locally
([local PR checks](../../scripts/dev/README.md)).

Final validation is CI on the exact revision that merges: the PR head, or the
batch head when several PRs are tested and merged as one batch. Before handover,
run `make check-quality` and the changed packages' tests locally; the full race
suites count as final from that CI run.

## Pull requests

PR CI runs lint (v2.14.0), build, vet, race tests for every package except
`pkg/callharness` with Redis required, the short memory harness, a separate
race run of `TestRelayUncertainTransferSurvives` with Redis required, and the
memory timing smoke in parallel jobs. Evidence judge tests run separately: PRs
use a deterministic required/optional field sample; main/nightly/manual runs use
full sweeps. Named regressions, pinned-release comparisons and all owned mutants
run on PRs; the owned mutants run in their own `gate-mutation` job, in parallel
with the race tests. The smoke retains 20 planned moves,
20 hard kills, planned sequence wrap, and the full consent windows. Short mode reduces the
baseline echo calls to 5 s; some fault scenarios retain their fixed duration.
It skips `TestPlannedHandoverKeepsConsent` and the Redis-only uncertainty
scenarios. The separate PR Redis step restores uncertainty coverage.
The smoke also runs the video agent gate
([ADR 0019](../adr/0019-video-input-for-agents.md) slice 1) on memory: a Go
demo agent at 2 fps through 10 planned moves and 10 kills, with first-frame
gaps, keyframe source, checksums, duplicates, rate (per 10 s window and in
the 2.5 s after each event's first frame), latency and per-worker accounting,
its negative controls (`TestVideoAgentGateControls`) and its verdict unit test
(`TestVideoGateKeyframeSourceVerdicts`). Decoding
every frame needs a core under the race detector, so it runs without it; the
main timing job runs it on Redis too.
The `unit-tests` job builds Pebble, the test authority of Let's Encrypt, so that
`TestACMECertificateFromLocalAuthority`, `TestACMERecoversFromFailedOrder` and
`TestACMERenewsCertificate` run. Elsewhere they need a binary in
`RELAIS_TEST_PEBBLE` and skip without it.

Before its race tests, the `unit-tests` job runs the VP8 decoder gate,
`make test-vp8decode` ([ADR 0019](../adr/0019-video-input-for-agents.md)): it downloads the libvpx `vp80-00-comprehensive`
vectors, checks them against the SHA-256s in
`pkg/vp8decode/testdata/vp80-00-comprehensive.sha256`, compares every decoded
picture with the published MD5s, runs the upstream fuzz seeds and fuzzes the
wrapper for 30 s. `make check` does not run it. Every job builds with
`GOFLAGS=-tags=noasm`, as the Makefile does; a command with its own `-tags`
lists `noasm` too.
The `build` job aggregates these results. Making that gate required in GitHub
settings is a separate admin decision. Superseded PR runs are cancelled;
main pushes and nightly runs are not cancelled by this policy.

### Red-main gate

On a PR, `build` also fails while main is red: the latest completed push run of
this workflow on `main` concluded `failure`. Any failed job in that run counts,
including jobs outside the `build` aggregate. A rerun that passes makes main
green again, because the gate reads each run's latest attempt. A PR that fixes
main carries the `main-fix` label; with it, the gate passes while main is red.
The step reads the labels when it runs, so after adding the label, rerun the
`build` job. A failed lookup of the runs or labels fails the gate. The gate
reads state when the PR's `build` job runs; it does not recheck an older green
PR check when main turns red later. The job's token has only `actions: read`
and `pull-requests: read`. `scripts/ci/test_main_ci_gate.py` runs the step
against a stand-in `gh`.

A PR that only edits or adds regular Markdown files under `docs/` or at the
repository root takes a docs-only path: the `changes` job classifies the
local `git diff` against the PR base, and the heavy jobs skip. The classifier
and its fallback list come from the PR base commit. Every change under `.github/`
takes the full path, and reviewers must check workflow edits because a PR can
change how the workflow uses the classifier. `build` requires `changes`, `quality`
and `compatibility` to succeed on both paths. Other files, Markdown in other
directories, any rename, delete, mode change or classifier error, and any path in
`scripts/ci/docs-only-fallback.txt` (docs that code reads, the root `README.md`
and build inputs) take the full path. `make check-rules` fails when code, a
build file or a test fixture reads an unlisted `docs/` path or root Markdown
file. Pushes, nightly and manual runs keep the full set of jobs for their event.

The Redis Cluster job also runs on full-path PRs. It uses disposable local Redis processes
on `ubuntu-24.04`, with TLS/ACL and process-topology coverage, and runs packages
serially to protect the media timing gates. It remains outside the `build` aggregate.

The `dial-out-process-pr` job runs a short subset of the dial-out process tests
on PRs that change `pkg/controlplane/`, `pkg/sessionstore/`,
`internal/workerlink/`, `internal/privateapi/`, `pkg/workerapp/`,
`cmd/relais-control/`, `cmd/relais-worker/`, `cmd/relais-relay/`,
`cmd/crash-run/`, `go.mod` or `.github/workflows/ci.yml`. The `changes` job selects it from the local
`git diff` against the PR base; `scripts/ci/test_docs_only.py` runs that step
on a temporary repository. The subset is the two #745 regressions,
`TestDialOutProcessShutdownDuringDrain` and the dial-out cases of
`TestProcessImmediateMoveAfterUncertainExport`, plus
`TestDialOutProcessMoveRestartAndSIGKILL`: 20 dial-out moves, a control
restart and a worker SIGKILL takeover. The tests take about 35 s under the race
detector on a developer machine, and the step has a 10-minute limit. When the
job is selected, `build` requires it to succeed; otherwise it skips. The full
`dial-out-process` job runs on main, nightly and manual runs.

The `store-stall-pr` job runs one store-stall case on PRs that change
`pkg/mediaworker/`, `pkg/sessionstore/`, `pkg/agent/`, `pkg/workerapp/`,
`pkg/controlplane/`, `internal/componentcodec/`, `internal/agentbridge/`,
`internal/agenthost/`, `internal/processrun/`, `cmd/crash-run/`,
`examples/delayed-loopback/`, `go.mod`, `go.sum` or
`.github/workflows/ci.yml`: the custom `delayed-loopback/v1` worker survives a
15 s live Redis pause ([ADR 0008](../adr/0008-store-outage-budget.md)). This
case caught the #764 regression. The `changes` job selects it in the same way
as the dial-out subset, and `scripts/ci/test_docs_only.py` tests that step.
The step has a 10-minute limit. When the job is selected, `build` requires it
to succeed; otherwise it skips. The full `store-stall` job runs on main,
nightly and manual runs.

The advisory `chrome-turn-netns` job runs on full-path PRs targeting `main`,
pushes to `main`, nightly runs and manual dispatches. Installed Chrome makes
a cold call over TURN in isolated Linux namespaces. Three parallel lanes cover
the cold-only cases, ten healthy changes to R1 and ten rollbacks. The cold
lane also tests the operator's provider TURN check against a loopback fake
provider. Each Chrome
step has an eight-minute limit and each job
has a 15-minute limit including setup. While the carrier is a
prototype, this job runs outside the `build` aggregate and does not gate merges.
See [Chrome cold call on a TURN carrier](netns-topology.md#chrome-cold-call-on-a-turn-carrier).

## Main, nightly and manual runs

Nightly at 08:00 UTC, pushes to `main`, and manual `workflow_dispatch` runs
add the full race harness and timing gates on memory and Redis, benchmarks,
and `make crash-run`. The crash-run job also runs three repeated worker crashes
with `-worker-restart -runs=3 -after=1s`. Each cycle requires takeover before
restart, automatic HTTP re-admission at the same address, ordinary new-call
placement, and clean audio on both calls. `-model-bridge -runs=3 -after=5s`
SIGKILLs the `examples/model-bridge` worker that owns an H.264 call on the
loopback model fake
([ADR 0021](../adr/0021-realtime-model-bridge.md) slice 4). After each crash
the new model session must start from a whole keyframe, audio must go on in
both directions, and the caller must keep its connection. It also runs two relay drills with
`-relay-replenish -runs=2 -after=1s`. Each takes two relay SIGKILLs in a row on
one live call. The drill reads the restart policy from the deployed relay
units, and the restarted relay must log that it waits behind the new active,
then take over the second fault. These short drills do not replace the existing 60-second consent trials.
The same job runs `make test-video-process`, the video agent gate
([ADR 0019](../adr/0019-video-input-for-agents.md) slice 1) on separate
`relais-relay`, `relais-control` and three worker processes on an owned
throwaway Redis. The workers are the test binary running the Go demo agent;
they write each delivered picture and keyframe request to their output, so
the records survive a real SIGKILL. Five calls take 10 planned moves and
10 SIGKILL takeovers with the in-process gates. Accounting is exact for each
worker process that is still alive at hangup; a SIGKILL takes the killed
process's counters, so the in-process gate covers those. The job also runs the
duplicate-window negative control: with suppression off, the target
re-delivers the source's last keyframe, and the duplicate gate fails. The
control of the control runs with suppression on. The run takes about two
minutes, so it runs on main, nightly and manual runs, not on PRs.
The `store-stall` job adds five trials per case on main pushes, nightly runs and
manual dispatch, with failure logs and a 45-minute limit: live workers survive
5 s, 15 s and 29 s pauses with a waiting standby. A track already flowing must
keep flowing through the pause. The delayed-loopback agent's first reply falls
in the pause: its audio must reach the caller within ADR 0002's hold bound
(about 4.35 s) plus 250 ms of when agent diagnostics first show it queued, or
after the pause when the bound outlasts it. A 1.5 s crash resumes with scaled
margins; there a first reply still held at the kill must reach the caller
after takeover; a 5 s crash counts checkpoint-unsafe loss; a 35 s live pause
counts `ownership_expired` loss.
All require zero decryption failures. The default store outage budget is 30 s;
configure matching `-store-outage-budget` on worker and control
([ADR 0008](../adr/0008-store-outage-budget.md)).
Relay TTL stays 600 ms; reachable staleness observation preserves fast frozen
relay takeover while failed polls prevent outage-driven takeover
([ADR 0004](../adr/0004-standby-relay.md)).
The `relay-continuity` matrix keeps the relay-restart, same-host standby and
in-process relay-loss lanes. Its `relay-loss-processes` lane runs the same
relay-loss machinery with shipped relay, control and worker binaries, including
control's repeated `-relay name=URL` path. Both loss lanes interleave frozen
and killed slots, with eight affected calls and a 5 s recovery bound. The
process lane also checks worker and caller decryption counters and caller
RTP duplicates. Run a local smoke with
`make crash-run CRASH_FLAGS="-relay-loss-processes -runs=1 -after=3s"`;
the CI lane keeps ten trials per mode and 60 s observation.
The `relay-drain` lane reuses that shipped two-relay setup. Each of ten
trials drains eight live calls through `POST /relays/r1/drain`, checks empty
draining status and subsequent placement, and observes media for 60 s.
Per-track gaps use ADR 0016's planned-change target, pooled across the 80
changes, with zero decryption failures, RTP duplicates or reconnects. Run a
local smoke with `make crash-run CRASH_FLAGS="-relay-drain -runs=1 -after=3s"`.
The short observation does not prove the 60-second consent window.

The `netns-crash-run` matrix adds a `relay-loss` lane on the same main,
nightly and manual triggers as its `worker-crash` lane. It runs
`crash-run -topology=netns -relay-loss-netns -runs=10 -after=60s` using the
existing namespace topology, shipped control and workers, and a second relay.
Each trial blackholes all input and output in the lost relay's namespace.
This blocks its public media, private legs, HTTP and store renewal while the
process stays alive. Eight affected calls must recover within 5 s with zero
worker/caller decryption failures and zero duplicate caller RTP. Per-call
recovery gaps and per-trial tables appear in the job summary. Failed runs
retain process logs; every outcome checks namespace and link cleanup.
The separate `netns-network-profiles` matrix still runs only nightly/manual.

The separate `scale-to-zero-gates.yml` workflow repeats the process gates with the
scale-to-zero store profile on: store outages, worker crashes, relay drain,
standby, restart and process loss, the dial-out fault matrix, and control
restarts during call operations. Its custom-worker,
model-bridge, replenishment and network-namespace drills are not repeated. `make build` first, then
`scripts/ci/store_profile_binaries.sh` puts launchers in `bin/` that add
`-scale-to-zero-store` to control and every worker. The drivers, tests and
thresholds are the same files as above. The `control-restart` job builds
its own binaries. Its tests check that control and both workers really use the profile. It runs nightly, by hand on a chosen
revision, and on PRs that change the workflow, the launcher script, the load grader, the
reference profile, control's process tests or the load topology. Each `gate` job first
checks that control refuses a pool whose workers lack the profile.
Its `reference` jobs start a fresh durable Redis with
`scripts/dev/store-profile/redis-reference.conf`. One runs `make qualify-store` and
two run `make measure-store-load` with the append file in memory, because a runner
disk can stall for hundreds of milliseconds. Each must pass at its first try, and the JSON
evidence is kept as an artifact.
Its `systemd idle stop` job installs the units of `deploy/local` on the runner
and runs `scripts/ci/idle_stop_systemd.sh`. Four calls connect with returned media.
For the last two the media host is a role of its own on the same runner and is off
first. The host start unit starts that role after 14 s. The poweroff unit only
requests the stop of the role, which begins 4 s later, and the media host must see
that request. No call arrives in those 4 s: only the process tests cover that. Each call must start control before the media host, and
the linger time is checked against its setting. The job also checks some units
that the media host's user cannot start or stop.
After each call every participant must stop cleanly and the store must
receive no command for 10 s. The journal must hold a clean exit of the process
of every participant that ran after each call, and no failed exit at all. Then
`TestCarrierFunctionUnit` makes one cold call against the same deployment, with a TURN
server in the test program. Control starts the function worker as a unit, is killed with
SIGKILL and starts again. The same function process must keep the call until it is on the
media host, and exit cleanly. No function unit is left, and the deployment is idle again.
The job also checks that the function's user cannot read control's settings, and some
units that control's user cannot start. PRs that change those units, the unit start in
control, activation, the media host program or the relay stop run the workflow too.
Its `cold carrier` job runs `make test-carrier-gate`: real processes of the two-host
layout with a local TURN server and the media host off before each call. Ten calls in
a row start on a TURN allocation, move to the media host and leave the deployment idle,
and the log ends with the minimum, median and maximum time of each step. The other tests
make one fault each: a relay that never answers the caller's checks, a control process
killed at five points, two lost create replies, a function launch that runs twice, a
TURN server that refuses the credential and one that never answers. The last one has a
limit of one cold call at once and restarts control while the second caller waits.
Two tests run the voice agent with a scripted model server. In one, the function and the
host each answer a question of one call, and the second answer knows the first. When
the store has the end of the second turn, the host's worker is killed with SIGKILL, and the
host's other worker takes the call over and answers a third question with the whole
conversation. The caller hears each answer once, in one RTP stream. No sequence number is
missing before the kill or after the takeover. At the takeover the numbers can skip forward
once. It runs with split checkpoints
and with one checkpoint. In the other, the two workers have different agent settings, and
the caller waits for the host. `TestCarrierGateProviderFixture` runs the calls of the operator's
[test with a real TURN provider](provider-turn-check.md#the-released-programs-together) against the local
TURN server, and `TestCarrierGateProviderUnavailable` requires that a call waits for the media
host when control cannot reach the provider's credential service. No CI job uses a real provider.
Each one requires the outcome of ADR 0018 and that every allocation is closed. The unit
job runs only two cycles without a fault. The `cold carrier` job then runs `make test-chrome-carrier`: the
runner's Chrome makes two of these calls with the shipped demo page, its fake microphone
and the page's test pattern. A local STUN server gives Chrome its public address. The page's own
ICE restart takes the call from the allocation to the relay. The job summary has the selected
candidate pairs, the longest audio and video gaps with a resolution of about 70 ms, and the
concealed audio. The test fails on a gap of 2 s. It uses loopback, so kernel NAT stays with the
[`chrome-turn-netns`](netns-topology.md#chrome-cold-call-on-a-turn-carrier) job.
PRs that change these tests or the page's two caller libraries run the workflow too.

The `deploy-small-template.yml` workflow checks the
[small AWS template](../../deploy/aws-small/README.md) without an account. Its
`small-template-boot` job takes the user data, units and settings out of the resolved template
and boots both hosts on one runner with real systemd units and fake cloud commands.
The media host boots before the store exists and must stay on. Then two calls must
start the media host, connect with returned media and end in a poweroff request.
These boots have no archive, package or secret source. The rounds are the same code
as in the `systemd idle stop` job. The media host runs a custom worker: the release's
program with another digest, from a local HTTPS server and with model settings.
Then both alerts must start and end with short limits: the fake cloud first refuses
every start of the media host, and later nothing powers the host off. Its address then
drops packets while it is off. At the end both hosts boot again as a new deployment with
the cold carrier. `TestCarrierFunctionUnit` makes four calls on a TURN server in the test
program and a fifth that must wait for the media host, and kills control with SIGKILL. The
four function processes must keep their calls until the media host has them. The function's
user must not read control's settings, and only control may have the TURN secret.

The `chrome-relay-change` job runs `TestChromeRelayChange` on main, nightly
and manual runs. It uses the Chrome already supplied by `ubuntu-24.04`,
records the exact runner image and browser version, and adds no browser
download source. There is no separate Chrome version pin in this repository;
the browser version follows the runner image. Its summary reports audio and
video p50/p95/max gaps for ten planned changes and eight calls after active
and standby relay SIGKILL. On this shared runner the planned-change p95 is
reported against the ADR 0016 row 1 target and fails only past twice that
target (`RELAIS_CHROME_TIMING=shared-runner`); without it the test enforces
the target, for a run on a quiet host. Otherwise the test verdict remains
authoritative. Missing
rows and unavailable browser decryption counters stay explicit. These are
fake-media browser and namespace trials; new timing results remain NOT-RUN
until CI runs the changed revision.

To run manually, select **Actions → CI → Run workflow** on the desired branch.

## Redis in tests

The short targets clear the Redis test address and disable its requirement,
so all Redis subtests skip even when the invoking shell has Redis configured.
Storage stream and group tests skip before constructing a client when
`RELAIS_TEST_REDIS_ADDR` is unset. Use a disposable Redis for local tests.
Storage benchmarks also skip Redis unless `RELAIS_TEST_REDIS_ADDR` is set.
Memory benchmarks always run; Redis variants use random prefixes and remove
their keys at cleanup. With `RELAIS_TEST_REDIS_REQUIRE=1`, missing or
unreachable Redis fails integration tests and Redis benchmarks.

The separate `operator-rehearsal.yml` job adds a clock admission step (152 seconds plus bounded preflight, at most 162)
after negative controls restore. It archives sanitized evidence, policy, receipt
and status; report/log print bounds/counts or refusal. Selection is recorded only
([admission details](operator-gates.md#rehearsal-admission-receipt-slice-5c)).
On every outcome, `scripts/ci/rehearsal_summary.py` writes the verdict, gate and
media statuses, timing-undecided rows, untrusted caller event counts and the clock
selection cause to the run page. It reads only `report.json` and
`clock-selection-status.json` and never changes the job result.

### Rehearsal images

Hosted runners share IP addresses, and public registries limit anonymous pulls
per address ([#593](https://github.com/relaishq/relais/issues/593)). A normal
rehearsal run therefore pulls no image. `internal/operatorrehearsal/assets/images.txt`
pins the two registry images, the Amazon Linux base and the Valkey store, by
digest. Every job in `operator-rehearsal.yml` first runs
`.github/actions/rehearsal-images`:

- On a cache hit it runs `docker load`. The cache key contains the hash of
  `images.txt`, so new pins never match an old entry.
- On a miss it pulls both images by digest, tags them, and saves one archive.

The host build and the store refer to the tag, because `docker load` restores
tags but not registry digests. With the runner's default Docker builder, `FROM`
prefers a local tag. The build still installs packages from the Amazon Linux
package mirror.

A failure in the action does not fail the job. Boot checks each tag and pulls a
missing image by digest, with the retry and classification described below.

PR runs can read the cache of `main`; a cache that a PR saves stays with that PR.
The nightly run on `main` reads the entry daily, which keeps it inside the 7-day
retention. To change an image, edit `images.txt` and the tag in
`assets/Dockerfile` or `storeImage`; a test compares them.

## One automatic rehearsal rerun

`operator-rehearsal-flake-rerun.yml` handles failed `Operator rehearsal` runs
only on attempt 1 and only for `pull_request` or `push`. Scheduled and manual
runs stay red. It reruns failed jobs once, then adds one short line with the
signature, run URL and attempt numbers to the open tracking issue
[#511](https://github.com/relaishq/relais/issues/511), "Operator rehearsal
automatic reruns". The workflow-level `RERUN_TRACKING_ISSUE` value is the only
place that names it. The second attempt cannot trigger another automatic retry.

`generator-saturation-flake` and `lease-expired-flake` require a failed schema-1
report, clean calibration, no latch, no errors or uncertainties, completed
cleanup, four identified gates and no unexplained failure code or media failure.
`generator-saturation-flake` requires only `pooled-media-not-passed`, completed
procedures and media, generator event exclusion with an interval-max violation,
at least 10 qualified takeovers and fewer than 20 qualified moves. Pooled
`excludedEvents` and `saturationOverlaps` are not used: both counters are zero
in the four historical generator positives, whose pooled failure comes from a
`clock-coverage-missing` timing row; the rule accepts that row only together
with generator evidence. Each media phase inventory must match the exact
expected population. A trial-count shortage alone is insufficient.
`lease-expired-flake` requires exactly one gate with `reason:
clock-lease-expired` and an empty category, refused before its procedure starts.
Its media is absent; the other three procedures complete, with exactly three CPU
phases and matching media phase inventories. Later gates must complete, rather
than report `prior-gate-stopped`. The exact failure set contains that gate's
`procedure-incomplete`, `media-missing-or-failed`, `procedure-error`,
`not-passed` and `pooled-media-not-passed`. The missing-media failure is emitted
by Go for a preparation refusal. A missing lease or incomplete armed inventory
alone does not prove lease expiry.

`clock-select-flake` requires a failed schema-1 report with no latch, completed
cleanup and no uncertainties or exemptions. Failed windows must be nonempty.
Clock selection and every failed window must report `clock-select-ceiling`. The
errors are exactly `clock-binding-failed` and `clock-binding-missing`. The
failure set adds only `calibration-failed`, `gate-count-differs` and
`pooled-media-not-passed`. No gate, clock, caller timing, undecided timing or
CPU phase can be present. Pooled media must be null, and caller affinities must
be empty. Calibration must be unstarted: failed with only
`incomplete-calibration-evidence`, no checks, zero counters and an empty media
window. This signature covers clock selection failure before any gate or caller
work starts.

`registry-rate-limit-flake` covers an image pull or a base image metadata request
that returns HTTP 429. Boot pulls only an image that has no local tag. It waits
30 seconds and retries the pull or the image build once. The pull is a separate
`docker pull` step, so a failed pull prints its redacted output; it retries any
confirmed pull failure once. If the registry rate-limits the last attempt, the
four-gate report records
`boot-failed` and `registry-rate-limited`. The rerun rule requires confirmed cleanup and an
unstarted calibration, with no latch, uncertainty, or evidence of later work.
The failure list must contain only those two errors and the expected failures
for the skipped calibration, gates, pooled media, and relay host loss check.

`relay-loss-generator-flake` covers the `part-r` job: the caller's load generator
stalled once on the shared runner
([#703](https://github.com/relaishq/relais/issues/703)). The only judge cause, for
the run and for each of the four calls, must be `relay-loss-generator`. The only
generator checks must be the skipped and flagged percent limits, from one sample
that overlaps no relay-loss event. The procedure, restore and cleanup must
complete, every gap must stay within 5 s, and only affected calls may restart
ICE. The gate and its limits do not change.

Every job that failed must match a known signature in its own report. A failed
job without a rule, such as `template-boot`, prevents the rerun.
Missing, malformed or unexplained evidence produces `not-known` and no retry.
Classification and a fixed reason appear in the job summary. Extracted report
fixtures live in `scripts/ci/fixtures/rehearsal-flakes/`; they include a
log-only lease refusal that deliberately stays `not-known` because its JSON
lacks that cause.

This privileged workflow checks out only default-branch code. It reads the
triggering run's two report artifacts as untrusted JSON with Python `-I`, outside the trusted
checkout. Artifact text never becomes shell code or comment text. Its token has
only `actions: write`, `issues: write` and `contents: read`. A final live-run
check prevents a queued handler from retrying an attempt that has already changed.
The job also requires the triggering workflow path to be exactly
`.github/workflows/operator-rehearsal.yml`.
