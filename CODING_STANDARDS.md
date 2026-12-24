# Coding standards

Reviewers apply this checklist to each change. `make check` enforces the mechanical rules: shipped-code example dependencies, behaviour names, shared Redis test endpoints, workflow Redis ports, versioned runner labels, local paths in Markdown, lint version parity, and configured formatting.

## Claims match evidence

- Cite the test, run or measurement behind each claim in docs, ADRs, result tables and PR text. Label numbers from one machine or one run as such.
- “Pass” means the gate ran under the stated condition. Use VERIFIED, PARTIAL or NOT-RUN for verification status.

## Verdicts and gates

- Test every verdict: pass, fail and inconclusive. Show that a known-bad input fails. “Inconclusive” must never hide a failure.
- Check each phase. A whole-run average must not hide a failing phase.

## Call safety

- Use typed errors on move, takeover and placement paths. Classify definite and uncertain outcomes. Bound each retry and end it with a typed outcome. See [ADR 0002](docs/adr/0002-checkpoint-age-envelope.md) on uncertain ownership and terminal accounting, and [ADR 0008](docs/adr/0008-store-outage-budget.md) on command and retry bounds.
- Never drop input and report that nothing happened. Never report a refusal as success. Preserve accepted input and explicit outcomes as described in [ADR 0010](docs/adr/0010-pluggable-agents.md).
- A fail-closed path must not turn a survivable fault into a dropped call. Preserve live calls through transient store faults under [ADR 0008](docs/adr/0008-store-outage-budget.md). A successful hang-up is a terminal end, not a loss ([ADR 0002](docs/adr/0002-checkpoint-age-envelope.md)).
- Decide competing terminal outcomes in the store. When more than one path can write a terminal outcome (for example, end versus success), one durable atomic decision chooses it: a compare-and-set or an equivalent store transaction. Every effect the caller can see follows the stored outcome. An in-memory lock cannot order store writes. See the episode decision in [ADR 0016](docs/adr/0016-relay-change-ice-restart.md#implementation-note-2026-11-04-confirmation-choices-left-open).

## Repeating defect classes

- Check that size and byte reservations follow configuration ([ADR 0002](docs/adr/0002-checkpoint-age-envelope.md), [ADR 0010](docs/adr/0010-pluggable-agents.md)).
- Give callbacks copies: they can run after cancellation ([ADR 0006](docs/adr/0006-agent-interface.md)).
- Handle the store clock stepping backward ([ADR 0002](docs/adr/0002-checkpoint-age-envelope.md)).
- Keep Redis I/O and heavy loops out of hot-path locks. Check lock costs against CI runner timings, as in [ADR 0009](docs/adr/0009-planned-move-export-replay.md).
- Bound memory and work that a caller can grow ([ADR 0010](docs/adr/0010-pluggable-agents.md)).
- Give each explicit `http.Transport` and `http.Server` the shared idle timeout from `internal/httpidle`, so a client drops an idle connection before its server closes it. `scripts/ci/check_rules.py` checks this.
- Check timing margins against CI runner timings. A fast local machine is insufficient evidence ([ADR 0009](docs/adr/0009-planned-move-export-replay.md)).

## Tests

- Every bug fix needs a regression test that fails on the old code. Call-loss regression tests also run in `-short`.
- Heavy tests skip in `-short`. Keep the short harness within its time budget.
- No test depends on a 100 ms callback deadline under `-race`.

## Compatibility

- Preserve legacy echo and demo behaviour, golden fixtures and documented guarantees unless the ticket says otherwise.
- A format or contract that is in no release needs no migration and no mixed-version path. Check with `git tag --contains <commit>`. Refuse an unknown or old unreleased format cleanly: return an explicit error, or discard it as stale. Never guess what it means. Released contracts, golden fixtures, documented guarantees and ADR restrictions still apply. `compat check --base` checks only the generated manifest and how each contract changes. It does not prove that a live pool is safe; `relais-compat preflight` checks the running pool before each rollout step ([release compatibility](scripts/release/README.md)).
