#!/usr/bin/env python3
"""Publish the default-alert numbers for this deployment to CloudWatch.

Runs once per timer tick on the control host. It reads control's private
health and metrics on this host and publishes numbers only, under one
dimension: the stack name. It never publishes addresses, names, call
identifiers, keys or text. It fails open: every failure is one log line and
exit status 0, and nothing here waits on or changes control.

Call setup counts are gauges: the failures and successes seen in the last 15
to 17 minutes. STATE_DIRECTORY holds control's last counters and one count per
minute, so a lost, refused or repeated publication changes no count. While
part of the window was not observed (control restarted, or could not be read),
CallSetupCountKnown is 0 and the counts are left out, never zero. Failures that
reach the alarm's threshold by themselves are still published. A dry run never
writes the state.

CapacityRefusalMinutes is how long control has been refusing new calls because
no worker had room: the time from the first refusal to the latest one, or 0
after calls found room again. STATE_DIRECTORY holds this too.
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
FAILURES, SUCCESSES = 'CallSetupFailures15m', 'CallSetupSuccesses15m'
COUNTERS = {FAILURES: SETUPS + '{outcome="failed"}', SUCCESSES: SETUPS + '{outcome="answered"}'}
START = 'relais_control_start_time_seconds'
READY_WORKERS = 'relais_control_pool_workers{state="ready"}'
POOL_STALE = 'relais_control_pool_sample_stale'
STORE_LEASE = 'relais_control_store_lease_healthy'
REFUSED = 'relais_control_refusals_total{reason="at_capacity"}'
PLACED = 'relais_control_calls_total'
# Only these families are read; a malformed or repeated sample of one of them
# makes the whole scrape unknown. Other families are not parsed.
FAMILIES = {SETUPS, START, 'relais_control_pool_workers', POOL_STALE, STORE_LEASE, 'relais_control_refusals_total', PLACED}
WINDOW = 15  # minutes
# 15 minutes can touch 16 clock minutes. One more keeps a count that reaches the
# threshold in at least two samples, so one lost publication does not hide it.
KEPT = WINDOW + 2
ALARM_FAILURES = 5  # CallSetupFailuresAlarm's threshold in preview.yaml
# Refusals are over when more than this many minutes passed without one: 5 if a
# call was placed since, because a busy full pool also places a call whenever one
# ends. Without a placed call nothing shows that there is room, so callers who
# try rarely still count as one period.
ROOM_FOUND, NOBODY_CALLED = 5, 15
# The most one scrape adds to a period, so that a clock step or lost scrapes
# cannot make a short burst look long.
MAX_STEP = 120  # seconds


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
DOMAINS = {COUNTERS[FAILURES]: whole, COUNTERS[SUCCESSES]: whole,
           REFUSED: whole, PLACED: whole, START: lambda v: math.isfinite(v) and v > 0, READY_WORKERS: whole,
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
    """Return control's start and counters from one complete scrape, or None."""
    if metrics is None or START not in metrics or not all(c in metrics for c in COUNTERS.values()):
        return None
    return {'start': metrics[START], **{metric: int(metrics[c]) for metric, c in COUNTERS.items()}}


def load_history(path):
    """Return the saved history, or None when it is absent or malformed."""
    try:
        data = json.loads(path.read_text())
        if set(data) != {'start', 'at', 'since', 'minutes', *COUNTERS} or len(data['minutes']) > KEPT:
            return None
        counts = [data[metric] for metric in COUNTERS]
        for minute, failed, answered in data['minutes']:
            counts += [minute, failed, answered]
        times = [data['start'], data['at'], data['since']]
        if not all(map(whole, counts)) or not all(math.isfinite(v) and v > 0 for v in times):
            return None
    except (OSError, ValueError, TypeError, OverflowError):
        return None
    return data


def save_history(path, history):
    """Replace the history atomically."""
    try:
        partial = path.with_suffix('.tmp')
        partial.write_text(json.dumps(history))
        os.replace(partial, path)
    except OSError:
        log('counter state not saved')


def observe(previous, current, now):
    """Return the history after one complete scrape.

    `since` is when unbroken observation began. A new count goes into the
    minute it was seen, so after a scrape gap it can stay in the window longer
    than 17 minutes, never shorter than 15.
    """
    span = WINDOW * 60
    same = previous is not None and previous['start'] == current['start']
    new, since = [0, 0], now
    if same and now - previous['at'] <= span and all(current[m] >= previous[m] for m in COUNTERS):
        new = [current[m] - previous[m] for m in COUNTERS]
        if now >= previous['at']:  # a clock that stepped back keeps the counts, not the coverage
            since = previous['since']
    elif not same and 0 <= now - current['start'] <= span:
        # A new control process: all it counted is recent. What the last one
        # counted after its last scrape is lost, so coverage starts again.
        new, since = [current[m] for m in COUNTERS], current['start']
    # Otherwise new counts cannot be placed in the window: coverage starts now.
    this = int(now // 60)
    minutes = {}
    for minute, failed, answered in [*(previous['minutes'] if previous else []), [this, *new]]:
        minute = min(minute, this)
        if minute > this - KEPT:
            old = minutes.get(minute, [0, 0])
            minutes[minute] = [old[0] + failed, old[1] + answered]
    return {**current, 'at': now, 'since': since, 'minutes': [[m, *c] for m, c in sorted(minutes.items())]}


def setup_gauges(history, scraped, now):
    """Return the 15-minute counts, and whether they are complete."""
    recent = [m for m in history['minutes'] if m[0] > int(now // 60) - KEPT] if history else []
    counts = {FAILURES: sum(m[1] for m in recent), SUCCESSES: sum(m[2] for m in recent)}
    if scraped and now - history['since'] >= WINDOW * 60:
        return {'CallSetupCountKnown': 1, **counts}
    # A part of the count is missing. The known part alone can prove the alarm;
    # below its threshold it proves nothing, and CloudWatch keeps the state.
    if counts[FAILURES] >= ALARM_FAILURES:
        return {'CallSetupCountKnown': 0, FAILURES: counts[FAILURES]}
    return {'CallSetupCountKnown': 0}


def load_refusals(path):
    """Return the saved refusal period, or None when it is absent or malformed."""
    keys = {'at', 'start', 'refused', 'placed', 'active', 'since_first', 'since_last', 'room'}
    try:
        data = json.loads(path.read_text())
        if set(data) != keys or not all(whole(v) for k, v in data.items() if k != 'start') or not math.isfinite(data['start']):
            return None
    except (OSError, ValueError, TypeError, OverflowError):
        return None
    return data


def observe_refusals(previous, metrics, now):
    """Return the refusal period after one scrape, or None without both counters.

    `since_first` and `since_last` are the observed seconds since the first and
    the latest refusal of an active period; `room` is 1 when a call was placed
    after the latest one. A new control start, or a lower counter where control
    does not report its start, means that all it counts is new.
    """
    if metrics is None or REFUSED not in metrics or PLACED not in metrics:
        return None
    state = {'at': round(now), 'start': metrics.get(START, 0), 'refused': int(metrics[REFUSED]),
             'placed': int(metrics[PLACED]), 'active': 0, 'since_first': 0, 'since_last': 0, 'room': 0}
    if previous is None:
        return state
    step = min(max(state['at'] - previous['at'], 0), MAX_STEP)
    since_first, since_last = previous['since_first'] + step, previous['since_last'] + step
    restarted = state['start'] != previous['start'] or any(state[k] < previous[k] for k in ('refused', 'placed'))
    refused, placed = (0, 0) if restarted else (previous['refused'], previous['placed'])
    room = int(previous['room'] or state['placed'] > placed)
    # Whole minutes: the samples are a minute apart, give or take a second.
    active = previous['active'] and round(since_last / 60) <= (ROOM_FOUND if room else NOBODY_CALLED)
    if state['refused'] > refused:
        since_first, since_last, room, active = since_first if active else 0, 0, 0, 1
    if active:
        state.update(active=1, since_first=since_first, since_last=since_last, room=room)
    return state


def refusal_gauge(previous, refusals):
    # The first scrape cannot tell when its refusals happened.
    if previous is None:
        return {}
    return {'CapacityRefusalMinutes': round((refusals['since_first'] - refusals['since_last']) / 60)}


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
    """Send one data set or log a failure; the next tick sends new gauges."""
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
    values = sample(state, metrics, bool(environ.get('RELAY_TWO_PRIVATE')))
    now = time.time()
    current = scrape_counters(metrics)
    history = load_history(path) if path is not None else None
    if current is not None:
        since = history['since'] if history else None
        history = observe(history, current, now)
        if history['since'] != since:
            log('call setup count incomplete: observation restarted')
        if not dry_run and path is not None:
            save_history(path, history)
    values.update(setup_gauges(history, current is not None, now))
    refusals_path = Path(state_dir) / 'refusals.json' if state_dir else None
    previous = load_refusals(refusals_path) if refusals_path is not None else None
    refusals = observe_refusals(previous, metrics, now)
    if refusals is not None:
        values.update(refusal_gauge(previous, refusals))
        if not dry_run and refusals_path is not None:
            save_history(refusals_path, refusals)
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
