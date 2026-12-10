# Worker replacement evidence

Replay the synthetic run from the repository root. The command reads version 1 JSON from standard input and emits both case results in plan order. A comparison with the checked-in expected rows exits zero on a byte-for-byte match.

```sh
set -o pipefail
dir=internal/operatorevidence/workerjudge/testdata
gzip -dc "$dir/replacement.json.gz" | go run ./cmd/worker-replacement-judge | cmp - "$dir/replacement.rows.json"
```

The fixture has three calls in the worker-loss case and two in the zone-return case. One call undergoes a takeover and one undergoes a planned move. It uses synthetic packet arrivals, content returns, consent answers, generator samples and control receipts. The offline result proves the verdict for those observations.

## Producing an input

Use the types in `types.go`. Put the expected caller ordinals in the plan before collecting observations. Reserve the third ordinal in case A for the ordinary call on the replacement. Each independently collected receipt repeats the run, case, step, caller generation and build-set digest. `Builds.Digest()` hashes the canonical Go JSON representation of the six artifact digests in declaration order.

Use stable, distinct aliases for private identifiers across all receipts. Resolve each member's primary address to its worker process and registration. Take owner leases from private control and join them to the caller by session ID. A worker slot in the output is the one-based position in the initial member list, with slot 3 reserved for the new member. The `created` receipt records the initial private owner of A's third call.

Keep the group's settled activity cursor in each snapshot. An action carries the ordered launch and retirement it caused after the initial cursor. Use `unknown` for an ambiguous mutation reply, including a later observed effect. A bound first-registration receipt identifies the running control, heartbeat result, challenge and authenticated response nonce digests, inventory process, address and counts. Preserve a definitive boot or registration refusal when capacity never returns. The retirement polls use a single control clock and bracket the time the registration disappeared.

Receipt producers for #578 and #579 have two source requirements.

- Emit `first-registration` and `verified` from the running control's first-registration decision and credential verifier. Capture the results when the heartbeat and inventory challenge are checked.
- Populate `Retirement.LastContact` from the control plane's own last-contact record for that worker, as the interval it maps to on the caller's origin. Keep any worker-reported timestamp separate. Retirement fails only when the longest possible grace (first absent poll minus the earliest contact) is under two minutes, and passes only when the shortest possible grace (last present poll minus the latest contact) is at least two minutes; otherwise it is inconclusive.

Use one monotonic origin for the caller generation, including its generator samples. Record the submission bracket and mapped control completion. A move also needs the mapped control start from the bound control process. A measured kill identifies the departing worker process. Leave `actualStart` absent for a takeover when the actual kill was unobserved. Store decrypted packet arrivals for each track, identified audio returns, decoded non-repeated video returns, the latest successful send, settled delivery counts and answered consent through hangup. An explicitly complete empty history records observed silence. Omit missing evidence.

In `unanswered`, list each consent request still unanswered at hangup, in start order, as the times its UDP write began and returned. List at most 16. Set `unansweredIncomplete` when the list may miss or misattribute a request: more than 16, a reused transaction ID, an answer that matches no recorded request, or a request recorded after hangup whose write began before it. Every request needs an answer, with one exception: on a takeover, a request written entirely between the earliest possible kill and the latest control completion may go unanswered, because the dead owner cannot answer it. Any other unanswered request, a list that does not match the counts or an incomplete list leaves consent inconclusive.

**ASSUMED for the drill.** Case A's third call must serve at least 30 seconds of identified audio and decoded live video with answered consent. Keep both tracks and consent active together for the full interval and collect the normal whole-call delivery and gap evidence through hangup. Set `plannedHangup` when the caller actually finished its scheduled duration. A confirmed scheduled end that cuts service short fails. Incomplete receipt coverage leaves the duration inconclusive.

## Reading the rows

Case and track verdicts distinguish a confirmed failure from an unresolved observation. A skipped case still has its planned rows. Procedure, cleanup and cost-record fields report their own outcomes. `latched` records a mutation of unknown effect. A later successful observation cannot clear it.

Per-track gaps span packet boundaries and include silence up to hangup. The upper event bound includes every compatible event window and caller stall allowance. The lower bound uses gaps that cross every possible window. The campaign judge's baseline, move outlier and strict pause rules also grade the observed handoff. One case contains at most one handoff, so the separate campaign sample requirement remains inconclusive. A null kill-to-live field means the observation does not establish that metric.

**Settled content loss.** The judge grades audio units and video frames separately for each call, including unaffected and new calls. It first checks each lost unit's send time against the call span, settlement cutoff and generator evidence. An unqualified loss adds `loss-unqualified` and consumes no budget.

The drill assumes a protected interval from one second before the earliest possible handoff start through two seconds after the latest possible completion, inclusive. With a usable event window, a qualified loss sent in that interval fails the track with `content-lost`. Outside it, the track allows one qualified loss per 2,000 settled units over the whole track (500 ppm, rounded down). Exceeding that allowance fails the track with `content-loss-budget`. With no usable window, every qualified loss fails with `content-lost`.

`budgetedLosses` counts qualified outside-window losses up to the allowance, including on a failed track. The field is omitted at zero. The observed counts stay in `settled` and `returned`. The allowance does not establish where a packet was lost. Delivery accounting discrepancies still add `delivery-accounting`, and a lost-unit inventory overflow still fails the track.
