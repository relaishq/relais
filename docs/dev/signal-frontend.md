# Test signaling frontend

`relais-signal` lets test callers use a small authenticated HTTPS surface in
front of a private control plane. It starts no relay, worker, store or browser.
Start those services separately. `make build` produces `bin/relais-signal`.

## Start with a per-run certificate

Use an explicit private or loopback bind IP and a nonzero TCP port. There is no
default listener. The control URL must be an HTTP(S) origin with a literal
private or loopback IP. Paths, queries, credentials and fragments are refused.
The command does not use environment HTTP proxies or follow upstream redirects.

For a local test with control listening at `127.0.0.1:9200`:

```sh
run_dir="$(mktemp -d)"
export RELAIS_SIGNAL_TOKEN="$(openssl rand -hex 32)"
./bin/relais-signal \
  -listen=127.0.0.1:9443 \
  -control=http://127.0.0.1:9200 \
  -advertise-ips=127.0.0.1 \
  -cert-out="$run_dir/frontend.pem"
```

For another host, choose its private listener IP and reachable HTTPS port, and
put the IPs callers use in `-advertise-ips`. The comma-separated list supports
IPv4 and IPv6. Binding port 443 can require OS privileges; choose an unprivileged
port for local tests.

Each process creates a fresh self-signed ECDSA P-256 certificate, valid for
24 hours, with the configured IP SANs (Subject Alternative Names). The private
key stays in memory. `-cert-out` optionally writes only the public PEM
certificate with mode 0644 (subject to the process umask) and refuses an
existing path. The startup line prints the listener
and the leaf certificate's SHA-256 fingerprint as lowercase hex:

```text
https=127.0.0.1:9443 certificate_sha256=<64 hex characters>
```

Deliver the public certificate and token to callers through a trusted channel.
Check the certificate fingerprint against that startup record, then add the
certificate as an explicit client trust root. Keep normal TLS hostname/IP SAN
verification enabled. Each new process needs its new trust root. Do not use
`curl -k` or disable certificate verification.

## Existing certificate and token files

To use an existing PEM certificate chain and its matching private key:

```sh
./bin/relais-signal \
  -listen=127.0.0.1:9443 \
  -control=http://127.0.0.1:9200 \
  -cert=frontend.pem -key=frontend-key.pem \
  -advertise-ips=127.0.0.1 \
  -token-file=frontend-token.txt
```

The certificate's validity period is checked at startup. `-advertise-ips` is
optional for loaded certificates; when supplied, each IP must match a SAN.
The leaf fingerprint is printed for loaded certificates too. `-cert-out` is
only for generated certificates.

## Public certificate

On a host that callers reach by a DNS name, `relais-signal` can get and renew a
certificate from a public authority (ACME, `tls-alpn-01`):

```sh
relais-signal \
  -listen=10.0.0.10:443 \
  -control=http://10.0.0.10:24710 \
  -acme-domain=calls.example.com \
  -acme-cache=/var/lib/relais-signal/acme
```

With `-acme-domain` you accept the terms of the authority. The default authority
is Let's Encrypt. `-acme-directory` selects another one, for example a staging
authority for tests. The DNS record must name this host, and TCP port 443 of that
address must reach the listener, also for each renewal. `-listen` stays a private
address behind the public one. The flags exclude `-cert`, `-cert-out` and
`-advertise-ips`.

`-acme-cache` keeps the account key and the certificate with its private key. Use
an absolute path on a disk that survives a restart, for one process and one user.
Without the directory every start orders again, and an authority limits how often.
Each authority has its own subdirectory, so a staging certificate is never used
after a change to another authority.
A directory that cannot be written stops the start. If orders keep failing with a
key error after a power loss, stop signaling, delete the authority's subdirectory
and start again.

The process orders the first certificate by itself after the start. Until then,
and for every other server name, it refuses the TLS handshake. A caller never
causes the first order. After a failure signaling keeps running, logs
`no certificate for NAME` and tries again after 2 minutes, then after twice that
time, up to an hour. Restart it to try at once. Renewal begins about 30 days
before the end of a 90-day certificate. If it does not succeed, the log says
`was not renewed` in the last quarter of the lifetime, 22 days before the end. The startup line prints
`acme_domain=NAME` in place of the fingerprint, because the certificate changes.

## Token options

`-token-env` names the environment variable to read (default:
`RELAIS_SIGNAL_TOKEN`). `-token-file` takes precedence over the environment and
reads a token with an optional trailing newline. Tokens must contain 32 to
16384 bearer-token characters with no internal whitespace. Generate a random token; the minimum length is not an entropy check.
Authentication compares SHA-256 token digests in constant time. Protect token
and key files with restrictive permissions. The frontend has no token-value flag,
never logs the token, and strips the bearer credential before contacting
control. There is one token per frontend process, with access to all calls in
that test; it is not a multi-tenant service.

## API

All requests except the canonical health route require one `Authorization: Bearer <token>` header, including
status, clock and requests for unknown paths. Invalid tokens return 401.

| Method and path | Behavior |
| --- | --- |
| `POST /calls` | Forward the SDP offer to control; return its SDP answer and relative `Location: /calls/{id}`. Use `Content-Type: application/sdp`. Only one `worker` query parameter is allowed; its value must contain 1 to 256 letters, digits, `-` or `_`. |
| `DELETE /calls/{id}` | Hang up through control. IDs must be one segment using letters, digits, `-` or `_`. |
| `GET /health` | Return one deployment state with HTTP 200 or 503 without authentication or wake. The AWS target group probes the signal port directly. The public ALB listener returns 404 for this path. See [signaling health](../../deploy/aws/README.md#signaling-health). |
| `GET /status` | Fetch control status and return the sanitized polling view. |
| `GET /clock` | Return frontend-host `received_at` and `sent_at` UTC timestamps in RFC 3339 format. |

With a valid token, unknown paths return 404 and unsupported methods on known
paths return 405. HEAD is refused. There are no move, kill, drain, registration,
metrics, static files or arbitrary proxy routes. Noncanonical paths and encoded
path segments are refused without redirects. Unknown query keys, malformed
queries, duplicate `worker` values and invalid worker names return 400. DELETE,
status and clock accept no query parameters. Outbound queries are rebuilt from
the validated worker name; DELETE sends an empty query. `OPTIONS *` also passes
through authentication and is refused.

Call creation is an SDP exchange, so its answer necessarily advertises the
media address callers must reach. The sanitized status view omits worker
addresses and call owner addresses. It retains call IDs, lease epochs, move
counts, heartbeat and move timestamps, loss counts, and recent takeover/move
events with numeric measurement data. Numeric worker names remain unchanged
for existing caller polling. Other names become `worker-<HMAC>` identifiers
using HMAC-SHA-256 with a random key held only in memory for that frontend process. The same name maps
to the same identifier in calls and events within the run; a new run uses a
new key and different aliases.
Raw error messages and diagnostic IDs are omitted. Failed events retain a
nonempty generic error, `lost`, and the known loss cause. Unknown enum labels
become `unknown`. New private fields do not automatically enter the public view.
The status shape remains decodable as `controlplane.Status`; address fields
are absent. Responses use `Cache-Control: no-store`.

The clock samples bracket handler execution: receive is captured before
authentication, and send immediately before JSON encoding. This endpoint
measures the **frontend host**, not a separately hosted control plane or worker.
It does not prove clock agreement across hosts. A caller must retain its own
send/receive times and judge uncertainty separately. Cross-host mapping
(caller to frontend, and frontend to control) is the responsibility of
[distributed event evidence, #109](https://github.com/relaishq/relais/issues/109).
A deployment either colocates the frontend with control or supplies a measured
inter-host clock bound, for example through chrony or a cloud time service.
A configured time source alone is not proof of the bound.

### Optional frontend-to-host clock recording

To record an independent clock cross-check, start control and both workers
with `-clock-prober`. Their private HTTP listeners then register `GET /clock`
with the same `received_at` and `sent_at` UTC shape. The route is absent (404)
by default. This does not change signal's existing authenticated `/clock`.

Start signal with `-clock-prober`, `-clock-probe-file=<run-local path>` and all
three repeatable targets: `-clock-probe-target=control=<origin>`,
`-clock-probe-target=w1=<origin>` and `-clock-probe-target=w2=<origin>`.
Origins must use literal private or loopback IPs and HTTP(S), without
credentials, paths, queries or fragments. Duplicate/unknown targets, missing
targets/file, or targets/file without `-clock-prober` are startup errors.
The process must be able to create or append the file in its parent directory.
Use a new file for each run; process restarts append to that run's file.

Each target gets one immediate probe and then one per second, with a 750 ms
deadline, 1 KiB response limit, no redirects and no retries. Normal HTTPS
certificate verification stays enabled. The send timestamp is captured after
TCP/TLS setup, before the request is written, so setup does not widen the clock
interval. The deadline still includes setup. The prober uses no environment proxy
and sends no caller credentials. Its loops stop and join when signal stops.
The bounded file records request failures and invalid samples too; a runtime
file-write failure stops recording and logs one warning with a sanitized error
reason while signaling stays available. Capacity stops probing after one marker. These records
do not change clock bounds or media judgments. See the
[probe line format](operator-gates.md) for the file contract and limits.

For example, in a separate shell with the same token and trusted certificate:

```sh
curl --cacert "$run_dir/frontend.pem" \
  -H "Authorization: Bearer $RELAIS_SIGNAL_TOKEN" \
  https://127.0.0.1:9443/clock
```

The existing external caller must supply an HTTP client that trusts this
certificate and attaches the token to signaling and status requests. This
command does not change the caller client or implement distributed event joins.

## Limits and failures

Requests are limited to 64 KiB and fully read before proxying, so an oversized
offer returns 413 without starting a call. Signaling responses are also bounded
to 64 KiB; private status responses are bounded to 4 MiB. Response headers are
allowlisted. Private failure bodies, redirects, absolute call locations and
transport errors never pass through to callers.

The server uses a 5-second header timeout, 15-second read/write timeouts,
a 3-minute idle timeout, and a 32 KiB header limit. Upstream operations have
a 10-second deadline, a 3-second dial/TLS handshake timeout, and a 32 KiB
response-header limit. Upstream HTTPS uses normal certificate verification.
TLS 1.2 is the minimum frontend version. Interrupt or SIGTERM stops accepting
connections and allows up to 5 seconds for active requests before closing them.

Signaling mutations are never retried by the frontend. An upstream failure or
lost response can leave the call creation or deletion outcome uncertain.
Inspect status before deciding the next action; a generic error is not proof
that nothing changed. A POST can succeed upstream while frontend response
validation fails, for example when the SDP answer exceeds 64 KiB or the call
location is invalid. The resulting 502 hides the resource location and can
orphan a live call. Reconcile through status and private control before
retrying; the frontend does not automatically delete such calls.

## Local verification

```sh
go vet ./...
go test -race -count=1 ./cmd/relais-signal
make build
```

The tests use trusted HTTPS, an in-process control plane, an actual media worker
and relay, and a Pion caller. They prove call creation, echoed RTP, sanitized
status and hangup. Additional checks cover tokens, refused routes, oversized
requests, upstream failures/cancellation/timeouts, clock timestamps,
certificate generation/loading, trust-root rejection and graceful shutdown.
They start no Redis process.
