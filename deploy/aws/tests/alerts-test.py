#!/usr/bin/env python3
"""Default-alert probe: numbers only, unknown is never healthy, fails open.

Runs with the standard library only, under `python3 -I`.
"""
from configparser import ConfigParser
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
PROBE = ROOT / 'boot/alerts.py'
spec = importlib.util.spec_from_file_location('alerts', PROBE)
alerts = importlib.util.module_from_spec(spec)
spec.loader.exec_module(alerts)

CALL_ID = 'c0ffee00-call-id'
OLD_START = 1.7e9  # a control that started long before any baseline


def metrics_text(failed=2, answered=7, start=OLD_START, refused=4, placed=99, extra=''):
    return f"""# HELP relais_control_call_setups_total Public call setups by final result.
# TYPE relais_control_call_setups_total counter
relais_control_call_setups_total{{outcome="answered"}} {answered}
relais_control_call_setups_total{{outcome="failed"}} {failed}
relais_control_calls_total {placed}
relais_control_pool_sample_stale 0
relais_control_pool_workers{{state="draining"}} 0
relais_control_pool_workers{{state="ready"}} 2
relais_control_refusals_total{{reason="at_capacity"}} {refused}
relais_control_refusals_total{{reason="no_target"}} 6
relais_control_start_time_seconds {start!r}
relais_control_store_lease_healthy 1
relais_test_private_labels{{address="10.42.0.10:24780",call="{CALL_ID}"}} 1
{extra}"""


ALLOWED = {'ProbeHeartbeat', 'ControlServing', 'RelayRedundancy', 'PlaceableWorkers',
           'StoreLeaseHealthy', 'CallSetupFailures15m', 'CallSetupSuccesses15m', 'CallSetupCountKnown',
           'CapacityRefusalMinutes'}
FAILURES, SUCCESSES, KNOWN = 'CallSetupFailures15m', 'CallSetupSuccesses15m', 'CallSetupCountKnown'
REFUSAL_MINUTES = 'CapacityRefusalMinutes'
RESTARTED = 'relais-alerts: call setup count incomplete: observation restarted\n'
HEALTHY = {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 1, 'PlaceableWorkers': 2, 'StoreLeaseHealthy': 1}
FAKE_AWS = """#!{python}
import json, os, sys, time
time.sleep(float(os.environ.get('FAKE_AWS_SLEEP', '0')))
with open(os.environ['FAKE_AWS_OUT'], 'a') as out:
    out.write(json.dumps(sys.argv[1:]) + '\\n')
sys.stderr.write('An error occurred (AccessDenied) arn:aws:iam::000000000000:role/x 10.42.10.20\\n')
sys.exit(int(os.environ.get('FAKE_AWS_EXIT', '0')))
"""


class Control:
    """A stand-in for control's private listener on loopback."""

    def __init__(self):
        self.health, self.metrics = b'{"state":"serving"}', metrics_text().encode()
        self.truncated, self.chunk_cut = set(), set()
        owner = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = 'HTTP/1.1'

            def do_GET(self):
                body = {'/private/health': owner.health, '/metrics': owner.metrics}.get(self.path)
                if body is None:
                    self.send_error(404)
                    return
                self.close_connection = True
                self.send_response(200)
                if self.path in owner.chunk_cut:
                    # One chunk, then the connection drops before the last chunk.
                    self.send_header('Transfer-Encoding', 'chunked')
                    self.end_headers()
                    self.wfile.write(b'%x\r\n%s\r\n' % (len(body), body))
                    return
                declared = len(body) + (16 if self.path in owner.truncated else 0)
                self.send_header('Content-Length', str(declared))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.port = self.server.server_address[1]
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def close(self):
        if self.server is not None:
            self.server.shutdown()
            self.server.server_close()
            self.server = None


class ProbeTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(prefix='relais-alerts-test-')
        self.addCleanup(scratch.cleanup)
        self.dir = Path(scratch.name)
        self.bin = self.dir / 'bin'
        self.bin.mkdir()
        aws = self.bin / 'aws'
        aws.write_text(FAKE_AWS.format(python=sys.executable))
        aws.chmod(0o755)
        self.out = self.dir / 'aws-calls.jsonl'
        self.state = self.dir / 'state'
        self.state.mkdir()
        self.control = Control()
        self.addCleanup(self.control.close)

    def env(self, **overrides):
        env = {'PATH': str(self.bin) + os.pathsep + os.environ.get('PATH', ''), 'FAKE_AWS_OUT': str(self.out),
               'CONTROL_PRIVATE': '127.0.0.1', 'CONTROL_HTTP_PORT': str(self.control.port),
               'RELAIS_STACK': 'relais-test', 'AWS_REGION': 'us-east-1', 'STATE_DIRECTORY': str(self.state),
               'RELAY_TWO_PRIVATE': '10.42.1.10'}
        env.update(overrides)
        return {k: v for k, v in env.items() if v is not None}

    def probe(self, *args, **overrides):
        return subprocess.run([sys.executable, '-I', '-B', str(PROBE), *args], env=self.env(**overrides),
                              capture_output=True, text=True, timeout=60)

    def calls(self):
        if not self.out.exists():
            return []
        return [json.loads(line) for line in self.out.read_text().splitlines()]

    def published(self, argv):
        self.assertEqual(argv[:2], ['cloudwatch', 'put-metric-data'])
        options = dict(zip(argv[2::2], argv[3::2]))
        self.assertEqual(options['--region'], 'us-east-1')
        self.assertEqual(options['--namespace'], 'Relais')
        data = json.loads(options['--metric-data'])
        for entry in data:
            self.assertEqual(set(entry), {'MetricName', 'Dimensions', 'Value', 'Unit'})
            self.assertEqual(entry['Dimensions'], [{'Name': 'Stack', 'Value': 'relais-test'}])
            self.assertIn(entry['MetricName'], ALLOWED)
            self.assertIsInstance(entry['Value'], float)
            self.assertEqual(entry['Unit'], 'Count')
        return {entry['MetricName']: entry['Value'] for entry in data}

    def last(self):
        return self.published(self.calls()[-1])

    def history(self):
        return json.loads((self.state / 'counters.json').read_text())

    def observe_since(self, seconds, **counters):
        """Save a history whose unbroken observation began that long ago."""
        now = time.time()
        history = alerts.observe(None, {'start': OLD_START, FAILURES: 2, SUCCESSES: 7, **counters}, now - 60)
        (self.state / 'counters.json').write_text(json.dumps({**history, 'since': now - seconds}))

    def assert_numbers_only(self, text):
        self.assertIsNone(re.search(r'\b\d{1,3}(\.\d{1,3}){3}\b', text), 'an IP address left the host')
        for private in (CALL_ID, str(self.control.port), 'AccessDenied', 'arn:', '000000000000'):
            self.assertNotIn(private, text)

    def test_publishes_every_class_signal_as_numbers_only(self):
        first = self.probe()
        self.assertEqual((first.returncode, first.stdout, first.stderr), (0, '', RESTARTED))
        self.observe_since(3600)
        self.control.metrics = metrics_text(failed=5, answered=9).encode()
        second = self.probe()
        self.assertEqual((second.returncode, second.stderr), (0, ''))
        calls = self.calls()
        self.assertEqual(len(calls), 2)
        for argv in calls:
            self.assert_numbers_only(json.dumps(argv))
        self.assertEqual(self.published(calls[0]), {**HEALTHY, KNOWN: 0}, 'an old control seen for the first time: unknown, not zero')
        self.assertEqual(self.published(calls[1]), {**HEALTHY, KNOWN: 1, FAILURES: 3, SUCCESSES: 2, REFUSAL_MINUTES: 0})
        # The saved history holds numbers and nothing else.
        history = self.history()
        self.assertEqual(set(history), {'start', 'at', 'since', 'minutes', FAILURES, SUCCESSES})
        self.assertRegex(json.dumps([*history.values()]), r'^[-0-9.e+, \[\]]+$')
        self.assertEqual((history['start'], history[FAILURES], history[SUCCESSES]), (OLD_START, 5, 9))
        refusals = json.loads((self.state / 'refusals.json').read_text())
        self.assertAlmostEqual(refusals.pop('at'), time.time(), delta=60)
        self.assertEqual(refusals, {'start': OLD_START, 'refused': 4, 'placed': 99, 'active': 0, 'since_first': 0, 'since_last': 0, 'room': 0})

    def test_refusals_are_published_as_minutes(self):
        now = round(time.time())
        path = self.state / 'refusals.json'
        path.write_text(json.dumps({'at': now, 'start': OLD_START, 'refused': 4, 'placed': 99, 'active': 1,
                                    'since_first': 900, 'since_last': 60, 'room': 0}))
        self.probe()
        self.assertEqual(self.last()[REFUSAL_MINUTES], 14)
        self.control.metrics = metrics_text(refused=5).encode()
        before = path.read_text()
        dry = {e['MetricName']: e['Value'] for e in json.loads(self.probe('--dry-run').stdout)['MetricData']}
        self.assertEqual((dry[REFUSAL_MINUTES], path.read_text()), (15, before))
        self.probe()
        self.assertEqual(self.last()[REFUSAL_MINUTES], 15)
        self.assert_numbers_only(json.dumps(self.calls()))
        self.control.truncated.add('/metrics')
        self.probe()
        self.assertNotIn(REFUSAL_MINUTES, self.last(), 'unknown is not zero')

    def test_single_relay_deployment_publishes_no_redundancy(self):
        self.probe(RELAY_TWO_PRIVATE='')
        self.assertNotIn('RelayRedundancy', self.last())

    def test_an_undelivered_or_repeated_publication_changes_no_count(self):
        # The fake CLI records the data, then fails: the same as an accepted
        # publication whose acknowledgement is lost.
        self.observe_since(3600)
        self.control.metrics = metrics_text(failed=5).encode()
        result = self.probe(FAKE_AWS_EXIT='255')
        self.assertEqual((result.returncode, result.stderr), (0, 'relais-alerts: publish failed: exit status 255\n'))
        self.assertEqual(self.last()[FAILURES], 3)
        for _ in range(3):
            self.probe()
            self.assertEqual(self.last()[FAILURES], 3, 'still three failures, neither lost nor doubled')

    def test_a_timed_out_publication_changes_no_count(self):
        self.observe_since(3600)
        self.control.metrics = metrics_text(failed=4).encode()
        stderr = io.StringIO()
        with mock.patch.dict(os.environ, self.env(FAKE_AWS_SLEEP='5'), clear=True), \
                mock.patch.object(alerts, 'PUBLISH_TIMEOUT', 0.5), mock.patch.object(sys, 'stderr', stderr):
            alerts.main([], dict(os.environ))
        self.assertEqual(stderr.getvalue(), 'relais-alerts: publish timed out\n')
        self.probe()
        self.assertEqual(self.last()[FAILURES], 2)

    def test_dry_run_prints_the_payload_and_never_writes_state(self):
        result = self.probe('--dry-run')
        self.assertEqual((result.returncode, result.stderr), (0, RESTARTED))
        payload = json.loads(result.stdout)
        self.assertEqual(payload['Namespace'], 'Relais')
        self.assertEqual({e['MetricName'] for e in payload['MetricData']}, {*HEALTHY, KNOWN})
        self.assertEqual(self.calls(), [])
        self.assertFalse((self.state / 'counters.json').exists())
        self.observe_since(3600)
        before = self.history()
        self.control.metrics = metrics_text(failed=6).encode()
        for _ in range(2):
            counts = {e['MetricName']: e['Value'] for e in json.loads(self.probe('--dry-run').stdout)['MetricData']}
            self.assertEqual(counts[FAILURES], 4)
        self.assertEqual(self.history(), before)
        self.probe()
        self.assertEqual(self.last()[FAILURES], 4, 'a dry run consumed nothing')

    def test_failed_state_write_neither_hides_nor_doubles_a_count(self):
        self.observe_since(3600)
        self.control.metrics = metrics_text(failed=5).encode()
        self.state.chmod(0o500)
        try:
            results = [self.probe() for _ in range(2)]
        finally:
            self.state.chmod(0o700)
        for result, argv in zip(results, self.calls()):
            self.assertEqual(result.stderr, 'relais-alerts: counter state not saved\n' * 2, 'one line per file')
            self.assertEqual(self.published(argv)[FAILURES], 3)
        self.probe()
        self.assertEqual(self.last()[FAILURES], 3)

    def test_partial_scrape_is_unknown_and_loses_nothing(self):
        self.observe_since(3600)
        before = self.history()
        self.control.metrics = metrics_text(failed=4).replace('outcome="answered"', 'outcome="other"').encode()
        self.probe()
        self.assertEqual(self.last(), {**HEALTHY, KNOWN: 0})
        self.assertEqual(self.history(), before)
        self.control.metrics = metrics_text(failed=4).encode()
        self.probe()
        self.assertEqual((self.last()[KNOWN], self.last()[FAILURES]), (1, 2))

    def test_truncated_health_is_control_unavailable(self):
        self.control.truncated.add('/private/health')
        result = self.probe()
        self.assertEqual(result.stderr, 'relais-alerts: control unavailable\n')
        self.assertEqual(self.last(), {'ProbeHeartbeat': 1, 'ControlServing': 0, KNOWN: 0})

    def test_broken_metrics_keep_the_health_signals(self):
        for broken in ('truncated', 'chunk_cut'):
            with self.subTest(broken):
                getattr(self.control, broken).add('/metrics')
                result = self.probe()
                getattr(self.control, broken).discard('/metrics')
                self.assertEqual((result.returncode, result.stderr), (0, 'relais-alerts: control metrics unavailable\n'))
                self.assertEqual(self.last(), {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 1, KNOWN: 0})

    def test_unreachable_control_still_beats_and_logs_one_line(self):
        self.control.close()
        result = self.probe()
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, 'relais-alerts: control unavailable\n')
        self.assertEqual(self.published(self.calls()[0]), {'ProbeHeartbeat': 1, 'ControlServing': 0, KNOWN: 0})

    def test_publish_failure_is_one_fixed_line_without_tool_output(self):
        self.observe_since(3600)
        result = self.probe(FAKE_AWS_EXIT='255')
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, 'relais-alerts: publish failed: exit status 255\n')

    def test_missing_aws_cli_fails_open(self):
        self.observe_since(3600)
        result = self.probe(PATH=str(self.dir / 'empty'))
        self.assertEqual((result.returncode, result.stderr), (0, 'relais-alerts: publish command unavailable\n'))

    def test_bad_settings_publish_nothing_and_log_one_line(self):
        cases = {'CONTROL_PRIVATE': ('http://10.0.0.1', 'control address not configured'),
                 'CONTROL_HTTP_PORT': ('0', 'control address not configured'),
                 'RELAIS_STACK': ('bad stack/name', 'stack name not configured'),
                 'AWS_REGION': (None, 'region not configured')}
        for key, (value, message) in cases.items():
            with self.subTest(key):
                result = self.probe(**{key: value})
                self.assertEqual((result.returncode, result.stderr), (0, 'relais-alerts: ' + message + '\n'))
        self.assertEqual(self.calls(), [])

    def test_unexpected_error_fails_open_with_a_fixed_line(self):
        stderr = io.StringIO()
        with mock.patch.object(alerts, 'run', side_effect=RuntimeError('10.42.0.10 secret')), \
                mock.patch.object(sys, 'stderr', stderr):
            alerts.main([], {})
        self.assertEqual(stderr.getvalue(), 'relais-alerts: probe failed\n')

    def test_usage_error_fails_open(self):
        result = self.probe('--publish-everything')
        self.assertEqual((result.returncode, result.stderr), (0, 'relais-alerts: usage: alerts.py [--dry-run]\n'))
        self.assertEqual(self.calls(), [])


class SampleTest(unittest.TestCase):
    def parsed(self, **kw):
        return alerts.parse_metrics(metrics_text(**kw))

    def test_health_states(self):
        self.assertEqual(alerts.sample('serving', None, True), {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 1})
        self.assertEqual(alerts.sample('relay_redundancy_missing', None, True),
                         {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 0})
        for state in ('serving', 'relay_redundancy_missing'):
            self.assertEqual(alerts.sample(state, None, False), {'ProbeHeartbeat': 1, 'ControlServing': 1})
        for state in ('control_unavailable', 'intentionally_idle', None):
            self.assertEqual(alerts.sample(state, None, True), {'ProbeHeartbeat': 1, 'ControlServing': 0})

    def test_unknown_pool_is_not_zero_workers(self):
        metrics = self.parsed()
        self.assertEqual(alerts.sample('serving', metrics, True)['PlaceableWorkers'], 2)
        self.assertEqual(alerts.sample('control_unavailable', {**metrics, alerts.READY_WORKERS: 0}, True)['PlaceableWorkers'], 0)
        for unknown in ({alerts.POOL_STALE: 1}, {alerts.POOL_STALE: None}, {alerts.READY_WORKERS: None}):
            values = {k: v for k, v in {**metrics, **unknown}.items() if v is not None}
            self.assertNotIn('PlaceableWorkers', alerts.sample('serving', values, True))

    def test_store_lease_unknown_is_never_healthy(self):
        metrics = self.parsed()
        self.assertEqual(alerts.sample('serving', metrics, True)['StoreLeaseHealthy'], 1)
        self.assertEqual(alerts.sample('serving', {**metrics, alerts.STORE_LEASE: 0}, True)['StoreLeaseHealthy'], 0)
        del metrics[alerts.STORE_LEASE]
        self.assertNotIn('StoreLeaseHealthy', alerts.sample('serving', metrics, True))
        self.assertNotIn('StoreLeaseHealthy', alerts.sample(None, None, True))

    def test_relevant_samples_must_be_well_formed(self):
        lease = 'relais_control_store_lease_healthy 1\n'
        bad = {'duplicate': metrics_text(extra='relais_control_store_lease_healthy 0\n'),
               'conflicting duplicate ending healthy': metrics_text().replace(lease, 'relais_control_store_lease_healthy 0\n' + lease),
               'trailing garbage': metrics_text().replace(lease, 'relais_control_store_lease_healthy 1 garbage\n'),
               'fractional workers': metrics_text().replace('{state="ready"} 2', '{state="ready"} 1.5'),
               'negative count': metrics_text(failed=-1),
               'fractional count': metrics_text(failed=1.5),
               'not a flag': metrics_text().replace(lease, 'relais_control_store_lease_healthy 0.5\n'),
               'not a number': metrics_text().replace(lease, 'relais_control_store_lease_healthy NaN\n'),
               'infinite': metrics_text(failed='+Inf'),
               'no start': metrics_text(start=0),
               'empty labels duplicate': metrics_text().replace(lease, 'relais_control_store_lease_healthy{} 0\n' + lease),
               'indented duplicate': metrics_text().replace(lease, lease + '  relais_control_store_lease_healthy 0\n')}
        for name, text in bad.items():
            with self.subTest(name):
                self.assertIsNone(alerts.parse_metrics(text))

    def test_other_families_are_not_parsed(self):
        text = metrics_text(extra='relais_bad NaN\nrelais_other{x="a b} c"} 1 2 3\nrelais_control_pool_workers{state="ready"} junk\n')
        self.assertIsNone(alerts.parse_metrics(text), 'a relevant family is still checked')
        parsed = alerts.parse_metrics(metrics_text(extra='relais_bad NaN\nrelais_other{x="a b} c"} 1 2 3\n'))
        self.assertEqual(parsed[alerts.READY_WORKERS], 2)
        self.assertNotIn('relais_bad', parsed)
        self.assertEqual(alerts.parse_metrics(metrics_text().replace(
            'relais_control_store_lease_healthy 1', 'relais_control_store_lease_healthy 1 1797600000000'))[alerts.STORE_LEASE], 1)

    def test_corrupt_state_is_no_history(self):
        good = {'start': OLD_START, 'at': OLD_START + 90, 'since': OLD_START, FAILURES: 3, SUCCESSES: 1, 'minutes': [[28333333, 1, 0]]}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'counters.json'
            path.write_text(json.dumps(good))
            self.assertEqual(alerts.load_history(path), good)
            bad = [{**good, **change} for change in (
                {'extra': 1}, {FAILURES: True}, {FAILURES: -1}, {FAILURES: 1.5}, {FAILURES: '1'}, {FAILURES: float('inf')},
                {'start': 'x'}, {'at': float('nan')}, {'since': 0}, {'since': None}, {'minutes': None}, {'minutes': [[1, 2]]},
                {'minutes': [[1, 2, -1]]}, {'minutes': [7]}, {'minutes': good['minutes'] * (alerts.KEPT + 1)},
                {'minutes': [[10 ** 350, 1, 0]]})]
            for text in ('', 'not json', '[]', '{}', '7', *map(json.dumps, bad)):
                with self.subTest(text):
                    path.write_text(text)
                    self.assertIsNone(alerts.load_history(path))
            self.assertIsNone(alerts.load_history(Path(tmp) / 'absent.json'))


class SetupCountTest(unittest.TestCase):
    """The rolling count over a simulated clock."""

    def setUp(self):
        self.now, self.start, self.total, self.history = OLD_START + 7200.0, OLD_START, [0, 0], None
        self.tick()
        for _ in range(15):
            self.now += 60
            self.tick()

    def tick(self, failed=0, answered=0):
        self.total = [self.total[0] + failed, self.total[1] + answered]
        current = {'start': self.start, FAILURES: self.total[0], SUCCESSES: self.total[1]}
        self.history = alerts.observe(self.history, current, self.now)
        self.assertLessEqual(len(self.history['minutes']), alerts.KEPT)
        return alerts.setup_gauges(self.history, True, self.now)

    def later(self, seconds, **counts):
        self.now += seconds
        return self.tick(**counts)

    def test_window_covers_fifteen_minutes_at_every_second(self):
        # Five failures 15 minutes apart at most are in two samples or more.
        for second in range(0, 60, 7):
            for spread in (0, 60, 840, 899):
                with self.subTest(second=second, spread=spread):
                    self.setUp()
                    self.later(60 + second, failed=4)
                    due = self.now + spread
                    while self.now + 60 < due:
                        self.later(60)
                    self.assertEqual(self.later(due - self.now, failed=1)[FAILURES], 5)
                    self.assertEqual(self.later(60)[FAILURES], 5)

    def test_window_is_fifteen_to_seventeen_minutes(self):
        self.assertEqual(self.later(60, failed=2, answered=1), {KNOWN: 1, FAILURES: 2, SUCCESSES: 1})
        for minute in range(1, 17):
            self.assertEqual(self.later(60)[FAILURES], 2, minute)
        self.assertEqual(self.later(60), {KNOWN: 1, FAILURES: 0, SUCCESSES: 0})

    def test_first_observation_becomes_complete_after_the_window(self):
        self.history = None
        self.assertEqual(self.tick(), {KNOWN: 0})
        for _ in range(14):
            self.assertEqual(self.later(60), {KNOWN: 0})
        self.assertEqual(self.later(60), {KNOWN: 1, FAILURES: 0, SUCCESSES: 0})

    def test_a_short_scrape_gap_keeps_its_failures(self):
        self.assertEqual(self.later(240, failed=5), {KNOWN: 1, FAILURES: 5, SUCCESSES: 0})
        self.assertEqual(self.later(780, failed=1)[FAILURES], 6)
        self.assertEqual(self.later(240)[FAILURES], 1)

    def test_a_gap_longer_than_the_window_is_unknown_not_zero(self):
        self.assertEqual(self.later(901, failed=9), {KNOWN: 0})
        self.assertEqual(self.later(60, failed=4), {KNOWN: 0}, 'four known failures prove nothing')
        self.assertEqual(self.later(60, failed=1), {KNOWN: 0, FAILURES: 5}, 'five do')

    def test_unreadable_control_is_unknown_and_known_failures_still_count(self):
        self.later(60, failed=4)
        self.assertEqual(alerts.setup_gauges(self.history, False, self.now + 60), {KNOWN: 0})
        self.later(60, failed=1)
        self.assertEqual(alerts.setup_gauges(self.history, False, self.now + 60), {KNOWN: 0, FAILURES: 5})
        self.assertEqual(alerts.setup_gauges(self.history, False, self.now + 1200), {KNOWN: 0}, 'old failures expire')

    def test_control_restart_keeps_old_failures_and_marks_the_gap(self):
        self.later(60, failed=3, answered=10)
        # Both counters restart, and the new totals can be higher than the old.
        self.start, self.total = self.now + 30, [0, 0]
        self.assertEqual(self.later(60, failed=1, answered=11), {KNOWN: 0})
        self.assertEqual(self.later(60, failed=1), {KNOWN: 0, FAILURES: 5})
        for _ in range(13):
            self.assertEqual(self.later(60), {KNOWN: 0, FAILURES: 5})
        self.assertEqual(self.later(60), {KNOWN: 1, FAILURES: 5, SUCCESSES: 21}, 'complete 15 minutes after the restart')
        self.assertEqual(self.later(60), {KNOWN: 1, FAILURES: 2, SUCCESSES: 11})

    def test_clock_step_back_keeps_counts_but_not_coverage(self):
        self.later(60, failed=5)
        self.assertEqual(self.later(-3600), {KNOWN: 0, FAILURES: 5})
        self.assertEqual(self.later(900), {KNOWN: 1, FAILURES: 5, SUCCESSES: 0})
        self.assertEqual(self.later(120), {KNOWN: 1, FAILURES: 0, SUCCESSES: 0})

    def test_a_decrease_without_a_restart_is_unknown(self):
        self.later(60, failed=3)
        self.total[0] -= 2
        self.assertEqual(self.later(60), {KNOWN: 0})


class RefusalTest(unittest.TestCase):
    """The refusal period, minute by minute."""

    # One mark per minute, from minute 0. R: a call was refused. P: a call was
    # placed. B: both. .: neither. Lower case or a comma: the scrape was lost.
    # Before a minute, |: control restarted. >: the clock steps 13 minutes
    # forward. <: it steps an hour back.
    # Then: the first minute that shows 15 or more, and the last number shown.
    SEQUENCES = {
        'refused every minute': ('R' * 16, 15, 15),
        'one minute less': ('R' * 15, None, 14),
        'full with churn': ('B' * 16, 15, 15),
        'every 5 minutes, ended calls replaced between': ('RP...' * 3 + 'R', 15, 15),
        'every 5 minutes, one call placed in the same minute': ('B....' * 3 + 'B', 15, 15),
        'every 6 minutes, calls placed between: the documented limit': ('RP....' * 6, None, 0),
        'every 8 minutes, nobody gets in': ('R.......' * 2 + 'R', 16, 16),
        'every 15 minutes, nobody gets in': ('R' + '.' * 14 + 'R', 15, 15),
        'every 16 minutes, nobody gets in': ('R' + '.' * 15 + 'R', None, 0),
        'room for 5 minutes': ('RRR' + 'P' * 5, None, 2),
        'room for 6 minutes': ('RRR' + 'P' * 6, None, 0),
        'nobody called for 15 minutes': ('RRR' + '.' * 15, None, 2),
        'nobody called for 16 minutes': ('RRR' + '.' * 16, None, 0),
        'recovery seen before a drain': ('RRRR........PRRRR', None, 3),
        'recovery in a lost scrape before a drain': ('RRRR........pRRRR', None, 3),
        'forward clock step in a burst': ('RR>R', None, 3),
        'the end of a burst and the recovery in lost scrapes': ('RRr' + 'p' * 12 + 'P', None, 3),
        'backward clock step': ('RRRRR<RR', None, 5),
        'control restarts': ('RRRRR|.R', None, 6),
        'control restarts and its counters match the old ones': ('R.......|R.......R', 16, 16),
    }

    def play(self, sequence, interval):
        """Return the number each minute shows, None for a lost scrape."""
        now, start, refused, placed, shown = 1.8e9, OLD_START, 0, 0, []
        state = alerts.observe_refusals(None, {alerts.REFUSED: 0, alerts.PLACED: 0, alerts.START: start}, now)
        for mark in sequence:
            if mark == '|':
                start, refused, placed = start + 1, 0, 0
            elif mark in '<>':
                now += {'<': -3600, '>': 780}[mark]
            else:
                now += interval
                refused, placed = refused + (mark in 'RrB'), placed + (mark in 'PpB')
                if mark in 'rp,':
                    shown.append(None)
                    continue
                previous, metrics = state, {alerts.REFUSED: refused, alerts.PLACED: placed, alerts.START: start}
                state = alerts.observe_refusals(previous, metrics, now)
                shown.append(alerts.refusal_gauge(previous, state)[REFUSAL_MINUTES])
        return shown

    def test_sequences(self):
        for name, (sequence, fires, last) in self.SEQUENCES.items():
            for interval in (59, 60, 61):  # the timer is a second off at most
                with self.subTest(name, interval=interval):
                    shown = self.play(sequence, interval)
                    fired = [minute for minute, value in enumerate(shown) if value is not None and value >= 15]
                    self.assertEqual((fired[0] if fired else None, shown[-1]), (fires, last), shown)

    def test_first_scrape_and_a_release_without_a_start_time(self):
        first = alerts.observe_refusals(None, {alerts.REFUSED: 40, alerts.PLACED: 900}, 1.8e9)
        self.assertEqual((alerts.refusal_gauge(None, first), first['active']), ({}, 0), 'old refusals have no known time')
        restarted = alerts.observe_refusals(first, {alerts.REFUSED: 1, alerts.PLACED: 0}, 1.8e9 + 60)
        self.assertEqual(restarted['active'], 1, 'a lower counter restarted')

    def test_missing_counters_are_unknown(self):
        for metrics in (None, {alerts.REFUSED: 1}, {alerts.PLACED: 1}):
            self.assertIsNone(alerts.observe_refusals(None, metrics, 1.8e9))

    def test_corrupt_state_is_no_period(self):
        good = {'at': 9, 'start': OLD_START + .5, 'refused': 4, 'placed': 99, 'active': 1, 'since_first': 2, 'since_last': 1, 'room': 1}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'refusals.json'
            self.assertIsNone(alerts.load_refusals(path))
            path.write_text(json.dumps(good))
            self.assertEqual(alerts.load_refusals(path), good)
            bad = [{**good, **change} for change in (
                {'extra': 1}, {'since_first': None}, {'since_last': -1}, {'refused': 1.5}, {'placed': 10 ** 350},
                {'start': 'x'}, {'start': float('nan')})]
            for text in ('', '[]', '7', *map(json.dumps, bad)):
                with self.subTest(text[:80]):
                    path.write_text(text)
                    self.assertIsNone(alerts.load_refusals(path))


class UnitTest(unittest.TestCase):
    def unit(self, name):
        unit = ConfigParser(interpolation=None, strict=False)
        unit.optionxform = str
        unit.read_string((ROOT / 'units' / name).read_text())
        return unit

    def test_probe_unit_is_isolated_and_bounded(self):
        service = self.unit('relais-alerts.service')['Service']
        expected = {'Type': 'oneshot', 'DynamicUser': 'yes', 'ExecStart': '/usr/bin/python3 -I /opt/relais/boot/alerts.py',
                    'EnvironmentFile': '/etc/relais/node.env', 'StateDirectory': 'relais-alerts', 'TimeoutStartSec': '50s',
                    'NoNewPrivileges': 'yes', 'ProtectSystem': 'strict', 'ProtectHome': 'yes', 'CapabilityBoundingSet': '',
                    'UMask': '0077'}
        for key, value in expected.items():
            self.assertEqual(service.get(key), value, key)
        self.assertNotIn('Restart', service, 'a timer runs the probe; a failure waits for the next tick')
        self.assertGreater(int(service['TimeoutStartSec'].rstrip('s')), alerts.PUBLISH_TIMEOUT + 2 * alerts.HTTP_TIMEOUT)

    def test_timer_runs_once_a_minute(self):
        timer = self.unit('relais-alerts.timer')
        self.assertEqual(timer['Timer']['OnCalendar'], '*-*-* *:*:30')
        self.assertEqual(timer['Install']['WantedBy'], 'timers.target')

    def test_probe_is_installed_only_on_a_control_host_with_alarms_on(self):
        # Run the real loader: every host gets the common boot files. Only the
        # control host keeps the probe, and its units need alarms on.
        files = {'/opt/relais/boot/alerts.py': {'content': '# probe\n', 'mode': '000755'},
                 '/opt/relais/boot/run.sh': {'content': '# run\n', 'mode': '000755'},
                 '/etc/systemd/system/relais-alerts.service': {'content': '# unit\n', 'mode': '000644'},
                 '/etc/systemd/system/relais-alerts.timer': {'content': '# unit\n', 'mode': '000644'}}
        roles = (['control'], ['relay'], ['worker'], ['signal'], ['relay', 'worker', 'control', 'signal'])
        for components, flag in ((c, f) for c in roles for f in ('true', 'false', None)):
            with self.subTest(components=components, alerts=flag), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / 'etc/relais').mkdir(parents=True)
                (root / 'etc/relais/common.json').write_text(json.dumps({'RelaisFiles': files}))
                node = {'components': components, **({'alerts': flag} if flag else {})}
                host = {'/etc/relais/node.json': {'content': json.dumps(node), 'mode': '000600'},
                        '/etc/relais/node.env': {'content': 'CONTROL_PRIVATE=10.42.0.10\n', 'mode': '000600'}}
                (root / 'etc/relais/host.json').write_text(json.dumps({'RelaisFiles': host}))
                subprocess.run([sys.executable, '-I', '-B', str(ROOT / 'boot/load.py'), str(root)], check=True, timeout=30)
                self.assertTrue((root / 'opt/relais/boot/run.sh').exists())
                self.assertEqual((root / 'opt/relais/boot/alerts.py').exists(), 'control' in components)
                installed = {p.name for p in (root / 'etc/systemd/system').glob('*')}
                self.assertEqual(installed, {'relais-alerts.service', 'relais-alerts.timer'}
                                 if 'control' in components and flag == 'true' else set())


if __name__ == '__main__':
    unittest.main(verbosity=2)
