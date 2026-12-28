import unittest

from store_load_report import CASES, GENERATOR_LIMITS, REFERENCE, grade
from test_split_capacity_report import fixture, reconcile_bins


def local_run():
    data = fixture()
    data.update(kind="local-store-load", topology="loopback-processes",
                reference=dict(addr="127.0.0.1:16461", revision="1" * 40, redis=REFERENCE.copy(), modified=False,
                               generator_processes=2, workers=3, generator_gomaxprocs=1, seed=41))
    steps = {s["measurement"]["scenario"]: s for s in data["steps"] if s["measurement"]["arm"] == "after"}
    data["steps"] = [steps[name] for name in CASES]
    for name, step in steps.items():
        if name not in CASES:
            continue
        m, run = step["measurement"], step["run"]
        step.setdefault("custom_agent", {})["ForcedAttempts"] = 2
        m["ages"]["samples"] = 400
        m["takeovers"] = [{"id": session, "kind": "takeover"} for session in ("a", "b")] if name == "n-plus-one" else []
        trace = m["store"]
        for phase in [*CASES[name], "hangup", "cleanup"]:
            end = max(i["end"] for parts in trace["phase_intervals"].values() for i in parts)
            trace["phase_seconds"][phase] = 1
            trace["phase_intervals"][phase] = [dict(start=end, end=end + 1)]
        if name == "history-churn":
            trace["phases"]["churn"]["components"]["history"] = {"writes": 9}
        reconcile_bins(trace)
        run["events"] = [{"event": {"kind": event}, "sessions": ["a", "b"], "affected": 2, "recorded": 2} for event in CASES[name]]
        run["limits"] = GENERATOR_LIMITS.copy()
        run["leaks"]["store_keys"] = ["relais:load:0000000:control:{control}", "relais:load:0000000:control:{control}:usage"]
        run["processes"] = [{"calls": [{"call": {"DecryptionFailures": dict(AuthTag=0, Replay=0, Other=0)}}]}] * 2
        counters = {f'relais_store_wire_{kind}_total{{client="{label}"}}': 1 if kind == "commands" else 0
                    for label in ("owners", "frame", "session") for kind in ("commands", "parse_failures")}
        procs = [dict(name=name, rates_per_call_second=counters.copy()) for name in ("store", "control", "relay")]
        for n in range(3):
            procs.append(dict(name=f"worker-{n}", rates_per_call_second=counters.copy(),
                              last_metrics={"relais_worker_decryption_failures_total": 0}))
        samples = [dict(at=at, status=dict(id=session, app=dict(inputs=n, refused=refused)))
                   for at, n, refused in (("first", 402, 1), ("last", 450, 5)) for session in ("a", "b")]
        run["telemetry"] = dict(agent_diagnostics=dict(interval_ms=100, samples=samples), processes=procs)
    return data


class StoreLoadReport(unittest.TestCase):
    def test_matched_local_profile_passes_without_hosted_cpu_evidence(self):
        self.assertEqual("pass", grade(local_run())["verdict"])

    def test_missing_or_invalid_evidence_is_inconclusive(self):
        for change in (lambda d: d["reference"]["redis"].update(appendfsync="everysec"),
                       lambda d: d["reference"].update(addr="192.0.2.1:16461"),
                       lambda d: d["steps"][3]["run"]["leaks"].pop("store_keys"),
                       lambda d: d["steps"][4]["run"]["leaks"]["store_keys"].pop(),
                       lambda d: d["steps"][0].update(generator_outcome="saturated"),
                       lambda d: d["steps"][0]["measurement"]["ages"].update(coverage_complete=False),
                       lambda d: d["steps"][0]["measurement"]["store"]["seconds"]["1"].update(reply_bytes=1),
                       lambda d: d["steps"][2]["measurement"]["store"]["phases"]["churn"]["components"].clear(),
                       lambda d: d["steps"].pop()):
            data = local_run()
            change(data)
            self.assertEqual("inconclusive", grade(data)["verdict"])

    def test_measured_failure_survives_an_invalid_generator(self):
        for change in (lambda s: s["measurement"]["ages"].update(checkpoint_age_p99_ms=551, checkpoint_age_max_ms=551),
                       lambda s: s["measurement"]["ages"].update(snapshot_age_p99_ms=551, snapshot_age_max_ms=551),
                       lambda s: s["measurement"].update(history_refusals=0),
                       lambda s: s["run"]["telemetry"]["processes"][3]["last_metrics"].update(relais_worker_decryption_failures_total=1),
                       lambda s: s["run"]["telemetry"]["processes"][3]["rates_per_call_second"].update(
                           {'relais_store_wire_commands_total{client="frame"}': 101})):
            data = local_run()
            step = data["steps"][2]
            step["generator_outcome"] = "inconclusive"
            change(step)
            self.assertEqual("fail", grade(data)["verdict"])

    def test_churn_and_ten_second_bursts_override_passing_lifecycle(self):
        data = local_run()
        step = data["steps"][2]
        trace = step["measurement"]["store"]
        for i in range(40, 50):
            trace["seconds"][str(i)]["request_bytes"] += 2 * 131073
        trace["phases"]["churn"]["request_bytes"] += 20 * 131073
        row = grade(data)["steps"][2]
        self.assertLess(row["traffic"]["lifecycle"]["request_reply_bytes_per_call_second"], 131072)
        self.assertIn("churn ten-second byte limit", row["failures"])

    def test_churn_command_rate_cannot_hide_in_passing_whole_window(self):
        data = local_run()
        trace = data["steps"][2]["measurement"]["store"]
        trace["phases"]["churn"]["commands"] = 2201
        reconcile_bins(trace)
        row = grade(data)["steps"][2]
        self.assertLess(row["traffic"]["whole_media_window"]["commands_per_call_second"], 100)
        self.assertIn("churn traffic limit", row["failures"])

    def test_setup_alone_can_fail_lifecycle(self):
        data = local_run()
        trace = data["steps"][0]["measurement"]["store"]
        trace["phases"]["setup"]["commands"] += 4000
        reconcile_bins(trace)
        self.assertIn("lifecycle traffic limit", grade(data)["steps"][0]["failures"])
