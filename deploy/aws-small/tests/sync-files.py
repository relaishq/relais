#!/usr/bin/env python3
"""Refresh only the file copies in small.yaml; never generate topology."""
from pathlib import Path
import sys
import yaml

ROOT = Path(__file__).resolve().parents[1]
REPOSITORY = ROOT.parents[1]
sys.path.insert(0, str(REPOSITORY / 'deploy/aws/tests'))
from template import load  # noqa: E402

BOOT, UNITS, POLKIT = '/opt/relais/boot/', '/etc/systemd/system/', '/etc/polkit-1/rules.d/'
# The media host runs the units in deploy/local unchanged. Each of them gets the
# drop-in that keeps it away from the instance metadata service. The poweroff unit
# needs root and runs no Relais program, so it gets no sandbox.
MEDIA_UNITS = ('relais-idle-host.service', 'relais-poweroff.service', 'relais-relay@.service',
               'relais-relay-stop@.service', 'relais-worker@.service')
# (group, installed path, source in the repository, mode)
FILES = [
    ('common', BOOT + 'install.sh', 'deploy/aws-small/boot/install.sh', '0755'),
    ('common', BOOT + 'check-release.sh', 'deploy/aws-small/boot/check-release.sh', '0755'),
    ('common', BOOT + 'prepare.py', 'deploy/aws-small/boot/prepare.py', '0755'),
    ('common', BOOT + 'download.sh', 'deploy/aws/boot/download.sh', '0755'),
    ('ingress', BOOT + 'store.conf', 'deploy/aws-small/boot/store.conf', '0644'),
    ('ingress', BOOT + 'alerts.py', 'deploy/aws-small/boot/alerts.py', '0755'),
    ('ingress', '/usr/local/libexec/relais-start-host', 'deploy/aws-small/boot/start-host.sh', '0755'),
    *(('ingress', UNITS + name, 'deploy/aws-small/units/' + name, '0644') for name in (
        'relais-store.service', 'relais-activation.service', 'relais-control@.service', 'relais-signal.service',
        'relais-alerts.service', 'relais-alerts.timer')),
    ('ingress', UNITS + 'relais-host@.service', 'deploy/local/relais-host@.service', '0644'),
    ('ingress', UNITS + 'relais-host@.service.d/media.conf', 'deploy/aws-small/units/start-host.conf', '0644'),
    ('ingress', POLKIT + 'relais-activation.rules', 'deploy/aws-small/units/relais-activation.rules', '0644'),
    # The check of the owner's worker secret, for prepare.py.
    ('worker', BOOT + 'model_settings.py', 'deploy/aws/boot/prepare.py', '0644'),
    ('media', '/etc/sysctl.d/60-relais-udp.conf', 'deploy/aws/boot/udp-buffers.conf', '0644'),
    *(('media', UNITS + name, 'deploy/local/' + name, '0644') for name in MEDIA_UNITS),
    *(('media', UNITS + name + '.d/no-metadata.conf', 'deploy/aws-small/units/no-metadata.conf', '0644') for name in MEDIA_UNITS),
    *(('media', UNITS + name + '.d/sandbox.conf', 'deploy/aws-small/units/sandbox.conf', '0644')
      for name in MEDIA_UNITS if name != 'relais-poweroff.service'),
    ('media', UNITS + 'relais-worker@.service.d/user.conf', 'deploy/aws-small/units/worker-user.conf', '0644'),
    ('media', POLKIT + 'relais-idle-host.rules', 'deploy/local/relais-idle-host.rules', '0644'),
    # The ingress host gets these and the group before only with the cold carrier.
    ('carrier', UNITS + 'relais-function@.service', 'deploy/local/relais-function@.service', '0644'),
    ('carrier', UNITS + 'relais-function@.service.d/no-metadata.conf', 'deploy/aws-small/units/no-metadata.conf', '0644'),
    ('carrier', UNITS + 'system-relaisfunction.slice', 'deploy/local/system-relaisfunction.slice', '0644'),
    ('carrier', POLKIT + 'relais-function.rules', 'deploy/local/relais-function.rules', '0644'),
]


def copies():
    groups = {}
    for group, path, source, mode in FILES:
        groups.setdefault(group, {})[path] = {'content': (REPOSITORY / source).read_text(), 'mode': mode}
    return groups


def user_data(resource):
    return (ROOT / 'boot/user-data.sh').read_text().replace('HOST_RESOURCE', resource)


def check(template):
    assert template['Resources']['BootFiles']['Metadata'] == copies(), 'stale or unexpected embedded file'
    for name in ('IngressHost', 'MediaHost'):
        script = template['Resources'][name]['Properties']['UserData']['Fn::Base64']['Fn::Sub']
        assert script == user_data(name), 'stale user data of ' + name


if __name__ == '__main__':
    data = load(ROOT / 'small.yaml')
    if sys.argv[1:] == ['--write']:
        data['Resources']['BootFiles']['Metadata'] = copies()
        for host in ('IngressHost', 'MediaHost'):
            data['Resources'][host]['Properties']['UserData'] = {'Fn::Base64': {'Fn::Sub': user_data(host)}}

        class Dumper(yaml.SafeDumper):
            def ignore_aliases(self, value):
                return True

        Dumper.add_representer(str, lambda dumper, value: dumper.represent_scalar(
            'tag:yaml.org,2002:str', value, style='|' if '\n' in value else None))
        (ROOT / 'small.yaml').write_text(
            '# Native CloudFormation; file copies are maintained by tests/sync-files.py --write.\n' +
            yaml.dump(data, Dumper=Dumper, sort_keys=False, width=120))
    check(data)
    print('PASS: embedded files match their sources')
