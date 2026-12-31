# Measure the cold TURN carrier on an operator Mac

Measure Cloudflare Realtime TURN from the repository root with Go and
Chrome or Chromium installed. The
operator supplies a private key file outside the checkout with
`CF_TURN_KEY_ID` and `CF_TURN_API_TOKEN` assignments. The command reads
them directly. The browser receives only the discovery (STUN) URL.

```sh
go run -p 2 -tags turnspike,noasm ./cmd/turn-provider-check \
  -provider-env "$STATE_DIR/cloudflare-turn.env" \
  -out "$STATE_DIR/turn-check-$(date +%Y%m%d-%H%M%S).json"
```

Set `STATE_DIR` to the directory that contains the key file. Use `-chrome`
to select a specific executable. Each invocation creates a new private JSON
file and prints a summary. The browser uses a temporary profile beside the
report, a generated Web Audio tone and an ephemeral DevTools port. The command launches
and closes its own browser.

Use `-only` to select a comma-separated subset of `cold,change,expiry,revoke,chrome,ipv6`.
For example, `-only change,revoke` makes two calls and one fresh Allocate attempt.
`-only cold` measures ten independent cold calls. By default, all six probes run.

The ten sequential Pion calls each use a freshly minted credential and UDP
allocation. The caller gathers a server-reflexive IPv4 candidate with a
Binding request on its own media socket and adds it to its offer. The worker
uses the C0a public IPv4 admission policy and installs permissions before
handing the answer to signaling. The command prefers UDP port 3478 when the
credential API offers it. Ordinary calls have a 20 s deadline. The expiry trial allows the requested TTL plus 20 s.
`-expiry-ttl` accepts 1–300 seconds and defaults to 120 seconds, the same TTL
as the ordinary calls. The provider's minimum is unverified. A mint rejection
records the requested TTL, HTTP status and available sanitized JSON code and message. Including the two fresh credential probes, IPv6 and Chrome, the run
attempts at most 14 allocations. Pion sends the harness fixtures at about
24 kb/s for Opus and 160 kb/s for VP8. The browser sends audio only.

| Evidence | Measurement |
| --- | --- |
| Allocate | Total client Allocate time including the authentication challenge, plus separate challenge and authenticated transaction RTTs. Each RTT starts with the first transmission of that transaction ID and includes retransmits. |
| CreatePermission | Wall time from the request for all eligible peer IPs to successful return. |
| Answer to first check | From signaling handoff to the first incoming ICE Binding request at the allocation with PRIORITY and valid message integrity for the answer. |
| Answer to nomination | From the same handoff to the worker reporting nomination under the C0a four-second deadline. The tagged Pion caller sets its relay acceptance wait to zero because the answer advertises only the carrier. Pion otherwise waits two seconds for preferred paths. |
| Answer to first returned audio | From handoff to the Pion caller matching a decrypted Opus payload to a frame it sent. |
| Carrier to R1 | On the first call, enroll a same-Mac Relais relay, restart ICE and require a confirmed generation 1 with decoded audio and video on the same DTLS association. Close the TURN allocation and match a newly sent audio frame on R1. |
| Credential expiry and revoke | Establish live audio first. On call nine request revocation and record the HTTP status. On call ten request the configured expiry TTL and wait until one second beyond that TTL measured from the mint response. After each event count matched newly packetized frames across a two-second window and record the last match. Then try Allocate on a fresh UDP socket with the same credential and CreatePermission on the original allocation. Record acceptance, a numeric TURN response, or an inconclusive transport error. |
| IPv6 | Dial the provider using UDP6, request an IPv4 relay, and record the actual local socket family and allocated address family. A missing macOS IPv6 default route yields `not-run: host has no IPv6 route` and is neutral for the exit status. |
| Chrome | Gather an IPv4 server-reflexive candidate using the provider's STUN, place a separate cold call, and check Chrome's selected remote relay tuple, non-concealed returned audio samples and the worker's controlled association. The launch, navigate, gather, connect and audio phases have limits of 6, 3, 8, 6 and 4 seconds. Each uses at most the remainder of the overall 20-second deadline. |

Each `diagnostics.allocations` entry names the probe and the resolved server
family. When the socket opens, it also records whether the local IP and port or
the full UDP five-tuple appeared earlier in this invocation. The OS selects
the local port for every new socket. A repeated five-tuple and an authenticated
437 are evidence to inspect together. `challenge_response_code` records the
anonymous response, normally 401. `stage`, `failure_kind` and
`stun_error_code` distinguish DNS, socket, challenge and authenticated
Allocate failures. Each explicit CreatePermission has its own result and code.
A timeout during authenticated Allocate can accompany a successful challenge.

The report identifies its source as `cloudflare` or `loopback_fixture`. It
gives a sample count, nearest-rank p50 and maximum in milliseconds
for each stage. An incomplete call retains its observed stages. A nonzero exit
after report creation flags incomplete evidence. Check that each required
stage has ten samples before publishing timings. Review the nomination
distribution and timeouts against the four-second budget. See [ADR 0018](../adr/0018-turn-cold-carrier.md).
The live credential observations cover the stated window. A later refresh
or provider propagation delay requires a separate measurement.

## The released programs together

The command above uses library code. This test runs the released programs with the provider,
on one Mac with a throwaway Redis:

```sh
python3 scripts/dev/with-redis.py env RELAIS_TEST_REDIS_REQUIRE=1 \
  RELAIS_TEST_TURN_PROVIDER_ENV="$STATE_DIR/cloudflare-turn.env" \
  go test -tags noasm -v -count=1 -timeout 20m -run '^TestCarrierProvider(Cycles|VoiceAgent)$' ./cmd/relais-signal/
```

Control mints the credentials, and each function worker allocates at the provider. The
caller asks the provider's STUN server for its public address. Two calls each hear their
own audio on the allocation, change to a relay on this Mac, move to the media host's worker
and end, and the deployment is idle again. A third call does the same with the voice agent
and a scripted model.

The log has the times of the first two calls and their audio packets: sent on the carrier,
back at the caller's socket from it, and without a match in the caller, which decrypts them
but plays nothing. The caller drops the packets that are still on their way when it changes, so a
packet without a match is not always network loss. The loss has no limit. These lines have no
address, call ID or credential. The text of a failed test can have a call ID.
The test fails if the key, or a credential that a worker got, is in a program's log or on a
command line at the moment of a check, or if the function worker gets the key. It does not know
a credential that control minted and gave to no worker. It does not see the provider's allocations: control's
record says only that the worker closed its own. It refuses to run when `CI` is set.
`TestCarrierGateProviderFixture` makes the same calls with a local TURN server.

## Local verification

For local verification, the tagged tests supply an HTTP credential service
and a Pion TURN server on loopback. The public-provider path refuses to run
when `CI` is set. Set `RELAIS_TURN_FIXTURE_CHROME` to an installed headless
Chrome or Chromium executable to include a real browser in the loopback test.

```sh
go test -p 2 -race -tags turnspike,noasm ./cmd/turn-provider-check
node --test cmd/turn-provider-check/chrome.test.cjs
```
