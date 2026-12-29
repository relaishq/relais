#!/usr/bin/env python3
"""Mail the owner when one of two states lasts too long, and when it ends.

relais-alerts.timer runs this once a minute on the ingress host.

It opens and closes private connections to the media host and reads two store
keys. It uses the cloud only to send a message, and a message holds only names of
states and numbers. A failure is one log line; the next run tries again.
"""
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import time

# The longest time between two runs that still counts. After a restart of this host or
# a changed clock nobody knows whether a state lasted, so it starts again.
MAX_STEP = 120
GUIDE = 'https://github.com/relaishq/relais/blob/main/deploy/aws-small/README.md#alerts'
# state: (setting with its limit, meaning)
STATES = {
    'media-host-not-ready': ('RELAIS_NOT_READY_SECONDS', 'A call wants the media host, and it does not serve calls.'),
    'media-host-unused': ('RELAIS_UNUSED_SECONDS', 'The media host is on, and nobody calls.'),
}


def connect(address, timeout):
    host, port = address.rsplit(':', 1)
    return socket.create_connection((host, int(port)), timeout=timeout)


def answer(address):
    """A host that is on accepts or refuses. One that is off does not answer."""
    try:
        connect(address, 2).close()
    except ConnectionRefusedError:
        return 'refused'
    except OSError:
        return 'none'
    return 'accepted'


def read_store(environ):
    """Return (a call wants the media host, calls now, admissions and ends so far)."""
    control = environ['RELAIS_REDIS_PREFIX'] + 'control:{control}:'
    with connect(environ['RELAIS_REDIS_ADDR'], 5) as connection, connection.makefile('rb') as replies:
        def answer_line():
            line = replies.readline()
            if not line.endswith(b'\r\n'):
                raise ValueError('incomplete answer')
            return line[:-2]

        def command(*words):
            connection.sendall((' '.join(words) + '\r\n').encode())
            line = answer_line()
            if line == b'+OK':
                return None
            if line != b'*2':
                raise ValueError('the store refused a command')
            values = []
            for _ in range(2):
                # A field that is not there has no line of its own.
                values.append('' if answer_line() == b'$-1' else answer_line().decode())
            return values

        command('AUTH', environ['RELAIS_REDIS_USERNAME'], environ['RELAIS_REDIS_PASSWORD'])
        generation, proposed = command('HMGET', control + 'wake', 'generation', 'proposed')
        active, changes = command('HMGET', control + 'usage', 'active', 'seq')
    # Under an open proposal the members stop, and no call waits.
    return generation != '' and proposed != '1', int(active or 0), int(changes or 0)


def observe(relay, workers, store, changes):
    """Return state -> True, False, or None for unknown."""
    on = any(state != 'none' for state in (relay, *workers))
    serves = relay == 'accepted' and 'accepted' in workers
    if store is None:
        # Calls may run. Never tell the owner that nobody calls.
        return {'media-host-not-ready': False if serves else None, 'media-host-unused': None if on else False}
    wanted, calls, now_changes = store
    return {'media-host-not-ready': wanted and not serves,
            'media-host-unused': on and calls == 0 and changes in (None, now_changes)}


def publish(environ, subject, message):
    try:
        result = subprocess.run(
            ['aws', 'sns', 'publish', '--topic-arn', environ['RELAIS_ALERT_TOPIC'], '--region', environ['AWS_REGION'],
             '--subject', subject, '--message', message, '--cli-connect-timeout', '5', '--cli-read-timeout', '10'],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=20)
        sent = result.returncode == 0
    except subprocess.TimeoutExpired:
        sent = False
    if not sent:
        log('a message was not sent')
    return sent


def log(text):
    # Fixed text only: never an address, a secret or a tool's output.
    print('relais-alerts: ' + text, file=sys.stderr)


def run(environ):
    path = Path(environ['STATE_DIRECTORY']) / 'state.json'

    def save():
        path.with_suffix('.tmp').write_text(json.dumps(state))
        path.with_suffix('.tmp').replace(path)

    try:
        state = json.loads(path.read_text())
    except (FileNotFoundError, ValueError):  # A power loss can leave an empty file.
        state = {'at': time.time(), 'changes': None, 'alerts': {}}
    relay, *workers = [answer(address) for address in environ['RELAIS_MEDIA_HTTP'].split()]
    try:
        store = read_store(environ)
    except (OSError, ValueError):
        log('the store was not read')
        store = None
    now, alerts = time.time(), state['alerts']
    step = now - state['at']
    watched = 0 <= step <= MAX_STEP
    seen = observe(relay, workers, store, state['changes'])
    state['at'] = now
    if store is not None:
        state['changes'] = store[2]
    numbers = 'relay={} workers={}/{} calls={}'.format(
        relay, workers.count('accepted'), len(workers), 'unknown' if store is None else store[1])
    # An alert waits until its state has lasted long enough, then it is started. An
    # ended one stays until its message is sent, also when the state comes back.
    for name, (limit, _) in STATES.items():
        alert = alerts.get(name, {'phase': 'waiting', 'seconds': 0})
        if alert['phase'] == 'waiting':
            if not seen[name]:
                alerts.pop(name, None)
                continue
            alert['seconds'] = alert['seconds'] + step if name in alerts and watched else 0
            alert['due'] = 'started' if alert['seconds'] >= int(environ[limit]) else None
        elif alert['phase'] == 'started':
            alert['seconds'] += step if watched else 0
            if seen[name] is False:
                alert.update(phase='ended', due='ended')
        alerts[name] = alert
    # Save before a message. A state that cannot be saved must not mail each minute.
    save()
    for name, alert in list(alerts.items()):
        change = alert['due']
        if not change or not publish(
                environ, f'Relais: {name} {change}',
                f'{name} {change}: {STATES[name][1]}\nseconds={round(alert["seconds"])} {numbers}\n{GUIDE}'):
            continue
        if change == 'started':
            alert.update(phase='started', due=None)
        else:
            del alerts[name]
        save()


if __name__ == '__main__':
    try:
        run(os.environ)
    except Exception:  # The next run tries again, and calls do not depend on this.
        log('the check failed')
