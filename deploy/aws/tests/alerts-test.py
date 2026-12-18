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
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
PROBE = ROOT / 'boot/alerts.py'
spec = importlib.util.spec_from_file_location('alerts', PROBE)
alerts = importlib.util.module_from_spec(spec)
spec.loader.exec_module(alerts)

CALL_ID = 'c0ffee00-call-id'
METRICS = f'''# HELP relais_control_calls_total Successfully created calls.
# TYPE relais_control_calls_total counter
relais_control_calls_total 7
relais_control_call_errors_total 2
relais_control_pool_sample_stale 0
relais_control_pool_workers{{state="draining"}} 0
relais_control_pool_workers{{state="ready"}} 2
relais_control_store_lease_healthy 1
relais_test_private_labels{{address="10.42.0.10:24780",call="{CALL_ID}"}} 1
'''
ALLOWED = {'ProbeHeartbeat', 'ControlServing', 'RelayRedundancy', 'PlaceableWorkers',
           'StoreLeaseHealthy', 'CallSetupFailures', 'CallSetupSuccesses'}
FAKE_AWS = '''#!{python}
import json, os, sys, time
time.sleep(float(os.environ.get('FAKE_AWS_SLEEP', '0')))
with open(os.environ['FAKE_AWS_OUT'], 'a') as out:
    out.write(json.dumps(sys.argv[1:]) + '\\n')
sys.stderr.write('An error occurred (AccessDenied) arn:aws:iam::000000000000:role/x 10.42.10.20\\n')
sys.exit(int(os.environ.get('FAKE_AWS_EXIT', '0')))
'''


class Control:
    """A stand-in for control's private listener on loopback."""

    def __init__(self):
        self.health, self.metrics = b'{"state":"serving"}', METRICS.encode()
        owner = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                body = {'/private/health': owner.health, '/metrics': owner.metrics}.get(self.path)
                if body is None:
                    self.send_error(404)
                    return
                self.send_response(200)
                self.send_header('Content-Length', str(len(body)))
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
               'RELAIS_STACK': 'relais-test', 'AWS_REGION': 'us-east-1', 'STATE_DIRECTORY': str(self.state)}
        env.update(overrides)
        return {k: v for k, v in env.items() if v is not None}

    def probe(self, *args, **overrides):
        return subprocess.run([sys.executable, '-I', str(PROBE), *args], env=self.env(**overrides),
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

    def assert_numbers_only(self, text):
        self.assertIsNone(re.search(r'\b\d{1,3}(\.\d{1,3}){3}\b', text), 'an IP address left the host')
        for private in (CALL_ID, str(self.control.port), 'AccessDenied', 'arn:', '000000000000'):
            self.assertNotIn(private, text)

    def test_publishes_every_class_signal_as_numbers_only(self):
        first = self.probe()
        self.assertEqual((first.returncode, first.stdout, first.stderr), (0, '', ''))
        self.control.metrics = METRICS.replace('_total 7', '_total 9').replace('errors_total 2', 'errors_total 5').encode()
        second = self.probe()
        self.assertEqual((second.returncode, second.stderr), (0, ''))
        calls = self.calls()
        self.assertEqual(len(calls), 2)
        for argv in calls:
            self.assert_numbers_only(json.dumps(argv))
        self.assertEqual(self.published(calls[0]), {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 1,
                                                    'PlaceableWorkers': 2, 'StoreLeaseHealthy': 1})
        self.assertEqual(self.published(calls[1]), {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 1,
                                                    'PlaceableWorkers': 2, 'StoreLeaseHealthy': 1,
                                                    'CallSetupFailures': 3, 'CallSetupSuccesses': 2})
        self.assertEqual(set(json.loads((self.state / 'counters.json').read_text())),
                         {'relais_control_calls_total', 'relais_control_call_errors_total'})

    def test_dry_run_prints_the_payload_and_never_calls_aws(self):
        result = self.probe('--dry-run')
        self.assertEqual((result.returncode, result.stderr), (0, ''))
        payload = json.loads(result.stdout)
        self.assertEqual(payload['Namespace'], 'Relais')
        self.assertEqual({e['MetricName'] for e in payload['MetricData']},
                         {'ProbeHeartbeat', 'ControlServing', 'RelayRedundancy', 'PlaceableWorkers', 'StoreLeaseHealthy'})
        self.assertEqual(self.calls(), [])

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

    def test_publish_timeout_fails_open(self):
        env = self.env(FAKE_AWS_SLEEP='5')
        stderr = io.StringIO()
        with mock.patch.dict(os.environ, env, clear=True), mock.patch.object(alerts, 'PUBLISH_TIMEOUT', 0.5), \
                mock.patch.object(sys, 'stderr', stderr):
            alerts.publish('us-east-1', [])
        self.assertEqual(stderr.getvalue(), 'relais-alerts: publish timed out\n')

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
    def metrics(self, **values):
        base = {alerts.POOL_STALE: 0, alerts.READY_WORKERS: 2, alerts.STORE_LEASE: 1,
                'relais_control_calls_total': 4, 'relais_control_call_errors_total': 1}
        base.update(values)
        return {k: v for k, v in base.items() if v is not None}

    def test_health_states(self):
        self.assertEqual(alerts.sample('serving', None, None), {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 1})
        self.assertEqual(alerts.sample('relay_redundancy_missing', None, None),
                         {'ProbeHeartbeat': 1, 'ControlServing': 1, 'RelayRedundancy': 0})
        for state in ('control_unavailable', 'intentionally_idle', None):
            self.assertEqual(alerts.sample(state, None, None), {'ProbeHeartbeat': 1, 'ControlServing': 0})

    def test_unknown_pool_is_not_zero_workers(self):
        self.assertEqual(alerts.sample('serving', self.metrics(), None)['PlaceableWorkers'], 2)
        self.assertEqual(alerts.sample('control_unavailable', self.metrics(**{alerts.READY_WORKERS: 0}), None)['PlaceableWorkers'], 0)
        for unknown in ({alerts.POOL_STALE: 1}, {alerts.POOL_STALE: None}, {alerts.READY_WORKERS: None}):
            self.assertNotIn('PlaceableWorkers', alerts.sample('serving', self.metrics(**unknown), None))

    def test_store_lease_unknown_is_never_healthy(self):
        self.assertEqual(alerts.sample('serving', self.metrics(), None)['StoreLeaseHealthy'], 1)
        self.assertEqual(alerts.sample('serving', self.metrics(**{alerts.STORE_LEASE: 0}), None)['StoreLeaseHealthy'], 0)
        self.assertEqual(alerts.sample('serving', self.metrics(**{alerts.STORE_LEASE: 0.5}), None)['StoreLeaseHealthy'], 0)
        self.assertNotIn('StoreLeaseHealthy', alerts.sample('serving', self.metrics(**{alerts.STORE_LEASE: None}), None))
        self.assertNotIn('StoreLeaseHealthy', alerts.sample(None, None, None))

    def test_counter_deltas_survive_a_control_restart(self):
        previous = {'relais_control_calls_total': 10, 'relais_control_call_errors_total': 3}
        self.assertNotIn('CallSetupFailures', alerts.sample('serving', self.metrics(), None))
        values = alerts.sample('serving', self.metrics(**{'relais_control_calls_total': 12, 'relais_control_call_errors_total': 6}), previous)
        self.assertEqual((values['CallSetupSuccesses'], values['CallSetupFailures']), (2, 3))
        values = alerts.sample('serving', self.metrics(), previous)  # restarted: 4 and 1 since start
        self.assertEqual((values['CallSetupSuccesses'], values['CallSetupFailures']), (4, 1))

    def test_corrupt_state_gives_no_delta(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'counters.json'
            for text in ('', 'not json', '[]', '{"relais_control_calls_total": -1, "relais_control_call_errors_total": 0}',
                         '{"relais_control_calls_total": "1", "relais_control_call_errors_total": 0}'):
                path.write_text(text)
                self.assertIsNone(alerts.load_previous(path))
            self.assertIsNone(alerts.load_previous(Path(tmp) / 'absent.json'))

    def test_prometheus_text_parsing(self):
        with mock.patch.object(alerts, 'fetch', return_value=(METRICS + 'relais_bad NaN\nrelais_big 1e+06\n# junk 1\n').encode()):
            parsed = alerts.control_metrics('http://unused')
        self.assertEqual(parsed[alerts.READY_WORKERS], 2)
        self.assertEqual(parsed['relais_big'], 1e6)
        self.assertNotIn('relais_bad', parsed)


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

    def test_probe_is_not_installed_on_any_host_yet(self):
        # Template alarms, IAM and enabling the timer land together later.
        for script in ('load.py', 'install.sh'):
            self.assertNotIn('relais-alerts', (ROOT / 'boot' / script).read_text())


if __name__ == '__main__':
    unittest.main(verbosity=2)
