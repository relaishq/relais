#!/usr/bin/env python3
"""Offline tests for preflight.py: a fake AWS CLI, no credentials and no network."""
import copy
import importlib.util
import io
import json
from pathlib import Path
import re
import socket
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from template import ROOT, load, resolve

spec = importlib.util.spec_from_file_location('preflight', ROOT / 'preflight.py')
preflight = importlib.util.module_from_spec(spec)
spec.loader.exec_module(preflight)

CHECKS = [name for name, _ in preflight.Preflight.CHECKS]
QUOTA_CHECKS = ['quota.vcpu', 'quota.elastic-ip', 'quota.vpc', 'quota.internet-gateway', 'quota.nat-gateway', 'quota.alb']
ACCOUNT = '123456789012'
DIGEST = 'ab' * 32
CUSTOM = {'WorkerArtifactURL': 'https://artifacts.example.org/w', 'WorkerArtifactSHA256': 'cd' * 32}
# Usage text of aws-cli 2.27.49, which predates --include-managed-resources.
OLD_CLI_STDERR = ('\nusage: aws [options] <command> <subcommand> [<subcommand> ...] [parameters]\nTo see help text, you can run:\n\n'
                  '  aws help\n  aws <command> help\n  aws <command> <subcommand> help\n\n'
                  'Unknown options: --include-managed-resources\n')
# Which checks read each operation; a denied call must fail every one of them.
READERS = {
    ('sts', 'get-caller-identity'): ['quota.vcpu', 'quota.vpc', 'quota.internet-gateway'],
    ('ec2', 'describe-availability-zones'): ['region.zones', 'region.instance-type', 'quota.nat-gateway'],
    ('ec2', 'describe-subnets'): ['region.zones', 'region.instance-type', 'quota.nat-gateway'],
    ('ec2', 'describe-instance-types'): ['region.instance-type', 'quota.vcpu'],
    ('ec2', 'describe-instance-type-offerings'): ['region.instance-type'],
    ('ec2', 'describe-images'): ['version.image'],
    ('ec2', 'describe-instances'): ['quota.vcpu'],
    ('ec2', 'describe-capacity-reservations'): ['quota.vcpu'],
    ('ec2', 'describe-addresses'): ['quota.elastic-ip'],
    ('ec2', 'describe-vpcs'): ['quota.vpc'],
    ('ec2', 'describe-internet-gateways'): ['quota.internet-gateway'],
    ('ec2', 'describe-nat-gateways'): ['quota.nat-gateway'],
    ('elbv2', 'describe-load-balancers'): ['quota.alb'],
    ('elasticache', 'describe-cache-engine-versions'): ['region.valkey'],
    ('acm', 'describe-certificate'): ['region.certificate'],
    ('service-quotas', 'get-service-quota'): QUOTA_CHECKS,
    ('service-quotas', 'get-aws-default-service-quota'): QUOTA_CHECKS,
}


def instance_type(name, arch, vcpus, recovery=True):
    return {'InstanceType': name, 'ProcessorInfo': {'SupportedArchitectures': [arch]},
            'VCpuInfo': {'DefaultVCpus': vcpus}, 'AutoRecoverySupported': recovery}


class FakeAws:
    """Answers each describe/get call from editable state, like the real filters do; records every call."""

    def __init__(self, region):
        self.region = region
        self.calls = []
        self.denied = set()
        self.json_errors = False
        self.overrides = {}
        self.zones = [region + z for z in 'abc']
        self.default_subnets = []
        self.types = {t['InstanceType']: t for t in (
            instance_type('m7g.large', 'arm64', 2), instance_type('m7i.large', 'x86_64', 2),
            instance_type('t3.micro', 'x86_64', 2), instance_type('c7g.xlarge', 'arm64', 4),
            instance_type('g5g.xlarge', 'arm64', 4))}
        self.offered = {t: list(self.zones) for t in self.types}
        self.valkey = [{'Engine': 'valkey', 'EngineVersion': '9.0', 'CacheParameterGroupFamily': 'valkey9'}]
        self.certificate = 'ISSUED'
        self.images = {
            'ami-0123456789abcdef0': {'State': 'available', 'Architecture': 'arm64', 'ImageOwnerAlias': 'amazon',
                                      'Name': 'al2023-ami-2023.6.20241010.0-kernel-6.1-arm64'},
            'ami-0fedcba9876543210': {'State': 'available', 'Architecture': 'x86_64', 'ImageOwnerAlias': 'amazon',
                                      'Name': 'al2023-ami-2023.6.20241010.0-kernel-6.1-x86_64'}}
        self.instances = [{'InstanceType': 't3.micro'}]
        self.managed_instances = []
        self.cli_supports_managed = True
        self.capacity = []
        self.quotas = {'L-1216C47A': ('ec2', 32), 'L-0263D0A3': ('ec2', 5), 'L-F678F1CE': ('vpc', 5),
                       'L-A4707A72': ('vpc', 5), 'L-FE5A380F': ('vpc', 5), 'L-53DA6B97': ('elasticloadbalancing', 50)}
        self.no_applied = set()
        self.quota_errors = {}
        self.addresses = [{}]
        self.vpcs, self.igws = [ACCOUNT], [ACCOUNT]
        self.albs = 0
        self.nat_zones = []

    def fail(self, argv, code, message='an error'):
        if self.json_errors:
            stderr = json.dumps({'Code': code, 'Message': message}, indent=4) + '\n'
        else:
            stderr = '\naws: [ERROR]: An error occurred (%s) when calling the operation: %s\n' % (code, message)
        raise subprocess.CalledProcessError(254, argv, output=b'', stderr=stderr.encode())

    def __call__(self, argv, **kwargs):
        assert kwargs == {'stdin': subprocess.DEVNULL, 'stderr': subprocess.PIPE, 'timeout': 60}, kwargs
        cli, service, operation, *rest = argv
        assert cli == 'aws'
        assert rest[:4] == ['--region=' + self.region, '--output=json', '--no-cli-pager', '--no-cli-auto-prompt'], rest
        args = tuple(rest[4:])
        self.calls.append((service, operation, args))
        options, flags = {}, set()
        for arg in args:
            name, equals, value = arg.partition('=')
            assert name.startswith('--'), arg
            if equals:
                assert name not in options, arg
                options[name] = value
            else:
                flags.add(name)
        if (service, operation) in self.denied:
            self.fail(argv, 'AccessDenied', 'not authorized to perform this operation')
        if (service, operation) in self.overrides:
            return json.dumps(self.overrides[service, operation]).encode()
        return json.dumps(self.answer(argv, service, operation, options, flags)).encode()

    def answer(self, argv, service, operation, options, flags):
        assert flags <= {'--include-managed-resources'}, flags
        if operation == 'get-caller-identity':
            return {'Account': ACCOUNT, 'UserId': 'AIDA', 'Arn': 'arn:aws:iam::%s:user/operator' % ACCOUNT}
        if operation == 'describe-availability-zones':
            return {'AvailabilityZones': [{'ZoneName': z, 'State': 'available'} for z in reversed(self.zones)]}
        if operation == 'describe-subnets':
            return {'Subnets': [{'SubnetId': 'subnet-' + z, 'AvailabilityZone': z, 'DefaultForAz': z in self.default_subnets}
                                for z in self.zones]}
        if operation == 'describe-instance-types':
            name = options['--instance-types']
            if name not in self.types:
                self.fail(argv, 'InvalidInstanceType', 'The following supplied instance types do not exist')
            return {'InstanceTypes': [self.types[name]]}
        if operation == 'describe-instance-type-offerings':
            assert options['--location-type'] == 'availability-zone'
            name = options['--filters'].removeprefix('Name=instance-type,Values=')
            return {'InstanceTypeOfferings': [{'InstanceType': name, 'Location': z} for z in self.offered.get(name, [])]}
        if operation == 'describe-cache-engine-versions':
            assert options == {'--engine': 'valkey', '--engine-version': '9.0'}
            return {'CacheEngineVersions': self.valkey}
        if operation == 'describe-certificate':
            return {'Certificate': {'CertificateArn': options['--certificate-arn'], 'Status': self.certificate}}
        if operation == 'describe-images':
            image = self.images.get(options['--image-ids'])
            if image is None:
                self.fail(argv, 'InvalidAMIID.NotFound', 'The image id does not exist')
            return {'Images': [dict(image, ImageId=options['--image-ids'])]}
        if operation == 'describe-instances':
            assert options == {'--filters': 'Name=instance-state-name,Values=pending,running'}
            if flags and not self.cli_supports_managed:
                raise subprocess.CalledProcessError(252, argv, output=b'', stderr=OLD_CLI_STDERR.encode())
            visible = self.instances + (self.managed_instances if flags else [])
            return {'Reservations': [{'Instances': visible}]}
        if operation == 'describe-capacity-reservations':
            states = options['--filters'].removeprefix('Name=state,Values=').split(',')
            return {'CapacityReservations': [r for r in self.capacity if r['State'] in states]}
        if operation in ('get-service-quota', 'get-aws-default-service-quota'):
            code, service = options['--quota-code'], options['--service-code']
            if self.quotas[code][0] != service:
                self.fail(argv, 'NoSuchResourceException', 'The request failed because the specified service does not exist.')
            if operation == 'get-service-quota' and code in self.no_applied:
                self.fail(argv, 'NoSuchResourceException', 'The request failed because the quota was not found.')
            quota = {'QuotaCode': code, 'ServiceCode': service, 'Value': float(self.quotas[code][1])}
            if code in self.quota_errors:
                quota['ErrorReason'] = self.quota_errors[code]
            return {'Quota': quota}
        if operation == 'describe-addresses':
            return {'Addresses': self.addresses}
        if operation == 'describe-vpcs':
            return {'Vpcs': [{'VpcId': 'vpc-%d' % i, 'OwnerId': o} for i, o in enumerate(self.vpcs)]}
        if operation == 'describe-internet-gateways':
            return {'InternetGateways': [{'InternetGatewayId': 'igw-%d' % i, 'OwnerId': o} for i, o in enumerate(self.igws)]}
        if operation == 'describe-nat-gateways':
            assert options == {'--filter': 'Name=state,Values=pending,available,deleting'}
            return {'NatGateways': [{'SubnetId': 'subnet-' + z} for z in self.nat_zones]}
        if operation == 'describe-load-balancers':
            return {'LoadBalancers': [{'Type': 'application'}] * self.albs + [{'Type': 'network'}, {'Type': 'gateway'}]}
        raise AssertionError('unexpected operation ' + operation)


class PreflightTest(unittest.TestCase):
    def setUp(self):
        guard = patch.object(socket, 'socket', side_effect=AssertionError('preflight opened a socket'))
        guard.start()
        self.addCleanup(guard.stop)
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.region = 'us-east-1'
        self.stack = 'relais-preview'
        self.aws = FakeAws(self.region)
        self.params = {'AlertEmail': 'ops@example.org', 'ReleaseVersion': '0.5.0', 'ArchiveSHA256': DIGEST, 'ImageId': 'ami-0123456789abcdef0',
                       'CertificateArn': 'arn:aws:acm:us-east-1:%s:certificate/0f0e0d0c-0000-4000-8000-000000000000' % ACCOUNT}
        self.checksums = '%s  relais_0.5.0_linux_arm64.tar.gz\n%s  relais_0.5.0_linux_amd64.tar.gz\n' % (DIGEST, 'ef' * 32)

    def run_preflight(self):
        params = Path(self.dir.name, 'params.json')
        params.write_text(json.dumps([{'ParameterKey': k, 'ParameterValue': v} for k, v in self.params.items()]))
        checksums = Path(self.dir.name, 'checksums.txt')
        checksums.write_text(self.checksums)
        out = io.StringIO()
        argv = ['--region', self.region, '--stack-name', self.stack, '--parameters', str(params), '--checksums', str(checksums)]
        with patch('subprocess.check_output', side_effect=self.aws):
            code = preflight.main(argv, out)
        lines = out.getvalue().splitlines()
        results = {}
        for line in lines[:-1]:
            status, name, rest = re.fullmatch(r'(PASS|WARN|FAIL) ([a-z.-]+): (.*)', line).groups()
            results[name] = (status, rest)
        self.assertEqual(list(results), CHECKS)
        statuses = [r[0] for r in results.values()]
        self.assertEqual(lines[-1], 'preflight: %d failed, %d warnings, %d passed'
                         % (statuses.count('FAIL'), statuses.count('WARN'), statuses.count('PASS')))
        self.assertEqual(code, 1 if 'FAIL' in statuses else 0)
        return code, results

    def expect(self, name, status, *fragments):
        """Exactly one check has the given status; every other check passes."""
        code, results = self.run_preflight()
        self.assertEqual(results[name][0], status, results[name])
        if status != 'PASS':
            self.assertIn(' Fix: ', results[name][1])
        for fragment in fragments:
            self.assertIn(fragment, results[name][1])
        others = {n: r for n, r in results.items() if n != name and r[0] != 'PASS'}
        self.assertEqual(others, {})
        return results[name][1]

    # Pass cases.
    def test_every_branch_passes(self):
        expected = {('lean', False): (10, 3), ('lean', True): (8, 2), ('resilience', False): (14, 4), ('resilience', True): (12, 3)}
        for (profile, custom), (vcpu, eips) in expected.items():
            for arch, image in (('arm64', 'ami-0123456789abcdef0'), ('x86_64', 'ami-0fedcba9876543210')):
                with self.subTest(profile=profile, custom=custom, arch=arch):
                    self.params.update(Profile=profile, Architecture=arch, ImageId=image,
                                       ArchiveSHA256=DIGEST if arch == 'arm64' else 'ef' * 32)
                    for key in CUSTOM:
                        self.params.pop(key, None)
                    if custom:
                        self.params.update(CUSTOM)
                    code, results = self.run_preflight()
                    self.assertEqual({r[0] for r in results.values()}, {'PASS'}, results)
                    self.assertIn('needs %d vCPU; 2 in use' % vcpu, results['quota.vcpu'][1])
                    self.assertIn('needs %d Elastic IPs' % eips, results['quota.elastic-ip'][1])
                    zones = 'us-east-1a, us-east-1b;' if profile == 'resilience' else 'us-east-1a;'
                    self.assertIn(zones, results['quota.nat-gateway'][1])

    def test_alarms_without_a_destination_warn(self):
        del self.params['AlertEmail']
        self.expect('alerts.destination', 'WARN', 'NOBODY WILL BE NOTIFIED', 'AlertEmail or AlertTopicArn')
        self.params['EnableDefaultAlarms'] = 'false'
        self.expect('alerts.destination', 'PASS', 'alarms are off')
        self.params.update(EnableDefaultAlarms='true', AlertTopicArn='arn:aws:sns:us-east-1:%s:ops' % ACCOUNT)
        self.expect('alerts.destination', 'PASS')
        self.params.update(AlertTopicArn='', AlertEmail='ops@example.org')
        code, results = self.run_preflight()
        self.assertEqual(results['alerts.destination'][0], 'PASS')
        self.assertNotIn('ops@example.org', str(results), 'the address is never printed')

    def test_alert_destinations_the_template_refuses_fail(self):
        template = (ROOT / 'preview.yaml').read_text()
        topic = 'arn:aws:sns:us-east-1:%s:ops' % ACCOUNT
        for name, pattern in preflight.ALERT_PATTERNS.items():
            self.assertIn("  %s:\n    Type: String\n" % name, template)
            self.assertIn('    AllowedPattern: %s\n' % pattern, template)
        for email, arn in (('****', ''), ('ops@example', ''), ('', topic + '.fifo'), ('ops@example.org', topic)):
            self.params.update(AlertEmail=email, AlertTopicArn=arn)
            self.expect('alerts.destination', 'FAIL', 'template refuses')

    def test_scheduled_calls_the_template_refuses_fail(self):
        self.expect('alerts.test-call', 'PASS', 'is off')
        self.params['CheckCallURL'] = 'https://calls.example.org/calls'
        for release, alarms, status, text in (
                ('0.6.1', 'true', 'PASS', 'a release that supports it'),
                ('0.5.0', 'true', 'FAIL', 'template refuses CheckCallURL with ReleaseVersion 0.5.0 and 0.6.0'),
                ('0.6.0', 'true', 'FAIL', 'template refuses CheckCallURL with ReleaseVersion 0.5.0 and 0.6.0'),
                ('0.6.1', 'false', 'FAIL', 'template refuses CheckCallURL with EnableDefaultAlarms=false')):
            self.params.update(ReleaseVersion=release, EnableDefaultAlarms=alarms)
            result = self.run_preflight()[1]['alerts.test-call']
            self.assertEqual(result[0], status)
            self.assertIn(text, result[1])
        for url in ('http://calls.example.org/calls', 'https://calls.example.org/calls/'):
            self.params['CheckCallURL'] = url
            result = self.run_preflight()[1]['alerts.destination']
            self.assertEqual(result[0], 'FAIL')
            self.assertIn('CheckCallURL is not valid', result[1])

    def test_custom_agent_without_artifact_uses_one_relay(self):
        self.params['WorkerAgent'] = 'delayed-loopback/v1'
        code, results = self.run_preflight()
        self.assertIn('needs 8 vCPU', results['quota.vcpu'][1])
        self.assertIn('needs 2 Elastic IPs', results['quota.elastic-ip'][1])

    def test_only_read_operations_and_documented_permissions(self):
        self.aws.no_applied.add('L-53DA6B97')
        self.run_preflight()
        used = {(service, operation) for service, operation, _ in self.aws.calls}
        self.assertEqual(used, set(preflight.ACTIONS))
        self.assertEqual(set(READERS), set(preflight.ACTIONS))
        self.assertTrue(all(op.startswith(('describe-', 'get-')) for _, op in used))
        readme = (ROOT / 'README.md').read_text()
        section = readme.split('## Preflight before creation', 1)[1].split('\n## ', 1)[0]
        documented = set(re.findall(r'`([a-z0-9-]+:[A-Za-z]+)`', section))
        self.assertEqual(documented, set(preflight.ACTIONS.values()))

    def test_every_cli_argument_is_one_option_value_item(self):
        self.run_preflight()
        for service, operation, args in self.aws.calls:
            for arg in args:
                self.assertTrue(re.fullmatch(r'--[a-z-]+=\S+', arg) or arg == '--include-managed-resources',
                                (operation, arg))

    # Argument injection.
    def test_hostile_image_id_never_reaches_the_cli(self):
        for value in ('--endpoint-url=http://127.0.0.1:9', 'ami-0123 --region=eu-west-1', 'ami-0123456789abcdef', 'ami-ABCDEF01'):
            with self.subTest(value=value):
                self.aws.calls.clear()
                self.params['ImageId'] = value
                self.expect('version.image', 'FAIL', 'is not an AMI ID', 'set ImageId to an AMI ID')
                self.assertNotIn('describe-images', {op for _, op, _ in self.aws.calls})

    def test_hostile_instance_type_never_reaches_the_cli(self):
        for value in ('--region=eu-west-1', 'm7g.large --endpoint-url=http://x', 'M7G.large', 'm7g'):
            with self.subTest(value=value):
                self.aws.calls.clear()
                self.params['ArmInstanceType'] = value
                code, results = self.run_preflight()
                self.assertEqual((code, results['region.instance-type'][0], results['quota.vcpu'][0]), (1, 'FAIL', 'FAIL'))
                self.assertIn('set ArmInstanceType to an instance type', results['region.instance-type'][1])
                self.assertFalse([a for _, _, args in self.aws.calls for a in args if value in a])

    def test_aws_instance_types_are_validated_before_use(self):
        self.aws.instances.append({'InstanceType': '--endpoint-url=http://x'})
        self.expect('quota.vcpu', 'FAIL', 'unexpected AWS response', 'malformed instance type')

    # One failure per check.
    def test_stack_name(self):
        for name in ('Relais', 'a' * 25, 'relais--preview', 'relais-', '1relais', 'relais_preview'):
            with self.subTest(name=name):
                self.stack = name
                self.expect('stack.name', 'FAIL', 'prefixes IAM role names')
        self.stack = 'a' * 24
        self.expect('stack.name', 'PASS')

    def test_untested_region_warns_and_real_checks_decide(self):
        self.region = 'eu-west-1'
        self.aws = FakeAws(self.region)
        self.params['CertificateArn'] = self.params['CertificateArn'].replace('us-east-1', 'eu-west-1')
        text = self.expect('region.tested', 'WARN')
        self.assertTrue(text.startswith('region eu-west-1 has not been tested by the project; the checks below still apply.'))
        self.aws.valkey = []
        code, results = self.run_preflight()
        self.assertEqual((code, results['region.tested'][0], results['region.valkey'][0]), (1, 'WARN', 'FAIL'))

    def test_one_zone_fails(self):
        self.aws.zones = ['us-east-1a']
        code, results = self.run_preflight()
        self.assertEqual((code, results['region.zones'][0]), (1, 'FAIL'))
        self.assertIn('at least two Availability Zones', results['region.zones'][1])

    def test_get_azs_uses_default_subnet_zones(self):
        self.aws.default_subnets = ['us-east-1a', 'us-east-1c']
        self.aws.offered['m7g.large'] = ['us-east-1a', 'us-east-1c']
        self.aws.nat_zones = ['us-east-1b'] * 5
        self.expect('region.zones', 'PASS', 'us-east-1a and us-east-1c', 'candidates: us-east-1a, us-east-1c')

    def test_instance_type_not_offered(self):
        self.aws.offered['m7g.large'] = ['us-east-1a', 'us-east-1c']
        self.expect('region.instance-type', 'FAIL', 'not offered in us-east-1b', 'choose an instance type offered')

    def test_instance_type_missing_in_unselected_zone_warns(self):
        self.aws.offered['m7g.large'] = ['us-east-1a', 'us-east-1b']
        self.expect('region.instance-type', 'WARN', 'could not verify', 'us-east-1c', 'does not guarantee')

    def test_instance_type_architecture_and_recovery(self):
        self.params['ArmInstanceType'] = 't3.micro'
        code, results = self.run_preflight()
        self.assertEqual((code, results['region.instance-type'][0]), (1, 'FAIL'))
        self.assertIn('does not support Architecture arm64', results['region.instance-type'][1])
        self.params['ArmInstanceType'] = 'm7g.large'
        self.aws.types['m7g.large']['AutoRecoverySupported'] = False
        self.expect('region.instance-type', 'FAIL', 'automatic instance recovery')

    def test_unknown_instance_type(self):
        self.params['ArmInstanceType'] = 'm99g.large'
        code, results = self.run_preflight()
        self.assertEqual((code, results['region.instance-type'][0], results['quota.vcpu'][0]), (1, 'FAIL', 'FAIL'))
        self.assertIn('InvalidInstanceType', results['region.instance-type'][1])
        self.assertIn('correct the value', results['region.instance-type'][1])

    def test_valkey_missing(self):
        self.aws.valkey = [{'Engine': 'valkey', 'EngineVersion': '9.0.1', 'CacheParameterGroupFamily': 'valkey8'}]
        self.expect('region.valkey', 'FAIL', 'Valkey 9.0', 'tested: us-east-1')

    def test_certificate(self):
        arn = self.params['CertificateArn']
        self.params['CertificateArn'] = arn.replace('us-east-1', 'us-west-2')
        self.expect('region.certificate', 'FAIL', 'issue or import the ACM certificate in us-east-1')
        self.assertNotIn('describe-certificate', {op for _, op, _ in self.aws.calls})
        self.params['CertificateArn'] = arn + ' --endpoint-url=http://x'
        self.expect('region.certificate', 'FAIL', 'not an ACM certificate ARN')
        self.params['CertificateArn'] = arn
        self.aws.certificate = 'PENDING_VALIDATION'
        self.expect('region.certificate', 'FAIL', 'PENDING_VALIDATION', 'ISSUED')

    def test_release_version(self):
        for version in ('0.4.9', 'v0.5.0', '0.5', '0.10.0-rc1'):
            with self.subTest(version=version):
                self.params['ReleaseVersion'] = version
                self.checksums = '%s  relais_%s_linux_arm64.tar.gz\n' % (DIGEST, version)
                self.expect('version.release', 'FAIL', '0.5.0 or newer')
        self.params['ReleaseVersion'] = '0.12.3'
        self.checksums = '%s  relais_0.12.3_linux_arm64.tar.gz\n' % DIGEST
        self.expect('version.release', 'PASS')

    def test_archive_digest(self):
        self.params['ArchiveSHA256'] = 'cd' * 32
        self.expect('version.archive', 'FAIL', 'set ArchiveSHA256 to ' + DIGEST)
        self.params['ArchiveSHA256'] = DIGEST
        self.checksums = '%s  relais_0.5.0_linux_amd64.tar.gz\n' % DIGEST
        self.expect('version.archive', 'FAIL', 'no entry for relais_0.5.0_linux_arm64.tar.gz', 'release v0.5.0')
        self.checksums = '%s  relais_0.5.0_linux_arm64.tar.gz\n%s *relais_0.5.0_linux_arm64.tar.gz\n' % (DIGEST, 'ef' * 32)
        self.expect('version.archive', 'FAIL', 'conflicting entries')

    def test_image(self):
        image = self.aws.images['ami-0123456789abcdef0']
        for change, fragment in (({'Architecture': 'x86_64'}, 'architecture x86_64'),
                                 ({'Name': 'al2023-ami-minimal-2023.6.20241010.0-kernel-6.1-arm64'}, 'not a standard AL2023'),
                                 ({'Name': 'al2023-ami-ecs-hvm-2023.0.20241010-kernel-6.1-arm64'}, 'not a standard AL2023'),
                                 ({'ImageOwnerAlias': 'aws-marketplace'}, 'not owned by Amazon'),
                                 ({'State': 'deregistered'}, 'state deregistered')):
            with self.subTest(change=change), patch.dict(image, change):
                self.expect('version.image', 'FAIL', fragment, 'standard AL2023 arm64 AMI')
        del image['ImageOwnerAlias']
        self.expect('version.image', 'FAIL', 'not owned by Amazon')
        self.params['ImageId'] = 'ami-00000000000000000'
        code, results = self.run_preflight()
        self.assertEqual(results['version.image'][0], 'FAIL')
        self.assertIn('InvalidAMIID.NotFound', results['version.image'][1])

    def test_vcpu_quota(self):
        self.aws.quotas['L-1216C47A'] = ('ec2', 11)
        self.expect('quota.vcpu', 'FAIL', 'needs 10 vCPU; 2 in use', 'request Running On-Demand Standard', '>= 12',
                    'L-1216C47A')
        self.aws.quotas['L-1216C47A'] = ('ec2', 12)
        self.expect('quota.vcpu', 'PASS')

    def test_vcpu_usage_excludes_spot_and_other_families(self):
        self.aws.instances = [{'InstanceType': 't3.micro'}, {'InstanceType': 'c7g.xlarge', 'InstanceLifecycle': 'spot'},
                              {'InstanceType': 'g5g.xlarge'}]
        self.expect('quota.vcpu', 'PASS', 'needs 10 vCPU; 2 in use')

    def test_capacity_reservations_count_reserved_total_in_every_quota_state(self):
        def reservation(state, total=2, available=0, owner=ACCOUNT, cr_id='cr-1'):
            entry = {'CapacityReservationId': cr_id, 'State': state, 'OwnerId': owner, 'InstanceType': 'c7g.xlarge',
                     'TotalInstanceCount': total, 'AvailableInstanceCount': available}
            if state == 'scheduled':
                # Before its start date a future-dated reservation has no instances, only its commitment.
                entry.update(TotalInstanceCount=0, AvailableInstanceCount=0, CommitmentInfo={'CommittedInstanceCount': total})
            return entry
        # States that count toward the On-Demand quota, as listed in the AWS Capacity Reservations guide.
        for state in ('assessing', 'scheduled', 'pending', 'active', 'delayed'):
            with self.subTest(state=state):
                # Fully used by another account: available 0, still 2 x 4 vCPU on this account's quota.
                self.aws.capacity = [reservation(state)]
                self.expect('quota.vcpu', 'PASS', 'needs 10 vCPU; 10 in use')
        for state in ('cancelled', 'expired', 'failed', 'unsupported', 'payment-failed'):
            with self.subTest(state=state):
                self.aws.capacity = [reservation(state)]
                self.expect('quota.vcpu', 'PASS', 'needs 10 vCPU; 2 in use')
        self.aws.capacity = [reservation('active', owner='210987654321', cr_id='cr-shared')]
        self.expect('quota.vcpu', 'PASS', 'needs 10 vCPU; 2 in use')
        # An instance in a counted reservation is part of its total; one in another owner's reservation is not.
        self.aws.capacity = [reservation('active'), reservation('active', owner='210987654321', cr_id='cr-shared')]
        self.aws.instances = [{'InstanceType': 'c7g.xlarge', 'CapacityReservationId': 'cr-1'},
                              {'InstanceType': 'c7g.xlarge', 'CapacityReservationId': 'cr-shared'}]
        self.expect('quota.vcpu', 'PASS', 'needs 10 vCPU; 12 in use')
        self.aws.quotas['L-1216C47A'] = ('ec2', 21)
        self.expect('quota.vcpu', 'FAIL', '>= 22')

    def test_reservation_never_counts_less_than_its_running_instances(self):
        self.aws.capacity = [{'CapacityReservationId': 'cr-1', 'State': 'active', 'OwnerId': ACCOUNT,
                              'InstanceType': 'c7g.xlarge', 'TotalInstanceCount': 1, 'AvailableInstanceCount': 0}]
        self.aws.instances = [{'InstanceType': 'c7g.xlarge', 'CapacityReservationId': 'cr-1'}] * 2
        self.expect('quota.vcpu', 'PASS', 'needs 10 vCPU; 8 in use')
        self.aws.quotas['L-1216C47A'] = ('ec2', 14)
        self.expect('quota.vcpu', 'FAIL', '>= 18')

    def test_hidden_managed_instances_count(self):
        self.aws.managed_instances = [{'InstanceType': 'c7g.xlarge'}, {'InstanceType': 'c7g.xlarge'}]
        self.aws.quotas['L-1216C47A'] = ('ec2', 16)
        self.expect('quota.vcpu', 'FAIL', 'needs 10 vCPU; 10 in use', '>= 20')

    def test_cli_without_managed_flag_never_passes(self):
        self.aws.cli_supports_managed = False
        self.expect('quota.vcpu', 'WARN', 'could not verify managed instances', 'upgrade the aws CLI')
        self.aws.quotas['L-1216C47A'] = ('ec2', 11)
        self.expect('quota.vcpu', 'FAIL', '>= 12')

    def test_vcpu_non_standard_family(self):
        self.params['ArmInstanceType'] = 'g5g.xlarge'
        self.expect('quota.vcpu', 'FAIL', 'Standard-family')

    def test_no_applied_quota_value_warns_or_fails(self):
        for json_errors in (False, True):
            with self.subTest(json_errors=json_errors):
                self.aws = FakeAws(self.region)
                self.aws.json_errors = json_errors
                self.aws.no_applied.add('L-0263D0A3')
                self.expect('quota.elastic-ip', 'WARN', 'could not verify the applied value', 'Service Quotas console')
                self.aws.addresses = [{}] * 3
                self.expect('quota.elastic-ip', 'FAIL', 'used the AWS default', '>= 6')
                self.aws.no_applied = {'L-FE5A380F'}
                self.aws.addresses = [{}]
                self.expect('quota.nat-gateway', 'WARN', 'could not verify the applied value')

    def test_quota_error_reason_never_passes(self):
        for code, name in (('L-1216C47A', 'quota.vcpu'), ('L-FE5A380F', 'quota.nat-gateway'), ('L-53DA6B97', 'quota.alb')):
            with self.subTest(name=name):
                self.aws.quota_errors = {code: {'ErrorCode': 'DEPENDENCY_THROTTLING_ERROR', 'ErrorMessage': 'throttled'}}
                self.expect(name, 'FAIL', 'DEPENDENCY_THROTTLING_ERROR')
                # Both ErrorReason members are optional; an empty reason beside a value is still an error.
                self.aws.quota_errors = {code: {}}
                self.expect(name, 'FAIL', 'unknown error')

    def test_quota_service_codes(self):
        for code, (service, _) in self.aws.quotas.items():
            self.assertEqual(next(s for s, c, _ in preflight.QUOTAS.values() if c == code), service)

    def test_region_quotas(self):
        for name, field, value, fragment in (('quota.elastic-ip', 'addresses', [{}] * 3, 'retained from deleted stacks'),
                                             ('quota.vpc', 'vpcs', [ACCOUNT] * 5, 'VPCs per Region'),
                                             ('quota.internet-gateway', 'igws', [ACCOUNT] * 5, 'Internet gateways per Region'),
                                             ('quota.alb', 'albs', 50, 'Application Load Balancers per Region')):
            with self.subTest(name=name):
                fake = copy.deepcopy(self.aws)
                setattr(self.aws, field, value)
                self.expect(name, 'FAIL', fragment)
                self.aws = fake

    def test_only_owned_and_quota_counted_resources(self):
        self.aws.addresses = [{}, {'PublicIpv4Pool': 'amazon'}] + [{'PublicIpv4Pool': 'ipv4pool-ec2-0123456789abcdef0'}] * 3
        self.aws.vpcs = [ACCOUNT] * 4 + ['210987654321'] * 3
        self.aws.igws = [ACCOUNT] * 4 + ['210987654321'] * 3
        self.aws.albs = 49
        code, results = self.run_preflight()
        self.assertEqual({r[0] for r in results.values()}, {'PASS'}, results)
        for name, text in (('quota.elastic-ip', 'needs 3 Elastic IPs; 2 in use'), ('quota.vpc', 'needs 1 VPC; 4 in use'),
                           ('quota.internet-gateway', 'needs 1 internet gateway; 4 in use'),
                           ('quota.alb', 'needs 1 Application Load Balancer; 49 in use')):
            self.assertIn(text, results[name][1])

    def test_nat_quota_per_zone(self):
        self.aws.nat_zones = ['us-east-1a'] * 5
        self.expect('quota.nat-gateway', 'FAIL', 'us-east-1a', 'request NAT gateways per Availability Zone >= 6')
        self.aws.nat_zones = ['us-east-1b'] * 5
        self.expect('quota.nat-gateway', 'WARN', 'could not verify', 'us-east-1b')
        self.params['Profile'] = 'resilience'
        self.expect('quota.nat-gateway', 'FAIL', 'us-east-1b')

    def test_malformed_responses_fail_only_their_checks(self):
        cases = (
            ('quota.nat-gateway', ('ec2', 'describe-nat-gateways'),
             {'NatGateways': [{'SubnetId': 'subnet-us-east-1a'}] * 4 + [{'SubnetId': 'subnet-unknown'}]}),
            ('quota.nat-gateway', ('ec2', 'describe-nat-gateways'), {'NatGateways': [{}]}),
            ('quota.alb', ('elbv2', 'describe-load-balancers'), {'LoadBalancers': [{'Type': 'application'}] * 49 + [{}]}),
            ('quota.alb', ('elbv2', 'describe-load-balancers'), {'LoadBalancers': [None]}),
            ('quota.elastic-ip', ('ec2', 'describe-addresses'), {'Addresses': {}}),
            ('quota.elastic-ip', ('ec2', 'describe-addresses'), {'Addresses': [{'PublicIpv4Pool': None}]}),
            ('quota.vpc', ('ec2', 'describe-vpcs'), {'Vpcs': [{'VpcId': 'vpc-1'}]}),
            ('quota.vpc', ('ec2', 'describe-vpcs'), {'Vpcs': [{'VpcId': 'vpc-%d' % i, 'OwnerId': ACCOUNT} for i in range(4)]
                                                    + [{'VpcId': 'vpc-4', 'OwnerId': ''}]}),
            ('quota.internet-gateway', ('ec2', 'describe-internet-gateways'), {'InternetGateways': [{'OwnerId': '12345'}]}),
            ('quota.elastic-ip', ('ec2', 'describe-addresses'), {'Addresses': [{}, {}, {'PublicIpv4Pool': ''}]}),
            ('quota.vcpu', ('ec2', 'describe-capacity-reservations'), {'CapacityReservations': [
                {'CapacityReservationId': 'cr-1', 'State': 'active', 'OwnerId': '', 'InstanceType': 'c7g.xlarge',
                 'TotalInstanceCount': 2}]}),
            ('quota.alb', ('elbv2', 'describe-load-balancers'), {'LoadBalancers': [{'Type': 'application'}] * 49 + [{'Type': ''}]}),
            ('region.valkey', ('elasticache', 'describe-cache-engine-versions'),
             {'CacheEngineVersions': [{'Engine': 'valkey', 'EngineVersion': '9.0.invalid', 'CacheParameterGroupFamily': 'valkey9'}]}),
            ('region.valkey', ('elasticache', 'describe-cache-engine-versions'),
             {'CacheEngineVersions': [{'Engine': 'valkey', 'EngineVersion': '9.1', 'CacheParameterGroupFamily': 'valkey9'}]}),
            ('region.certificate', ('acm', 'describe-certificate'), {'Certificate': None}),
            ('version.image', ('ec2', 'describe-images'), {'Images': [{'ImageId': 'ami-0123456789abcdef0'}]}),
            ('region.instance-type', ('ec2', 'describe-instance-type-offerings'),
             {'InstanceTypeOfferings': [{'InstanceType': 'm7g.large'}]}),
        )
        for name, operation, reply in cases:
            with self.subTest(name=name, reply=reply):
                self.aws.overrides = {operation: reply}
                self.expect(name, 'FAIL', 'unexpected AWS response', 'check this by hand')
        self.aws.overrides = {}
        zero = copy.deepcopy(self.aws.types['m7g.large'])
        zero['VCpuInfo']['DefaultVCpus'] = 0
        self.aws.types['m7g.large'] = zero
        code, results = self.run_preflight()
        self.assertEqual((results['region.instance-type'][0], results['quota.vcpu'][0]), ('FAIL', 'FAIL'))
        self.assertIn('DefaultVCpus is not positive', results['quota.vcpu'][1])
        self.aws.types['m7g.large']['VCpuInfo']['DefaultVCpus'] = 2
        self.aws.zones = ['us-east-1a', 'us-east-1a']
        code, results = self.run_preflight()
        self.assertEqual({n for n, r in results.items() if r[0] == 'FAIL'},
                         {'region.zones', 'region.instance-type', 'quota.nat-gateway'})
        self.assertIn('duplicate zone names', results['region.zones'][1])
        self.aws.zones = ['us-east-1a', 'us-east-1b', 'us-east-1c']
        self.aws.default_subnets = list(self.aws.zones)
        subnets = [{'SubnetId': 'subnet-' + z, 'AvailabilityZone': z, 'DefaultForAz': True} for z in self.aws.zones]
        for duplicate in (dict(subnets[0], DefaultForAz=False), dict(subnets[0])):
            with self.subTest(duplicate=duplicate):
                self.aws.overrides = {('ec2', 'describe-subnets'): {'Subnets': subnets + [duplicate]}}
                code, results = self.run_preflight()
                self.assertEqual({n for n, r in results.items() if r[0] == 'FAIL'},
                                 {'region.zones', 'region.instance-type', 'quota.nat-gateway'})
                self.assertIn('duplicate subnet IDs', results['region.zones'][1])
        self.aws.default_subnets = []
        self.aws.overrides = {('service-quotas', 'get-service-quota'): {'Quota': {'QuotaCode': 'L-1216C47A'}}}
        code, results = self.run_preflight()
        self.assertEqual({n for n, r in results.items() if r[0] == 'FAIL'}, set(QUOTA_CHECKS))

    def test_unencodable_values_never_stop_the_output(self):
        self.params['ArmInstanceType'] = 'm7g.large\uff0e'
        self.aws.valkey = [{'Engine': 'valkey', 'EngineVersion': '9.\udcff', 'CacheParameterGroupFamily': 'valkey9'}]
        params = Path(self.dir.name, 'params.json')
        params.write_text(json.dumps([{'ParameterKey': k, 'ParameterValue': v} for k, v in self.params.items()]))
        checksums = Path(self.dir.name, 'checksums.txt')
        checksums.write_text(self.checksums)
        raw = io.BytesIO()
        out = io.TextIOWrapper(raw, encoding='ascii')
        with patch('subprocess.check_output', side_effect=self.aws):
            code = preflight.main(['--region', self.region, '--stack-name', self.stack, '--parameters', str(params),
                                   '--checksums', str(checksums)], out)
        out.flush()
        lines = raw.getvalue().decode('ascii').splitlines()
        self.assertEqual((code, len(lines)), (1, len(CHECKS) + 1))
        self.assertIn('m7g.large\\uff0e', lines[CHECKS.index('region.instance-type')])
        self.assertIn('9.\\udcff', lines[CHECKS.index('region.valkey')])

    def test_a_crashing_check_does_not_stop_the_others(self):
        def crash(_):
            raise AttributeError("'NoneType' object has no attribute 'get'")
        checks = tuple((name, crash if name == 'region.valkey' else check) for name, check in preflight.Preflight.CHECKS)
        with patch.object(preflight.Preflight, 'CHECKS', checks):
            self.expect('region.valkey', 'FAIL', 'unexpected AWS response (AttributeError)')

    def test_every_denied_operation_fails_its_checks_and_names_its_action(self):
        for operation, action in preflight.ACTIONS.items():
            with self.subTest(action=action):
                self.aws = FakeAws(self.region)
                if operation == ('service-quotas', 'get-aws-default-service-quota'):
                    self.aws.no_applied = set(self.aws.quotas)
                self.aws.denied = {operation}
                code, results = self.run_preflight()
                self.assertEqual(code, 1)
                for name in READERS[operation]:
                    self.assertEqual(results[name][0], 'FAIL', (name, results[name]))
                    self.assertIn(action, results[name][1])
                    self.assertIn('grant the read-only action ' + action, results[name][1])
                self.assertEqual({n for n, r in results.items() if r[0] != 'PASS'}, set(READERS[operation]))

    def test_usage_errors(self):
        for params in ({'Unknown': 'x'}, {'Profile': 'large'}):
            with self.subTest(params=params):
                self.params.update(params)
                with self.assertRaises(SystemExit) as result, patch('sys.stderr', io.StringIO()):
                    self.run_preflight()
                self.assertEqual(result.exception.code, 2)
                for key in params:
                    self.params.pop(key)
        del self.params['ImageId']
        with self.assertRaises(SystemExit) as result, patch('sys.stderr', io.StringIO()):
            self.run_preflight()
        self.assertEqual(result.exception.code, 2)
        self.assertEqual(self.aws.calls, [])


class TemplateDrift(unittest.TestCase):
    """The script's copies of template facts must match preview.yaml."""

    def test_footprint_matches_every_branch(self):
        template = load()
        branches = [({}, True), (CUSTOM, False), ({'WorkerAgent': 'delayed-loopback/v1'}, False),
                    (dict(CUSTOM, WorkerAgent='delayed-loopback/v1'), False)]
        for profile in ('lean', 'resilience'):
            for parameters, relay_set in branches:
                resources = resolve(template, profile=profile, **parameters)
                types = [r['Type'] for r in resources.values()]
                group, = (r['Properties'] for r in resources.values() if r['Type'] == 'AWS::AutoScaling::AutoScalingGroup')
                self.assertEqual(group['MinSize'], group['MaxSize'])
                actual = {'instances': types.count('AWS::EC2::Instance') + int(group['DesiredCapacity']),
                          'eips': types.count('AWS::EC2::EIP'), 'nat_zones': types.count('AWS::EC2::NatGateway'),
                          'vpcs': types.count('AWS::EC2::VPC'), 'igws': types.count('AWS::EC2::InternetGateway'),
                          'albs': sum(1 for r in resources.values()
                                      if r['Type'] == 'AWS::ElasticLoadBalancingV2::LoadBalancer'
                                      and r['Properties']['Type'] == 'application')}
                self.assertEqual(preflight.footprint(profile, relay_set), actual, (profile, parameters))

    def test_parameters_defaults_and_patterns(self):
        parameters = load()['Parameters']
        self.assertEqual({k: str(v['Default']) for k, v in parameters.items() if 'Default' in v}, preflight.DEFAULTS)
        self.assertEqual(sorted(k for k, v in parameters.items() if 'Default' not in v), sorted(preflight.REQUIRED))
        self.assertEqual(parameters['ReleaseVersion']['AllowedPattern'], preflight.RELEASE_PATTERN)
        self.assertEqual(parameters['CertificateArn']['AllowedPattern'], preflight.CERTIFICATE_PATTERN)
        for name in ('ArmInstanceType', 'X86InstanceType'):
            self.assertTrue(preflight.INSTANCE_TYPE.fullmatch(parameters[name]['Default']))
        self.assertEqual(preflight.TESTED_REGIONS, ('us-east-1',))

    def test_store_engine_matches(self):
        resources = load()['Resources']
        self.assertEqual(resources['Store']['Properties']['EngineVersion'], preflight.VALKEY_VERSION)
        self.assertEqual(resources['StoreParameters']['Properties']['CacheParameterGroupFamily'], preflight.VALKEY_FAMILY)


if __name__ == '__main__':
    unittest.main()
