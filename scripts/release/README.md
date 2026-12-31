# Release compatibility contracts

`compatibility.json` is generated from encoded format versions, explicit contract
versions, versioned fixtures, and the reviewed `compatibility-policy.json`.
It contains no whole-source fingerprints. The unfiltered CI `compatibility` job
runs `check --base` against the PR base (or `HEAD^` on main) and is required by
`build`. Updating a golden and regenerating the manifest cannot bypass that gate.

- HTTP: bump `internal/privateapi.ContractVersion`, then run
  `RELAIS_UPDATE_HTTP_GOLDEN=1 go test ./internal/privateapi -run TestPrivateHTTPContractGolden`.
  Keep older versioned fixtures. The test reads actual handler registrations and
  decoder and written response types, query names, status and failure codes, and anonymous bodies.
- Lua: run `RELAIS_UPDATE_STORE_GOLDEN=1 go test ./pkg/sessionstore -run TestStoreScriptContractGolden`.
  Review every changed SHA. Bump `sessionstore.ScriptContractVersion`, or add a
  new reviewed `unchanged_tuples` note stating that persisted state **and wire
  behaviour** are unchanged. The field name is retained for manifest compatibility.
  Discovery covers the transitive local-package imports of `relais-worker`,
  `relais-control`, `relais-relay` and `relais-signal`. It includes every non-test
  Go file in those packages, across build tags. Diagnostic binaries such as
  `relais-load` are excluded unless a component imports their package.
  `NewScript`, `Eval`/`EvalSha` and `EvalRO`/`EvalShaRO` bodies must resolve
  statically. Raw Redis `Do`/`Process` commands must resolve to constants and
  cannot use `EVAL`, `EVALSHA`, `EVAL_RO`, `EVALSHA_RO`, `FCALL` or `FCALL_RO`.
- Keys: bump `sessionstore.KeyContractVersion`, then run
  `RELAIS_UPDATE_KEY_GOLDEN=1 go test ./pkg/sessionstore ./pkg/framecache -run TestRedisKeyContractGolden`.
- UDP: bump `relayleg.ContractVersion`, then run
  `RELAIS_UPDATE_UDP_GOLDEN=1 go test ./internal/relayleg -run TestUDPContractGolden`.
  Rejoin is an HTTP heartbeat token exchange; UDP fixtures cover caller headers
  and drain requests/acknowledgements.

Regenerate and verify:

```sh
go run ./scripts/release/compat generate --output scripts/release/compatibility.json
go run ./scripts/release/compat check --base BASE_COMMIT
```

A version bump records a contract change, not live interoperability. Before
publishing a supported pair, nominate its exact version and floors in the policy,
then run both upgrade and rollback on that candidate. `tested_peers: ["self"]`
refuses distinct builds.

### Install tests

`release.yml` installs the tag's own archives on Linux (amd64 and arm64) and on an
Apple silicon Mac. The draft release waits for Linux only, because GitHub can leave
the Mac job without a machine for hours. Before you publish, read the
`install-test-mac` result. If it failed, find the cause first. If it got no machine,
you can publish: say in the release notes that the macOS archives were not
install-tested.

### Release pair drill

Every release tag runs the drill in the `release-pair` job of `release.yml`; the
draft release waits for it. For each tested peer the tag's policy nominates, it
downloads that published release as A, takes the tag's own archives as B and runs
`pair-drill.sh`. Every run must pass:

1. Upgrade A to B and roll back, with live callers.
2. One B process fails, once per kind of `-pair-fail-start`: `worker-1` and
   `control` exit before readiness; `worker-1-registered` registers and is then
   rejected as never ready; `standby` exits before `STANDBY_WAIT`;
   `relay-takeover` takes over the relay addresses and is then rejected. Each
   time the drill stops that process, restarts its slot on A without an
   operator (a worker after control reports it dead and its draining mark is
   reset; the active relay on the same addresses), then rolls every other B
   process back to A, with live callers. A start failure that the drill did not
   inject fails the pair even when the return succeeds.
3. One worker cannot hold every call (`-pair-worker-call-cap 1`). The upgrade is
   refused as `insufficient_capacity` before any process changes, and
   `release-pair-verdict.json` records that refusal.

A tag that nominates no peer must instead refuse the newest older published
release (`unsupported_pair`) before any process changes. Another refusal code
fails the check for a person to review, and so does a tag with no older
published release unless none has been published yet.

Each run boots A with a relay, a standby relay, two echo workers, control and
signaling on a throwaway Redis that it owns. Before every change it collects
the inventory, runs the target archive's own `relais-compat preflight` and
checks that the other worker can hold every call. It keeps
`release-pair-verdict.json`. The judge fails on lost content outside a relay
handover, a planned-move p95 gap over 150 ms, a relay handover gap of 1 s or
more, a lost call, a crash takeover, an ICE restart or a decryption failure.

Before tagging, try a pair with the **Release pair** workflow (Actions,
`workflow_dispatch` with both versions; build the unpublished side from its ref)
or `make release-pair-source PAIR_A_VERSION=0.5.0 PAIR_A_SOURCE=<ref-or-checkout>
PAIR_B_VERSION=0.5.1-rc.1 PAIR_B_SOURCE=<ref-or-checkout>`. Both run every drill
above; the workflow's `expect_refusal` input runs only that refusal check.
`make release-pair PAIR_A=<dir> PAIR_B=<dir>` runs one drill on existing archives,
and `./scripts/release/pair-drill.sh <a-dir> <b-dir>` runs them all. See the
[operator procedure](../../deploy/aws/README.md#compatibility-gate-before-upgrade-or-rollback)
for offline inventory sources.

Dial-out is additive within manifest schema 2. Inbound profiles keep HTTP v2
request bodies and UDP v1 media writes; new readers also understand HTTP v3/v4/v5 and
UDP v2. Optional response fields do not change the inbound request contract.
The `dial-out` worker profile selects command-link v3 and asynchronous leg-rebind drain acknowledgement. Control
and relay advertise matching `dial-out` capability profiles. Preflight requires
those capabilities on every control and relay before admitting a dial-out pool,
refuses rollback below them while a dial-out worker is registered, and preserves
each worker's connection mode during an upgrade. Changing mode requires a new
worker name. Bridge attach and split-checkpoint dial-out profiles are separate
work.

Function workers of the [cold carrier](../../docs/adr/0018-turn-cold-carrier.md) are not
part of a pool inventory: each one serves one call and ends, so no rollout step can replace it.
Freeze new calls and wait until no function worker runs before you collect the inventory.
Preflight refuses a listed one (`unknown_profile`) when the hosts use split checkpoints.

The `model-bridge` worker profile is for a custom build whose workers register a
model bridge (ADR 0021). No released binary registers one, so the published
manifest has no such profile. The custom build's reviewed manifest adds it with
the formats of `split`, and lists the bridge registration under `agents`.
Preflight refuses a pool that has the bridge on some workers only, and an upgrade
or rollback that would add or remove it one worker at a time (`agent_incompatible`;
a release without this profile, such as 0.5.0, refuses with `unknown_agent`).
To add or remove the bridge, start a new pool.

The capability profiles use the existing format domains because published
schema-2 readers validate every profile, including unselected profiles. Adding a
new domain or top-level field would prevent an older target's own preflight from
reading an inbound-only pool during rollback. The command-link layout has its
own versioned fixture in `internal/workerlink/testdata/`.

The local dial-out process smoke uses the built worker, control and relay binaries
with a dedicated Redis. It checks 20 planned moves, control restart with the same
worker processes, and SIGKILL takeover. It does not replace the full consent and
repeated crash gates:

```sh
make build
RELAIS_TEST_DIAL_OUT_PROCESS=1 RELAIS_TEST_REDIS_ADDR=127.0.0.1:16379 \
  RELAIS_TEST_REDIS_REQUIRE=1 go test -race -v -count=1 -timeout 2m \
  -run '^TestDialOutProcessMoveRestartAndSIGKILL$' ./cmd/crash-run
```

Start your own disposable Redis on that address first. Set
`RELAIS_TEST_KEEP_PROCESS_LOGS=1` to retain successful process logs under `bin/`.
