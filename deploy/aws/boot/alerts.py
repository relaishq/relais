#!/usr/bin/env python3
"""Publish the default-alert numbers for this deployment to CloudWatch.

Runs once per timer tick on the control host. It reads control's private
health and metrics on this host and publishes numbers only, under one
dimension: the stack name. It never publishes addresses, names, call
identifiers, keys or text. It fails open: every failure is one log line and
exit status 0, and nothing here waits on or changes control.

Call setup counts are deltas against a baseline in STATE_DIRECTORY. The new
baseline is written before publishing, and the old one is put back when the
publication fails or times out, so those counts are sent again later. A dry
run never writes the baseline.
"""
import http.client
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import urllib.request

NAMESPACE = 'Relais'
HTTP_TIMEOUT = 2
PUBLISH_TIMEOUT = 25
HEALTH_LIMIT = 128
METRICS_LIMIT = 1 << 20
STACK = re.compile(r'[A-Za-z][A-Za-z0-9-]{0,127}')
REGION = re.compile(r'[a-z]{2}(-[a-z]+)+-[0-9]+')
NAME = re.compile(r'[A-Za-z_:][A-Za-z0-9_:]*')
SAMPLE = re.compile(r'([A-Za-z_:][A-Za-z0-9_:]*(?:\{[^}]*\})?) (\S+)(?: -?[0-9]+)?')
SETUPS = 'relais_control_call_setups_total'
COUNTERS = {'CallSetupFailures': SETUPS + '{outcome="failed"}',
            'CallSetupSuccesses': SETUPS + '{outcome="answered"}'}
START = 'relais_control_start_time_seconds'
READY_WORKERS = 'relais_control_pool_workers{state="ready"}'
POOL_STALE = 'relais_control_pool_sample_stale'
STORE_LEASE = 'relais_control_store_lease_healthy'
# Only these families are read; a malformed or repeated sample of one of them
# makes the whole scrape unknown. Other families are not parsed.
FAMILIES = {SETUPS, START, 'relais_control_pool_workers', POOL_STALE, STORE_LEASE}
# Counts older than this are not published: an alarm window must not receive
# failures that accumulated while the probe could not publish.
MAX_GAP = 180


def log(message):
    # Fixed text only: never an address, a URL, an exception or a tool's output.
    print('relais-alerts: ' + message, file=sys.stderr, flush=True)


def fetch(base, path, limit):
    """Return the complete body, or None for any transport or size problem."""
    try:
        with urllib.request.urlopen(base + path, timeout=HTTP_TIMEOUT) as response:
            body = response.read(limit + 1)
            length = response.headers.get('Content-Length')
    except (OSError, ValueError, http.client.HTTPException):
        return None
    if len(body) > limit:
        return None
    # A body cut short of its declared length is not a response.
    if length is not None and (not length.isdigit() or int(length) != len(body)):
        return None
    return body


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


def whole(value):
    """A count: a finite, nonnegative whole number that is not a boolean."""
    return (isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)
            and value >= 0 and value == int(value))


def flag(value):
    return value in (0, 1)


# Each value read must be in its domain, or the scrape is unknown.
DOMAINS = {COUNTERS['CallSetupFailures']: whole, COUNTERS['CallSetupSuccesses']: whole,
           START: lambda v: math.isfinite(v) and v > 0, READY_WORKERS: whole,
           POOL_STALE: flag, STORE_LEASE: flag}


def parse_metrics(text):
    """Return the samples of FAMILIES, or None if any of them is malformed."""
    values = {}
    for line in text.splitlines():
        line = line.strip()
        name = NAME.match(line)
        if line.startswith('#') or name is None or name.group(0) not in FAMILIES:
            continue
        match = SAMPLE.fullmatch(line)
        if match is None:
            return None
        key = match.group(1).removesuffix('{}')  # `name{}` is the same sample as `name`
        if key in values:
            return None
        try:
            value = float(match.group(2))
        except ValueError:
            return None
        if key in DOMAINS and not DOMAINS[key](value):
            return None
        values[key] = value
    return values


def control_metrics(base):
    body = fetch(base, '/metrics', METRICS_LIMIT)
    if body is None:
        log('control metrics unavailable')
        return None
    values = parse_metrics(body.decode('utf-8', 'replace'))
    if values is None:
        log('control metrics unreadable')
    return values


def scrape_counters(metrics):
    """Return the baseline from one complete scrape, or None."""
    if metrics is None or START not in metrics or not all(c in metrics for c in COUNTERS.values()):
        return None
    return {'start': metrics[START], **{metric: int(metrics[c]) for metric, c in COUNTERS.items()}}


def load_baseline(path):
    try:
        data = json.loads(path.read_text())
    except (OSError, ValueError):
        return None
    if not isinstance(data, dict) or set(data) != {'start', 'at', *COUNTERS}:
        return None
    for key in ('start', 'at'):
        value = data[key]
        if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value) or value <= 0:
            return None
    if not all(whole(data[metric]) for metric in COUNTERS):
        return None
    return data


def save_baseline(path, baseline):
    """Replace the baseline atomically, or remove it for None; True on success."""
    try:
        if baseline is None:
            path.unlink(missing_ok=True)
            return True
        partial = path.with_suffix('.tmp')
        partial.write_text(json.dumps(baseline))
        os.replace(partial, path)
        return True
    except OSError:
        log('counter state not saved')
        return False


def setup_counts(current, previous, now):
    """Return the setup counts to publish now, both or neither."""
    if current is None:
        return {}
    if previous is not None and previous['start'] == current['start']:
        if 0 <= now - previous['at'] <= MAX_GAP and all(current[m] >= previous[m] for m in COUNTERS):
            return {m: current[m] - previous[m] for m in COUNTERS}
        return {}  # a long gap or a clock step: start a new baseline
    # No baseline for this process, which started recently: everything it
    # counted is recent. This also covers a restart, which resets both counters.
    if 0 <= now - current['start'] <= MAX_GAP:
        return {m: current[m] for m in COUNTERS}
    return {}


def sample(state, metrics, relay_pair):
    """Return metric name -> number; an unknown value is left out."""
    values = {'ProbeHeartbeat': 1}
    values['ControlServing'] = 1 if state in ('serving', 'relay_redundancy_missing') else 0
    # Control checks redundancy only with two relays; one relay has none.
    if relay_pair and state == 'serving':
        values['RelayRedundancy'] = 1
    elif relay_pair and state == 'relay_redundancy_missing':
        values['RelayRedundancy'] = 0
    if metrics is None:
        return values
    # A stale or missing pool observation is unknown, not zero workers.
    if metrics.get(POOL_STALE) == 0 and READY_WORKERS in metrics:
        values['PlaceableWorkers'] = metrics[READY_WORKERS]
    # Releases without the gauge report nothing: unknown is never healthy.
    if STORE_LEASE in metrics:
        values['StoreLeaseHealthy'] = metrics[STORE_LEASE]
    return values


def metric_data(stack, values):
    return [{'MetricName': name, 'Dimensions': [{'Name': 'Stack', 'Value': stack}],
             'Value': float(value), 'Unit': 'Count'} for name, value in sorted(values.items())]


def publish(region, data):
    """Return True only when CloudWatch accepted the data."""
    command = ['aws', 'cloudwatch', 'put-metric-data', '--region', region, '--namespace', NAMESPACE,
               '--metric-data', json.dumps(data), '--cli-connect-timeout', '5', '--cli-read-timeout', '10',
               '--no-cli-pager', '--no-cli-auto-prompt']
    try:
        result = subprocess.run(command, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL, timeout=PUBLISH_TIMEOUT, check=False)
    except subprocess.TimeoutExpired:
        log('publish timed out')
        return False
    except OSError:
        log('publish command unavailable')
        return False
    if result.returncode != 0:
        log('publish failed: exit status ' + str(result.returncode))
        return False
    return True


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
    values = sample(state, metrics, bool(environ.get('RELAY_TWO_PRIVATE')))
    now = time.time()
    current = scrape_counters(metrics)
    previous = load_baseline(path) if path is not None else None
    counts = setup_counts(current, previous, now) if path is not None else {}
    # Write the new baseline before publishing. If that write fails, skip the
    # counts: a stale baseline after a delivered publication would send them
    # twice, and a skipped delta is the smaller error for this alarm.
    if not dry_run and current is not None and path is not None:
        if not save_baseline(path, {**current, 'at': now}):
            counts = {}
    values.update(counts)
    data = metric_data(stack, values)
    if dry_run:
        print(json.dumps({'Namespace': NAMESPACE, 'MetricData': data}, sort_keys=True))
        return
    if not publish(region, data) and counts:
        save_baseline(path, previous)  # undelivered: count these again next run


def main(argv, environ):
    try:
        run(argv, environ)
    except Exception:  # noqa: BLE001 - fail open; the next tick tries again
        log('probe failed')


if __name__ == '__main__':
    main(sys.argv[1:], os.environ)
    sys.exit(0)
