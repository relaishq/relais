# S0 · TURN cold carrier

**Full ICE worked.** A Pion caller nominated the worker's genuine TURN relay candidate, then restarted onto ICE-lite on R1. Late enrollment over the real command link also worked under a fixed-address contract. A translated worker port broke that contract. These were separate loopback experiments.

## S0d · Directional consent, control restart and send cutoff

**Outbound consent.** On the selected TURN pair the worker sends a fresh authenticated Binding request every 4–6 s. Only an authenticated success to a live worker transaction on the same generation, leg and peer can renew the 30 s send deadline. Consent probes have separate IDs and remain matchable while later probes are in flight. Ordinary connectivity checks retransmit the same ID with backoff. A signed early USE-CANDIDATE on an unsignaled peer tuple triggered an outbound check. Nomination waited through a 549 ms retransmission and five responses with the wrong ID, key, reflected address, peer or leg. The test also accepted a delayed consent reply exactly once. This covers remote peer-reflexive discovery on an already permitted IP. See pkg/mediaworker/turnspike_d1.go:157, :304, :334 and pkg/mediaworker/turnspike_d1_test.go:124.

In the directional race test the TURN peer socket saw the last worker media **29.995271 s** after its last authenticated outbound success. All 6 worker-check responses were suppressed while the worker answered 14 caller checks through +28.162 s. Counts stayed at 1,402 audio and 935 video packets for another second. The worker expired the session. With both directions healthy the companion run returned 3,050 audio and 2,027 video packets and decoded 61 VP8 keyframes over 61.501 s. The tap saw 13 successes to worker checks, the caller matched 33/33 replies, and caller/worker/independent SRTP failures were 0/0/0. The old carrier keeps the same send check during a pending R1 restart. The directional loss test runs on an established cold call. See pkg/mediaworker/ice.go:186, pkg/mediaworker/turnspike_fence.go:13 and pkg/callharness/turnspike_direction_test.go:18.

**Control recovery.** Each cut disconnects the old signaling handler and stops lease renewal. For the two in-flight cuts the test exits the old operator goroutine at the indicated durable state. A new Plane acquires a new control lease after the original 1 s TTL, rebuilds against the same memory store and contacts the same live worker over signed loopback HTTP. The caller, worker and allocation survive the cut. A means both MIDs met ADR 0016's decode-mode reporting contract. The Pion reporter uses decrypted packet progress as its decode proxy.

| Durable state when control stopped | With the carrier record | TURN creates / deletes at observation |
|---|---|---:|
| TURN g0 active, R1 g1 pending, R1 drops checks | Abort pending g1, confirm both MIDs on original TURN allocation at g2 | 1 / 0 |
| R1 g1 committed, caller withholds g1 A | Honor saved A bound, confirm both MIDs on original TURN allocation at g2 | 1 / 0 |
| R1 g1 has durable A, release intent still unwritten | Derive release intent from A, wait grace, release and ACK, R1 media advances | 1 / 1 |
| R1 g1 has durable A, worker already released, ACK lost | Redeliver the same release, persist ACK, R1 media advances | 1 / 1 |

Stock rebuild already has the current/pending assignment, original slot, generation, confirmation evidence and store-clock bound. It requires an acknowledged cold route to choose TURN for rollback (pkg/controlplane/relay_episode.go:1015). With the journal disabled, the stock successor ended the worker session 16.024 s after the pre-commit cut and 15.972 s after the post-commit/pre-A cut. The allocation remained live in both cases. After durable A the stock successor carried both tracks on R1/g1, with one TURN allocation still open when read after rebuild. Stock rebuild has no per-call record with which to re-enroll or release that allocation.

The prototype records the call, leased worker identity and epoch, worker incarnation, allocation nonce, carrier slot including public/private endpoints and slot epoch, attempt generation, absolute pre-switch and outer deadlines, release status and release-after time. ADR 0016 retains ownership of A and its store-clock deadline. The test reads back both attempt deadlines after restart. Stock ADR 0016 runs its existing recovery episode on rebuild. The 3 s and 5 s timing results below cover a live control instance. A single memory-store compare-and-set fences the control tenure, owner lease, assignment, generation and previous carrier row. The store rejected the old controller's write after authority changed. A stale g1 ACK and a delayed g1 release were rejected after g2 reused the allocation. The bridge test also delayed a release which had *actually qualified* at g1 A until after g2 confirmed on TURN. See pkg/controlplane/turnspike_rebuild.go:16 and :119, pkg/controlplane/relay_confirm.go:574, pkg/sessionstore/turnspike_carrier.go:15, pkg/mediaworker/turnspike_release.go:42 and pkg/callharness/turnspike_crash_test.go:28.

**Bridge fence.** A random 16-byte generation token accompanies application datagrams on the worker-to-bridge socket. The bridge validates the token, peer, current path, cutoff and consent under the session lock through the final allocation WriteTo. The TURN server's peer-socket tap saw one positive control. After switching to R1 it saw **zero** old media sends from 11 held callbacks and 24 frames drained from a paused bridge reader. Replaying the frames after rollback onto the same allocation, including to the new selected tuple, and after cutoff also yielded zero. A new worker reused the exact old UDP leg port with a fresh allocation and valid peer permission. While both tracks advanced on its own call, its bridge received 22 replays of the 11 stale frames addressed to the old and the new peer. Its TURN server forwarded zero stale frames. A separate cutoff could only ACK after a deliberately stalled write completed (120.634 ms). Datagrams accepted before switch may still arrive across a network afterwards. See pkg/mediaworker/turnspike_fence.go:48, pkg/callharness/turnspike_test.go:278 and pkg/callharness/turnspike_fence_test.go:44 and :210.

**D4 under impairment.** Each of four seeded directions independently drops each datagram with probability 0.02 and delays survivors by a uniform 0–50 ms. This reorders TURN-bridge and real R1 media-path datagrams, including ICE, DTLS and SRTP. Signaling, command links and the store stay local and healthy. Each trial uses a new audio/video call, checks the durable g1 A for both MIDs, checks media progress, and counts actual TURN creates and deletes.

Across 20 calls there were **0 false aborts and 0 rollbacks**. All 20 kept the same worker tenure and DTLS association and created/deleted exactly one allocation. R1 committed in 35–231 ms. A arrived in 1.220–1.480 s, p95 1.320 s, below the 5 s outer bound. Actual drops were TURN ingress 95/4,020, TURN egress 75/3,774, R1 ingress 72/3,646 and R1 egress 67/3,426.

| Largest packet gap per call | Baseline p95 / max | Change p95 / max |
|---|---:|---:|
| Audio | 96.6 / 101.0 ms | 170.6 / 259.2 ms |
| Video | 117.4 / 126.7 ms | 230.6 / 298.3 ms |

Each sample is the largest decrypted packet inter-arrival interval in a call's 2 s baseline or post-event observation through resumed track progress. P95 is the 19th of 20 sorted samples. These packet gaps describe this loopback sample. Rendered silence and a population false-abort rate remain unmeasured. See pkg/callharness/turnspike_impair_test.go:28 and :76 and pkg/callharness/turnspike_d1_test.go:183.

**Production changes still needed.** Put the per-call carrier identity and deadlines into the admission/relay state before returning an answer. Make admission, generation advance, release intent and ACK recoverable under store time and competing writers. The spike writes the initial record from the fixture and uses an atomic memory-store section. Redis Cluster needs a key-placement and fencing design across control and session keys. Integrate worker inventory, bound release and idempotent ACK into the authenticated command link and the normal rebuild loop. Persist a terminal outcome for an absent owner or allocation. Replace the synthetic cold process lease with authenticated route enrollment. Bound/join outstanding bridge writes when retiring the real bridge. Keep separate per-generation ICE and consent state and test real browser decode, paused tracks, NAT translation, burst loss, signaling delay and uncertain store writes. No worker, store or host loss was simulated.

The following commands use the dispatch Go environment, the memory store and loopback UDP4.

```sh
go test -p 2 -race -tags turnspike -count=1 -v -timeout 185s -run '^TestTURNSpikeS0d(EarlyNomination|DirectionalConsent|ControlCrash|BridgeFence|CutoffQuiescence)$' ./pkg/mediaworker ./pkg/callharness
go test -p 2 -tags turnspike -count=1 -v -timeout 310s -run '^TestTURNSpike(S0dImpaired20|D1Consent)$' ./pkg/callharness
```

VERIFIED — Both S0d commands passed. The race call harness took 113.367 s, and the impairment plus healthy-consent harness took 205.636 s. The tagged D1 transaction and four rollback regressions passed under race, as did three targeted untagged regressions, make vet, targeted tagged vet and formatting checks. The full repository quality and affected-package gates include package installation and process SIGKILL tests outside this dispatch.

## S0c · Worker-owned ICE and retained allocation

The worker uses one bridge-owned UDP4 TURN allocation across ICE generations. Its controlled checklist advertises a single `typ relay` with the related address from Allocate success. R1 uses ICE-lite. The worker keeps its DTLS certificate and SRTP state. The tagged transaction test exercises four prioritized ordinary pairs at Ta = 50 ms, a triggered check to a fifth authenticated tuple, both directions of signed role conflict 487, rejection of wrong-key and wrong-path responses, and controlling-role nomination after the conflict. See pkg/mediaworker/turnspike_d1.go:57, :144, :239, :303 and turnspike_d1_test.go:19.

The D4 control experiment starts its outer clock immediately before publishing the relay event. For an A-mode call on a `turn:` slot it uses 3 s for absence of a pending authenticated check and 5 s for the original attempt. An authenticated pending check permits waiting up to the outer deadline. The existing 3 s post-commit A bound and 15 s recovery episode still apply. The test uses the real A reporting endpoint and both MIDs. The Pion reporter uses fresh decrypted packet progress as its decoder proxy (pkg/callharness/relay_restart.go:254). The store keeps the lease epoch and the caller observes one connected DTLS association throughout.

**Cold call.** The caller nominated the relayed pair and received 3,050 audio and 2,027 video packets, including 61 decoded VP8 keyframes. Caller consent matched 33/33 over 61.505 s with 2.001 s longest silence. The server tap matched 13 replies to worker checks and 33 worker replies to caller checks with correct XOR addresses. Caller, worker and independent SRTP observer recorded 0/0/0 failures. Maximum cold audio/video gaps were 42.85/58.64 ms. The earlier Pion full-ICE and ICE-lite host-label runs also nominated, with 33/33 and 34/34 caller checks respectively (Qa below). See pkg/callharness/turnspike_test.go:326.

**Rollback measurements.** Times start at ChangeRelay entry. Store observations are sampled every 5 ms. Gaps are maximum adjacent decrypted packet arrival intervals per track, including the interval crossing the event. Generation 1 used lite on R1. Each rollback used fresh credentials and full ICE on the original relayed address at generation 2.

| Injected condition | R1 commit | Abort or start rollback | Final durable A, both MIDs | Audio / video max gap |
|---|---:|---:|---:|---:|
| R1 dropped all 15 checks | Never | 3.005 s | TURN at 6.021 s | 3.019 / 3.028 s |
| R1 dropped 254 return media/control datagrams after allowing STUN | 0.016 s | 3.026 s | TURN at 6.031 s | 5.039 / 5.067 s |
| Delayed restart answer by 2.35 s and withheld generation-1 A with media passing | 2.360 s | 5.006 s | TURN at 8.031 s | 2.360 / 2.400 s |
| Ordinary checks reached R1, nomination/media held 3.3 s | 3.315 s | None | R1 at 4.420 s | 3.320 / 3.333 s |

Server-side lifecycle hooks recorded one creation and one deletion per call. Allocation count stayed at 1 through either rollback and returned to 0 on release. The three generation-2 TURN commits landed at 5.005, 5.025 and 7.016 s, about 2 s after rollback started. Pion ICE v4.4.2 gates nomination of a relay candidate on a default 2 s wait (agent_config.go:43, selection.go:49). The 5 s cap bounds the original R1 attempt. The later generation still has to nominate and pass the caller's per-MID freshness window. On success the harness waited 500 ms after durable confirmation, revoked the bridge leg, closed it and observed continued R1 media. See pkg/callharness/turnspike_d1_test.go:183 and :272.

**20 successful changes.** Twenty independent calls confirmed R1 in 1.2103–1.2108 s each. The two equal windows were the 2 s immediately before and after ChangeRelay on the same call. Each sample is that window's largest inter-arrival gap, assigned by the later packet's timestamp. The p95 is the 19th sorted sample of 20 (pkg/callharness/turnspike_d1_test.go:29, :278).

| Track | Baseline p95 / max | Handover p95 / max |
|---|---:|---:|
| Audio | 32.07 / 32.57 ms | 32.14 / 39.64 ms |
| Video | 41.75 / 42.41 ms | 38.69 / 41.30 ms |

**Scope and size.** The tagged file has 370 physical lines including comments, whitespace and 11 lines for the D4 observation. D1 occupies lines 1–358, plus 35 added integration lines across pkg/mediaworker/ice.go:16, worker.go:646 and relay_restart.go:422. The existing bridge is in pkg/callharness/turnspike_test.go:207. Restart adds four lines to install the per-generation mode and cache the answer. Abort, packet switch, fenced commit and snapshot format needed no edits. D4 selects the bounds in pkg/controlplane/relay_change.go:227 and consults the worker at relay_confirm.go:601.

**Production work.** Install a per-call carrier slot during admission, link it to the durable A contract and implement worker-owned release after confirmation plus grace, rollback retention, and cutoff on teardown. Carry the generation-fenced pending-check observation over the command link. This harness uses a directly registered worker, a synthetic cold process lease and a real late loopback R1. It orchestrates cleanup in the test. Opaque worker identity, control recovery, permission changes across networks, other clients and provider behavior remain open. Qualify the caller’s relay nomination and A-report delays separately when setting a recovery-time target. The measured timings apply to this Pion caller and local UDP4.

These commands reproduce S0c with the dispatch environment and writable Go caches.

```sh
go test -p 2 -tags turnspike -count=1 -v -timeout 310s -run '^TestTURNSpikeD1' ./pkg/mediaworker ./pkg/callharness
go test -p 2 -race -tags turnspike -count=1 -v -timeout 85s -run '^TestTURNSpikeD1(Transactions|Rollback)$' ./pkg/mediaworker ./pkg/callharness
```

VERIFIED — Local S0c passed in 244.738 s for the call harness. All four fault and timing cases also passed under race in 46.016 s. The transaction test, targeted untagged race regressions, make vet, targeted tagged vet, gofmt and git diff --check passed. The full repository gates include installation and process SIGKILL cases outside this dispatch.

## Characterization before the prototypes

The worker wraps one UDP socket in relayConn. It checks the source leg, strips the Relais framing to recover the caller, and reapplies it on writes (pkg/mediaworker/relayleg.go:49). BindRelay sends Hello from that socket and waits for the matching observation (dial_out.go:22). ICE-lite authenticates checks, nominates the peer tuple, refreshes consent and returns that tuple in XOR-MAPPED-ADDRESS (ice.go:98). The answer contains one host candidate on the BUNDLE transport (sdp.go:281). The Pion harness gathers a complete loopback UDP4 host offer without mDNS or ICE servers (pkg/callharness/call.go:289, :795).

## Qa · Full ICE and permissions

Uninstrumented examples. The host baseline and host switch were separate calls. The full-ICE row is one continuous call. Gaps are the largest intervals between adjacent decrypted packets spanning the change through observed post-change progress. These samples do not establish latency percentiles.

| Cold answer | Caller nomination | Cold audio/video packets | Consent | R1 confirmation | Audio/video change gap |
|---|---|---:|---|---:|---|
| ICE-lite, TURN mislabeled host | Succeeded, nominated | 3,045 / 2,026 | 61.501 s, 34/34 checks | 881 ms | 24.8 / 34.5 ms |
| Full ICE, genuine relay | Succeeded, nominated | 3,040 / 2,022 | 61.001 s, 33/33 checks | 1,012 ms | 32.7 / 35.6 ms |

The full agent gathered only a relayed UDP4 candidate, ran controlled ICE, and sent checks in both directions. All 66 Binding success responses reported the correct reflected address. Both variants matched decrypted media to the caller's fixtures, decoded 61 VP8 keyframes and had zero worker/caller decryption failures. The full run's longest cold consent silence was 2.012 s. Baseline audio/video maximum gaps were 90.7/77.9 ms for host and 96.1/94.1 ms for full ICE. R1's answer advertised ICE-lite, fresh credentials and the original certificate fingerprint. The same PeerConnection, DTLS connection and worker lease epoch continued. The tagged worker handler returns the cold answer to control. The Qa topology still uses the original fixture's synthetic cold relay lease and a directly registered worker control endpoint (pkg/callharness/turnspike_full_test.go:62, :182, :272).

**Real permission lifetime.** Both allocations initially received the permitted IPv4 peer's probe. With only explicit CreatePermission, the server acknowledged once and the probe failed at 305.5 s. One worker WriteTo caused a second CreatePermission, then automatic renewals at 120.006 s and 240.007 s. Its probe succeeded at 305.5 s. Both allocations were still live. Pion adds the destination to its refresh map on WriteTo (turn/v5@v5.1.0/internal/client/udp_conn.go:206). See pkg/callharness/turnspike_renewal_test.go:17.

**Address family.** A separate Pion client explicitly set RequestedAddressFamilyIPv4 over a real ::1 control socket. On the wire, Pion omits the family attribute for IPv4. With the server's StrictAddressFamily enabled, it allocated 127.0.0.1 and delivered an IPv4 peer datagram. With the default listener-family behavior and this IPv4-only generator it returned STUN 508. The full ICE call itself pinned UDP4 for both transports. Its native gatherer currently skips IPv6 TURN transport (ice/v4@v4.4.2/gather.go:1017). See pkg/callharness/turnspike_candidate_test.go:88.

## Qb · Why rollback took ten seconds

| Mode-C fault on the original TURN fixture | Store and media outcome |
|---|---|
| Before switch, R1 discarded 50 checks | TURN remained current with R1 pending. Control aborted the pending credentials, consumed generation 1 and confirmed a fresh TURN restart at generation 2. Elapsed 10.781 s. Audio/video gaps 10.019/10.033 s. |
| After switch, R1 accepted checks but its return path discarded 833 datagrams | R1 committed generation 1. Neither MID confirmed delivery. Recovery confirmed TURN at generation 2 after 10.881 s. Audio/video gaps 10.020/10.033 s. |

The planned event-to-confirmation limit is 10 s (pkg/controlplane/relay_confirm.go:23, relay_change.go:227). With no commit, waitRelayChange returns at commitBy (relay_confirm.go:599). Abort retires the pending generation (relay_change.go:478). After commit, mode C uses the original outer deadline (relay_confirm.go:657, :687). Control cannot undo the commit by aborting it. Recovery publishes a higher generation (relay_change.go:322, :384). Pion clears its selected pair when the caller creates the restart offer (pkg/callharness/relay_restart.go:159, ice/v4@v4.4.2/agent.go:2062). The control deadline is deliberate. The media outage depends on the silent fault and caller restart behavior. Successful changes did not incur it. The two measured rollbacks used the original host-labeled carrier. In the full-ICE test, invoking Pion Agent.Restart after R1 confirmation removed the only local candidate and changed the TURN server allocation count from 1 to 0 before the agent closed (pkg/callharness/turnspike_full_test.go:394). A fresh-generation rollback cannot rely on that API to retain the old allocation. See pkg/callharness/turnspike_change_test.go:105.

## Qc · Ownership on the real dial-out link

The stock signed HTTP/2 handshake reached ExpectWorker twice with R1 absent. It registered zero workers. ExpectWorker precedes welcome (pkg/controlplane/worker_link.go:318). BindRelay supplies the tuple that LocalAddr returns and Claim stores as lease.Worker (pkg/controlplane/dial_out.go:144, pkg/mediaworker/worker.go:501, :885). R1 routes to that tuple (pkg/relay/relay.go:1031). A changed observation with live calls triggers rebind/drain, and AdoptRelayAddress refuses to rewrite it (pkg/controlplane/worker_link.go:351, :370, pkg/mediaworker/dial_out.go:117).

In the tagged fixed-address experiment the worker preclaimed its loopback media tuple in the signed handshake. The real command link carried create, late bind and end. A full-ICE TURN call was already returning both tracks before R1 started. There was no synthetic process lease or DialOut=false registration. A port-translating proxy produced a different R1 observation. Enrollment was refused and the live lease survived. A direct R1 Hello/Observed matched the original owner, AddBoundWorker succeeded, and both tracks advanced at the original epoch. This gate ends at R1 enrollment. Installing the first relay set on this live call still returns ErrMoveInProgress. See pkg/controlplane/turnspike.go:32 and pkg/callharness/turnspike_link_test.go:49.

## Qd · Unusable or misleading offers

Empty and mDNS-only candidates produce ErrSpikeNoPeer. Private, shared-address-space and incompatible IPv6 hosts are ineligible. A public literal IPv4 host passed offline classification. Loopback proved delivery when the candidate and actual peer IP matched, including a different peer port. With 127.0.0.2 in SDP and actual signed nomination checks from 127.0.0.1, TURN saw eight checks, forwarded none and answered none. The tagged worker expired one 750 ms nomination budget, released the session and allocation, and returned ErrSpikeNoNomination for host-wait placement. Cleanup was observed at about 762 ms. Host launch and public reachability were untested. See pkg/callharness/turnspike_candidate_test.go:23 and pkg/mediaworker/turnspike.go:148.

## Other original S0 measurements

- The TURN peer socket classified all traffic as STUN, DTLS, SRTP or SRTCP. It exposed addresses, sizes, timing and clear headers. There were zero known plaintext fixture-prefix matches in either direction. Both plaintext positive controls matched.
- After confirmed host-variant handover and TURN deallocation, a real planned move transferred ownership to worker 1 in 1.57 ms. Audio/video gaps were 19.9/33.7 ms.
- With a 1 s REST credential and an 8 s allocation, automatic refresh received STUN 400 at +4.002 s. Existing permission traffic continued until allocation expiry at +8.005 s. This characterizes the local Pion server.

## Production delta and reproduction

1. Own the full ICE agent, allocation, permissions and credential deadline at the worker. Admit compatible peer IPs independently, bound nomination, and release resources on fallback.
2. Persist the initial TURN slot, confirmation capability and restart identity at create. Keep the allocation recoverable across fresh generations until confirmation or rollback. Preserve single-path output, packet ordering and fencing. S0c verifies same-allocation rollback with the worker-owned ICE mode.
3. Separate command-link readiness from physical relay enrollment. For variable NAT, persist a stable worker identity and an authenticated per-relay route to the observed tuple. For a proven stable network, require exact equality and fail closed on a changed observation.
4. Trigger ChangeRelay only after the pair is ready. Forbid move while TURN owns the call. Permit the planned move after R1 confirms. Initial placement, cleanup after control restart, agent-v2/split sessions, Chrome, provider and Lambda remain outside these measurements.

Use the dispatch Go environment, CGO_ENABLED=1, writable scratch GOCACHE/GOTMPDIR and GOFLAGS=-p=2. All experiments are build-tagged. The two stock handshake entry points consult a compile-time flag which is false in ordinary builds.

```sh
go test -p 2 -short -tags turnspike -count=1 -v -timeout 235s -run '^TestTURNSpike' -skip '^TestTURNSpike(D1|S0d)' ./pkg/callharness
go test -p 2 -tags turnspike -count=1 -v -timeout 330s -run '^TestTURNSpikeRealPermissionLifetime$' ./pkg/callharness
```


S0b PARTIAL — The short tagged suite passed in 170.779 s and the independent permission lifetime run passed in 305.956 s. Targeted race tests passed, including the final worker-handler and command-link integration in 69.267 s. Untagged link/rebind regressions and make vet passed. Combined late-link ADR 0016 change without a synthetic TURN slot, full-agent rollback on a retained allocation, public NAT and browser behavior remain unverified. Full repository gates include a package install and process SIGKILL cases excluded by this dispatch.
