# Emulated machines for the real-process driver

The Linux-only `netns` topology runs the relay, each worker, control plane,
and throwaway Redis in separate network namespaces. The caller's UDP socket
is created in a sixth namespace. A seventh namespace owns the network fabric.
Veth pairs connect the roles to two bridges inside that fabric:

- A private datacentre subnet joins the relay's worker leg, workers,
  control plane, store, and the driver (through a management veth pair).
- A separate caller subnet joins only the caller and relay's media side.
  The relay is dual-homed and does not forward IP packets between the subnets.

The fabric namespace keeps bridge forwarding independent of host firewall
rules, including Docker's host forwarding policy. The driver does not change
the host's firewall or forwarding settings.

The caller namespace permits UDP only to and from the relay's selected media
port. IPv6 is disabled in both caller and relay namespaces. The caller has no
route to the datacentre. Every trial first checks that private HTTP and store
listeners are live from the driver, then attempts those same ports on both
the private addresses and the relay's routable caller-side address. It also
probes a non-media UDP port on that address. Only permission denied, no route,
or timeout proves isolation; connection refused fails the check because the
packet passed the firewall. Linux integration tests
also check that the selected UDP port works, a second live UDP port does not,
and relay public TCP is unreachable.

## Run on Linux

Use a disposable Linux environment with Go, Redis, ffmpeg, `iproute2`,
`iptables`, and `sysctl` (`procps`). Namespace creation and `setns` require
root, including `CAP_SYS_ADMIN` and `CAP_NET_ADMIN`. Build as the normal user:

```sh
make build
sudo -E env RELAIS_REDIS_ADDR= ./bin/crash-run -topology=netns -profile=lan
```

This is the binary invocation behind `make crash-run`. It keeps the existing
phase-1 thresholds and runs ten trials in each cache/PLI mode with 60 seconds
of consent observation after each takeover. Expected final output includes:

```text
PASS: 10/10 real-process SIGKILL trials mode=redis-cache+pli
PASS: 10/10 real-process SIGKILL trials mode=pli-cache-off
```

The lines also include the existing cache attribution counts. Every trial
prints `ISOLATION PASS` before starting the call. The LAN profile leaves links
unshaped. `Plan.Links` identifies each veth endpoint for `tc netem` profiles. Shaped
profile acceptance requires `-scenario=move` or `-scenario=takeover`; see the
network profile guide below.

For a shorter development run, append `-runs=1 -after=3s`. This does not prove
the 60-second consent requirement. To exercise kernel isolation and cleanup:

```sh
go test -c -o bin/nettopology.test ./internal/nettopology
sudo -E env RELAIS_TEST_NETNS_REQUIRE=1 ./bin/nettopology.test -test.v -test.skip='^Test(LinuxProfile|Profile)' -test.timeout=3m
```

The store binds its own private address on port 16379. Existing external
Redis addresses are refused in this topology; port 6379 remains reserved.
Redis retains protected mode and requires a random per-run password. The
driver passes it to all store and frame-cache clients through
`RELAIS_REDIS_PASSWORD`. A private temporary configuration keeps the password
out of command arguments and uploaded run logs. The file is inside a root-owned
0700 temporary directory under `/tmp`, so the checkout owner cannot replace
it before Redis opens it. The directory is removed after Redis startup. The
driver requires an authenticated Redis PING before trials.
Private HTTP listeners receive only the explicit datacentre CIDR through
`RELAIS_PRIVATE_NETS`. Without this setting they accept loopback only;
wildcard and public listeners are always refused.

Each run has unique namespace and link names. The driver removes owned
processes, namespaces, veth pairs and bridges on completion, failure, SIGINT,
and SIGTERM, including a second interrupt during cleanup. At startup it
removes stale namespaces with its exact prefix and UID only when their owner
PID is absent. Living owner PIDs are preserved, including concurrent runs.
If a stale resource cannot be deleted, the driver logs it and continues
reclaiming other stale resources. Cleanup failures for the current run still
fail that run.
SIGKILL of the driver cannot run cleanup; the next run reclaims its stale
resources. Logs remain under `bin/crash-run-*`. The `netns-crash-run` CI job
runs nightly, manually, and on main pushes. It bounds the driver step at 28
minutes, asserts no topology namespaces or links remain, restores log ownership,
and uploads logs on failure or cancellation.

A local root run leaves root-owned logs. Before normal-user `make clean`,
restore ownership of this checkout's run directories:

```sh
sudo find bin -maxdepth 1 -type d -name 'crash-run-*' -exec chown -R "$(id -u):$(id -g)" {} +
make clean
```

## Run from a Mac

Run these commands **inside an existing Linux VM**, with the repository
copied or mounted into the VM. No namespace, firewall, forwarding, or bridge
settings change on macOS. The driver refuses `netns` on macOS. Installing or
starting a VM is a separate developer action.

An existing Linux container environment can also work. It needs root,
`CAP_SYS_ADMIN`, `CAP_NET_ADMIN`, permission for the `ip netns` mount operations,
and a security policy that permits `setns`. For a disposable container in a
Linux VM, a privileged container supplies these permissions. Bind-mount the
checkout, install the same Linux dependencies, and build inside the container.
Do not use the host's network namespace (`--network=host`). Container runtimes
on a Mac perform these operations inside their Linux VM, not in macOS.

## Emulation limit: signaling

The caller stays in the driver process. A locked OS thread enters its network
namespace, opens its media socket on the caller's private address, and returns
to the driver's namespace. The socket retains the caller namespace. HTTP
signaling and driver control requests use the driver's datacentre connection.
Production would need a public signaling front; this run does not implement
or prove that front. It proves media crossing the caller link, private API
isolation, and the existing caller-observed crash thresholds.

## Network profiles

See [network profile acceptance](network-profiles.md) for shaped moves and
buffered takeovers, per-link settings, verdict rules and nightly/manual CI.
The existing unshaped LAN cache/PLI lane remains available.

## Chrome cold call on a TURN carrier

The `chrome-turn-netns` PR job exercises the worker's cold carrier with the
runner's installed Chrome. The `turnspike` tag enables the fixture, which drives
the production R1 change and rollback paths. The media path crosses two NATs. The fixture has
five network namespaces and no host-facing link.

```text
Chrome -- home NAT -- fixture internet (STUN/TURN) -- worker NAT -- cold worker
```

STUN and TURN control listen at `192.0.2.10:3478`. TURN allocates a UDP port
on `192.0.2.11`. The worker can route only to TURN control beyond its LAN.
The Chrome page uses a loopback HTTPS listener opened inside the caller
namespace. The control handler and worker run together in the worker namespace.
TURN's control and allocation sockets live on the fixture internet. Each trial
starts a fresh Chrome profile, a single allocation and a new set of namespaces.
This isolates the fixed STUN mapping from the previous trial's UDP conntrack
state. The carrier-only cases run with R1 absent. All cases use the memory store.

The home NAT maps Chrome to port 40000 toward STUN and 40001 toward the
allocation. The worker creates one TURN permission per eligible offered IP and
checks distinct peer ports. The fixture admits only the home NAT's designated
TEST-NET address. Untagged carrier placements require a public IPv4 candidate.

- **Port change and consent.** The page checks both capability echoes, the
  exact selected relay candidate, nomination, non-concealed audio samples and
  decoded video frames. It sends the initial generation's decoded MIDs to a
  fixture observation endpoint after the 500 ms grace and observation windows.
  The real control handler negotiates the capabilities. Generation zero has no
  pending restart to acknowledge. After 60 seconds of advancing media, the
  bridge discards only responses to the worker's checks. Chrome records further
  successful checks. The fixture measures the last outbound RTP at the TURN
  allocation against the last authenticated worker consent (30 s plus 1 s
  margin) and checks that the worker ended while Chrome remained open.
- **Destination-specific IP.** The same STUN discovery succeeds. The home
  NAT then sends checks to the allocation from `192.0.2.4`. The TURN server
  sees those checks, the worker receives none, and the four-second nomination
  deadline releases the session and allocation.
- **Blocked UDP.** The home NAT drops forwarded UDP. Chrome submits its
  gathered offer, the fixture rejects it before creating a session, and the
  firewall counter must show traffic. A separate SDP test covers mDNS-only offers.

The same cold lane also serves the cluster demo page in two cases.
`demo-carrier` requires fresh non-concealed audio and decoded video through
the TURN allocation within 5 s of starting the call. In `demo-fallback`, the
home NAT uses a different source IP for the allocation. The fixture opens the
event stream after control records the nomination failure. The page must make
one new host-wait create and decode both media tracks through the host relay.
The fixture supplies demo status and signaling IDs. Both paths use real
workers and local media sockets.

The `chrome-turn-carrier-cold` artifact contains the runner/browser version, wire
events for the translated tuple, consent and nomination timings, and Chrome
getStats samples. At admission, the job logs the STUN request and reply counts,
the mapped address, redacted candidate lines from the submitted SDP, and the
candidates visible to Chrome getStats after the response. On macOS the tagged
loopback test exercises the same worker, bridge, TURN wire observers and control
handler with a Pion caller. Only the Linux job exercises kernel NAT and Chrome.

### Chrome carrier change and rollback

The `changes` lane runs ten healthy calls. The `rollbacks` lane interleaves
five calls per fault. Each call first decodes audio and video on the cold
allocation. The fixture then starts a real R1 relay on the worker LAN. The
edge NAT forwards its public fabric endpoint `192.0.2.12:45486` to R1.
Its private UDP leg and control API use the worker namespace's loopback.
The home NAT uses disjoint port ranges for STUN, the allocation and R1 so a
fresh browser socket can coexist with a previous generation's UDP mapping.

The worker answers advertise successively higher candidate priorities for the
cold allocation and each requested restart generation, including the R1 retry after rollback. Chrome can pair the same
new local socket with both the new and retained remote candidates. In the
post-switch fault, R1 still answers consent on its selected pair. In run
49079407011 Chrome sent zero checks on the lower-priority rollback pair in
all five trials. The JSONL records candidate priorities and per-pair STUN
request and response counts.

Chrome applies the ICE-lite answer at generation 1. In the pre-switch fault,
the kernel drops R1's incoming Binding requests. In the post-switch fault,
it passes STUN and drops outgoing SRTP/SRTCP. Both require a positive kernel
drop count. Rollback must select the original allocation on a fresh full-ICE
answer at generation 2. Chrome must select a different pair ID from the
original carrier pair before it can report decode confirmation. The fixture
checks the recorded switch commits, the saved decoded MIDs, the live DTLS
connection and one TURN create/delete per call. After confirmed rollback in the
post-switch fault, the fixture restores the R1 return path and requires a
generation-3 retry, both decoded MIDs and fresh decode after carrier release. The change lanes use the
per-call allocation and control reconciler. A healthy R1 commit and decoded
confirmation start the 500 ms release grace. Chrome stays open to prove
fresh decode on R1 after cutoff and release. Rollback keeps the allocation
through confirmation.

Set `RELAIS_TURN_NO_CHECK` and `RELAIS_TURN_OUTER` (Go durations, defaults
`3s` and `5s`) to vary the original attempt policy. Control stores both deadlines with
the pending assignment before publishing the relay-change event.

Read `fabric.log` for completed calls, healthy false aborts and their observed
denominator. Each trial's JSONL ends with a `change-measurement` when the
page reaches the change. Its per-track maxima compare intervals between
observed decoder advances during a two-second baseline and through recovery,
including the interval across the change. An ongoing stall contributes to the
maximum through the last sample, even if decoding never resumes. Samples are
about 25 ms apart.
They measure decoder progress rather than speaker or display output.
The browser records the original pair, missing pair and other-pair sample
counts between applying a local offer and observing a worker commit or
superseding event. It counts samples with increasing old-pair received bytes.
An unsampled interval is reported as unobserved. Browser times use the page's
monotonic clock from baseline start. Worker commit and outcome times use the
server clock from change request. Gap and latency values are measurements.

This TURN-to-R1 fixture leaves ADR 0016's two-real-relay Chrome planned-gap
row open. Its run artifacts are `chrome-turn-carrier-changes` and
`chrome-turn-carrier-rollbacks`.

### Pion carrier-to-R1 packet gaps

On macOS loopback, 20 of 20 Pion calls confirmed R1, released their single
TURN allocation and continued audio and video after a planned move to a second
worker. Each call measured a one-second baseline. The change window included
the gap across the transition and ended after carrier release, before the
worker move. Pion used decrypted packet progress as its confirmation signal.

| Track | Median of baseline p95 gaps | Median of largest change gaps | Largest gap in all 20 changes |
| --- | ---: | ---: | ---: |
| Audio | 21.705 ms | 22.341 ms | 40.826 ms |
| Video | 35.022 ms | 35.236 ms | 51.651 ms |

To repeat the 20-call race run and print the per-call gaps, run
`go test -p 2 -race -tags turnspike,noasm -count=20 -run '^TestTurnSpikeLateRelay$/healthy' -v ./internal/nettopology`.
