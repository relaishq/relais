"""Qualify the standalone Redis profile using the complete store test packages."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import time


ROOT = Path(__file__).resolve().parents[3]
PREFLIGHT = "TestReferenceRedisProfile"
DELAYED = "TestRedisDelayedPutCannotRollBackState"
# Both standalone branches provision another Redis. Their cluster branches
# still register and report the normal cluster opt-in skip.
OWNED_SERVERS = ("TestClusterComponentRevisionOrderingUnderUTF8",
                 "TestRedisClusterFencedScriptLostReplyNotResent")
OWNED_REASON = "Fixture starts its own Redis on another port."
# Only this existing opt-in skip qualifies as a cluster exclusion. All other
# skips (including a missing standalone backend) fail qualification.
CLUSTER_SKIP = "set RELAIS_TEST_REDIS_CLUSTER=1 to start a disposable local cluster"


def run_package(package, env, report, preflight=False):
    required = None
    outcomes = {}
    backends = {PREFLIGHT: "redis"} if preflight else {}
    reasons = {}
    if preflight:
        required = PREFLIGHT
        # An explicit -tags replaces GOFLAGS; keep ADR 0019's noasm decoder build.
        flags = ["-tags=storeprofile,noasm", "-run=^" + PREFLIGHT + "$", "-skip=^$"]
    elif package == "sessionstore":
        required = DELAYED
        flags = ["-run=.", "-skip=^(" + "|".join(OWNED_SERVERS) + ")$/^standalone$"]
        for test in OWNED_SERVERS:
            case = test + "/standalone"
            outcomes[case] = "not-selected"
            backends[case] = "redis"
            reasons[case] = OWNED_REASON
    else:
        flags = ["-run=.", "-skip=^$"]

    if required:
        outcomes[required] = "not-run"
    command = ["go", "test", "-race", "-count=1", "-short=false", "-timeout=20m",
               "-json", *flags, "./pkg/" + package]
    try:
        run = subprocess.run(command, cwd=ROOT, env=env, stdout=subprocess.PIPE,
                             text=True, errors="replace")
    except OSError as exc:
        if required:
            report["cases"].setdefault("redis", {})[f"{package}/{required}"] = "not-run"
        report["errors"].append(str(exc))
        return

    package_passed = False
    opened_redis = False
    cluster_skips = set()
    for line in run.stdout.splitlines():
        try:
            event = json.loads(line)
            action = event["Action"]
        except (ValueError, TypeError, KeyError):
            report["errors"].append(f"{package}: invalid go test event: {line}")
            continue
        name = event.get("Test")
        if action in ("output", "build-output"):
            output = event["Output"]
            print(output, end="", file=sys.stderr)
            if name and output.rstrip().endswith(": " + CLUSTER_SKIP):
                cluster_skips.add(name)
        elif not name:
            if action == "pass":
                package_passed = True
        elif action == "run":
            outcomes[name] = "not-run"
        elif action == "attr" and event["Key"] == "store.backend":
            backends[name] = event["Value"]
            if event["Value"] == "redis":
                opened_redis = True
        elif action == "attr" and event["Key"] == "store.backends":
            for backend in event["Value"].split():
                case = name + "/" + backend
                backends[case] = backend
                outcomes.setdefault(case, "not-run")
        elif action in ("pass", "fail", "skip"):
            outcomes[name] = action
            if action == "skip" and name in cluster_skips:
                outcomes[name] = "not-selected"
                backends[name] = "cluster"
                reasons[name] = "Requires a Redis Cluster."

    if run.returncode or not package_passed:
        report["errors"].append(f"{package}: go test did not pass (exit {run.returncode})")
    if not preflight and not opened_redis:
        report["errors"].append(f"{package}: no fixture selected the Redis endpoint")
    if required and (outcomes[required] != "pass" or backends.get(required) != "redis"):
        report["errors"].append(f"{package}/{required}: missing required Redis pass")
        backends[required] = "redis"

    # Report terminal cases. A passing parent can merely wrap skipped children.
    parents = {name.rpartition("/")[0] for name in outcomes if "/" in name}
    for name, outcome in outcomes.items():
        if name in parents and outcome == "pass":
            continue
        ancestor = name
        while ancestor and ancestor not in backends:
            ancestor = ancestor.rpartition("/")[0]
        backend = backends.get(ancestor, "memory" if name.startswith("TestMemory") else "local")
        case = f"{package}/{name}"
        report["cases"].setdefault(backend, {})[case] = outcome
        if outcome == "not-selected":
            report["not_selected_reasons"].setdefault(backend, {})[case] = reasons[name]
        elif outcome != "pass":
            report["errors"].append(f"{case}: {outcome}")


def qualify(profile):
    start = time.monotonic()
    report = {"profile": profile, "cases": {}, "not_selected_reasons": {}, "errors": []}
    env = dict(os.environ, RELAIS_TEST_REDIS_REQUIRE="1",
               RELAIS_TEST_REDIS_CLUSTER="0", RELAIS_TEST_REDIS_CLUSTER_ADDRS="",
               RELAIS_UPDATE_KEY_GOLDEN="0", RELAIS_UPDATE_STORE_GOLDEN="0")
    run_package("sessionstore", env, report, preflight=True)
    if not report["errors"]:
        for package in ("sessionstore", "framecache"):
            run_package(package, env, report)
    else:
        report["cases"].setdefault("redis", {})["sessionstore/" + DELAYED] = "not-run"
    report["qualified"] = not report["errors"]
    report["wall_seconds"] = round(time.monotonic() - start, 3)
    return report


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("profile", choices=["redis-reference"])
    result = qualify(parser.parse_args().profile)
    print(json.dumps(result, indent=2, sort_keys=True))
    sys.exit(0 if result["qualified"] else 1)
