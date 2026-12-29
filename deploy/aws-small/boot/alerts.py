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

# The most that one run adds to a state. Time that nobody watched, such as a
# restart of this host, and a changed clock must not make a state look long.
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
        def command(*words):
            connection.sendall((' '.join(words) + '\r\n').encode())
            line = replies.readline().rstrip()
            if line == b'+OK':
                return None
            if line != b'*2':
                raise ValueError('the store refused a command')
            values = []
            for _ in range(2):
                size = replies.readline().rstrip()
                if not size.startswith(b'$'):
                    raise ValueError('incomplete answer')
                # A field that is not there has no line of its own.
                values.append('' if size == b'$-1' else replies.readline().rstrip().decode())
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
        # An unreadable store shows no call, and it keeps the media host on.
        return {'media-host-not-ready': None, 'media-host-unused': on}
    wanted, calls, now_changes = store
    return {'media-host-not-ready': wanted and not serves,
            'media-host-unused': on and calls == 0 and changes in (None, now_changes)}


def publish(environ, subject, message):
    result = subprocess.run(
        ['aws', 'sns', 'publish', '--topic-arn', environ['RELAIS_ALERT_TOPIC'], '--region', environ['AWS_REGION'],
         '--subject', subject, '--message', message, '--cli-connect-timeout', '5', '--cli-read-timeout', '10'],
        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=20)
    if result.returncode != 0:
        log('a message was not sent')
    return result.returncode == 0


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
        state = {'at': time.time(), 'changes': None, 'seconds': {}, 'sent': []}
    relay, *workers = [answer(address) for address in environ['RELAIS_MEDIA_HTTP'].split()]
    try:
        store = read_store(environ)
    except (OSError, ValueError):
        log('the store was not read')
        store = None
    now = time.time()
    step = min(max(now - state['at'], 0), MAX_STEP)
    seen = observe(relay, workers, store, state['changes'])
    state['at'], seconds = now, state['seconds']
    if store is not None:
        state['changes'] = store[2]
    numbers = 'relay={} workers={}/{} calls={}'.format(
        relay, workers.count('accepted'), len(workers), 'unknown' if store is None else store[1])
    due = []
    for name, (limit, _) in STATES.items():
        if seen[name]:
            seconds[name] = seconds[name] + step if name in seconds else 0
        elif seen[name] is False and name in seconds and name not in state['sent']:
            del seconds[name]
        if seen[name] is False and name in state['sent']:
            due.append((name, 'ended'))
        elif seen[name] and name not in state['sent'] and seconds[name] >= int(environ[limit]):
            due.append((name, 'started'))
    # Save before a message. A state that cannot be saved must not mail each minute.
    save()
    for name, change in due:
        if not publish(environ, f'Relais: {name} {change}',
                       f'{name} {change}: {STATES[name][1]}\nseconds={round(seconds[name])} {numbers}\n{GUIDE}'):
            continue
        if change == 'started':
            state['sent'].append(name)
        else:
            state['sent'].remove(name)
            del seconds[name]
        save()


if __name__ == '__main__':
    try:
        run(os.environ)
    except Exception:  # The next run tries again, and calls do not depend on this.
        log('the check failed')
