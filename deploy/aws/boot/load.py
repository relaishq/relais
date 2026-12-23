#!/usr/bin/env python3
"""Materialize reviewed public metadata; credential values are fetched separately."""
import json
import socket
from pathlib import Path
import sys

root = Path(sys.argv[1])
common = json.loads((root / 'etc/relais/common.json').read_text())['RelaisFiles']
host = json.loads((root / 'etc/relais/host.json').read_text())['RelaisFiles']
assert set(host) == {'/etc/relais/node.json', '/etc/relais/node.env'}
node = json.loads(host['/etc/relais/node.json']['content'])
components = node['components']
# Each group member uses its assigned interface. A UDP connect chooses the
# route to control without sending a packet or needing an instance API.
node_env = host['/etc/relais/node.env']
if 'NODE_PRIVATE=auto\n' in node_env['content']:
    settings = dict(line.split('=', 1) for line in node_env['content'].splitlines())
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as route:
        route.connect((settings['CONTROL_PRIVATE'], 24710))
        address = route.getsockname()[0]
    node_env['content'] = node_env['content'].replace('NODE_PRIVATE=auto\n', f'NODE_PRIVATE={address}\n').replace(
        'WORKER_NAME=auto\n', 'WORKER_NAME=worker-' + address.replace('.', '-') + '\n')
units = {'relais-prepare.service', *('relais-' + c + '.service' for c in components)}
if 'relay' in components:
    units.add('relais-relay-standby.service')
# With default alarms on, the control host also gets the alert probe's units.
if 'control' in components and node.get('alerts') == 'true':
    units |= {'relais-alerts.service', 'relais-alerts.timer'}
for name, entry in {**common, **host}.items():
    if name.startswith('/etc/systemd/system/') and Path(name).name not in units:
        continue
    # The alert probe reads control on its own host; no other host keeps it.
    if name == '/opt/relais/boot/alerts.py' and 'control' not in components:
        continue
    path = root / name.lstrip('/')
    if not path.parent.exists():
        path.parent.mkdir(parents=True, mode=0o755)
    path.write_text(entry['content'])
    path.chmod(int(entry['mode'], 8))
