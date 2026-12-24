#!/usr/bin/env python3
"""Fast regression checks for boot permissions, diagnostics and fixed-port safety."""
import contextlib
import copy
from email.message import Message
import importlib.util
import io
import json
from pathlib import Path
import re
import runpy
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
import urllib.error
from unittest.mock import Mock, patch
from urllib.error import HTTPError, URLError

from template import ROOT, load, resolve
from policy import check_component_ports

spec = importlib.util.spec_from_file_location('boot_test', Path(__file__).with_name('boot-test.py'))
boot = importlib.util.module_from_spec(spec)
spec.loader.exec_module(boot)

spec = importlib.util.spec_from_file_location('install_test', Path(__file__).with_name('install-test.py'))
install = importlib.util.module_from_spec(spec)
spec.loader.exec_module(install)
InstallBootContracts = install.InstallBootContracts


class StorePolicyCheck(unittest.TestCase):
    def setUp(self):
        self.store = {'ResourceType': 'AWS::ElastiCache::ReplicationGroup', 'PhysicalResourceId': 'preview-store'}
        self.group = {'ReplicationGroupId': 'preview-store', 'MemberClusters': ['node-a', 'node-b']}
        self.clusters = {
            member: {'CacheClusterId': member, 'ReplicationGroupId': 'preview-store',
                     'CacheParameterGroup': {'CacheParameterGroupName': 'applied',
                                             'ParameterApplyStatus': 'in-sync'}}
            for member in self.group['MemberClusters']}
        self.parameters = {'applied': [{'ParameterName': 'maxmemory-policy', 'ParameterValue': 'noeviction'}]}

    def describe(self, argv, **kwargs):
        self.assertEqual(kwargs.get('timeout'), 30)
        self.assertEqual(kwargs.get('stdin'), subprocess.DEVNULL)
        cli, service, operation, *args = argv
        self.assertEqual(cli, 'aws')
        self.assertEqual(args[:6], ['--region', 'test-region', '--output', 'json', '--no-cli-pager', '--no-cli-auto-prompt'])
        target = args[6:]
        if operation == 'describe-stack-resource':
            self.assertEqual((service, target), ('cloudformation', ['--stack-name', 'stack', '--logical-resource-id', 'Store']))
            result = {'StackResourceDetail': self.store}
        else:
            self.assertEqual(service, 'elasticache')
            flag, name = target
            if operation == 'describe-replication-groups':
                self.assertEqual((flag, name), ('--replication-group-id', 'preview-store'))
                result = {'ReplicationGroups': [self.group]}
            elif operation == 'describe-cache-clusters':
                self.assertEqual(flag, '--cache-cluster-id')
                result = {'CacheClusters': [self.clusters[name]]}
            else:
                self.assertEqual((operation, flag), ('describe-cache-parameters', '--cache-parameter-group-name'))
                result = {'Parameters': self.parameters[name]}
        return json.dumps(result).encode()

    def run_check(self, success):
        script = ROOT / 'boot/ready.py'
        with patch.object(sys, 'argv', [str(script), '--store-policy', 'stack', 'test-region']), \
                patch('subprocess.check_output', side_effect=self.describe), \
                contextlib.redirect_stdout(io.StringIO()), self.assertRaises(SystemExit) as result:
            runpy.run_path(str(script), run_name='__main__')
        self.assertEqual(result.exception.code == 0, success)

    def test_applied_noeviction_on_both_members(self):
        self.run_check(True)

    def test_wrong_stack_resource_type_refuses_acceptance(self):
        self.store['ResourceType'] = 'AWS::ElastiCache::CacheCluster'
        self.run_check(False)

    def test_wrong_replication_group_id_refuses_acceptance(self):
        self.group['ReplicationGroupId'] = 'other'
        self.run_check(False)

    def test_second_member_has_evicting_group(self):
        self.clusters['node-b']['CacheParameterGroup']['CacheParameterGroupName'] = 'different'
        self.parameters['different'] = [{'ParameterName': 'maxmemory-policy', 'ParameterValue': 'volatile-lru'}]
        self.run_check(False)

    def test_unapplied_or_missing_policy_refuses_acceptance(self):
        group = self.clusters['node-a']['CacheParameterGroup']
        for override in ({'ParameterApplyStatus': 'applying'}, {'CacheNodeIdsToReboot': ['0001']}):
            with self.subTest(override=override), patch.dict(group, override):
                self.run_check(False)
        self.parameters['applied'] = []
        self.run_check(False)

    def test_incomplete_or_unrelated_members_refuse_acceptance(self):
        with patch.dict(self.group, MemberClusters=['node-a']):
            self.run_check(False)
        self.clusters['node-b']['ReplicationGroupId'] = 'other'
        self.run_check(False)

    def test_unreadable_policy_refuses_acceptance(self):
        read = self.describe

        def deny_parameters(argv, **kwargs):
            if argv[2] == 'describe-cache-parameters':
                raise subprocess.CalledProcessError(1, argv)
            return read(argv, **kwargs)

        with patch.object(self, 'describe', side_effect=deny_parameters):
            self.run_check(False)


class WorkerSmokeContracts(unittest.TestCase):
    def setUp(self):
        self.smoke = runpy.run_path(str(ROOT / 'boot/worker_smoke.py'))['smoke']
        self.settings = {'NODE_PRIVATE': '10.42.10.11', 'CONTROL_PRIVATE': '10.42.10.20',
                         'WORKER_NAME': 'worker-one', 'WORKER_AGENT': 'custom/v1'}
        self.call = 'http://10.42.10.20:24710/calls/probe1'

    def answer(self, audio_port=24780):
        response = io.BytesIO(f'v=0\r\nm=audio {audio_port} UDP/TLS/RTP/SAVPF 111\r\n'.encode())
        response.status = 201
        response.headers = Message()
        response.headers['Content-Type'] = 'application/sdp'
        response.headers['Location'] = '/calls/probe1'
        return response

    def session(self, name):
        return io.BytesIO(json.dumps({'agent_session': {'id': 'probe1', 'name': name}}).encode())

    def run_smoke(self, responses):
        self.open = Mock(side_effect=responses)
        with patch.dict(self.smoke.__globals__, urlopen=self.open), patch('time.sleep'):
            self.smoke(self.settings)

    def test_worker_smoke_refuses_rejected_audio_and_ends_the_call(self):
        with self.assertRaisesRegex(RuntimeError, 'Opus offer'):
            self.run_smoke([self.answer(0), io.BytesIO()])
        requests = [call.args[0] for call in self.open.call_args_list]
        self.assertEqual([(r.get_method(), r.full_url) for r in requests], [
            ('POST', 'http://10.42.10.20:24710/calls?worker=worker-one'), ('DELETE', self.call)])

    def test_transport_retries_delete_known_call_before_next_offer(self):
        timed_out_answer = self.answer()
        timed_out_answer.read = Mock(side_effect=TimeoutError('answer read timeout'))
        self.run_smoke([URLError('no route to host'), OSError('host unreachable'), TimeoutError(),
                        timed_out_answer, io.BytesIO(), self.answer(), self.session('custom/v1'),
                        HTTPError(self.call, 404, 'already ended', {}, None)])
        requests = [call.args[0] for call in self.open.call_args_list]
        self.assertEqual([r.get_method() if not isinstance(r, str) else 'GET' for r in requests],
                         ['POST', 'POST', 'POST', 'POST', 'DELETE', 'POST', 'GET', 'DELETE'])
        self.assertEqual(requests[4].full_url, self.call)

    def test_transport_retries_stop_at_deadline(self):
        clock = Mock()
        clock.monotonic.side_effect = [0, 0, 2, 2]
        opener = Mock(side_effect=URLError('unreachable'))
        with patch.dict(self.smoke.__globals__, time=clock, urlopen=opener):
            with self.assertRaisesRegex(RuntimeError, 'timed out.*unreachable'):
                self.smoke(self.settings, timeout=2)
        opener.assert_called_once()
        self.assertEqual(opener.call_args.kwargs['timeout'], 2)

    def test_cleanup_preserves_identity_failure(self):
        for status in [404, 500]:
            with self.subTest(status=status):
                with self.assertRaisesRegex(RuntimeError, 'did not instantiate custom/v1') as failure:
                    self.run_smoke([self.answer(), self.session('wrong/v1'),
                                    HTTPError(self.call, status, 'delete failed', {}, None)])
                if status == 500:
                    self.assertIn('cleanup failed: HTTP Error 500', str(failure.exception))
                else:
                    self.assertNotIn('cleanup failed', str(failure.exception))
        with self.assertRaisesRegex(RuntimeError, 'cleanup failed.*unreachable'):
            self.run_smoke([self.answer(), self.session('custom/v1'), URLError('unreachable')])

    def test_demo_requires_its_status_for_this_call(self):
        self.settings['WORKER_AGENT'] = 'demo'
        for payload in [b'{"progress": {}}', b'{}']:
            demo = io.BytesIO(payload)
            demo.status = 200
            responses = [self.answer(), self.session(''), demo, io.BytesIO()]
            if payload == b'{}':
                with self.assertRaisesRegex(RuntimeError, 'did not instantiate demo'):
                    self.run_smoke(responses)
            else:
                self.run_smoke(responses)
            self.assertEqual(self.open.call_args_list[2].args[0], 'http://10.42.10.11:24701/demo/agents/probe1')
            self.assertEqual(self.open.call_args_list[-1].args[0].get_method(), 'DELETE')


class BootContracts(unittest.TestCase):
    def launcher(self, component, extra=None):
        # Capture the exact launcher contract without running a media process.
        with tempfile.TemporaryDirectory() as directory:
            binary = Path(directory) / ('relais-' + ('relay' if component == 'relay-standby' else component))
            binary.write_text('#!/bin/bash\nprintf "%s\\n" "$@"\n')
            binary.chmod(0o755)
            env = {'PATH': '/usr/bin:/bin', 'RELAIS_BIN_DIR': directory,
                   'RELAY_PRIVATE': '10.42.0.10', 'RELAY_PUBLIC': '192.0.2.10',
                   'CONTROL_PRIVATE': '10.42.10.20', 'WORKER_CALL_CAP': '2'}
            env.update(extra or {})
            return subprocess.check_output(['bash', str(ROOT / 'boot/run.sh'), component], env=env, text=True).splitlines()

    def test_signal_boot_accepts_listening_even_when_control_unavailable(self):
        spec = importlib.util.spec_from_file_location('readiness', ROOT / 'boot/ready.py')
        readiness = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(readiness)
        with tempfile.TemporaryDirectory() as directory:
            config, settings = Path(directory) / 'config', Path(directory) / 'settings'
            config.write_text('{"components":["signal"]}')
            settings.write_text('NODE_PRIVATE=127.0.0.1')
            def check(reply, healthy):
                with patch.object(readiness.time, 'monotonic', side_effect=[0, 0, 2]), \
                        patch.object(readiness.time, 'sleep'), patch.object(readiness.urllib.request, 'urlopen') as fetch:
                    if isinstance(reply, Exception):
                        fetch.side_effect = reply
                    else:
                        fetch.return_value = io.BytesIO(reply)
                        fetch.return_value.status = 200
                    if healthy:
                        readiness.ready(config, settings, timeout=1)
                    else:
                        with self.assertRaisesRegex(RuntimeError, 'signal'):
                            readiness.ready(config, settings, timeout=1)
                    self.assertEqual(fetch.call_args.args, ('https://127.0.0.1:24743/health',))
            for state in ('serving', 'relay_redundancy_missing', 'intentionally_idle'):
                check(('{"state":"' + state + '"}').encode(), True)
            for state in ('control_unavailable', 'cannot_activate'):
                body = io.BytesIO(json.dumps({'state': state}).encode())
                check(urllib.error.HTTPError('', 503, 'Unavailable', {}, body), True)
            for body in (b'unknown upstream', b'[]', b'{"state":"unknown"}', b'{"state":"serving"}'):
                check(urllib.error.HTTPError('', 503, 'Unavailable', {}, io.BytesIO(body)), False)
            check(b'{"ready":true}', False)
            check(urllib.error.HTTPError('', 401, 'Unauthorized', {}, io.BytesIO(b'{"state":"serving"}')), False)

    def test_replacement_signal_preserves_boot_result(self):
        prefix = (ROOT / 'boot/user-data.sh').read_text().split('trap finish EXIT')[0]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            signal = root / 'opt/aws/bin/cfn-signal'
            signal.parent.mkdir(parents=True)
            signal.write_text('#!/bin/bash\necho signal-refused >&2\nexit 1\n')
            signal.chmod(0o755)
            aws = root / 'aws'
            aws.write_text('#!/bin/bash\necho "$PHASE"\n')
            aws.chmod(0o755)
            for phase, boot_result, expected in [('CREATE_COMPLETE', 0, 0), ('UPDATE_COMPLETE', 12, 12), ('CREATE_IN_PROGRESS', 0, 1)]:
                script = prefix.replace('NODE_RESOURCE', 'WorkerPool') + 'trap finish EXIT\nexit ' + str(boot_result)
                env = {'PATH': directory + ':/usr/bin:/bin', 'RELAIS_INSTALL_ROOT': directory, 'PHASE': phase}
                result = subprocess.run(['bash', '-c', script], env=env, capture_output=True, text=True)
                self.assertEqual(result.returncode, expected)
                if phase.endswith('_COMPLETE'):
                    self.assertEqual(result.stderr, '')
                else:
                    self.assertIn(phase, result.stderr)

    def test_single_relay_launcher_contract(self):
        self.assertEqual(self.launcher('control'), ['-http', '10.42.10.20:24710', '-relay',
            'http://10.42.0.10:24700', '-worker-call-cap', '2', '-worker-registration'])
        args = self.launcher('relay-standby')
        self.assertEqual(args[-3:], ['-relay-lease', 'preview', '-standby'])

    def test_default_worker_boot_uses_release_echo_and_two_relay_hosts(self):
        template = load()
        for profile, count in [('lean', 2), ('resilience', 3)]:
            with self.subTest(profile=profile):
                resources = resolve(template, profile)
                pool = resources['WorkerPool']
                self.assertEqual(pool['Properties']['DesiredCapacity'], str(count))
                self.assertIn('RelayHost', resources)
                self.assertIn('RelayTwoHost', resources)
                files = pool['Metadata']['RelaisFiles']
                config = json.loads(files['/etc/relais/node.json']['content'])
                self.assertEqual(config['components'], ['worker'])
                self.assertEqual(config['sha256'], 'TEST_VALUE')
                settings = dict(line.split('=', 1) for line in files['/etc/relais/node.env']['content'].splitlines())
                self.assertEqual(settings['RELAY_TWO_PRIVATE'], '10.42.1.10')
                args = self.launcher('worker', settings)
                self.assertEqual(args[args.index('-agent') + 1], 'echo')

    def test_custom_profile_launches_one_unnamed_relay(self):
        template = load()
        for profile, control in [('lean', 'SharedHost'), ('resilience', 'ControlHost')]:
            resources = resolve(template, profile, WorkerAgent='custom/v1',
                                WorkerArtifactURL='https://artifacts.example.org/worker', WorkerArtifactSHA256='a' * 64)
            for host, component in [(control, 'control'), ('RelayHost', 'relay'), ('RelayHost', 'relay-standby')]:
                files = resources[host]['Metadata']['RelaisFiles']
                settings = dict(line.split('=', 1) for line in files['/etc/relais/node.env']['content'].splitlines())
                args = self.launcher(component, settings)
                if component == 'control':
                    self.assertEqual([args[i+1] for i, arg in enumerate(args) if arg == '-relay'],
                                     ['http://10.42.0.10:24700'])
                else:
                    self.assertNotIn('-relay-slot', args)
                    self.assertEqual(args[args.index('-advertise-media') + 1], 'RelayAddress:24780')

    def test_relay_set_launcher_uses_private_urls_and_distinct_leases(self):
        args = self.launcher('control', {'RELAY_TWO_PRIVATE': '10.42.1.10'})
        self.assertEqual([args[i+1] for i, x in enumerate(args) if x == '-relay'],
                         ['preview=http://10.42.0.10:24700', 'preview-two=http://10.42.1.10:24700'])
        for component in ('relay', 'relay-standby'):
            args = self.launcher(component, {'RELAY_PRIVATE': '10.42.1.10', 'RELAY_SLOT': 'preview-two', 'RELAY_TWO_PRIVATE': '10.42.1.10'})
            self.assertEqual(args[args.index('-relay-lease')+1], 'preview-two')
            self.assertEqual(args[args.index('-leg')+1], '10.42.1.10:24781')
            self.assertEqual(args[args.index('-advertise-media')+1], '192.0.2.10:24780')
            self.assertEqual(args[args.index('-relay-slot')+1], 'preview-two')

    def prepare(self, directory, owner_secret, components=('worker',)):
        # Every host secret and the owner's secret, through the real script.
        generated = {name: 'a' * 64 for name in ('relay', 'worker', 'control', 'token', 'snapshot', 'registration')}
        config, source, runtime = (Path(directory) / name for name in ('node.json', 'secrets.json', 'run'))
        config.write_text(json.dumps({'components': components, 'secrets': {name: name for name in generated},
                                      'workerSecret': 'owner'}))
        source.write_text(json.dumps({**generated, 'owner': owner_secret}))
        result = subprocess.run([sys.executable, str(ROOT / 'boot/prepare.py'), str(config), str(runtime)],
                                env={'PATH': '/usr/bin:/bin', 'RELAIS_TEST_SECRET_FILE': str(source)},
                                capture_output=True, text=True)
        return result, runtime

    def test_owner_secret_reaches_only_the_worker_file(self):
        owner = {'RELAIS_MODEL_API_KEY': 'sk-canary_model-key.1', 'RELAIS_MODEL_ENDPOINT': 'https://model.example.org',
                 'RELAIS_MODEL_ICE_TCP': '1', 'RELAIS_MODEL_TURN_URL': 'turns:turn.example.org:443?transport=tcp'}
        with tempfile.TemporaryDirectory() as directory:
            result, runtime = self.prepare(directory, json.dumps(owner), ('relay', 'worker', 'control', 'signal'))
            self.assertEqual((result.returncode, result.stdout, result.stderr), (0, 'role secrets prepared\n', ''))
            self.assertEqual((runtime / 'worker.env').stat().st_mode & 0o777, 0o600)
            for path in runtime.iterdir():
                self.assertEqual('RELAIS_MODEL_' in path.read_text(), path.name == 'worker.env', path.name)
            lines = (runtime / 'worker.env').read_text().splitlines()
            self.assertEqual(lines[4:], [f'{name}={value}' for name, value in owner.items()])
            # A rotated secret that is not valid must not leave the old key in use.
            result, runtime = self.prepare(directory, '')
            self.assertEqual(result.returncode, 1)
            self.assertFalse((runtime / 'worker.env').exists())
            # The key and the endpoint are enough; the README covers the network settings.
            enough = {name: owner[name] for name in ('RELAIS_MODEL_API_KEY', 'RELAIS_MODEL_ENDPOINT')}
            self.assertEqual(self.prepare(directory, json.dumps(enough))[0].returncode, 0)

    def test_owner_secret_cannot_set_other_names_or_break_a_line(self):
        key, endpoint = 'RELAIS_MODEL_API_KEY', 'RELAIS_MODEL_ENDPOINT'
        good = {key: 'sk-canary', endpoint: 'https://model.example.org'}
        for secret in ['', 'sk-canary-plain', '[]', '["RELAIS_MODEL_API_KEY"]', '"RELAIS_MODEL_API_KEY"', '{}',
                       json.dumps({key: good[key]}), json.dumps({endpoint: good[endpoint]}),
                       '{"RELAIS_MODEL_API_KEY":"sk-canary","RELAIS_MODEL_ENDPOINT":"https://model.example.org","RELAIS_MODEL_API_KEY":"sk-other"}',
                       *(json.dumps({**good, name: 'sk-canary'}) for name in (
                           'RELAIS_SESSIONSTORE_KEY', 'RELAIS_REDIS_PASSWORD', 'RELAIS_WORKER_CREDENTIAL', 'RELAIS_PRIVATE_NETS',
                           'CONTROL_PRIVATE', 'WORKER_AGENT', 'RELAIS_BIN_DIR', 'PATH', 'LD_PRELOAD', 'BASH_ENV', 'SSL_CERT_FILE',
                           'RELAIS_MODEL_LOOPBACK_TEST', 'RELAIS_MODEL_ICE_TPC', 'relais_model_api_key', key + '=x\nPATH')),
                       *(json.dumps({**good, key: value}) for value in (
                           '', 1, None, ['sk-canary'], 'sk-canary\nPATH=/x', 'sk-canary\r', 'sk canary', '"sk-canary"', "'sk-canary'", 'sk-canary\\', 'sk-canary\u00e9'))]:
            with self.subTest(secret=secret), tempfile.TemporaryDirectory() as directory:
                result, runtime = self.prepare(directory, secret)
                self.assertEqual((result.returncode, result.stdout), (1, ''))
                self.assertEqual(result.stderr, 'worker secret refused: want a JSON object of the model settings in '
                                 'deploy/aws/README.md\nsecret preparation failed; start refused\n')
                self.assertFalse((runtime / 'worker.env').exists())

    def test_owner_secret_names_are_the_model_bridge_settings(self):
        names = runpy.run_path(str(ROOT / 'boot/prepare.py'))['MODEL_SETTINGS']
        documented = (ROOT.parents[1] / 'examples/model-bridge/main.go').read_text().split('package main')[0]
        self.assertEqual(names | {'RELAIS_MODEL_LOOPBACK_TEST'},
                         {name for name in re.findall(r'RELAIS_MODEL_[A-Z_]+', documented)})

    def test_model_worker_gets_split_checkpoints_and_no_key_argument(self):
        settings = {'WORKER_NAME': 'w1', 'NODE_PRIVATE': '10.42.10.11', 'WORKER_AGENT': 'model'}
        plain = self.launcher('worker', settings)
        self.assertEqual(plain[-2:], ['-agent', 'model'])
        self.assertEqual(self.launcher('worker', {**settings, 'RELAIS_MODEL_API_KEY': 'sk-canary'}),
                         [*plain, '-agent-split-checkpoints'])

    def test_unknown_component_is_a_permanent_launcher_refusal(self):
        result = subprocess.run(['bash', str(ROOT / 'boot/run.sh'), 'unknown-component'], capture_output=True, text=True)
        self.assertEqual(result.returncode, 78)
        self.assertIn('unknown component; start refused', result.stderr)

    def test_program_access_rejects_owner_only_directories(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            for directory in ('opt/relais', 'opt/relais/boot', 'opt/relais/bin'):
                (root / directory).mkdir(parents=True, exist_ok=True)
                (root / directory).chmod(0o755)
            for relative in ('opt/relais/boot/run.sh', *(f'opt/relais/bin/relais-{name}' for name in ('relay', 'worker', 'control', 'signal', 'load'))):
                (root / relative).touch(mode=0o755)
            boot.check_program_access(root)
            for relative in ('opt', 'opt/relais', 'opt/relais/boot', 'opt/relais/bin'):
                (root / relative).chmod(0o700)
                with self.assertRaisesRegex(AssertionError, 'service users cannot'):
                    boot.check_program_access(root)
                (root / relative).chmod(0o755)

    def test_permission_errors_in_any_service_log_refuse_success(self):
        with tempfile.TemporaryDirectory() as temporary:
            trial = boot.Trial.__new__(boot.Trial)
            trial.args = SimpleNamespace(systemd=False)
            log = Path(temporary) / 'worker.log'
            trial.logs = {'worker': log}
            for message in ('NOPERM command denied', 'WRONGPASS invalid password', 'NOAUTH Authentication required',
                            'no permissions to access a key', "can't run this command", "ERR The user executing the script can't access at least one of the keys"):
                log.write_text(message)
                with self.assertRaisesRegex(AssertionError, 'Redis permission error in worker'):
                    trial.assert_no_permission_errors()
            log.write_text('worker started; request completed')
            trial.assert_no_permission_errors()

    def test_acl_selectors_refuse_old_or_unknown_redis_runtime(self):
        trial = boot.Trial.__new__(boot.Trial)
        for version in ('Redis server v=6.2.16 sha=00000000', 'unrecognized server version'):
            with patch.object(boot.subprocess, 'check_output', return_value=version):
                with self.assertRaisesRegex(AssertionError, r'Redis 7\.0\+ is required'):
                    trial.cluster()

    def test_component_ports_reject_ephemeral_template_or_launcher_values(self):
        template = load()
        launcher = (ROOT / 'boot/run.sh').read_text()
        check_component_ports(template, launcher)
        changed = copy.deepcopy(template)
        changed['Resources']['PublicRelay']['Properties']['FromPort'] = 34780
        with self.assertRaisesRegex(AssertionError, 'unreserved Linux ephemeral range'):
            check_component_ports(changed, launcher)
        with self.assertRaisesRegex(AssertionError, 'unreserved Linux ephemeral range'):
            check_component_ports(template, launcher.replace(':-24780}', ':-34780}'))

    def test_systemd_failure_report_is_complete_and_redacted(self):
        with tempfile.TemporaryDirectory() as temporary:
            trial = boot.Trial.__new__(boot.Trial)
            trial.work = Path(temporary)
            trial.args = SimpleNamespace(systemd=True, diagnostics_dir=str(trial.work / 'redacted'))
            secret = 'test-generated-secret-value-should-never-be-printed'
            trial.passwords = {'relay': secret}
            trial.units = ['relais-test-relay.service', 'relais-prepare.service']
            trial.logs = {}
            commands = []
            def command(argv, **kwargs):
                commands.append(argv)
                return subprocess.CompletedProcess(argv, 1,
                    'unit output ' + secret + '\nRELAIS_SESSIONSTORE_KEY=another-secret\nAuthorization: Bearer auth-value\n', '')
            output = io.StringIO()
            with patch.object(boot.subprocess, 'run', side_effect=command), contextlib.redirect_stdout(output):
                trial.diagnostics('startup', RuntimeError('failure ' + secret))
            artifact = trial.work / 'redacted/boot-startup.log'
            for text in (output.getvalue(), artifact.read_text()):
                self.assertNotIn(secret, text)
                self.assertNotIn('another-secret', text)
                self.assertNotIn('auth-value', text)
                self.assertIn('<REDACTED>', text)
            units = {p.name for p in (ROOT / 'units').glob('*.service')}
            units |= {'relais-test-' + n + '.service' for n in ('relay', 'relay-standby', 'worker', 'worker-two', 'control', 'signal')}
            for unit in units:
                self.assertIn(['systemctl', 'status', '--no-pager', '--full', unit], commands)
                self.assertIn(['journalctl', '--no-pager', '-u', unit, '--output=cat'], commands)
                self.assertIn(['systemctl', 'cat', '--no-pager', unit], commands)
            self.assertIn(['ss', '-lntup'], commands)
            self.assertEqual(artifact.stat().st_mode & 0o777, 0o644)
            self.assertEqual(artifact.parent.stat().st_mode & 0o777, 0o755)
            self.assertFalse(any(argv[0] in ('cat', 'env', 'printenv') for argv in commands))

    def test_installed_unit_dump_does_not_read_environment_files(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            unit = root / 'relais-test-relay.service'
            environment = root / 'relay.env'
            environment.write_text('RELAIS_REDIS_PASSWORD=do-not-read-this-file\n')
            unit.write_text('[Service]\nEnvironmentFile=' + str(environment) + '\n')
            dropins = Path(str(unit) + '.d')
            dropins.mkdir()
            (dropins / 'fixture.conf').write_text('[Service]\nRestart=no\n')
            text = '\n'.join(boot.installed_unit_text(root))
            self.assertIn(unit.read_text(), text)
            self.assertIn('Restart=no', text)
            self.assertNotIn('do-not-read-this-file', text)

    def test_diagnostic_command_failure_does_not_abort_report(self):
        with tempfile.TemporaryDirectory() as temporary:
            trial = boot.Trial.__new__(boot.Trial)
            trial.work = Path(temporary)
            trial.args = SimpleNamespace(systemd=True, diagnostics_dir=None)
            trial.passwords, trial.logs, trial.units = {}, {}, []
            with patch.object(boot.subprocess, 'run', side_effect=OSError('not available')), contextlib.redirect_stdout(io.StringIO()):
                trial.diagnostics('startup', RuntimeError('original failure'))
            text = (trial.work / 'diagnostics/boot-startup.log').read_text()
            self.assertIn('original failure', text)
            self.assertIn('diagnostic command unavailable', text)


if __name__ == '__main__':
    unittest.main()
