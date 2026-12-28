"""Grade the local reference workload. Input is the raw relais-load report."""
import argparse
import hashlib
import json
from pathlib import Path
import re

from split_capacity_report import (WIRE_COUNTERS, finite, rolling_phase,
                                   trace_totals, validate_phase_tiling)


CASES = {"echo": ["move"], "steady": ["move"], "history-churn": ["move"],
         "n-plus-one": ["kill", "move"], "drain": ["drain"]}
REFERENCE = {"redis_mode": "standalone", "role": "master", "connected_slaves": "0",
             "aof_enabled": "1", "aof_last_write_status": "ok", "appendonly": "yes",
             "appendfsync": "always", "no-appendfsync-on-rewrite": "no", "maxmemory-policy": "noeviction"}
GENERATOR_LIMITS = {"cpu_percent_per_gomaxprocs_limit": 85, "skipped_frame_percent_limit": 1,
                    "p99_lateness_limit_ns": 20000000}
INCOMPLETE = (KeyError, TypeError, ValueError, AttributeError, ZeroDivisionError)
COMMANDS, BYTES, AGE_MS = 100, 128 * 1024, 550


def rates(commands, wire_bytes, call_seconds):
    return {"commands_per_call_second": commands / call_seconds,
            "request_reply_bytes_per_call_second": wire_bytes / call_seconds}


def over(rate):
    return (rate["commands_per_call_second"] > COMMANDS or
            rate["request_reply_bytes_per_call_second"] > BYTES)


def traffic(trace, calls, duration, scenario, failed, missing):
    totals = trace_totals(trace)
    validate_phase_tiling(trace)
    if totals["phases"] != totals["seconds"]:
        missing.append("per-phase commands/request/reply bytes do not reconcile")
    if trace.get("errors"):
        missing.extend(trace["errors"])
    main = "churn" if scenario == "history-churn" else "steady"
    times = trace["phase_seconds"]
    required = {"setup", "steady", "hangup", "cleanup", main, *CASES[scenario]}
    if not required.issubset(times):
        missing.append("missing phase boundaries: " + str(sorted(required - times.keys())))
    phases = {}
    media_commands = media_bytes = media_seconds = 0
    for phase, seconds in times.items():
        row = trace["phases"].get(phase, dict.fromkeys(WIRE_COUNTERS, 0))
        wire_bytes = row["request_bytes"] + row["reply_bytes"]
        rate = rates(row["commands"], wire_bytes, calls * seconds)
        phases[phase] = {**{k: row[k] for k in WIRE_COUNTERS}, **rate,
                         "history_writes": row.get("components", {}).get("history", {}).get("writes", 0),
                         "script_loads": row.get("script_loads", 0),
                         "noscript_replies": row.get("noscript_replies", 0),
                         "intervals": trace["phase_intervals"][phase], "seconds": seconds}
        if phase in ("hangup", "cleanup"):
            continue
        if phase != "setup":
            media_commands += row["commands"]
            media_bytes += wire_bytes
            media_seconds += seconds
        if phase in ("setup", "steady", "churn") and not row["commands"]:
            missing.append(phase + " has no traffic")
        rolling = rolling_phase(trace, phase, calls)
        phases[phase]["rolling_10_seconds"] = rolling
        if rolling["worst"] and rolling["worst"]["request_reply_bytes_per_call_second"] > BYTES:
            failed.append(phase + " ten-second byte limit")
        if phase == main and not rolling["worst"]:
            missing.append(main + " lacks ten contiguous full seconds")
        if phase in ("steady", "churn") and over(rate):
            failed.append(phase + " traffic limit")
    if scenario == "history-churn" and times.get("churn", 0) < duration - 10:
        missing.append("short churn phase")
    total = totals["seconds"]
    lifecycle = rates(total["commands"], total["request_bytes"] + total["reply_bytes"], calls * duration)
    media = rates(media_commands, media_bytes, calls * media_seconds)
    for label, rate in (("lifecycle", lifecycle), ("whole media window", media)):
        if over(rate):
            failed.append(label + " traffic limit")
    return dict(phases=phases, totals=totals, whole_media_window=media, lifecycle=lifecycle)


def verdict(failed, missing):
    return "fail" if failed else "inconclusive" if missing else "pass"


def grade_step(step, calls, duration):
    failed, missing, store_failed, store_missing = [], [], [], []
    result = dict(scenario=(step.get("measurement") or {}).get("scenario"), failures=failed, incomplete=missing)
    if step.get("service_outcome") != "pass":
        (failed if step.get("service_outcome") == "fail" else missing).append("capacity service gate")
    # Only control started with -scale-to-zero-store writes the usage key, and
    # it refuses a worker that lacks the profile.
    keys = ((step.get("run") or {}).get("leaks") or {}).get("store_keys") or []
    if not any(key.endswith(":control:{control}:usage") for key in keys):
        missing.append("scale-to-zero store profile not observed")
    try:
        collect_recovery(result, step, calls, failed, missing)
    except INCOMPLETE as exc:
        missing.append("incomplete recovery evidence: " + str(exc))
    try:
        collect_store(result, step, calls, duration, store_failed, store_missing)
    except INCOMPLETE as exc:
        store_missing.append("incomplete store evidence: " + str(exc))
    result["store_limits_verdict"] = verdict(store_failed, store_missing)
    failed.extend(store_failed)
    missing.extend(store_missing)
    result["verdict"] = verdict(failed, missing)
    return result


def collect_recovery(result, step, calls, failed, missing):
    m, run = step["measurement"], step["run"]
    scenario = m["scenario"]
    result.update(generator=step["generator_outcome"], service=step["service_outcome"],
                  service_causes=step.get("causes"), ages=m["ages"],
                  generator_limits=run.get("limits"), tolerated_slips=step.get("tolerated_lateness_slips"),
                  fixture=("echo" if scenario == "echo" else
                           "history-churn/v1" if scenario == "history-churn" else "history-loopback/v1"),
                  takeovers=m["takeovers"], live_calls=m["live_calls"], lost_calls=m["lost_calls"],
                  events=run["events"], operator_budgets=m["operator_budgets"],
                  fixture_sizes=m.get("fixture_sizes"), fixture_environment=m.get("fixture_environment"),
                  worker_args=m["worker_args"], history_refusals=m["history_refusals"])
    if m["live_calls"] != calls or m["lost_calls"]:
        failed.append("call loss or incomplete admission")
    events = run["events"] or []
    if [e["event"]["kind"] for e in events] != CASES[scenario]:
        missing.append("missing scheduled event")
    for event in events:
        if event["affected"] < 1 or event["recorded"] != event["affected"]:
            missing.append("incomplete " + event["event"]["kind"] + " outcome")
        if event.get("failed") or event.get("error"):
            failed.append(event["event"]["kind"] + " failed")
    if scenario == "n-plus-one":
        affected = {session for e in events if e["event"]["kind"] == "kill" for session in e["sessions"]}
        takeovers = {t["id"] for t in m["takeovers"] or [] if t["kind"] == "takeover"}
        if len(affected) != calls or takeovers != affected:
            missing.append("missing individual takeover outcomes")
    result["unsafe_takeover_refusals"] = [t for t in m["takeovers"] or [] if t.get("loss_cause") == "checkpoint_unsafe"]
    for takeover in m["takeovers"] or []:
        if takeover.get("lost") or takeover.get("error"):
            failed.append("takeover refused: " + takeover["id"])
    cleanup = run["leaks"]
    result["cleanup"] = cleanup
    if (not cleanup["checked"] or cleanup.get("errors") or cleanup.get("processes") or
            cleanup.get("listeners") or any((cleanup.get("sessions") or {}).values())):
        failed.append("cleanup")
    telemetry = run["telemetry"]
    caller_reports = [c["call"] for p in (run["processes"] or []) for c in (p["calls"] or []) if c.get("call")]
    worker_counts = [p.get("last_metrics", {}).get("relais_worker_decryption_failures_total")
                     for p in telemetry["processes"] if p["name"].startswith("worker-")]
    decryption_incomplete = len(caller_reports) != calls or len(worker_counts) != 3 or not all(map(finite, worker_counts))
    if decryption_incomplete:
        missing.append("incomplete decryption coverage")
    caller_errors = sum(c["DecryptionFailures"][kind] for c in caller_reports for kind in ("AuthTag", "Replay", "Other"))
    result["decryption"] = dict(caller_failures=caller_errors, worker_last_counts=worker_counts,
                                verdict=verdict(caller_errors or any(worker_counts), decryption_incomplete))
    if caller_errors or any(v for v in worker_counts if finite(v)):
        failed.append("decryption failure")


def collect_store(result, step, calls, duration, failed, missing):
    m, run = step["measurement"], step["run"]
    scenario, telemetry = m["scenario"], run["telemetry"]
    if (run["callers"] != calls or run["duration_ns"] != duration * 1e9 or
            m["arm"] != "after" or m["worker_args"] != ["-agent-split-checkpoints"] or
            step.get("relay_buffer_enabled") is not True):
        missing.append("unmatched workload")
    agents = telemetry["agent_diagnostics"]
    # Keep the S3 store limits visible when a separate media gate fails.
    if step["generator_outcome"] != "valid" or run.get("limits") != GENERATOR_LIMITS:
        missing.append("admitted generator load not established")
    if (not m["ages"]["coverage_complete"] or agents.get("interval_ms") != 100 or
            m["ages"]["samples"] < calls * duration * 9):
        missing.append("incomplete 100 ms age samples")
    for age in ("checkpoint", "snapshot"):
        p99, maximum = (m["ages"][f"{age}_age_{q}_ms"] for q in ("p99", "max"))
        if not finite(p99) or not finite(maximum) or maximum < p99:
            missing.append(age + " age evidence")
        elif p99 > AGE_MS:
            failed.append(age + " age p99")
    if scenario != "echo":
        custom = step.get("custom_agent") or {}
        result["forced_checkpoints"] = {k: custom.get(k) for k in ("ForcedAttempts", "ForcedSuccesses", "ForcedFailures")}
        sizes = m.get("fixture_sizes", {})
        if len(sizes) != calls or any(s["working_bytes"] != 3072 or s["history_bytes"] != 8192 for s in sizes.values()):
            missing.append("full-size agent fixture")
        if scenario == "steady" and not custom.get("ForcedSuccesses"):
            missing.append("successful forced intent write")
        if not all(finite(v) for v in result["forced_checkpoints"].values()):
            missing.append("forced checkpoint counters")
        elif custom["ForcedFailures"] > 0:
            failed.append("forced checkpoint failed")
    if scenario == "history-churn":
        refusals = {}
        for sample in agents.get("samples") or []:
            status = sample["status"]
            app = status.get("app") or {}
            if app.get("refused", 0):
                item = refusals.setdefault(status["id"], dict(first_observed=sample["at"], first_input=app["inputs"]))
                item.update(last_observed=sample["at"], last_input=app["inputs"], total=app["refused"])
        result["history_capacity_refusals_by_session"] = refusals
        result["accepted_input_progress"] = m.get("accepted_input_progress")
        if any(r["last_input"] <= r["first_input"] for r in refusals.values()):
            missing.append("accepted input progress during history refusals")
        if not m["history_refusals"]:
            failed.append("expected history capacity refusal absent")
        elif len(refusals) != calls or sum(r["total"] for r in refusals.values()) != m["history_refusals"]:
            missing.append("per-session history refusal evidence")
        window = m["store"]["phases"].get("churn", {})
        if window.get("components", {}).get("history", {}).get("writes", 0) <= calls:
            missing.append("sustained accepted history writes")
    try:
        result["traffic"] = traffic(m["store"], calls, duration, scenario, failed, missing)
    except INCOMPLETE as exc:
        missing.append("store trace: " + str(exc))
    # Echo's legacy service verdict uses logical operations. Use the wire
    # counters on every application client for both arms, including retries.
    wire_commands = 0
    if {p["name"] for p in telemetry["processes"]} != {"store", "control", "relay", "worker-0", "worker-1", "worker-2"}:
        missing.append("missing service client counters")
    for process in telemetry["processes"]:
        if process["name"] == "store":
            continue
        counters = process.get("rates_per_call_second") or {}
        for label in ("frame", "owners", "session"):
            suffix = '{client="' + label + '"}'
            rate = counters.get("relais_store_wire_commands_total" + suffix)
            if finite(rate) and counters.get("relais_store_wire_parse_failures_total" + suffix) == 0:
                wire_commands += rate
            else:
                missing.append(process["name"] + ": incomplete " + label + " client counters")
    client = {"commands_per_call_second": wire_commands,
              "request_reply_bytes_per_call_second": step["store_bytes_per_call_second"]}
    result["client_media_window"] = client
    if not all(finite(n) and n > 0 for n in client.values()):
        missing.append("client wire counters")
    elif over(client):
        failed.append("client media window limit")


def grade(data):
    rows, missing = [], []
    result = dict(scope="local-store-load", reference=data.get("reference"), runner=data.get("runner"),
                  goos=data.get("goos"), topology=data.get("topology"), binary_sha256=data.get("binary_sha256"),
                  callers=data.get("callers"), duration_seconds=data.get("duration_seconds"),
                  media_fixture=dict(audio="caller-audio.ogg", audio_kbps=24, video="caller-video.ivf",
                                     video_target_kbps=160, video_fps=30),
                  cadence=dict(checkpoint_ms=100, age_sample_ms=100, resource_sample_ms=1000,
                               opus_packet_ms=20, history_turn_inputs=250, churn_from_input=400),
                  limits=dict(age_p99_ms=AGE_MS, commands_per_call_second=COMMANDS,
                              request_reply_bytes_per_call_second=BYTES), steps=rows, incomplete=missing)
    if data.get("kind") != "local-store-load" or data.get("outcome") != "complete":
        missing.append("local run incomplete")
    ref = data.get("reference") or {}
    endpoint = re.fullmatch(r"127\.0\.0\.1:([0-9]{1,5})", ref.get("addr", ""))
    if not endpoint or not 0 < int(endpoint[1]) < 65536 or int(endpoint[1]) == 6379:
        missing.append("local dedicated endpoint missing")
    if (not re.fullmatch(r"[0-9a-f]{40}", ref.get("revision", "")) or
            any((ref.get("redis") or {}).get(k) != v for k, v in REFERENCE.items())):
        missing.append("reference profile or revision missing")
    if (data.get("store_commands_budget_per_call_second") != COMMANDS or
            data.get("store_bytes_budget_per_call_second") != BYTES or
            data.get("topology") != "loopback-processes"):
        missing.append("local topology or fixed limits missing")
    builds = data.get("binary_sha256", {})
    if (set(builds) != {"relais-load", "relais-control", "relais-relay", "relais-worker", "delayed-loopback"} or
            not all(re.fullmatch("[0-9a-f]{64}", h) for h in builds.values())):
        missing.append("binary identities incomplete")
    if any(k not in ref for k in ("modified", "addr", "generator_processes", "generator_gomaxprocs", "seed", "workers")):
        missing.append("run configuration incomplete")
    for step in data.get("steps") or []:
        try:
            rows.append(grade_step(step, data["callers"], data["duration_seconds"]))
        except INCOMPLETE as exc:
            missing.append("incomplete step: " + str(exc))
    if [s["scenario"] for s in rows] != list(CASES):
        missing.append("missing or unmatched scenarios")
    result["verdict"] = verdict(any(s["verdict"] == "fail" for s in rows),
                                missing or any(s["verdict"] != "pass" for s in rows))
    return result


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("raw", type=Path)
    args = parser.parse_args()
    try:
        raw = args.raw.read_bytes()
        report = grade(json.loads(raw))
        report["raw_sha256"] = hashlib.sha256(raw).hexdigest()
        report["grader_sha256"] = {name: hashlib.sha256(Path(__file__).with_name(name).read_bytes()).hexdigest()
                                   for name in ("store_load_report.py", "split_capacity_report.py")}
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as err:
        report = {"scope": "local-store-load", "verdict": "inconclusive", "incomplete": [str(err)]}
    output = args.raw.with_suffix(".verdict.json")
    output.write_text(json.dumps(report, indent=2, allow_nan=False) + "\n")
    print(f"{report['verdict']}: {output}")
    raise SystemExit(report["verdict"] != "pass")
