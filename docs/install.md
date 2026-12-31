# Install Relais

Relais downloads contain seven programs for Linux and macOS on amd64 and arm64.
You do not need Go. You need Redis to run the browser demo or local topology.
Download the [latest release](https://github.com/relaishq/relais/releases/latest);
set `VERSION` to its tag number without the leading `v`.

**Failure reporting is on by default.** When `relais-control` detects a failure,
it writes one report line to its own log: versions, a failure class, timings and
a random number, nothing else. **From v0.7.0, a release
build also sends each report to the Relais project.** To keep reports on your
host, set `RELAIS_FAILURE_REPORT=log`. See
[Failure reporting](#failure-reporting) for every field and how to turn it off.

## Download

Choose `linux` or `darwin` (macOS), and `amd64` (Intel/AMD) or `arm64` (Apple
silicon/ARM). For example, on an Apple silicon Mac:

```bash
VERSION=0.10.0
OS=darwin
ARCH=arm64
ARCHIVE="relais_${VERSION}_${OS}_${ARCH}.tar.gz"
curl -fLO "https://github.com/relaishq/relais/releases/download/v${VERSION}/${ARCHIVE}"
curl -fLO "https://github.com/relaishq/relais/releases/download/v${VERSION}/checksums.txt"
```

Each archive has one directory named after the archive, without `.tar.gz`.
It contains `relais-relay`, `relais-worker`, `relais-control`, `relais-signal`,
`relais-demo`, `relais-load`, `relais-compat`, `compatibility.json`, `start.sh`,
`stop.sh`, `LICENSE`, `NOTICE`, and `README.md`. `relais-compat` checks a rolling
upgrade (see [Upgrading](#upgrading)). `compatibility.json` is the release
manifest it reads. From v0.7.0, `NOTICE` also holds the
license texts of the third-party code in the binaries.

## Checksum

On Linux, verify the downloaded archive against the SHA-256 manifest:

```bash
sha256sum -c --ignore-missing checksums.txt
```

On macOS, select the downloaded archive's entry, then verify it:

```bash
grep "  ${ARCHIVE}\$" checksums.txt | shasum -a 256 -c -
```

The result must say `OK`. The manifest covers all four platform archives.

## Extract and quarantine

```bash
tar xzf "$ARCHIVE"
cd "${ARCHIVE%.tar.gz}"
```

On macOS, files downloaded in a browser can carry the quarantine attribute.
macOS can block these unsigned programs when you first run them. Downloads
made with `curl` are not quarantined. After checking the download source and
checksum, remove the attribute from the extracted programs and scripts if needed:

```bash
xattr -d com.apple.quarantine relais-relay relais-worker relais-control \
  relais-signal relais-demo relais-load relais-compat start.sh stop.sh
```

A message that the attribute does not exist means that file needs no change.

## Redis

Install the Redis executable:

```bash
# Debian/Ubuntu
sudo apt-get update
sudo apt-get install redis-server

# macOS (Homebrew)
brew install redis
```

On Debian/Ubuntu, installing `redis-server` normally starts a system Redis
service on port 6379. Relais does not use that service. If nothing else needs
it, you may stop it and disable automatic startup:

```bash
sudo systemctl disable --now redis-server
```

Keep the service running if another application needs it. `brew install redis`
does not start a service.

Production processes accept remote Redis on port 6379, with TLS and ACL users.
Loopback port 6379 is refused by default to protect a developer's own Redis;
`RELAIS_REDIS_ALLOW_LOCAL_6379=1` explicitly permits it. Unspecified addresses
are refused. See [Managed Redis](deploy.md#managed-redis) for connection settings.
Development and test tools ignore that opt-in and refuse 6379 on every host.
The demo starts a throwaway Redis on a free port. `start.sh` starts its own Redis
on port 16380 by default, with persistence disabled. To use another dedicated
port, pass `-redis-port 16381`. It also refuses 6379.

## Demo

```bash
./relais-demo -bin . -agent=demo
```

Open the printed URL in Chrome. Click **Start** to hear the tone agent, then
try the move, drain, and kill controls. Stop the demo with Ctrl-C; it stops its
children and Redis. If port 9101 is busy, add `-http 127.0.0.1:9311`.
The demo writes its logs into a `demo-cluster-*` directory beside the binaries.

## Local topology

Run the real process topology on this machine:

```bash
./start.sh
```

This starts Redis, two relay slots, two workers, control, and the HTTPS signal
frontend, in that order. Every listener binds to loopback. The default worker
agent echoes audio and video. The script prints the signal URL, CA certificate
path, token-file path, control URL, and PID-file path. Secrets are generated
once and stored in `.relais-local`, which has mode 0700. They are never printed.
Keep this directory private. The public certificate is regenerated on each
full topology start.

The default ports are Redis 16380; relay HTTP 25700 and UDP 25780/25781;
workers HTTP 25701/25702 and UDP 25711/25712; control HTTP 25710; signal HTTPS
25743. These defaults stay below Linux's default ephemeral range (32768–60999).
Set `PORT_BASE` to shift the 25700-based ports together. Use `-state DIR`
on both scripts to choose another state directory.

In another terminal, start one 60-second call through the signal frontend:

```bash
./relais-load -external-caller \
  -signaling https://127.0.0.1:25743/calls \
  -signaling-cert .relais-local/secrets/signal.pem \
  -bearer-token-file .relais-local/secrets/signal.token \
  -relay 127.0.0.1:25780 -callers 1 -duration 60s \
  -output caller.jsonl > caller.log 2> caller.stderr &
CALLER_PID=$!
```

`relais-load` waits for a request to its local start endpoint. These commands
use Python 3 to read JSON and generate a portable UTC timestamp:

```bash
# Wait until caller.log has a JSON line with type=ready, then:
CALLER_HTTP=$(python3 -c 'import json; print(next(m["http"] for m in map(json.loads, open("caller.log")) if m.get("type") == "ready"))')
AT=$(python3 -c 'import datetime; print((datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(seconds=1)).isoformat())')
curl -fsS -X POST "$CALLER_HTTP/start" -H 'Content-Type: application/json' \
  -d "{\"at\":\"$AT\"}"
sleep 6
curl -fsS http://127.0.0.1:25710/status > status.json
CALL_ID=$(python3 -c 'import json; print(json.load(open("status.json"))["calls"][0]["id"])')

# Move to the other worker, then record the result in the caller report.
curl -fsS -X POST "http://127.0.0.1:25710/calls/$CALL_ID/move" > move.json
python3 -c 'import json; print(json.dumps([json.load(open("move.json"))]))' > moves.json
curl -fsS -X POST "$CALLER_HTTP/record-moves" \
  -H 'Content-Type: application/json' --data-binary @moves.json
sleep 6

# Resolve the current owner, then kill only its PID recorded by start.sh.
curl -fsS http://127.0.0.1:25710/status > status.json
OWNER=$(python3 -c 'import json; print(json.load(open("status.json"))["calls"][0]["owner"])')
OWNER_PID=$(awk -F '|' -v name="worker-${OWNER#w}" '$1==name {pid=$2} END {print pid}' .relais-local/pids)
AT=$(python3 -c 'import datetime; print(datetime.datetime.now(datetime.timezone.utc).isoformat())')
kill -9 "$OWNER_PID"
curl -fsS -X POST "$CALLER_HTTP/kill" -H 'Content-Type: application/json' \
  -d "{\"worker\":\"$OWNER\",\"at\":\"$AT\"}"
sleep 3
curl -fsS http://127.0.0.1:25710/status

# Restart the same worker with the saved binary path, ports and shared key.
./start.sh -restart-worker "$OWNER"
sleep 3
curl -fsS http://127.0.0.1:25710/status
wait "$CALLER_PID"
./stop.sh
```

After the kill, control status must show `lost_count: 0`, one entry in
`takeovers`, a new call `owner`, and `takeover_count: 1`. After restart, the
killed worker must have `dead: false`, `recovering: false`, and a fresh
`last_heartbeat`. The caller must exit 0. Its JSONL report contains one `call`
and one `done` message, plus the move and takeover observations.

`stop.sh` signals only recorded PIDs whose command names and start times still match, stops
workers while control is available, and verifies shutdown. Logs and secrets
remain for inspection and later restarts. After a verified stop, the PID file
is saved as `.relais-local/pids.stopped`. If a startup fails, see
`.relais-local/logs/`; the script stops the processes it recorded.

## Failure reporting

Failure reporting is **on by default**. Only `relais-control` reports. Each
time control detects a failure class from the table below, it makes one report.
A report holds only versions, a failure class, timings and a random number. It
never holds media, transcripts, agent state, IP addresses, host, worker or relay
names, call identifiers, keys or error text.

Control always writes the report to its own log as one line: `failure-report`
followed by the JSON report. Your alerts can read that line. Where else it goes
depends on the build:

| Control | Default |
| --- | --- |
| **From release v0.7.0 or later** | **The log line, and a copy to the Relais project** at `https://reports.relaisrtc.com/v1` |
| From release v0.6.0 or v0.6.1, or built from source | The log line only |
| Started by `start.sh`, `relais-demo` or `relais-load` | The log line only |
| From release v0.5.0 or older | No failure reporting. It ignores `RELAIS_FAILURE_REPORT` and refuses the flag |

After a rollback, the older release's behavior in this table applies.

**Why the project asks for them:** Relais runs in your account, so without
reports the project cannot see that a release fails. The project's collector
stores the fields below and the arrival time, for 90 days; deletion can take a few
more days. It does not store or log your IP address, although the network
connection itself shows it.

At startup, control logs whether reporting is on or paused, where reports go, and
which file turns it off.

| Setting | Effect |
| --- | --- |
| `-failure-report log`, or `RELAIS_FAILURE_REPORT=log` | One log line per report. Nothing is sent. The environment variable applies only when the flag is not given; an empty `-failure-report=` is refused at startup. |
| `-failure-report https://host/path` | The log line, and a copy as a JSON `POST` to that endpoint instead of the project. The URL must not contain credentials, a query or a fragment. Plain HTTP is accepted only on loopback. In v0.6.0 and v0.6.1, an endpoint replaces the log line. |
| `-failure-report off` | No reports. This needs a control restart. |
| The file `/etc/relais-failure-report-off` exists | Reports stop within one second, without a restart. Delete the file to resume. |

To stop reporting on a running control host:

```bash
sudo touch /etc/relais-failure-report-off
```

Control checks this file every second and again before it sends each report.
When it sees the file, it cancels a report send in progress. While the file
exists, control discards new reports and the reports already queued; it does
not send them later, also not after you delete the file. A file created and deleted within one second may go
unseen. Set another path with
`-failure-report-off-file` or `RELAIS_FAILURE_REPORT_OFF_FILE`. If control
cannot check the file (for example, permission denied), it also stops
reporting. For the local topology, start with
`RELAIS_FAILURE_REPORT=off ./start.sh`.

Reporting never waits and never slows a call. Control queues at most 64 reports
for its log, and at most 64 logged reports for the endpoint, so a slow endpoint
never costs a log line. When a queue is full, control drops the report there and
counts it in the `dropped` field of the next one that gets through. The log and
the endpoint have separate counts. An endpoint gets
5 seconds for each report. Control does not retry a failed or slow send. It
logs only the kind of failure (`timeout`, `canceled`, `connection failed` or
the HTTP status), never the endpoint address. Reports still queued when control
stops are dropped. Report lines go to the same standard error as control's
other log lines, so reporting adds no new way for a slow log output to delay
control.

### Report fields

These are all the fields. A test fails if the report and this table differ.

| Field | Type | Meaning |
| --- | --- | --- |
| `schema` | integer | Report format version, now `2`. v0.6.0 and v0.6.1 write `1`, without `run` |
| `version` | string | Control release version; empty in an unversioned build |
| `commit` | string | Control source commit; empty in an unversioned build |
| `run` | string | Random number of 16 hexadecimal digits, new at every control start. It connects the reports of one control start, and so tells one failing deployment from many. It is not made from anything on your host. It appears only in reports, and so also in your log and support bundle |
| `class` | string | One failure class from the table below |
| `at` | time | When control made the report, in UTC whole seconds (RFC 3339) |
| `duration_ms` | integer | The class's timing in milliseconds; absent for a class without a timing |
| `dropped` | integer | Reports missing here since the previous one: the queue was full, or the class was not in the table below |

For example:

```
failure-report {"schema":2,"version":"0.7.0","commit":"1a2b3c4","run":"9f86d081884c7d65","class":"takeover_completed","at":"2026-12-18T09:30:00Z","duration_ms":412,"dropped":0}
```

### Failure classes

Each class is a fixed name. Most classes match one increment of the
control metric in the last column.

| Class | When control reports it | Timing | Metric |
| --- | --- | --- | --- |
| `worker_declared_dead` | A live worker missed heartbeats or restarted, and control declared it dead | none | `relais_control_detection_events_total` |
| `takeover_completed` | A crashed worker's call resumed on another worker | takeover duration | `relais_control_takeovers_total` |
| `takeover_failed` | A crash takeover ended without resuming the call | takeover duration | `relais_control_takeover_errors_total` |
| `move_failed` | A planned move, including a drain move, failed | none | `relais_control_move_errors_total` |
| `drain_failed` | A worker drain request failed or partly failed | none | `relais_control_drain_errors_total` |
| `call_refused_at_capacity` | A new call was refused for capacity: every worker was at its call cap, or control's store journal was full | none | `relais_control_refusals_total{reason="at_capacity"}` |
| `call_refused_no_target` | A new call was refused because no worker could take it | none | `relais_control_refusals_total{reason="no_target"}` |
| `call_lost_ownership_expired` | A call was lost: its ownership lease expired before recovery | none | `relais_control_losses_total{cause="ownership_expired"}` |
| `call_lost_checkpoint_unsafe` | A call was lost: its checkpoint was too old to resume safely | none | `relais_control_losses_total{cause="checkpoint_unsafe"}` |
| `call_lost_checkpoint_missing` | A call was lost: it had no checkpoint to resume from | none | `relais_control_losses_total{cause="checkpoint_missing"}` |
| `call_lost_recovery_failed` | A call was lost: recovery failed for another reason | none | `relais_control_losses_total{cause="recovery_failed"}` |
| `call_lost_move_budget_exhausted` | A call was lost: its move retries used their whole time budget | none | none |
| `call_lost_relay_lost` | A call was lost with its relay | none | none |
| `call_lost_relay_change_failed` | A call was lost: the change to another relay did not complete | none | none |
| `call_lost_other` | A call was lost for a cause without its own class | none | none |
| `relay_lost` | Control decided a relay slot is lost. A relay that an idle stop ended is not reported | none | `relais_control_relay_loss_decisions_total` |
| `control_lease_lost` | Control lost its control lease (it expired, or another control took it) and must rebuild | none | none |
| `control_store_unavailable` | A control lease request to the store failed or timed out; once per outage | none | `relais_control_store_lease_healthy` becomes 0 |
| `control_store_recovered` | The store acknowledged control's lease again after `control_store_unavailable` | outage duration | `relais_control_store_lease_healthy` becomes 1 |

Workers and relays do not report. Their own failures (for example agent
callback failures or relay buffer drops) stay in their metrics and logs.
Control reports what it sees of them: a dead worker, a lost relay or a lost call.

## Support bundle

One command writes a support bundle: one text file that you read before you
send it. It sends nothing anywhere. For the local topology, run it from the
archive directory while the topology runs (it also works after `stop.sh`):

```bash
./relais-control support-bundle -state .relais-local
```

The file is `relais-support-control-<UTC time>.txt`, mode 0600, in the
current directory; `-o PATH` chooses another path. The command never
overwrites a file. `-since` (default `24h`) limits journal lines and failure
events. Each log keeps its newest 5,000 lines or 1 MiB, and its section header
says `truncated=true` when it dropped older lines.

**Secrets and keys are removed.** The command reads the secret files only to
find their values and remove them, in hex and base64 too. It also removes
credential-shaped text such as `PASSWORD=…`, `Authorization: Bearer …` and
`Basic …`, JSON `"token": …` fields, URL passwords, presigned URL query
strings and private key blocks. Settings, `node.json` fields, process
arguments, systemd unit directives and control status pass through
allowlists; other values show as `[omitted]`. **The bundle keeps addresses, hostnames, worker names, call IDs
and error text.** Remove them yourself before sending if you need to.

Every section starts with one header line, for example
`=== relais-support-bundle schema=1 section=log component=control source=file redaction=scrubbed truncated=false`.
The first section is a JSON summary that lists the others.

| Section | Contents |
| --- | --- |
| `summary` | Bundle schema, host layout, time window, what was removed and kept, and the section list |
| `versions` | `-version` of each Relais program on this host |
| `config` | Allowlisted settings: the state directory's `config`, or `/etc/relais/node.env`, `node.json` and the systemd units |
| `processes` | Each running process with allowlisted arguments. On AWS, also the state of each systemd unit |
| `status` | Control `GET /status` through a field allowlist |
| `failures` | Reporter mode, whether the off file exists, `failure-report` lines in the window, and `relais_control_*`/`relais_store_*` metrics |
| `store` | Store settings without credentials, control's view of the store and store outage events. Eviction and durability come from control's startup check. Where that check could not read them they are `NOT-CHECKED`: check them with `make qualify-store` or `ready.py --store-policy` |
| `log` | Each process log, newest lines last. On AWS also the alert probe's timer and service (`alerts-timer`, `alerts`); a host without them says `not installed` |

If a secret file in the state directory is missing or empty, the command
writes nothing: it could not remove that value from the logs. Failure and
store outage counts say `unavailable` when control's log cannot show them, and
`incomplete` when reporting was paused or events were dropped. Local logs
carry control's local time without a zone, so run the bundle with the same
`TZ` as the topology (the default when you run both from one shell).

`relais-relay`, `relais-worker` and `relais-signal support-bundle` write the
same file for their own host; see the [AWS guide](../deploy/aws/README.md#support-bundle).

## Checking the build

Tag releases create a draft only after the tagged commit is on `main` and its
latest `ci.yml` push run on `main` succeeds. The release gate waits up to 90
minutes for that run. If a main CI job flakes, a maintainer can re-run the failed
CI jobs, then re-run the failed release workflow jobs. The gate reads the latest
CI attempt, including partial reruns. Manual `workflow_dispatch` runs remain
artifacts-only and skip this gate.

All seven programs accept `-version` without starting services:

```bash
./relais-worker -version
# relais-worker version=<version> commit=<short-sha> date=<UTC-build-time>
```

Non-tag archives use `0.0.0-dev+<shortsha>`. These are development builds,
not published releases.

## Upgrading

A live rollout that mixes two release versions needs a supported pair. The pair
must be listed in `scripts/release/compatibility-policy.json`. Run
`relais-compat preflight` from the new archive before each upgrade or rollback
step. It refuses an unsupported pair. Every release tag runs the release pair
drill against each listed pair before the release is drafted: upgrade and
rollback with live calls, an automatic return when a new process fails to start,
and a refusal when capacity is short (see
[release compatibility](../scripts/release/README.md#release-pair-drill)). The
[operator procedure](../deploy/aws/README.md#compatibility-gate-before-upgrade-or-rollback)
gives the inventory and the role order. See also
[ADR 0009](adr/0009-planned-move-export-replay.md#compatibility-and-upgrade-order).

v0.3.0 supports only itself (`tested_peers: ["self"]`). Releases before v0.3.0
carry no manifest, so there is no supported pair with v0.2.0. To upgrade from
v0.2.0, stop all programs, replace them and start them again. Or start a new
pool or stack with v0.3.0.

Later 0.3 releases each list at most one tested peer. v0.3.1 pairs with
v0.3.0, v0.3.3 with v0.3.2, and v0.3.5 with v0.3.4. v0.3.2 and v0.3.4 support
only themselves. Read `scripts/release/compatibility-policy.json` in each
archive's source tag, and let `relais-compat preflight` decide.

Every release from v0.4.0 through v0.5.0 lists only itself, so no upgrade between
two of these releases works with live calls. v0.6.0 lists v0.5.0 as its tested peer.
v0.6.1 lists v0.5.0 and v0.6.0. v0.7.0 lists v0.5.0, v0.6.0 and v0.6.1.
v0.8.0 lists v0.5.0, v0.6.0, v0.6.1 and v0.7.0. v0.9.0 lists these four and v0.8.0.
v0.10.0 lists these five and v0.9.0: a pool on any of them can upgrade to v0.10.0 and roll
back with live calls. Start a new pool or stack with v0.10.0.

Before you upgrade to v0.8.0 or later, set `maxmemory-policy` to `noeviction` in your Redis.
From v0.8.0, control refuses to start when it sees another value, because such a store
can delete call state. See [Managed Redis](deploy.md#managed-redis).

### What live calls experience during an upgrade

A rolling upgrade or rollback replaces one process at a time, in the order
`relais-compat preflight` emits. Freeze new calls first. Each step has this
effect on calls that are already live:

| Step | Effect on live calls |
| --- | --- |
| Worker | Each call on the worker moves to the other worker: a short media pause, no ICE restart or renegotiation, same caller address. The drill lost no audio or video in moves, but a move can lose packets with the relay buffer off, under worker-to-relay reordering or after ring eviction (see [non-guarantees](guarantees.md#explicit-non-guarantees)). |
| Relay | The staged standby takes over the same address: a media pause under 1 second. Some packets sent during the pause can be lost. |
| Control | No media effect. Requests to create, move or end a call are refused until the new control is ready. No call is lost or taken over. |
| Signaling | No media effect. The HTTPS frontend is unavailable until the new process listens. |

On loopback, the release drill measured worker-move pauses of about one packet
interval (20 ms audio, 33 ms video at p95). Relay pauses were 100 to 400 ms.
Its gates are 150 ms at p95 for a move and 1 second for a relay pause. These
are not cloud timing bounds.

The other worker must hold every call while one worker is replaced. If it
cannot, the rollout procedure refuses before it changes any process. If a new
process fails to start, the procedure restarts that slot on the old release.
Then it rolls every other process back to the old release, with the same effects
per step. The release drill runs this procedure without an operator; the
[operator procedure](../deploy/aws/README.md#compatibility-gate-before-upgrade-or-rollback)
gives the same steps for a deployment.

Stop this local topology before replacing its programs. Keep the state directory
to reuse its secrets, then start with the new archive's `start.sh -state DIR`.
For a multi-host deployment, see the [deployment guide](deploy.md).

## Build from source

Go is required for this alternative:

```bash
git clone https://github.com/relaishq/relais
cd relais
make build
deploy/local/start.sh -bin bin
# Later:
deploy/local/stop.sh
```

`BIN=/absolute/path/to/bin deploy/local/start.sh` is the environment equivalent.
Source-built custom workers can use `-worker-bin PATH -agent NAME` with
`relais-demo` and `deploy/local/start.sh -single-relay`.
The local script also accepts
`WORKER_BIN`/`AGENT` and saves the resolved selection for worker restart. The
[agent guide](build-an-agent.md#hear-it-in-your-browser) gives the keyless example.
The download archive does not contain that example binary.

To build all four download archives, run `make dist`. Override the output or
version with `make dist DIST_VERSION=0.6.2 DIST_DIR=dist`. A release version
cannot be older than the policy's floors in
`scripts/release/compatibility-policy.json` (now 0.5.0).

## Flag reference

See [Deploy Relais](deploy.md) for the full process flag reference and deployment
limits, and [Check calls](check-calls.md) for `relais-load check`. The scripts
above are a loopback test topology for one machine.
