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

The published v0.4.2 control performs authenticated registration. Its journal predates the first-registration and retirement receipts. After the boot controls pass, the rehearsal reads `private_http_contract` from the digest-verified archive’s `compatibility.json`. The v0.4.2 archive declares contract 15 and returns `release-lacks-control-receipts` before any fault. Contract 16 or later allows the procedure to begin. The adapter compares each worker’s `relay_pair_epochs` with the epochs read directly from both relays. For an orderly move, it reads `last_move_start` and `last_move` from the call whose control lease changed.

Control logs a single verified challenge digest after it authenticates a new worker. The rehearsal copies that digest into both the sent and answered challenge fields. The judge’s equality check therefore cannot detect a mismatch in this rehearsal. Registration evidence comes from control’s verification decision.

After the callers hang up, `Closed` infers release for each requested session when control is ready, the group has settled and control reports zero call owners. The release evidence is this idle group observation.

## Running on hosted Linux

Use three distinct workflow dispatches on refs pointing to the same operator commit. Each dispatch must finish both matrix jobs. Record both reports per run ID. The procedure has a 72-minute deadline within its 80-minute workflow step. If a case cannot fit its full budget, it refuses to start, leaving time for cleanup and the report. The runner checks captured console output before publishing a fixed diagnostic code. The report writer checks the typed per-call verdicts, pins and cleanup result against the deployment credentials and observed challenges before saving the artifact.

```sh
gh workflow run operator-rehearsal.yml --repo relaishq/relais --ref "$PIN_ALIAS" -f part_w=true
```

The privileged step on each runner uses the binary built from that checkout.

```sh
sudo -n ./bin/relais-gates rehearse -part-w="$SHUTDOWN" -prepared \
  -assets runtime/part-w-releases -output runtime/part-w-report \
  -commit="$GITHUB_SHA" -execution="$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
```

Admission requires three distinct run IDs, identical operator, template/boot and release pins, passing call rows, both shutdown paths, no latch and confirmed cleanup. Container observations cover the rehearsal only.
