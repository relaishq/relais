# Run Relais yourself

[Install](install.md) a release archive, or [build from source](../README.md#five-minute-quick-start).
The live topology needs
`relais-relay`, `relais-worker`, `relais-control`, `relais-signal`, and Redis.
`relais-demo`, `relais-load`, and `crash-run` are test tools. To check a running
deployment from outside on a schedule, use [`relais-load check`](check-calls.md).

A reviewable [AWS preview template](../deploy/aws/README.md) defines the fixed
lean and resilience profiles in native CloudFormation. It is tested without an
AWS account. This template needs release v0.5.0 or later; older releases need
the template from their own tag. Both profiles have two always-on relay hosts and two stable public
addresses. The added footprint is one more always-on relay instance and one
more public address, plus its root volume and network interface. The supported
failure domain is one relay host lost at a time. A call whose relay and worker
both die is still lost. The [free host-loss rehearsal](../deploy/aws/README.md#free-relay-host-loss-rehearsal)
records all eight per-call recovery gaps against the unchanged 5 s budget.
Single-control restart recovery is tested locally; paid AWS acceptance still blocks public use.

For a deployment that is idle most of the time, the [small AWS template](../deploy/aws-small/README.md)
turns its media host off between calls. The first call then waits for a boot. No
one has run it in an AWS account yet.

## One machine

The [install guide](install.md) provides `start.sh` and `stop.sh` for this full
loopback topology. The manual recipe below is an alternative; do not run both
at once.

`start.sh` starts two relay slots: r1 uses public UDP 25780, private leg 25781
and HTTP 25700; r2 uses public UDP 25782, private leg 25783 and HTTP 25703.
It passes both named relay URLs to control. The manual recipe below keeps one
relay and legacy control behavior. Each relay always has one public UDP
address; a caller uses one slot at a time.

This loopback setup is for a trusted development machine. It is not a public
production deployment. Install Go 1.27+ and `redis-server` on PATH with
`brew install redis` or `sudo apt install redis-server`, then run `make build`.
The commands also use `openssl` and `curl`. Check that the example ports are
free; choose a different set if needed. Never use Redis port **6379**.

| Process | Listener | Purpose |
| --- | --- | --- |
| Redis | TCP 16380 | Dedicated disposable session and frame store |
| Relay | UDP 25780 | Caller media; one public media address per relay |
| Relay | UDP 25781; HTTP 25700 | Private worker leg and control |
| Worker w1 | UDP 25711; HTTP 25701 | Private media and coordination |
| Worker w2 | UDP 25712; HTTP 25702 | Private media and coordination |
| Control | HTTP 25710 | Private calls, placement, moves, heartbeats, status |
| Signal | HTTPS 25743 | Authenticated test signaling |

Run the following blocks in one shell from the repository root. Keep it open
until cleanup. The PIDs belong only to these commands; do not reuse them after
processes have exited. This Redis is disposable and has persistence disabled.

```sh
run_dir="$(mktemp -d)"
umask 077
export RELAIS_REDIS_ADDR=127.0.0.1:16380
export RELAIS_REDIS_PREFIX="relais:local:$(openssl rand -hex 8):"
export RELAIS_SESSIONSTORE_KEY="$(openssl rand -hex 32)"
export RELAIS_WORKER_CREDENTIAL="$(openssl rand -hex 32)"
export RELAIS_SIGNAL_TOKEN="$(openssl rand -hex 32)"
env -u RELAIS_WORKER_CREDENTIAL redis-server --bind 127.0.0.1 --port 16380 --save '' --appendonly no \
  --dir "$run_dir" >"$run_dir/redis.log" 2>&1 &
redis_pid=$!
```

Wait for `Ready to accept connections` in that Redis process's log before
continuing. Start relay, then workers, then control. Workers retry heartbeats
while control starts. Wait for each readiness check to succeed; stop and read
its log if any command fails.

```sh
env -u RELAIS_SESSIONSTORE_KEY -u RELAIS_WORKER_CREDENTIAL ./bin/relais-relay \
  -media=127.0.0.1:25780 -leg=127.0.0.1:25781 -http=127.0.0.1:25700 \
  >"$run_dir/relay.log" 2>&1 &
relay_pid=$!
curl --fail --retry 30 --retry-connrefused --retry-delay 1 \
  http://127.0.0.1:25700/status

./bin/relais-worker -name=w1 -media=127.0.0.1:25711 -http=127.0.0.1:25701 \
  -relay-leg=127.0.0.1:25781 -relay-media=127.0.0.1:25780 \
  -control=http://127.0.0.1:25710 -agent=demo >"$run_dir/w1.log" 2>&1 &
w1_pid=$!
./bin/relais-worker -name=w2 -media=127.0.0.1:25712 -http=127.0.0.1:25702 \
  -relay-leg=127.0.0.1:25781 -relay-media=127.0.0.1:25780 \
  -control=http://127.0.0.1:25710 -agent=demo >"$run_dir/w2.log" 2>&1 &
w2_pid=$!
curl --fail --retry 30 --retry-connrefused --retry-delay 1 \
  http://127.0.0.1:25701/status
curl --fail --retry 30 --retry-connrefused --retry-delay 1 \
  http://127.0.0.1:25702/status

./bin/relais-control -http=127.0.0.1:25710 -relay=http://127.0.0.1:25700 \
  -worker=w1=http://127.0.0.1:25701 -worker=w2=http://127.0.0.1:25702 \
  >"$run_dir/control.log" 2>&1 &
control_pid=$!
curl --fail --retry 30 --retry-connrefused --retry-delay 1 \
  http://127.0.0.1:25710/status

env -u RELAIS_WORKER_CREDENTIAL ./bin/relais-signal -listen=127.0.0.1:25743 \
  -control=http://127.0.0.1:25710 -advertise-ips=127.0.0.1 \
  -cert-out="$run_dir/frontend.pem" >"$run_dir/signal.log" 2>&1 &
signal_pid=$!
```

Each media process writes a JSON readiness line with its PID and addresses.
Wait for signal's `https=` startup line and compare the printed certificate
fingerprint before trusting `frontend.pem`. Then check authenticated status:

```sh
curl --fail --cacert "$run_dir/frontend.pem" \
  -H "Authorization: Bearer $RELAIS_SIGNAL_TOKEN" \
  https://127.0.0.1:25743/status
```

Control should list both workers alive. Use [Connect an app](connect-an-app.md)
for the SDP exchange. Both workers select the same audio agent; use `-agent=echo`
on both for plain audio echo. The default worker and demo-launcher agent is echo.
The shared key must encode 32 bytes as hex or base64. Relay must not receive it.
`-redis` / `RELAIS_REDIS_ADDR` selects the store; `-redis-prefix` /
`RELAIS_REDIS_PREFIX` must agree across relay, workers, and control.
`RELAIS_REDIS_PASSWORD` supplies an optional password. TLS and ACL users are
configured through the environment; see [Managed Redis](#managed-redis).
Use `-redis-cluster` for Cluster discovery; standalone remains the default.

Stop signal first to prevent new calls. Stop workers while control is still up,
so SIGTERM can drain them. Then stop control, relay, and this owned Redis:

```sh
kill -TERM "$signal_pid"
wait "$signal_pid" || true
kill -TERM "$w1_pid" "$w2_pid"
wait "$w1_pid" || true
wait "$w2_pid" || true
kill -TERM "$control_pid"
wait "$control_pid" || true
kill -TERM "$relay_pid"
wait "$relay_pid" || true
kill -TERM "$redis_pid"
wait "$redis_pid" || true
unset RELAIS_SESSIONSTORE_KEY RELAIS_SIGNAL_TOKEN
```

With no remaining eligible worker, the final worker closes calls after its
bounded drain attempt. For a single worker replacement, keep the relay and
control running and restart that worker with its original name and addresses.
The rejoin handshake fences old sessions before placement resumes. Adding a new
registration is not a general production autoscaling interface; the dynamic
registration routes below are test-only.

## Upgrade a named relay

Start control with at least two named, live relay slots, using repeated
`-relay r1=http://relay-one:25700 -relay r2=http://relay-two:25700` flags.
Callers must support the relay-change event stream and ICE restart
([ADR 0016](adr/0016-relay-change-ice-restart.md)). Keep the other relay and
the media workers running throughout the upgrade.
With only two relay slots, draining one leaves no backup relay while the
drain and replacement run. Keep the remaining relay healthy until the
drained slot is back in service.

1. Send `POST /relays/r1/drain` to control's **private** HTTP listener. The
   route has no `/private` prefix, like `POST /workers/{name}/drain`. It is
   not exposed by the public signaling frontend. Control refuses an unknown
   slot with HTTP 404, or a drain with no other live, non-draining slot with
   HTTP 409. A refused request does not mark the slot draining.
2. Control marks r1 draining before it selects calls. New calls use another
   slot. Existing calls use planned relay change, with at most eight changes
   running at once. The response contains `moves` with `id`, `from`, `to`
   and any `error` or `not_movable` result, plus a `not_movable` count.
   HTTP 200 carries per-call outcomes, including partial failures. Read every
   result. A failed move can leave a live call on r1 after rollback; retry
   the drain after addressing its reported failure.
3. Check private `GET /status`: `relays` lists each slot's `name`, `draining`,
   `lost` and `call_count`. Wait until r1 is draining with `call_count: 0`,
   and every selected call has a successful result. Keep the old relay alive
   while any call remains. Only then replace or upgrade that relay process.
4. Rejoin the replacement before draining another relay. This last step has
   a current limitation: control restores worker allowlist entries when a
   configured relay restarts at its configured URL, but does not clear that
   slot's draining or lost mark. There is no relay undrain or late-admission
   API in a running control. Relay rejoin and late admission are #545's
   scope. A replacement staying healthy does not make it eligible again;
   stop the rolling sequence at this gate until rejoin is supported.

The shipped-binary drill is
`make crash-run CRASH_FLAGS="-relay-drain -runs=10 -after=60s"`. Each trial
drains eight live audio/video calls from r1 to r2 through this API, checks
that new calls avoid r1, and requires zero decryption failures, RTP
duplicates and reconnects. It grades per-track gaps against ADR 0016's
planned-change target: at most one above the lower of same-run baseline p95
plus 50 ms and 150 ms per full 20 changes, pooled across trials. A local
`-runs=1 -after=3s` smoke has no gap-outlier allowance and does not establish
the full 60-second consent observation.

## Managed Redis

`relais-relay`, `relais-worker`, and `relais-control` use the same Redis
connection settings. `relais-signal` reaches Redis through control and has no
Redis client of its own. Keep the session-store encryption key configured as
before: TLS protects transport; it does not replace encrypted snapshots.

Set `maxmemory-policy=noeviction`. Some managed services use another policy by default, and
control refuses to start when it sees one. Then read `store_requirements` in private
`GET /status`. It shows the [known gaps](dev/session-store.md#store-check-at-control-startup)
in the store's settings. It cannot prove what the store does in a failover, so confirm that
with your provider.

| Variable | Meaning |
| --- | --- |
| `RELAIS_REDIS_ADDR` | Explicit Redis `host:port`, or comma-separated Cluster seeds; `-redis` overrides it. |
| `RELAIS_REDIS_CLUSTER` | Set to `1` for Cluster discovery; `-redis-cluster` overrides it. Unset or `0` selects standalone. |
| `RELAIS_REDIS_PREFIX` | Shared namespace; `-redis-prefix` overrides it. |
| `RELAIS_REDIS_USERNAME` | Optional Redis ACL username. |
| `RELAIS_REDIS_PASSWORD` | Password for the ACL user, or for the default user when no username is set. |
| `RELAIS_REDIS_TLS` | Set to `1` to enable TLS; unset or `0` disables it. Minimum TLS version: 1.2. |
| `RELAIS_REDIS_TLS_CA_FILE` | Optional PEM CA bundle. Unset uses system roots. |
| `RELAIS_REDIS_TLS_SERVER_NAME` | Optional shared certificate verification name and SNI override for every node. Unset verifies each connection against its announced hostname. |
| `RELAIS_REDIS_TLS_CERT_FILE` | Optional client PEM certificate chain for mutual TLS; requires the key file. |
| `RELAIS_REDIS_TLS_KEY_FILE` | Optional client private key; requires the certificate file. |
| `RELAIS_REDIS_ALLOW_LOCAL_6379` | Set to `1` to permit loopback 6379 in production processes; unset or `0` keeps the refusal. |

Leave `RELAIS_REDIS_TLS_SERVER_NAME` unset to verify each seed and discovered
node against its own hostname. Setting it forces one SNI and verification name
for every node; use it only when every node certificate covers that name. A node
that announces an IP needs an IP SAN, or a corrected announced hostname.

Production processes accept port 6379 on remote hosts. Literal loopback IPs
(`127.0.0.0/8`, `::1`, including mapped IPv4) and `localhost` refuse 6379 by
default. The opt-in exists to protect a developer's own Redis. Unspecified
addresses such as `0.0.0.0`, `::`, or an empty host are always refused.
Localhost subdomains and ambiguous numeric or hex host spellings also count as
local; `0` is unspecified. Other hostnames count as remote; validation does not
look up DNS. Use a dedicated endpoint and check where a hostname resolves when
you configure it.

The demo, `crash-run`, `relais-load`, local deployment scripts, install tests,
and test helpers always refuse 6379 on every host and ignore the opt-in.
The opt-in does not change those tools.

Example for a TLS managed service with an ACL user (placeholder values only):

```sh
export RELAIS_REDIS_ADDR='cache.example.invalid:6379'
export RELAIS_REDIS_TLS=1
export RELAIS_REDIS_USERNAME='relais-service'
# Supply RELAIS_REDIS_PASSWORD from your deployment's secret store.
# For a private CA, also set RELAIS_REDIS_TLS_CA_FILE=/path/to/ca-bundle.pem.
# For mutual TLS, set both RELAIS_REDIS_TLS_CERT_FILE and RELAIS_REDIS_TLS_KEY_FILE.
# Keep RELAIS_SESSIONSTORE_KEY configured on workers and control as before.
./bin/relais-control # Add the remaining topology flags from your deployment.
```

Give each Redis-using process the appropriate credentials and TLS settings.
Certificate verification is always enabled. TLS settings without
`RELAIS_REDIS_TLS=1`, an unreadable or invalid CA bundle, and a missing or invalid
certificate/key pair cause startup to fail. Credentials are environment-only;
do not put them in command-line arguments or logs.

The Go store constructors also accept `storage.RedisConfig.Username` and
`storage.RedisConfig.TLSConfig`, including Redis Cluster connections. The
process flags enable Cluster discovery with `-redis-cluster`.

### Cluster mode

All store clients in relay, worker and control use the same mode, including the
relay's keyless ownership client and the encrypted frame cache. Signaling uses
control's store connection; it has no direct store client or Redis flags.

```sh
# Standalone (the default), with the TLS/ACL environment settings above:
./bin/relais-worker -redis=cache.example.invalid:6379 # Add topology flags.
# Cluster, with one or more seed nodes:
./bin/relais-worker -redis-cluster -redis=cache-a.example.invalid:6379,cache-b.example.invalid:6379
# Or set RELAIS_REDIS_CLUSTER=1 and RELAIS_REDIS_ADDR to the same seed list.
```

Give every discovered node a reachable endpoint and a valid server certificate.
TLS, CA/SNI, optional client certificates, and environment-only ACL credentials
apply to seeds and discovered nodes. ACL permissions must allow Cluster
discovery (`CLUSTER SLOTS`, `COMMAND`), script execution/loading, scans, and
the store data commands. Ownership and route reads use primaries;
replica reads and latency/random routing are disabled. Redis 7+ topology and
command metadata are accepted without changing the application's bounded retry
or uncertain-write rules.

Every script and atomic multi-key command must stay within one Redis hash slot.
Lease, snapshot, recovery record, per-session epoch, route and ended marker use
`{sess:<id>}`; unusual session IDs are encoded before tagging. Worker indexes,
the global epoch allocator and relay leases are independent single-key
operations. Pipelines route each independent command to its own primary.
Route restore scans every primary. Worker-index listing reads its index's
primary and checks each member on that session's primary. Script-cache misses
reload on the affected node, including after a promotion.

The clients pin go-redis v9.23.0 and RESP2 (`Protocol: 2`). The Cluster builder
sets RESP2 and disables identity reporting and maintenance notifications in its
returned options. Its node-client constructor reapplies these settings to a
private copy, including when callers change those flags on the returned options
before constructing the Cluster client. The standalone builder applies the same
settings to a private copy when constructing its client. Restricted ACLs need no `CLIENT SETINFO`
permission. The driver sends `HELLO 2` and falls back to `AUTH` when HELLO is refused.
Context deadlines remain enabled; fenced/session/frame clients disable both
the driver's network mutation retries and its redirect loop, because that loop
also repeats commands whose reply was lost. NOSCRIPT remains a definite
not-run result and can reload the script on its primary. MOVED is also a definite
not-run result: the session, owner and wake clients reload the slot map and repeat
that one command once, inside its own deadline. The reload may take at most
**250 ms**, below the 600 ms relay lease and the one-second control lease. If it
fails or takes longer, that attempt ends with MOVED and no repeat.
Session reads and fenced session writes keep their three attempts around this,
because a discovery source can still report the old map. If MOVED is the only
failure, one command makes at most six sends and three reloads; a failed dial or a
script-cache miss adds sends. The two-second command limit bounds them all. ASK, pipelines and the frame cache do not get this repeat.

Native discovery tries sources in random order and continues after a source's
command or decode error, including an empty `CLUSTER SLOTS` reply. A failed
reload retains the last good map. It uses configured dial and I/O timeouts; the old
last-good preference and 250 ms per-source cap are removed. Every address the
client dials passes the seed endpoint policy both when its node client is
constructed and at dial time. A remote source's loopback
announcement is replaced by that source's host before use, so it never reaches
local Redis. TLS-only port-zero announcements use the source port. A node whose
effective address is refused fails closed for its slots; other slots remain
available. Raw announcements are not checked separately, so policy does not
depend on whether a node client was already cached. Development tools retain
`ValidateDev`, which refuses port 6379 on every host.

The slot map refreshes every **10 seconds**, preserving v8's cadence instead of
v9's 60-second default. go-redis itself reloads only when a routing operation
finds the map stale, and that operation still uses the old map. Every
production cluster client therefore also runs an independent 10-second refresh
timer, stopped when the store closes, so an idle process does not send its
first write after a primary failover to the dead primary. A failed dial also
requests a refresh ([#517](https://github.com/relaishq/relais/issues/517)).
Store clients bound each connection attempt, including the TLS handshake, to
**500 ms**. go-redis dials in a goroutine detached from the operation, so an
operation's own deadline ends only its wait, not the dial. With the go-redis
5-second default, a write routed to an old primary that drops connection
attempts after a failover waited out the whole two-second command limit and
ended with only its own deadline: no dial error, so no refresh and no retry.
The 500 ms bound turns that into a dial error inside the limit.
Discovery is serial over N candidate sources. Dial-only blackholes can cost
`N * DialTimeout` (store default **0.5N seconds**). Stalled connections can also spend
read/write budgets in connection setup and `CLUSTER SLOTS`. With DB 0, no client
name and identity reporting disabled, a conservative socket-budget bound for
fresh connections is `N * (DialTimeout + 3 * (ReadTimeout + WriteTimeout))`:
HELLO, optional AUTH fallback, then SLOTS. Store defaults give **18.5N seconds**;
pool waits and host scheduling can add time. A foreground operation's earlier
context deadline ends its wait sooner. Background topology reloads use their own
background context and can consume the full source sweep after the 10-second
refresh interval. This is a liveness
tradeoff, not a wider ownership or consent deadline.

`relais_store_commands_total` counts logical store commands and pipeline
commands, excluding connection `HELLO`, `AUTH`, `SELECT` and `CLIENT SETINFO`. Library
wire retries and connection setup remain in `relais_store_wire_commands_total`
and transport-byte metrics. Move diagnostics likewise exclude handshake commands.

[Local Cluster tests](dev/redis-cluster.md) exercise calls, planned moves,
SIGKILL worker takeover, same-host relay standby takeover, all-primary route
restore, per-node script-cache reload and coordinated replica promotion during
live media. TLS/ACL tests use an isolated six-node cluster with mutual TLS.
These tests skip under `-short`. They do not establish managed-store durability,
cloud network behavior, cross-host relay takeover, or a full 60-second consent
window in the short process probe. Open-source Redis replication is asynchronous;
coordinated `CLUSTER FAILOVER` tests reconnect and fencing without intentionally
losing writes. ASK redirects are returned to the application and are not followed.
During live resharding, a key migrating between SCAN pages can be missed without
an error. Route restoration therefore does not prove a complete inventory
during resharding. ADR 0011 still requires a managed store that preserves confirmed
ownership writes across failures.

## Other hosts and security

Use a specific relay bind IP for `-media`, not a wildcard. Workers' `-relay-media`
must advertise the caller-reachable address; it can differ from the bind address
behind NAT. Keep worker media, relay leg, Redis, and all private HTTP listeners
on a trusted network. Expose only relay UDP media and the separately protected
signaling entry point. Signal itself binds private or loopback IPs; public
routing needs NAT or a load balancer. This multi-host sketch is not a deployment
validated by this guide. There is no TURN, TCP, or TLS media fallback.

Private HTTP binds allow loopback by default. For private listeners elsewhere,
set `RELAIS_PRIVATE_NETS` to the permitted private CIDRs on each process. That
setting does not add API authentication or encryption. Local users can also
reach loopback APIs. Redis credentials and snapshot encryption do not protect
plaintext private coordination carrying key material. Use host isolation and
network controls appropriate to that trust boundary. See
[explicit non-guarantees](guarantees.md#explicit-non-guarantees).

Keep `-store-outage-budget` matched on workers and control. Inspect readiness
logs, private `/status`, and private `/metrics` on relay, worker, and control.
Signal provides sanitized status but no metrics or move/drain routes.
The relay is one process by default; read [restart conditions](guarantees.md#relay-restart)
and [same-host standby limits](guarantees.md#same-host-standby-relay) before planning recovery.

## Process flags and private APIs

`make build` also produces the individual binaries for manual process runs.
All three require `-redis` (or `RELAIS_REDIS_ADDR`), with an optional shared
`-redis-prefix` / `RELAIS_REDIS_PREFIX`. Only workers and the control plane need
the same `RELAIS_SESSIONSTORE_KEY` (32 bytes encoded as hex or base64). The relay
uses an ownership-only store with no snapshot key or decryption API; start it
without that environment variable (`env -u RELAIS_SESSIONSTORE_KEY ...`). The
driver strips the key from the relay environment. Run each with `-h` for flags:

- `relais-relay`: `-media` (public UDP), `-leg` (worker UDP), `-http` (private
  control HTTP), `-hold-timeout` (default 3 s).
- `relais-worker`: `-name`, `-media` (private UDP), `-http`, `-relay-leg`,
  `-relay-media`, `-control` (control-plane HTTP URL), `-drain-timeout` (5 s).
  `-agent-split-checkpoints` defaults to false. It selects v10 component
  checkpoints for new calls. Upgrade every worker and control process before
  enabling it; existing v10 calls continue in v10 even on a worker with this
  flag off. This is the ADR 0012 bridge: roll all state-reading/mutating
  participants to this full v10 reader/writer/lifecycle build first, with common
  keys and compatible registrations. Verify no old participants remain.
  Demo A's [default-budget crash proof](../examples/voice-agent/history_process_test.go)
  (#197) is complete. Activation per pool must still wait for #198 (traffic and
  capacity) and ADR 0012 slice G (separately approved paid managed-store acceptance).
  This bridge alone does
  not authorize activation. To roll back, disable new admission and
  keep the full v10 writer/lifecycle until every v10 call ends or drains; only
  then return to v0.2. Reader-only builds cannot serve live v10 calls.
  New v10 custom calls resolve zero app limits to 3,072 working bytes and 8,192
  history bytes. Legacy call profiles and explicit operator values stay intact.
  Split payload defaults are 70,000 B/s and 40,960 B burst; the 6,144-byte hot
  cap and 100 ms cadence are independent of cold history. History overflow or
  churn is refused before acceptance with typed Capacity. Local tests cover
  continued transport checkpoints after these refusals and required writes
  after cold updates; loaded timing and capacity acceptance remain pending.
  See [the component store](dev/session-store.md#component-checkpoints-v10).
  `-agent-drain-task-budget` defaults to 2 s; startup rejects values below 0
  or above 2 s. `-agent-drain-move-reserve` has no default: unset skips the
  handler wait; the placement mark always applies. When set, it must be greater
  than 0 and less than `-drain-timeout`, or startup fails. Use a measured loaded move round plus
  mark time and headroom; see [the measurement procedure](dev/drain-quiescence.md).
- `relais-control`: `-http`, `-relay URL` for one relay, or repeated
  `-relay name=http://relay-address` for several relay slots. A single entry
  keeps legacy behavior without a relay set. With several entries, each name
  must equal its relay's `-relay-slot` and `-relay-lease` key. Each relay
  reports its slot in private status; control never admits a relay whose slot
  differs from its listed name. With several listed relays it also refuses a
  relay that reports no slot (as relays from v0.5.0 and earlier do); a single
  named relay, as the cold carrier uses, may report none. Control shows the
  named mismatch in its log and as that slot's `error` in `GET /status`. Each relay has
  its own public UDP, private UDP leg and private HTTP address. Control
  discovers those UDP addresses from each relay's private status. Listed
  relays start pending and join independently after worker registration and
  enrollment acknowledgements. Control starts even if every relay is down;
  management stays available and creates remain not ready until a pair joins.
  Control configures workers and monitors slot leases for the
  [ADR 0016](adr/0016-relay-change-ice-restart.md) loss rule.
  For example: `-relay r1=http://127.0.0.1:25700` and
  `-relay r2=http://127.0.0.1:25703`. `RELAIS_RELAY_URL` remains the single URL
  fallback when no `-relay` flag is supplied; flags replace that fallback.
  Use repeated `-worker name=http://worker-address` flags for workers.
  `-worker-call-cap` sets
  one hard budget per worker: live calls plus incoming reservations. Default 0
  preserves unlimited admission. Negative values and malformed/duplicate worker
  entries fail startup. Each process prints one JSON listener-readiness line
  with its PID and bound addresses; ephemeral loopback ports are the defaults.
  With one relay, control listens even if that relay is down. Listed workers
  may be down in either mode. Fixed worker rebuild status requests have a
  250 ms deadline and run in parallel, once per
  worker per attempt. A saved worker that misses that deadline has unknown
  liveness (`liveness_unknown: true` in control status), rather than being
  declared dead. New calls wait until it heartbeats and answers a status
  request, because only the worker knows that it is stopping. A call that has
  lost its worker does not wait: it can move to such a worker after a heartbeat,
  if no other worker is left. The normal
  heartbeat detector declares death after `DeadAfter` (400 ms by default)
  without a heartbeat, measured from registration; rebuild retries do not
  restart that window. Background status requests have a one-second deadline and
  also run in parallel; discovery repeats them every 250 ms. Relay
  status/registration retries back off from 200 ms to 5 s after failure and
  poll every 100 ms when healthy. Acquiring or recovering the control lease
  immediately wakes relay registration and resets its backoff. Successful worker registration logs
  `worker bootstrap name=... attempt=1 result=registered`. Relay logs use
  `relay bootstrap attempt=... instance=... workers=... result=...`.
  Only configured workers are discovered. A previously known worker can remain
  down while its stored address and calls are recovered on healthy workers.
  A worker that has never answered remains pending and makes whole-pool demand
  unavailable. A failed relay status poll after successful registration does not
  revoke established readiness; a changed relay instance gates admission until
  its allowlist is restored.
  Failure reporting is on by default. It writes to control's own log, and a
  release build from v0.7.0 on also sends each report to the Relais project.
  `-failure-report` (`log`, `off` or an HTTPS endpoint) and
  `-failure-report-off-file` control it; see
  [Failure reporting](install.md#failure-reporting).

### Control restart

Run one control process per store namespace. Control claims a fenced store
lease with a one-second TTL and schedules renewal attempts every 250 ms from
request start, with at most four outstanding commands and a 750 ms command
deadline. Claims remain sequential. Renewals of the same fenced tenure can
overlap so delayed replies do not postpone subsequent attempts. Older replies
cannot replace a newer acknowledged deadline. A second process can listen
and answer status, but cannot become mutation-ready while the first
holds that lease. After a crash, the successor waits for expiry. On a graceful
stop, control first pauses crash detection and new mutations. It continues
renewing while HTTP handlers drain and existing recovery jobs stop, then
releases the lease. A transient renewal error retains mutation readiness until
the last acknowledged local deadline is within 250 ms. A slow successful reply
does not revoke readiness.
Crash detection pauses when the local lease deadline passes. Control keeps
renewing the same tenure through transient failures. A successful renewal
restores readiness; a definitive lost lease requires a new claim and rebuild.
Only an unrecoverable lease error stops control, with a logged reason and
nonzero exit status. This is not active/passive failover or protection against
a suspended predecessor resuming. Do not erase the lease to accelerate a restart.

Keep the store namespace and encryption key stable. Preserve fixed worker
entries and the worker registration credential across normal control restarts.
With `-worker-registration`, control restores self-registered names and addresses
from its store. A saved fixed worker omitted from `-worker` blocks rebuild with its name in
the error. Restore that fixed entry first, finish its calls and pending operations,
and verify it owns no leases or reservations. To retire it, stop control and the
worker, remove only `record:worker:<name>` and `record:drain:<name>` from
`<prefix>control:{control}` with an operator store connection, then restart
without that entry. Never remove records while calls or operation intents remain.
Startup combines saved worker addresses, current worker observations,
fenced ownership, worker indexes and authenticated routes. It settles saved
transfer candidates before deciding ownership. Split v10 recovery uses the
single component-tuple read. Worker observations never grant ownership. Old
workers without the inventory fields, or a truncated inventory, leave the
rebuild incomplete. Upgrade workers before control. Each inventory is capped
at 4,096 installed sessions; no store access occurs while building it.

Check private `GET /status`, not the JSON listener line. `ready` remains false
until control holds its lease and completes the rebuild. `rebuild.phase` shows
`waiting_lease`, `rebuilding`, `ready`, `renewing`, `lease_lost`, `stopping`,
`stopped` or `failed`;
`rebuild.error` explains an incomplete rebuild. Failed lease/rebuild attempts
and worker discovery errors also log their causes, at most once per second
for each source. `duration` and `lease_wait` are
nanoseconds. Create, move, drain and end refuse with HTTP 503 and
`control_not_ready` before mutation readiness. `relais-signal` tells callers to
[retry the create or the hangup](api_reference.md#calls-while-control-starts) then. Heartbeat detection and crash
takeover start after rebuild. Once rebuilt, the ordinary no-destination and
capacity refusals still apply. Established media continues through live workers
and the relay while control is down; new calls and recovery wait.

A Redis Cluster primary promotion can also temporarily remove mutation
readiness while control renews its lease. Operators may retry a definite
`control_not_ready` refusal after readiness returns. The process call harness
does this within the original two-second move request budget, only when the
response says no move started. It never retries a started or uncertain move.

If a worker also dies while control is down, recovery needs a sufficiently fresh
checkpoint when takeover runs. With default rates, no retained sequence advance
and the full 1.5-second adoption budget, the default-rate snapshot-age limit is
**2.2344 seconds**. It follows from the ADR 0002 RTP margin plus caller reserve
fitting below the 32,768-index half-space; the 550 ms envelope scales margins
rather than imposing that cutoff. DTLS has a separate 64-record reservation and
48-bit sequence guard, not a time-based checkpoint limit. Existing checkpoint
age, rebuild, detection and transfer all consume recovery headroom; higher rates
or retained advances can reduce it. Control must become ready again inside the
remaining bound, with time left for takeover.

Earlier, on one development Mac, ten no-delay simultaneous control/worker crash runs
with 16 calls each recovered 160/160 calls without loss. Readiness including
lease wait was 0.854–1.081 s (median 1.029 s); the oldest snapshot at takeover was
1.211 s, leaving 1.023 s inside the default-rate limit. Those runs preceded the
unknown-liveness registration grace. With that grace, ten black-holed-worker
restart trials recovered 160/160 calls with zero losses. Process start to the
last completed takeover, including lease wait, was 1.689 s median and 1.814 s
maximum. Workers with 300 ms and 900 ms status replies kept their owner tenures
in ten process trials each. These are local, one-machine measurements.
See the [derivation and limits](guarantees.md#control-restart).
A race-tested fixture adding 300 ms to each control-lease command kept readiness
without flapping over ten three-second observation windows. Slow-reply fixtures
also cover a single 600 ms reply and steady 450/520 ms replies. A black-holed
worker is observed once per parallel rebuild attempt; its timeout does not
cause a second sequential status request.

Operator drain marks and operation intents are stored before effects. Control-wide
records share one Redis slot; each session intent uses that session's slot.
Records contain bounded coordination metadata, not snapshots or keys. Unresolved
creates keep an incoming reservation until reconciled. A failed status read
retains the record and reservation while heartbeats still establish liveness.
The failed observation is logged per record and deferred; it does not block
rebuild or reconciliation of other create records.
Only the heartbeat detector declares a worker dead. Once declared dead, unknown
creates do not block takeover: control settles store transitions, hands committed
claims to crash recovery, and releases their reservations during reconciliation.
A successor adopts calls confirmed by the fenced lease and worker inventory,
or fences uninstalled creation claims.
It never repeats the original create request. An uncertain export/resume uses
fenced crash recovery from the latest stored checkpoint, not a repeated export
or an old final-export copy. Earlier interrupted-export trials lost every call.
After relay registration was ordered before rebuild recovery, the local rerun
recovered 3/3 move-export and 3/3 drain-export cuts from safe checkpoints.
The exact final export is still not durable; unsafe checkpoints still produce
a counted loss, so this does not promise no-loss recovery at that cut.
An interrupted drain keeps its placement fence and reports `partial` in
`rebuild.outcomes`; call drain again to continue it. A completed operator drain
also keeps its persisted placement fence across control restarts; calling drain
again does not clear it. [How a draining mark ends](#how-a-draining-mark-ends)
lists what does. Completed interrupted operations report typed outcomes there. Historical move counters and the full
event history remain process-local.

See [control restart evidence](guarantees.md#control-restart) for the tested
local topology and limits. Paid AWS provisioning and restart acceptance remain
pending.

With a positive cap, full ready workers refuse new calls with HTTP 503, JSON
`code: at_capacity`, and `Retry-After: 1`. No ready worker keeps `no_target`
(409). Signal preserves the capacity refusal as retryable. Ended calls free
capacity. Planned moves and drains never force calls onto full destinations;
those calls stay on the source and the operation returns a typed refusal.
Crash takeover prefers workers below the cap but can exceed it to preserve
live calls. Recovery of an already-exported planned move follows this overflow
rule too: it cannot stay on its original running session. Keep spare headroom for this recovery load; the cap is admission
policy, not a measured media capacity guarantee. Private status and metrics
report over-cap calls and a coherent pool sample with its timestamp, age and
freshness. Missing demand is null/omitted, never zero; failed refreshes retain
the old value marked stale. In the lean two-worker profile, a listed worker whose address has never been
observed removes the whole-pool demand signal until that host answers. A restart
retains previously saved addresses, so a known down worker is unreachable rather
than never answered. Calls can still use the other worker.
The sample's `never_answered_workers` count (also
`relais_control_pool_never_answered_workers`) explains this missing demand;
it is included in `pending_workers`. Once an address is known, a later worker
outage is counted as unreachable and does not by itself remove demand.
Refusal counters remain live even when the sample cannot refresh. Before the
first sample, sample-derived metrics are omitted, rather than reported as zero.
See [pool fields and metrics](api_reference.md#fixed-pool-admission-and-telemetry).

WHIP-style means a single WebRTC-HTTP offer/answer exchange, not full WHIP
compliance. SRTP is encrypted media; SRTCP is its encrypted control traffic.
ICE is WebRTC network-path setup.

The loopback control listener serves WHIP-style `POST /calls`, `DELETE /calls/{id}`,
move/drain endpoints and `GET /status`, plus a private heartbeat endpoint. The
worker API wraps create/end/export/resume/status; the relay API wraps worker
registration/removal and move/forget/hold/release. Private HTTP listeners allow
loopback by default, or explicitly allowed private prefixes through
`RELAIS_PRIVATE_NETS`. These unauthenticated APIs are a security limit:
loopback is not a security boundary on a multi-user host. Any local user able
to connect can invoke mutations and read worker snapshot key material.
Snapshots containing key material travel over this private HTTP leg.

## Worker shutdown

On SIGTERM (or SIGINT), `relais-worker` starts one `-drain-timeout` deadline
(default 5 s) and acknowledges control's private mark-only placement fence.
It then refuses raced local creates with a typed retryable error. Heartbeats do
not clear the mark. When `-agent-drain-move-reserve` is set, it stops new v2 task
launches and waits concurrently for handlers, never buffered playout. The wait
is at most `max(0, min(agent-drain-task-budget, remaining deadline - reserve))`,
computed once after the mark. New task starts stay `never_launched` and move
exactly. Unset skips the handler wait; the placement mark always applies,
followed by urgent v2 export.

The worker then asks control to drain its calls through the existing planned
move path, with the remaining deadline. Unfinished handlers use urgent typed
outcomes; buffered audio moves. HTTP, heartbeats, result consumption, pacing and
checkpoints remain live. The local wait holds no control call lock or drain slot.
A mark failure after at most 100 ms skips the wait and falls through to the
existing drain path, which marks as well.
A second SIGINT or SIGTERM during drain uses the default immediate exit.
It then closes. An unreachable control plane or failed drain is logged; the
worker closes remaining sessions after the bounded attempt.

### How a draining mark ends

A worker with a draining mark takes no new calls. Who set the mark decides how
it ends:

- **The worker's own shutdown.** The worker signs its mark and its drain call.
  The mark ends without an operator when another process of that worker has
  joined, control has recovered the old process, no old lease or assignment is
  left, and the new process says that it is not stopping. Control checks this at
  most every 1.5 s, so a host reboot or a service restart needs no other step.
  The mark is not stored. A restarted control learns from a worker's status that
  it is still stopping, and gives a worker no new calls before it has read that status.
- **An operator's drain**, which is any `POST /workers/{name}/drain` without a
  valid worker signature. The mark is stored and stays when the worker or
  control restarts. To end it, stop the worker, wait until private `/status`
  shows it `dead` with `recovering=false` and zero calls, call
  `POST /private/workers/{name}/replace`, then start the worker. Control refuses
  `/replace` for a live worker. A drain by an operator before, during or after
  the worker's own shutdown has the same effect.

A v0.5.0 worker does not sign its drain call, and a v0.5.0 control does not look
at the signature. If either one is v0.5.0, a normal stop counts as an operator's
drain and needs `/replace`. The same applies to a mark that a v0.5.0 control
stored before you upgraded it.

In three cases an operator's drain ends by itself:

- With `-worker-registration`, control forgets a registered worker that is away
  for longer than `-worker-retirement-grace` (two minutes by default), and its
  mark too. `/replace` then answers `unknown worker`. When the worker returns, it
  takes calls. To keep it out of service, do not start it, or drain it again
  after it joins.
- A dial-out worker gets a new registration when its new process links, so it
  takes calls after each restart.
- A worker that comes back at another media or HTTP address also gets a new
  registration. The default `-media` port is a free port that the system picks,
  so it can change at each start. To keep the drain, give the worker fixed ports.

See the [process registration API](#process-flags-and-private-apis).

Separate processes share an encrypted Redis frame cache. A resumed worker can
replay cached video; on a cache miss it asks the caller for a fresh keyframe
with a Picture Loss Indication (PLI). The relay also buffers caller encrypted
media for takeover. Neither cache is a durable no-loss log; see
[frame-cache limits](dev/frame-cache.md) and
[buffered takeover](guarantees.md#crash-takeover-with-the-relay-buffer). Session snapshots have an explicit format version. A mixed-version
rollout must first deploy decoders accepting **both old and new snapshot
versions**, then upgrade writers, and retain old-version decoding until old
snapshots are gone. The current single-version decoder does not provide that
rollout compatibility by itself. The encrypted DTLS sequence non-reuse guarantee
applies only after every worker runs the sequence-reservation build and assumes
the store never loses an acknowledged write (see [ADR 0011](adr/0011-deploy-and-autoscale.md)).

## UDP socket buffers

A UDP socket on the OS default receive buffer drops datagrams in the kernel
when its read loop stalls briefly. Every socket on the media path therefore
requests larger buffers:

| Socket | Receive | Send |
| --- | --- | --- |
| Relay media and worker leg | 16 MiB | 4 MiB |
| Worker media | 8 MiB | 4 MiB |
| Call-harness caller | 4 MiB | 1 MiB |

The kernel caps each request without an error. `relais-relay` and
`relais-worker` log the requested and effective sizes at startup, and print a
warning that names the host limit when it caps a request. On Linux, raise the
limits on the host; a container cannot change them. For example, in
`/etc/sysctl.d/60-relais-udp.conf`:

```conf
net.core.rmem_max = 16777216
net.core.wmem_max = 4194304
```

Apply it with `sudo sysctl --system`. Leave `rmem_default` and `wmem_default`
unchanged; they apply to every socket. Linux 6.18 and later default both limits
to 4 MiB; older kernels default to 212992 bytes. `ss -uamn` and `getsockopt`
show double the granted size; the startup log shows the granted size. Check
for kernel drops with `nstat -az UdpRcvbufErrors`. macOS caps each buffer at
`kern.ipc.maxsockbuf`.

## Contributor test tools

### Real processes: WebRTC you can kill -9

For Linux emulated machines, private API isolation, and running inside an
existing Linux VM or container from a Mac, see
[the namespace topology guide](dev/netns-topology.md). For low-latency private
Linux deployments, follow [the private-route TCP policy](dev/private-route-tuning.md).

`make crash-run` builds and starts `relais-relay`, `relais-control` and two
copies of `relais-worker` as separate OS processes. A real Pion caller sends
Opus audio and VP8 video continuously through the relay. The driver reads
`GET /status`, finds the call's owning worker, sends its PID **SIGKILL**, and
keeps the same call running for 60 seconds after automatic takeover. Recovery
uses missed 100 ms heartbeats (400 ms death threshold), encrypted snapshots and
fenced leases in a shared Redis session store. A fenced lease uses an increasing
ownership version to reject writes from the old owner. It never requests an ICE restart
or a second offer/answer exchange.

Prerequisites: Go 1.27+, `redis-server` and `ffmpeg` on PATH. On macOS, Redis
and ffmpeg can be installed with `brew install redis ffmpeg`. This run is
part of the full CI matrix (nightly, pushes to `main`, and manual runs). It stays
out of PR CI.

```bash
make crash-run                              # ten interleaved trials per mode: twenty total
make crash-run CRASH_FLAGS="-runs=1 -verbose" # one trial per mode: two total
make crash-run CRASH_FLAGS="-runs=1 -after=3s" # developer smoke test only
```

The default interleaves ten trials with Redis cache plus PLI and ten with
cache-off PLI: 20 trials total. PLI requests a fresh video keyframe. Each trial
lasts at least 61.5 seconds, including warmup and the post-takeover observation,
so budget more than 20 minutes plus build and startup time. `-runs=1` still runs
one trial per mode, for two trials total. Each trial requires a media gap below
2 seconds, zero decryption failures after the first resumed packet, zero ICE
restarts/reconnects or renegotiations, resumed audio and video, clean full VP8
decode with ffmpeg, and a connected caller with answered consent checks for
at least 60 seconds after takeover. It exits nonzero on failure. The summary
reports first decoded video **and first decoded live video from SIGKILL**, plus
detection time from SIGKILL. Total decryption failures are shown separately from
those after resume. `-after` below 60 seconds explicitly marks the consent
acceptance check `NOT-RUN`.

The driver creates its own Redis on a free loopback port, with persistence
turned off (`--save '' --appendonly no`) and a working directory under `bin/`.
It creates a fresh shared encryption key and a unique Redis namespace for each
run, and stops every child and its Redis on completion, failure or SIGINT/SIGTERM.
Process logs stay under `bin/crash-run-*/`. To use an existing **dedicated**
instance, set `RELAIS_REDIS_ADDR=127.0.0.1:16379`, or pass `-redis=...`; it will
not stop that instance or flush its data. Development drivers and this target
refuse port **6379** on every host, even with the production local opt-in set.
They have no Redis default address.

### Read the crash-run report

The report includes `run`, `gap_ms`, `decrypt(total/after)`, `reconnects`,
`renegotiations`, `decoded_ms`, `live_ms`, `detection_ms`, and `result`.
For accepted measured values and their exact conditions, use the
[native-process table in the guarantee matrix](guarantees.md#crash-takeover-with-the-relay-buffer).
Do not treat an example report as a performance promise.

External call-harness placement uses literal registration names: the zero value
`CallOptions{}` pins to `"0"`, so that registration must exist. Use
`CallOptions{Worker: -1}` for unpinned control-plane placement. Owned topologies
keep their existing worker-index semantics.

### Authenticated worker registration

Supply a generated `RELAIS_WORKER_CREDENTIAL` through the process environment
of control and workers. Each deployment has its own credential. Workers use
single-use proofs for heartbeats, drain marks, their own drain call and
command-link hellos. Control accepts a drain call without a valid proof as an
operator's. Each
proof binds the worker name, HTTP method and path, SHA-256 of the request
body (the first framed hello for a link), a nonce and a Unix timestamp.
Control admits timestamps within 30 seconds of its clock. This allows 15
seconds of relative clock skew plus 15 seconds for transport and scheduling,
well above the 100 ms heartbeat and 400 ms failure detector. It refuses reused
nonces during that window. When control polls a
worker to register it or reconcile inventory, it verifies the response to a
fresh challenge. The private diagnostic `GET /status` remains available to
operators. An unsigned diagnostic response cannot register a worker.

Control accepts configured `-worker` entries by default. With
`-worker-registration`, workers may also join under a new name without a
control restart or an address-list change. Use a unique name of up to 64 ASCII
letters, digits, periods, underscores or hyphens, starting with a letter or digit.
An HTTP worker announces its listening port on its heartbeat. Control contacts
the peer's private or loopback address and verifies the reported media address,
process identity and inventory. A dial-out worker proves its relay leg through
the existing bind handshake. A process returning to the same name and address
must still complete fenced recovery before it can take new calls. Control keeps
a dead dynamic worker's name for at least two minutes after its last contact by
default. Set `-worker-retirement-grace` to change this interval. Control removes
the registration after the interval elapses, recovery finishes and a fenced
check confirms zero leases. A new registration must report an empty inventory.

Rotation applies to the whole deployment. Remove a revoked worker's access to
secret delivery, rotate the credential, and reload control and the remaining
workers in a coordinated maintenance window. The restarted control rejects
proofs made with the previous credential.

### Distributed test registration

For distributed process tests, the control binary has a separate opt-in
`POST /private/test/register` route. Enable it with a repeatable flag that names
each exact private worker IP and its inclusive HTTP and UDP port ranges:

```text
-test-register-worker=10.0.0.10=9300-9399,41010-41109
-test-register-worker=10.0.0.11=9400-9499,42000-42099
```

The request is JSON, for example. Names must contain printable characters,
use at most 64 UTF-8 bytes, and contain at least one non-space character:

```json
{"name":"fresh-2","url":"http://10.0.0.10:9301","address":"10.0.0.10:41011"}
```

Hosts must be literal RFC 1918 or IPv6 unique-local addresses. DNS names,
loopback, public IPs, CIDRs and duplicate host flags are refused. The URL must
use HTTP with an explicit allowed port and no credentials, path, query or
fragment. The media address must use the same host and an allowed UDP port.
Control authenticates the worker's status proof and checks that its media address matches before registration.
Worker requests use no environment proxy and do not follow redirects.
Successful registration returns HTTP 200 with `name` and `address`; invalid
requests return 400, and worker, relay or duplicate-registration failures return
409. The relay accepts the verified media address before the control plane can
select the worker. A failed relay update prevents control-plane registration.
`Plane.Register` still rejects reused names and media addresses. Such a rejection
can leave the verified, in-bounds address in the relay allowlist; forwarding still
requires a confirmed caller flow. The route does not replace or revive an old
registration. Use a fresh name and ports for each replacement process. The
existing relay-sync loop continues to restore registrations after relay restarts.

This route is disabled when no `-test-register-worker` flags are supplied.
It does not enable or broaden the loopback-only `-demo-register` route or change
local defaults. Like the other private control routes, it has **no authentication**
and is **private-network only**. Restrict access to trusted test participants.
For a private control listener, explicitly allow its private prefix through
`RELAIS_PRIVATE_NETS`; the worker allowlist does not grant listener access.

### Private coordination internals

Remote requests have a two-second client bound and never automatically retry
media mutations. Resume uses the caller's coordination context when provided.
A lost transport reply is an uncertain outcome. Takeover retries the same
resume payload and lease; an already running matching tenure acknowledges it
without applying another margin. If that registration dies, drains or is
replaced, a different eligible target gets a new epoch and resumes from the
latest stored counters with a fresh margin. An uncertain export falls back to a fenced
single-call crash takeover from the stored snapshot. Planned rollback after
an uncertain resume uses crash margins. The relay private move API requires
`from`, unless `repair: true` explicitly authorizes repairing every authenticated
route of that session when its prior route is uncertain. A missing or empty
`from` without the flag returns HTTP 400.

A returning worker receives a rejoin token only after recovery of its old
leases settles. It fences and drops its old sessions before echoing that token;
an ordinary heartbeat cannot acknowledge rejoin. Repeating the same token is
safe if its acknowledgement response was lost. Placement and lease listing do
not hold the plane lock across Redis I/O; eligibility and reservations are
rechecked under the lock after listing.

Planned handovers resend the same UDP drain barrier every **75 ms** until its
ACK, without extending the **1 s** barrier deadline. After ACK, an abandoned
hold auto-releases in **3 s**, below the shortest 5 s caller connectivity window.
Healthy local coordination finishes in milliseconds. Slow coordination and
worst-case rollback can exceed the 3 s backstop and report an expired hold. It bounds packet holding, and does
not make a crashed control plane durably resumable.

### Driver cleanup

Each driver's Redis, relay, worker and control child has its own process group.
Cleanup sends group signals only while the child leader remains unreaped;
reaping and group signals share a lock so a reused PID cannot be targeted.
Normal completion, errors, SIGINT and SIGTERM terminate live child groups.
The driver keeps signal handling active during cleanup: the first SIGINT or
SIGTERM cancels the run; a second kills and reaps every owned child group,
including its throwaway Redis, before exiting. This driver policy differs from
the worker’s immediate second-signal exit during drain.

macOS has no `Pdeathsig`: if the driver itself is SIGKILLed, cleanup
cannot run and children (including Redis) survive. Find the driver’s printed
`bin/crash-run-*` directory, take the child PIDs from readiness lines and the
Redis startup log, and verify each with `lsof -p <pid>` (command and `cwd` must
match that run). Terminate only those groups with `kill -TERM -- -<child-pid>`;
use `kill -KILL -- -<child-pid>` only for a group that does not stop. Redis uses
no persistence. Do not target another run or the reserved Redis on port 6379.
