#!/usr/bin/env python3
"""Publish the default-alert numbers for this deployment to CloudWatch.

Runs once per timer tick on the control host. It reads control's private
health and metrics on this host and publishes numbers only, under one
dimension: the stack name. It never publishes addresses, names, call
identifiers, keys or text. It fails open: every failure is one log line and
exit status 0, and nothing here waits on or changes control.
"""
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys
import urllib.error
import urllib.request

NAMESPACE = 'Relais'
HTTP_TIMEOUT = 2
PUBLISH_TIMEOUT = 25
HEALTH_LIMIT = 128
METRICS_LIMIT = 1 << 20
STACK = re.compile(r'[A-Za-z][A-Za-z0-9-]{0,127}')
REGION = re.compile(r'[a-z]{2}(-[a-z]+)+-[0-9]+')
SAMPLE = re.compile(r'([A-Za-z_:][A-Za-z0-9_:]*(?:\{[^}]*\})?) (\S+)(?: \S+)?')
COUNTERS = {'CallSetupFailures': 'relais_control_call_errors_total',
            'CallSetupSuccesses': 'relais_control_calls_total'}
READY_WORKERS = 'relais_control_pool_workers{state="ready"}'
POOL_STALE = 'relais_control_pool_sample_stale'
STORE_LEASE = 'relais_control_store_lease_healthy'


def log(message):
    # Fixed text only: never an address, a URL, an exception or a tool's output.
    print('relais-alerts: ' + message, file=sys.stderr, flush=True)


def fetch(base, path, limit):
    try:
        with urllib.request.urlopen(base + path, timeout=HTTP_TIMEOUT) as response:
            body = response.read(limit + 1)
    except (OSError, ValueError):
        return None
    return body if len(body) <= limit else None


def health_state(base):
    """Return (state or None, whether control answered)."""
    body = fetch(base, '/private/health', HEALTH_LIMIT)
    if body is None:
        log('control unavailable')
        return None, False
    try:
        state = json.loads(body)['state']
    except (ValueError, KeyError, TypeError):
        state = None
    if not isinstance(state, str):
        log('control health unreadable')
        return None, True
    return state, True


def control_metrics(base):
    body = fetch(base, '/metrics', METRICS_LIMIT)
    if body is None:
        log('control metrics unavailable')
        return None
    values = {}
    for line in body.decode('utf-8', 'replace').splitlines():
        match = SAMPLE.fullmatch(line)
        if match is None:
            continue
        try:
            value = float(match.group(2))
        except ValueError:
            continue
        if math.isfinite(value):
            values[match.group(1)] = value
    return values


def load_previous(path):
    if path is None:
        return None
    try:
        data = json.loads(path.read_text())
    except (OSError, ValueError):
        return None
    if not isinstance(data, dict):
        return None
    counters = {name: data.get(name) for name in COUNTERS.values()}
    if not all(isinstance(value, (int, float)) and value >= 0 for value in counters.values()):
        return None
    return counters


def save_counters(path, metrics):
    if path is None:
        return
    counters = {name: metrics[name] for name in COUNTERS.values() if name in metrics}
    if len(counters) != len(COUNTERS):
        return
    try:
        partial = path.with_suffix('.tmp')
        partial.write_text(json.dumps(counters))
        os.replace(partial, path)
    except OSError:
        log('counter state not saved')


def sample(state, metrics, previous):
    """Return metric name -> number; an unknown value is left out."""
    values = {'ProbeHeartbeat': 1}
    values['ControlServing'] = 1 if state in ('serving', 'relay_redundancy_missing') else 0
    if state == 'serving':
        values['RelayRedundancy'] = 1
    elif state == 'relay_redundancy_missing':
        values['RelayRedundancy'] = 0
    if metrics is None:
        return values
    # A stale or missing pool observation is unknown, not zero workers.
    if metrics.get(POOL_STALE) == 0 and READY_WORKERS in metrics:
        values['PlaceableWorkers'] = metrics[READY_WORKERS]
    # Releases without the gauge report nothing: unknown is never healthy.
    if STORE_LEASE in metrics:
        values['StoreLeaseHealthy'] = 1 if metrics[STORE_LEASE] == 1 else 0
    if previous is not None:
        for metric, counter in COUNTERS.items():
            if counter in metrics:
                now, before = metrics[counter], previous[counter]
                # A smaller value means control restarted: count from zero.
                values[metric] = now - before if now >= before else now
    return values


def metric_data(stack, values):
    return [{'MetricName': name, 'Dimensions': [{'Name': 'Stack', 'Value': stack}],
             'Value': float(value), 'Unit': 'Count'} for name, value in sorted(values.items())]


def publish(region, data):
    command = ['aws', 'cloudwatch', 'put-metric-data', '--region', region, '--namespace', NAMESPACE,
               '--metric-data', json.dumps(data), '--cli-connect-timeout', '5', '--cli-read-timeout', '10',
               '--no-cli-pager', '--no-cli-auto-prompt']
    try:
        result = subprocess.run(command, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL, timeout=PUBLISH_TIMEOUT, check=False)
    except subprocess.TimeoutExpired:
        log('publish timed out')
        return
    except OSError:
        log('publish command unavailable')
        return
    if result.returncode != 0:
        log('publish failed: exit status ' + str(result.returncode))


def settings(environ):
    """Return (control base URL, stack, region) or None; logs the first problem."""
    try:
        address = ipaddress.IPv4Address(environ.get('CONTROL_PRIVATE', ''))
        port = int(environ.get('CONTROL_HTTP_PORT', '24710'))
    except ValueError:
        log('control address not configured')
        return None
    if not 0 < port < 65536:
        log('control address not configured')
        return None
    stack, region = environ.get('RELAIS_STACK', ''), environ.get('AWS_REGION', '')
    if not STACK.fullmatch(stack):
        log('stack name not configured')
        return None
    if not REGION.fullmatch(region):
        log('region not configured')
        return None
    return 'http://' + str(address) + ':' + str(port), stack, region


def run(argv, environ):
    dry_run = argv == ['--dry-run']
    if argv and not dry_run:
        log('usage: alerts.py [--dry-run]')
        return
    config = settings(environ)
    if config is None:
        return
    base, stack, region = config
    state_dir = environ.get('STATE_DIRECTORY', '')
    path = Path(state_dir) / 'counters.json' if state_dir else None
    state, answered = health_state(base)
    # One log line per failure: an unreachable control is not asked twice.
    metrics = control_metrics(base) if answered else None
    values = sample(state, metrics, load_previous(path))
    if metrics is not None:
        save_counters(path, metrics)
    data = metric_data(stack, values)
    if dry_run:
        print(json.dumps({'Namespace': NAMESPACE, 'MetricData': data}, sort_keys=True))
        return
    publish(region, data)


def main(argv, environ):
    try:
        run(argv, environ)
    except Exception:  # noqa: BLE001 - fail open; the next tick tries again
        log('probe failed')


if __name__ == '__main__':
    main(sys.argv[1:], os.environ)
    sys.exit(0)
