#!/usr/bin/env python3
"""Write the settings of every Relais program on this host, once, at the first boot.

They stay on the encrypted disk, so a later boot needs no secret service. Each file
holds only what its own program needs. This never prints a secret or a CLI error.
"""
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import subprocess
import sys

STORE, CONTROL, SIGNAL = 24720, 24710, 443
RELAY_MEDIA, RELAY_LEG, RELAY_HTTP = 24780, 24781, 24700
WORKERS = {'w1': (24711, 24701), 'w2': (24712, 24702)}  # media, HTTP
STORE_USERS = ('control', 'worker', 'relay', 'relay-stop', 'idle-host', 'wake', 'alerts')


def derive(media_secret, label):
    """One secret per use. A program that knows one of them cannot find another."""
    return hmac.new(media_secret.encode(), b'relais-small/' + label.encode(), hashlib.sha256).hexdigest()


def lines(settings):
    return ''.join(f'{key}={value}\n' for key, value in settings.items())


def store_access(node, media_secret, user):
    return {
        'RELAIS_REDIS_ADDR': f'{node["ingress"]}:{STORE}',
        'RELAIS_REDIS_PREFIX': 'relais:small:',
        'RELAIS_REDIS_USERNAME': user,
        'RELAIS_REDIS_PASSWORD': derive(media_secret, 'store/' + user),
    }


def ingress_files(node, media_secret, signal_token, store_template):
    store = store_template.replace('@ADDRESS@', node['ingress'])
    for user in STORE_USERS:
        password = derive(media_secret, 'store/' + user)
        store = store.replace(f'@{user}@', hashlib.sha256(password.encode()).hexdigest())
    workers = ' '.join(f'-worker={name}=http://{node["media"]}:{http}' for name, (_, http) in WORKERS.items())
    control = {
        **store_access(node, media_secret, 'control'),
        'RELAIS_PRIVATE_NETS': node['network'],
        'RELAIS_SESSIONSTORE_KEY': derive(media_secret, 'snapshot'),
        'RELAIS_WORKER_CREDENTIAL': derive(media_secret, 'registration'),
        'RELAIS_CONTROL_FLAGS': f'-idle-quiet-interval={node["quietInterval"]} -http={node["ingress"]}:{CONTROL} '
                                f'-relay=http://{node["media"]}:{RELAY_HTTP} {workers}',
    }
    if node['failureReport'] != 'release':
        control['RELAIS_FAILURE_REPORT'] = node['failureReport']
    return {
        'store.conf': store,
        'control.conf': lines(control),
        'activation.conf': lines(store_access(node, media_secret, 'wake')),
        'signal.conf': lines({
            'RELAIS_SIGNAL_TOKEN': signal_token,
            'RELAIS_SIGNAL_FLAGS': f'-listen={node["ingress"]}:{SIGNAL} -control=http://{node["ingress"]}:{CONTROL}',
            'RELAIS_SIGNAL_CERTIFICATE': node['certificate'],
        }),
        'start-host.conf': lines({'RELAIS_MEDIA_INSTANCE': node['mediaInstance'], 'AWS_REGION': node['region']}),
        'alerts.conf': lines({
            **store_access(node, media_secret, 'alerts'),
            'RELAIS_MEDIA_HTTP': ' '.join(f'{node["media"]}:{port}' for port in (RELAY_HTTP, *(http for _, http in WORKERS.values()))),
            'RELAIS_NOT_READY_SECONDS': node['notReadySeconds'],
            'RELAIS_UNUSED_SECONDS': node['unusedSeconds'],
            'RELAIS_ALERT_TOPIC': node['alertTopic'],
            'AWS_REGION': node['region'],
        }),
    }


def media_files(node, media_secret, model):
    public = f'{node["publicAddress"]}:{RELAY_MEDIA}'
    files = {
        'relay-slots/default.conf': lines({
            **store_access(node, media_secret, 'relay-stop'),
            'RELAIS_RELAY_MEMBERS': '-member=/var/lib/relais-relay/a.sock -member=/var/lib/relais-relay/b.sock',
        }),
        'idle-host.conf': lines({
            **store_access(node, media_secret, 'idle-host'),
            'RELAIS_IDLE_HOST_FLAGS': ' '.join((
                f'-linger={node["linger"]}', '-idle-relay=a', '-idle-relay=b', '-idle-relay-stop=default',
                *(f'-idle-worker={name}' for name in WORKERS))),
        }),
    }
    for member, role in (('a', ''), ('b', '-standby ')):
        files[f'relays/{member}.conf'] = lines({
            **store_access(node, media_secret, 'relay'),
            'RELAIS_PRIVATE_NETS': node['network'],
            'RELAIS_HOST_ID': 'media',
            'RELAIS_RELAY_MEDIA': f'{node["media"]}:{RELAY_MEDIA}',
            'RELAIS_RELAY_LEG': f'{node["media"]}:{RELAY_LEG}',
            'RELAIS_RELAY_HTTP': f'{node["media"]}:{RELAY_HTTP}',
            'RELAIS_RELAY_ROLE': f'{role}-advertise-media={public}',
        })
    for name, (media, http) in WORKERS.items():
        files[f'workers/{name}.conf'] = lines({
            **store_access(node, media_secret, 'worker'),
            'RELAIS_PRIVATE_NETS': node['network'],
            'RELAIS_SESSIONSTORE_KEY': derive(media_secret, 'snapshot'),
            'RELAIS_WORKER_CREDENTIAL': derive(media_secret, 'registration'),
            'RELAIS_CONTROL_URL': f'http://{node["ingress"]}:{CONTROL}',
            'RELAIS_RELAY_LEG': f'{node["media"]}:{RELAY_LEG}',
            'RELAIS_RELAY_MEDIA': public,
            'RELAIS_WORKER_MEDIA': f'{node["media"]}:{media}',
            'RELAIS_WORKER_HTTP': f'{node["media"]}:{http}',
            # A model bridge needs split checkpoints (ADR 0021).
            'RELAIS_WORKER_FLAGS': f'-agent={node["workerAgent"]}' + (' -agent-split-checkpoints' if model else ''),
            **model,
        })
    return files


def fetch(node, secret):
    result = subprocess.run(['aws', 'secretsmanager', 'get-secret-value', '--secret-id', secret,
                             '--region', node['region'], '--query', 'SecretString', '--output', 'text'],
                            capture_output=True, text=True, check=True)
    return result.stdout.rstrip('\n')


def generated(node, name):
    value = fetch(node, node['secrets'][name])
    if not re.fullmatch(r'[A-Za-z0-9]{64}', value):
        raise ValueError('invalid generated secret')
    return value


def main():
    node = json.loads(Path('/etc/relais/node.json').read_text())
    if node['role'] == 'ingress':
        template = Path('/opt/relais/boot/store.conf').read_text()
        files = ingress_files(node, generated(node, 'media'), generated(node, 'signal'), template)
    else:
        model = {}
        if node['workerSecret']:
            from model_settings import model_settings  # deploy/aws/boot/prepare.py; only the media host has it.
            model = model_settings(fetch(node, node['workerSecret']))
        files = media_files(node, generated(node, 'media'), model)
    os.umask(0o077)
    for name, content in files.items():
        path = Path('/etc/relais') / name
        path.parent.mkdir(exist_ok=True)
        path.write_text(content)


if __name__ == '__main__':
    try:
        main()
    except Exception:
        print('settings were not written; start refused', file=sys.stderr)
        sys.exit(1)
    print('settings written')
