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


def metrics_text(failed=2, answered=7, start=OLD_START, extra=''):
    return f"""# HELP relais_control_call_setups_total Public call setups by final result.
# TYPE relais_control_call_setups_total counter
relais_control_call_setups_total{{outcome="answered"}} {answered}
relais_control_call_setups_total{{outcome="failed"}} {failed}
relais_control_calls_total 99
relais_control_pool_sample_stale 0
relais_control_pool_workers{{state="draining"}} 0
relais_control_pool_workers{{state="ready"}} 2
relais_control_start_time_seconds {start!r}
relais_control_store_lease_healthy 1
relais_test_private_labels{{address="10.42.0.10:24780",call="{CALL_ID}"}} 1
{extra}"""


ALLOWED = {'ProbeHeartbeat', 'ControlServing', 'RelayRedundancy', 'PlaceableWorkers',
           'StoreLeaseHealthy', 'CallSetupFailures', 'CallSetupSuccesses'}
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

    def baseline(self):
        return json.loads((self.state / 'counters.json').read_text())

    def assert_numbers_only(self, text):
        self.assertIsNone(re.search(r'\b\d{1,3}(\.\d{1,3}){3}\b', text), 'an IP address left the host')
        for private in (CALL_ID, str(self.control.port), 'AccessDenied', 'arn:', '000000000000'):
            self.assertNotIn(private, text)

    def test_publishes_every_class_signal_as_numbers_only(self):
        first = self.probe()
        self.assertEqual((first.returncode, first.stdout, first.stderr), (0, '', ''))
        self.control.metrics = metrics_text(failed=5, answered=9).encode()
        second = self.probe()
        self.assertEqual((second.returncode, second.stderr), (0, ''))
        calls = self.calls()
        self.assertEqual(len(calls), 2)
        for argv in calls:
            self.assert_numbers_only(json.dumps(argv))
        self.assertEqual(self.published(calls[0]), HEALTHY, 'no baseline yet and an old start: no counts')
        self.assertEqual(self.published(calls[1]), {**HEALTHY, 'CallSetupFailures': 3, 'CallSetupSuccesses': 2})
        # The baseline holds four numbers and nothing else.
        baseline = self.baseline()
        self.assertEqual(set(baseline), {'start', 'at', 'CallSetupFailures', 'CallSetupSuccesses'})
        self.assertEqual(baseline['start'], OLD_START)
        self.assertIsInstance(baseline['at'], float)
        self.assertEqual((baseline['CallSetupFailures'], baseline['CallSetupSuccesses']), (5, 9))

    def test_single_relay_deployment_publishes_no_redundancy(self):
        self.probe(RELAY_TWO_PRIVATE='')
        self.assertNotIn('RelayRedundancy', self.last())

    def test_failed_publication_keeps_the_baseline(self):
        self.probe()
        self.control.metrics = metrics_text(failed=5).encode()
        result = self.probe(FAKE_AWS_EXIT='255')
        self.assertEqual((result.returncode, result.stderr), (0, 'relais-alerts: publish failed: exit status 255\n'))
        self.assertEqual(self.last()['CallSetupFailures'], 3)
        self.probe()
        self.assertEqual(self.last()['CallSetupFailures'], 3, 'the failed delivery is sent again')
        self.probe()
        self.assertEqual(self.last()['CallSetupFailures'], 0)

    def test_timed_out_publication_keeps_the_baseline(self):
        self.probe()
        before = self.baseline()
        self.control.metrics = metrics_text(failed=4).encode()
        stderr = io.StringIO()
        with mock.patch.dict(os.environ, self.env(FAKE_AWS_SLEEP='5'), clear=True), \
                mock.patch.object(alerts, 'PUBLISH_TIMEOUT', 0.5), mock.patch.object(sys, 'stderr', stderr):
            alerts.main([], dict(os.environ))
        self.assertEqual(stderr.getvalue(), 'relais-alerts: publish timed out\n')
        self.assertEqual(self.baseline(), before, 'an ambiguous delivery is counted again: a duplicate is safe')
        self.probe()
        self.assertEqual(self.last()['CallSetupFailures'], 2)

    def test_dry_run_prints_the_payload_and_never_writes_state(self):
        result = self.probe('--dry-run')
        self.assertEqual((result.returncode, result.stderr), (0, ''))
        payload = json.loads(result.stdout)
        self.assertEqual(payload['Namespace'], 'Relais')
        self.assertEqual({e['MetricName'] for e in payload['MetricData']}, set(HEALTHY))
        self.assertEqual(self.calls(), [])
        self.assertFalse((self.state / 'counters.json').exists())
        self.probe()
        before = self.baseline()
        self.control.metrics = metrics_text(failed=6).encode()
        for _ in range(2):
            counts = {e['MetricName']: e['Value'] for e in json.loads(self.probe('--dry-run').stdout)['MetricData']}
            self.assertEqual(counts['CallSetupFailures'], 4)
        self.assertEqual(self.baseline(), before)
        self.probe()
        self.assertEqual(self.last()['CallSetupFailures'], 4, 'a dry run consumed nothing')

    def test_control_restart_resets_both_counts(self):
        # Codex's two cases as (failures, successes): (3,10)->(3,0) and (3,2)->(4,3).
        for before, after in (((3, 10), (3, 0)), ((3, 2), (4, 3))):
            with self.subTest(before=before):
                self.control.metrics = metrics_text(failed=before[0], answered=before[1]).encode()
                self.probe()
                self.control.metrics = metrics_text(failed=after[0], answered=after[1], start=time.time() - 5).encode()
                self.probe()
                last = self.last()
                self.assertEqual((last['CallSetupFailures'], last['CallSetupSuccesses']), after)

    def test_failed_state_write_never_sends_counts_twice(self):
        self.probe()
        self.control.metrics = metrics_text(failed=5).encode()
        self.state.chmod(0o500)
        try:
            result = self.probe()
        finally:
            self.state.chmod(0o700)
        self.assertEqual(result.stderr, 'relais-alerts: counter state not saved\n')
        self.assertFalse({'CallSetupFailures', 'CallSetupSuccesses'} & set(self.last()), 'skipped, not sent unrecorded')
        self.probe()
        self.assertEqual(self.last()['CallSetupFailures'], 3)
        self.probe()
        self.assertEqual(self.last()['CallSetupFailures'], 0, 'each failure is sent once')

    def test_long_gap_starts_a_new_baseline(self):
        self.probe()
        stale = {**self.baseline(), 'at': time.time() - 600}
        (self.state / 'counters.json').write_text(json.dumps(stale))
        self.control.metrics = metrics_text(failed=9).encode()
        self.probe()
        self.assertNotIn('CallSetupFailures', self.last())
        self.assertEqual(self.baseline()['CallSetupFailures'], 9)
        self.probe()
        self.assertEqual(self.last()['CallSetupFailures'], 0)

    def test_partial_scrape_publishes_neither_count(self):
        self.probe()
        before = self.baseline()
        self.control.metrics = metrics_text(failed=4).replace('outcome="answered"', 'outcome="other"').encode()
        self.probe()
        self.assertFalse({'CallSetupFailures', 'CallSetupSuccesses'} & set(self.last()))
        self.assertEqual(self.baseline(), before)
        self.control.metrics = metrics_text(failed=4).encode()
        self.probe()
        self.assertEqual(self.last()['CallSetupFailures'], 2, 'counted once')

    def test_truncated_health_is_control_unavailable(self):
        self.control.truncated.add('/private/health')
        result = self.probe()
        self.assertEqual(result.stderr, 'relais-alerts: control unavailable\n')
        self.assertEqual(self.last(), {'ProbeHeartbeat': 1, 'ControlServing': 0})

    def test_broken_metrics_keep_the_health_signals(self):
        for broken in ('truncated', 'chunk_cut'):
            with self.subTest(broken):
                getattr(self.control, broken).add('/metrics')
                result = self.probe()
                getattr(self.control, broken).discard('/metrics')
                self.assertEqual((result.returncode, result.stderr), (0, 'relais-alerts: control metrics unavailable\n'))
                self.assertEqual(self.last(), {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 1})

    def test_unreachable_control_still_beats_and_logs_one_line(self):
        self.control.close()
        result = self.probe()
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, 'relais-alerts: control unavailable\n')
        self.assertEqual(self.published(self.calls()[0]), {'ProbeHeartbeat': 1, 'ControlServing': 0})

    def test_publish_failure_is_one_fixed_line_without_tool_output(self):
        result = self.probe(FAKE_AWS_EXIT='255')
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, 'relais-alerts: publish failed: exit status 255\n')

    def test_missing_aws_cli_fails_open(self):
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

    def test_setup_counts(self):
        now = OLD_START + 1000
        base = {'start': OLD_START, 'at': now - 60, 'CallSetupFailures': 3, 'CallSetupSuccesses': 10}

        def current(failed, answered, start=OLD_START):
            return {'start': start, 'CallSetupFailures': failed, 'CallSetupSuccesses': answered}

        both = lambda failed, answered: {'CallSetupFailures': failed, 'CallSetupSuccesses': answered}
        self.assertEqual(alerts.setup_counts(current(5, 12), base, now), both(2, 2))
        self.assertEqual(alerts.setup_counts(current(3, 0, start=now - 5), base, now), both(3, 0))
        self.assertEqual(alerts.setup_counts(current(4, 3, start=now - 5), {**base, 'CallSetupSuccesses': 2}, now), both(4, 3))
        self.assertEqual(alerts.setup_counts(current(9, 12), {**base, 'at': now - 600}, now), {}, 'long gap')
        self.assertEqual(alerts.setup_counts(current(9, 12), {**base, 'at': now + 60}, now), {}, 'clock stepped back')
        young = {'start': 1000, 'at': 1090, 'CallSetupFailures': 2, 'CallSetupSuccesses': 0}
        self.assertEqual(alerts.setup_counts(current(2, 0, start=1000), young, 1080), {},
                         'clock stepped back on a young process: no fallback to its totals')
        self.assertEqual(alerts.setup_counts(current(2, 12), base, now), {}, 'a decrease without a restart')
        self.assertEqual(alerts.setup_counts(current(1, 2, start=now - 30), None, now), both(1, 2), 'first run after start')
        self.assertEqual(alerts.setup_counts(current(1, 2), None, now), {})
        self.assertEqual(alerts.setup_counts(None, base, now), {})

    def test_corrupt_state_gives_no_baseline(self):
        good = {'start': OLD_START, 'at': OLD_START + 10, 'CallSetupFailures': 3, 'CallSetupSuccesses': 1}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'counters.json'
            path.write_text(json.dumps(good))
            self.assertEqual(alerts.load_baseline(path), good)
            for text in ('', 'not json', '[]', '{}', json.dumps({**good, 'extra': 1}),
                         json.dumps({**good, 'CallSetupFailures': True}), json.dumps({**good, 'CallSetupFailures': -1}),
                         json.dumps({**good, 'CallSetupFailures': 1.5}), json.dumps({**good, 'CallSetupFailures': '1'}),
                         json.dumps({**good, 'CallSetupFailures': float('inf')}), json.dumps({**good, 'start': True}),
                         json.dumps({**good, 'at': float('nan')})):
                with self.subTest(text):
                    path.write_text(text)
                    self.assertIsNone(alerts.load_baseline(path))
            self.assertIsNone(alerts.load_baseline(Path(tmp) / 'absent.json'))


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

    def test_probe_units_are_not_installed_on_any_host_yet(self):
        # Template alarms, IAM and enabling the timer land together later.
        for script in ('load.py', 'install.sh'):
            self.assertNotIn('relais-alerts', (ROOT / 'boot' / script).read_text())

    def test_probe_script_is_written_only_on_the_control_host(self):
        # Run the real loader: every host gets the common boot files except
        # the probe, which only the control host keeps. No host gets its units.
        files = {'/opt/relais/boot/alerts.py': {'content': '# probe\n', 'mode': '000755'},
                 '/opt/relais/boot/run.sh': {'content': '# run\n', 'mode': '000755'},
                 '/etc/systemd/system/relais-alerts.service': {'content': '# unit\n', 'mode': '000644'},
                 '/etc/systemd/system/relais-alerts.timer': {'content': '# unit\n', 'mode': '000644'}}
        for components in (['control'], ['relay'], ['worker'], ['signal'], ['relay', 'worker', 'control', 'signal']):
            with self.subTest(components=components), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / 'etc/relais').mkdir(parents=True)
                (root / 'etc/relais/common.json').write_text(json.dumps({'RelaisFiles': files}))
                host = {'/etc/relais/node.json': {'content': json.dumps({'components': components}), 'mode': '000600'},
                        '/etc/relais/node.env': {'content': 'CONTROL_PRIVATE=10.42.0.10\n', 'mode': '000600'}}
                (root / 'etc/relais/host.json').write_text(json.dumps({'RelaisFiles': host}))
                subprocess.run([sys.executable, '-I', '-B', str(ROOT / 'boot/load.py'), str(root)], check=True, timeout=30)
                self.assertTrue((root / 'opt/relais/boot/run.sh').exists())
                self.assertEqual((root / 'opt/relais/boot/alerts.py').exists(), 'control' in components)
                self.assertFalse((root / 'etc/systemd/system').exists())


if __name__ == '__main__':
    unittest.main(verbosity=2)
