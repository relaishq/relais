"""Check backend evidence and the qualification verdict using Go test events."""

import importlib.util
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch


SCRIPT = Path(__file__).resolve().parents[1] / "dev/store-profile/qualify.py"
SPEC = importlib.util.spec_from_file_location("qualify", SCRIPT)
qualify = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(qualify)


def event(action, name=None, **fields):
    return json.dumps({"Action": action, "Test": name, **fields})


def go_result(*lines, returncode=0):
    return subprocess.CompletedProcess([], returncode, stdout="\n".join(lines))


class Qualification(unittest.TestCase):
    def run_fixture(self, *events, delayed=True, returncode=0):
        preflight = go_result(event("pass", qualify.PREFLIGHT), event("pass"))
        required = [event("attr", qualify.DELAYED, Key="store.backend", Value="redis"),
                    event("pass", qualify.DELAYED)] if delayed else []
        session = go_result(*required, *events, event("pass"), returncode=returncode)
        framecache = go_result(event("attr", "TestFrame", Key="store.backend", Value="redis"),
                               event("pass", "TestFrame"), event("pass"))
        with patch.object(subprocess, "run", side_effect=[preflight, session, framecache]) as run:
            report = qualify.qualify("redis-reference")
        for call in run.call_args_list[1:]:
            self.assertIn("-run=.", call.args[0])
            self.assertIn("-timeout=20m", call.args[0])
            self.assertEqual("", call.kwargs["env"]["RELAIS_TEST_REDIS_CLUSTER_ADDRS"])
        return report

    def test_new_loop_and_direct_test_run_without_registration(self):
        root = "TestNewFixture"
        report = self.run_fixture(
            event("attr", root, Key="store.backends", Value="memory redis cluster"),
            event("pass", root + "/memory"), event("pass", root + "/redis"),
            event("output", root + "/cluster", Output="fixture.go:8: " + qualify.CLUSTER_SKIP + "\n"),
            event("skip", root + "/cluster"), event("pass", root),
            event("attr", "TestNewDirect", Key="store.backend", Value="redis"),
            event("pass", "TestNewDirect/nested"), event("pass", "TestNewDirect"))
        self.assertTrue(report["qualified"], report["errors"])
        self.assertGreaterEqual(report["wall_seconds"], 0)
        self.assertEqual("pass", report["cases"]["redis"]["sessionstore/TestNewDirect/nested"])
        for backend, status in [("memory", "pass"), ("redis", "pass"), ("cluster", "not-selected")]:
            case = "sessionstore/" + root + "/" + backend
            self.assertEqual(status, report["cases"][backend][case])
        self.assertIn("sessionstore/" + root + "/cluster", report["not_selected_reasons"]["cluster"])
        for name in qualify.OWNED_SERVERS:
            case = "sessionstore/" + name + "/standalone"
            self.assertEqual("not-selected", report["cases"]["redis"][case])
            self.assertIn("another port", report["not_selected_reasons"]["redis"][case])

    def test_missing_skipped_or_failed_backend_defeats_parent_pass(self):
        for action, outcome in [(None, "not-run"), ("skip", "skip"), ("fail", "fail")]:
            with self.subTest(action=action):
                child = [event(action, "TestLease/redis")] if action else []
                report = self.run_fixture(
                    event("attr", "TestLease", Key="store.backends", Value="memory redis"),
                    event("pass", "TestLease/memory"), *child, event("pass", "TestLease"))
                self.assertFalse(report["qualified"])
                self.assertEqual(outcome, report["cases"]["redis"]["sessionstore/TestLease/redis"])

    def test_delayed_fixture_requires_live_redis_pass(self):
        for events in [[], [event("pass", qualify.DELAYED)]]:
            with self.subTest(events=events):
                report = self.run_fixture(*events, delayed=False)
                self.assertFalse(report["qualified"])
                self.assertTrue(any(qualify.DELAYED in error for error in report["errors"]))

    def test_cluster_name_alone_cannot_excuse_skip(self):
        report = self.run_fixture(event("attr", "TestFixture", Key="store.backends", Value="cluster"),
                                  event("skip", "TestFixture/cluster"), event("pass", "TestFixture"))
        self.assertFalse(report["qualified"])
        self.assertEqual("skip", report["cases"]["cluster"]["sessionstore/TestFixture/cluster"])

    def test_bad_stdout_or_command_failure_overrides_passing_tests(self):
        for output, code in [(["unexpected go output"], 0), ([], 1)]:
            with self.subTest(output=output, code=code):
                report = self.run_fixture(*output, returncode=code)
                self.assertFalse(json.loads(json.dumps(report))["qualified"])
                self.assertTrue(report["errors"])

    def test_failed_preflight_prevents_fixture_writes(self):
        with patch.object(subprocess, "run", return_value=go_result(event("fail", qualify.PREFLIGHT),
                                                                    returncode=1)) as run:
            report = qualify.qualify("redis-reference")
        self.assertFalse(report["qualified"])
        self.assertEqual(1, run.call_count)
        self.assertEqual("not-run", report["cases"]["redis"]["sessionstore/" + qualify.DELAYED])
