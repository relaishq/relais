#!/usr/bin/env python3
"""Exercise fail-closed host installation without cloud, packages or services."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from template import load, resolve

ROOT = Path(__file__).resolve().parents[1]
WORKER_BYTES = b'#!/bin/bash\nprintf "%s\\n" "$@"\n'


class InstallBootContracts(unittest.TestCase):
    def install_boot(self, components, ssm, fail='', fail_code=42, custom_digest=None, alerts=None):
        """Real user-data/loader/install and exit trap, with local host commands."""
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            image, path = work / 'image', work / 'path'
            image.mkdir()
            path.mkdir()
            for tool in ('bash', 'cat', 'chmod', 'install'):
                (path / tool).symlink_to(shutil.which(tool))
            (path / 'python3').symlink_to(Path(sys.executable).resolve())
            command = work / 'command.py'
            command.write_text('#!' + str(Path(sys.executable).resolve()) + '\n' + '''
import json, os, sys
from pathlib import Path
name = Path(sys.argv[0]).name
args = sys.argv[1:]
if name == 'aws':
    resource = args[args.index('--logical-resource-id') + 1]
    print(json.loads(Path(os.environ['CLOUD']).read_text())[resource])
    sys.exit(0)
if name == 'cfn-signal':
    step = 'signal ' + args[args.index('-e') + 1]
elif name == 'systemctl':
    step = ' '.join(args)
elif name in ('dnf', 'nft', 'timeout'):
    step = name + ' ' + ' '.join(args)
else:
    step = name.removesuffix('.sh').removesuffix('.py')
with open(os.environ['TRACE'], 'a') as stream:
    stream.write(step + '\\n')
if step == os.environ['FAIL_STEP']:
    sys.exit(int(os.environ['FAIL_CODE']))
if name == 'timeout':
    os.execv(str(Path(os.environ['FIXTURE_PATH']) / args[2]), args[2:])
''')
            command.chmod(0o755)
            for tool in ('aws', 'systemctl', 'sysctl', 'readiness', 'dnf', 'nft', 'timeout'):
                (path / tool).symlink_to(command)
            signaler = image / 'opt/aws/bin/cfn-signal'
            signaler.parent.mkdir(parents=True)
            signaler.symlink_to(command)
            files = {}
            for name in ('load.py', 'install.sh'):
                files['/opt/relais/boot/' + name] = {
                    'content': (ROOT / 'boot' / name).read_text(), 'mode': '000755'}
            for name in ('download.sh', 'prepare.py'):
                files['/opt/relais/boot/' + name] = {'content': command.read_text(), 'mode': '000755'}
            files['/etc/sysctl.d/60-relais-udp.conf'] = {'content': '# fixture\n', 'mode': '000644'}
            node = {'version': '0.4.0', 'architecture': 'arm64', 'sha256': 'a' * 64,
                    'components': components, 'ssm': ssm, **({'alerts': alerts} if alerts else {})}
            resource = 'NODE_RESOURCE'
            script = ROOT / 'boot/user-data.sh'
            if custom_digest is not None:
                # Run the real WorkerPool UserData, downloader and hash check.
                url = 'https://artifacts.example.org/worker'
                resources = resolve(load(), WorkerArtifactURL=url, WorkerArtifactSHA256=custom_digest,
                                    WorkerAgent='custom/v1')
                resource = 'WorkerPool'
                settings = resources[resource]['Metadata']['RelaisFiles']
                node = json.loads(settings['/etc/relais/node.json']['content'])
                node.update(version='0.5.0', sha256='a' * 64)
                files['/opt/relais/boot/download.sh']['content'] = (ROOT / 'boot/download.sh').read_text()
                for name in ('ready.py', 'worker_smoke.py'):
                    files['/opt/relais/boot/' + name] = {'content': command.read_text(), 'mode': '000755'}
                script = work / 'user-data.sh'
                script.write_text(resources['WorkerRecoveryTemplate']['Properties']['LaunchTemplateData']['UserData'])
                for tool in ('mktemp', 'tr', 'shasum'):
                    (path / tool).symlink_to(shutil.which(tool))
                # TemporaryDirectory owns cleanup, including the downloader's staging directory.
                (path / 'rm').symlink_to(shutil.which('true'))
                (work / 'worker-artifact').write_bytes(WORKER_BYTES)
                curl = path / 'curl'
                curl.write_text('#!' + sys.executable + '\n' + """
import os, shutil, sys
from pathlib import Path
args = sys.argv[1:]
assert args[-1] == 'https://artifacts.example.org/worker'
for option in ('--proto', '--proto-redir'):
    assert args[args.index(option) + 1] == '=https'
shutil.copyfile(Path(os.environ['TMPDIR']) / 'worker-artifact', args[args.index('--output') + 1])
""")
                curl.chmod(0o755)
            cloud = work / 'cloud.json'
            cloud.write_text(json.dumps({
                'BootFiles': json.dumps({'RelaisFiles': files}),
                resource: json.dumps({'RelaisFiles': {
                    '/etc/relais/node.json': {'content': json.dumps(node), 'mode': '000600'},
                    '/etc/relais/node.env': {'content': '# fixture\n', 'mode': '000600'}}})}))
            trace = work / 'trace'
            env = {**os.environ, 'PATH': str(path), 'FIXTURE_PATH': str(path), 'TMPDIR': str(work),
                   'RELAIS_INSTALL_ROOT': str(image), 'RELAIS_TEST_READY': str(path / 'readiness'),
                   'CLOUD': str(cloud), 'TRACE': str(trace), 'FAIL_STEP': fail, 'FAIL_CODE': str(fail_code)}
            if custom_digest is not None:
                del env['RELAIS_TEST_READY']
            result = subprocess.run(['bash', str(script)],
                                    env=env, capture_output=True, text=True, timeout=10)
            if custom_digest is not None:
                binary = image / 'opt/relais/bin/relais-worker'
                if result.returncode == 0:
                    launcher_env = dict(line.split('=', 1) for line in settings['/etc/relais/node.env']['content'].splitlines())
                    args = subprocess.check_output(['bash', str(ROOT / 'boot/run.sh'), 'worker'],
                        env={**env, **launcher_env, 'RELAIS_BIN_DIR': str(binary.parent)}, text=True).splitlines()
                    self.assertEqual(args[args.index('-agent') + 1], 'custom/v1')
                elif 'digest mismatch' in result.stderr:
                    self.assertFalse(binary.exists())
            return result, trace.read_text().splitlines()

    def test_custom_worker_download_and_mismatch_signal(self):
        digest = hashlib.sha256(WORKER_BYTES).hexdigest().upper()
        result, trace = self.install_boot(['worker'], 'false', custom_digest=digest)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(trace[-3:], ['ready', 'worker_smoke', 'signal 0'])
        result, trace = self.install_boot(['worker'], 'false', fail='worker_smoke', custom_digest=digest)
        self.assertEqual(result.returncode, 42, result.stderr)
        self.assertEqual(trace[-3:], ['ready', 'worker_smoke', 'signal 42'])
        result, trace = self.install_boot(['worker'], 'false', custom_digest='0' * 64)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('artifact digest mismatch; installation refused', result.stderr)
        self.assertEqual(trace, ['signal 1'])

    def test_downloader_rejects_http_before_fetching(self):
        with tempfile.TemporaryDirectory() as work:
            # Bypass template validation. The downloader must refuse the URL
            # itself, before invoking any utilities or contacting the host.
            digest = 'a' * 64
            result = subprocess.run([shutil.which('bash'), str(ROOT / 'boot/download.sh'),
                                     '0.5.0', 'arm64', digest, work, 'worker',
                                     'http://artifacts.example.org/worker', digest],
                                    env={'PATH': work}, capture_output=True, text=True)
            self.assertEqual(result.returncode, 2)
            self.assertIn('custom worker requires an HTTPS URL', result.stderr)

    @staticmethod
    def non_relay_steps(components, ssm):
        steps = ['download', 'prepare', 'sysctl', 'enable chronyd.service', 'restart chronyd.service']
        steps += (['disable --now amazon-ssm-agent.service', 'mask amazon-ssm-agent.service']
                  if ssm == 'false' else ['enable --now amazon-ssm-agent.service'])
        return [*steps, 'daemon-reload', *(f'enable --now relais-{c}.service' for c in components),
                *(f'is-active --quiet relais-{c}.service' for c in components), 'readiness', 'signal 0']

    def test_non_relay_boot_characterization(self):
        for components in (['worker'], ['control'], ['signal'], ['control', 'signal']):
            for ssm in ('false', 'true'):
                with self.subTest(components=components, ssm=ssm):
                    result, trace = self.install_boot(components, ssm)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(trace, self.non_relay_steps(components, ssm))

    def test_non_relay_boot_fails_closed_at_each_step(self):
        for ssm in ('false', 'true'):
            steps = self.non_relay_steps(['worker'], ssm)
            for i, step in enumerate(steps[:-1]):
                with self.subTest(ssm=ssm, failure=step):
                    result, trace = self.install_boot(['worker'], ssm, fail=step)
                    self.assertEqual(result.returncode, 42, result.stderr)
                    self.assertEqual(trace, [*steps[:i+1], 'signal 42'])
                    self.assertNotIn('boot services started and ready', result.stdout)

    def test_alert_timer_starts_last_and_only_with_alarms_on(self):
        timer = 'enable --now relais-alerts.timer'
        for components in (['control'], ['control', 'signal']):
            steps = self.non_relay_steps(components, 'false')
            _, trace = self.install_boot(components, 'false', alerts='false')
            self.assertEqual(trace, steps)
            result, trace = self.install_boot(components, 'false', alerts='true')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(trace, [*steps[:-1], timer, 'signal 0'])
            # A healthy deployment never rolls back because its alert timer failed.
            result, trace = self.install_boot(components, 'false', fail=timer, alerts='true')
            self.assertEqual((result.returncode, trace), (0, [*steps[:-1], timer, 'signal 0']))
            self.assertIn('relais-alerts: timer did not start; boot continues', result.stderr)
            self.assertIn('boot services started and ready', result.stdout)

    def test_ssm_relay_installs_and_checks_nft_before_starting_services(self):
        result, trace = self.install_boot(['relay'], 'true')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(trace, [
            'download', 'timeout --kill-after=10s 120s dnf install -y nftables',
            'dnf install -y nftables', 'nft --version', 'prepare', 'sysctl',
            'enable chronyd.service', 'restart chronyd.service',
            'enable --now amazon-ssm-agent.service', 'daemon-reload',
            'enable --now relais-relay.service', 'enable --now relais-relay-standby.service',
            'is-active --quiet relais-relay.service', 'is-active --quiet relais-relay-standby.service',
            'readiness', 'signal 0'])

    def test_relay_without_ssm_installs_nothing(self):
        result, trace = self.install_boot(['relay'], 'false')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(any(step.startswith(('timeout ', 'dnf ', 'nft ')) for step in trace))
        self.assertEqual(trace[-1], 'signal 0')

    def test_nft_install_timeout_and_version_failure_signal_boot_failure(self):
        steps = ['download', 'timeout --kill-after=10s 120s dnf install -y nftables',
                 'dnf install -y nftables', 'nft --version']
        for i, step in enumerate(steps[1:], 1):
            failure_code = 124 if step.startswith('timeout ') else 42
            with self.subTest(failure=step):
                result, trace = self.install_boot(['relay'], 'true', fail=step, fail_code=failure_code)
                self.assertEqual(result.returncode, failure_code, result.stderr)
                self.assertEqual(trace, [*steps[:i+1], f'signal {failure_code}'])
                self.assertNotIn('boot services started and ready', result.stdout)


if __name__ == '__main__':
    unittest.main()
