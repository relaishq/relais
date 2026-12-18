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
DIGEST = 'ab' * 32
CUSTOM = {'WorkerArtifactURL': 'https://artifacts.example.org/w', 'WorkerArtifactSHA256': 'cd' * 32}


def instance_type(name, arch, vcpus, recovery=True):
    return {'InstanceType': name, 'ProcessorInfo': {'SupportedArchitectures': [arch]},
            'VCpuInfo': {'DefaultVCpus': vcpus}, 'AutoRecoverySupported': recovery}


class FakeAws:
    """Answers each describe/get call from editable state; records every call."""

    def __init__(self, region):
        self.region = region
        self.calls = []
        self.denied = set()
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
        self.capacity = []
        self.quotas = {'L-1216C47A': 32, 'L-0263D0A3': 5, 'L-F678F1CE': 5, 'L-A4707A72': 5,
                       'L-FE5A380F': 5, 'L-53DA6B97': 50}
        self.no_applied = set()
        self.addresses, self.vpcs, self.igws, self.albs = 1, 1, 1, 0
        self.nat_zones = []

    def fail(self, argv, message):
        raise subprocess.CalledProcessError(254, argv, output=b'', stderr=message.encode())

    def __call__(self, argv, **kwargs):
        assert kwargs == {'stdin': subprocess.DEVNULL, 'stderr': subprocess.PIPE, 'timeout': 60}, kwargs
        cli, service, operation, *rest = argv
        assert cli == 'aws'
        assert rest[:6] == ['--region', self.region, '--output', 'json', '--no-cli-pager', '--no-cli-auto-prompt']
        args = tuple(rest[6:])
        self.calls.append((service, operation, args))
        if (service, operation) in self.denied:
            self.fail(argv, 'An error occurred (AccessDenied) when calling the operation: not authorized')
        return json.dumps(self.answer(argv, service, operation, args)).encode()

    def answer(self, argv, service, operation, args):
        if operation == 'describe-availability-zones':
            return {'AvailabilityZones': [{'ZoneName': z, 'State': 'available'} for z in reversed(self.zones)]}
        if operation == 'describe-subnets':
            return {'Subnets': [{'SubnetId': 'subnet-' + z, 'AvailabilityZone': z, 'DefaultForAz': z in self.default_subnets}
                                for z in self.zones]}
        if operation == 'describe-instance-types':
            assert args[0] == '--instance-types'
            if any(t not in self.types for t in args[1:]):
                self.fail(argv, 'An error occurred (InvalidInstanceType) when calling DescribeInstanceTypes')
            return {'InstanceTypes': [self.types[t] for t in args[1:]]}
        if operation == 'describe-instance-type-offerings':
            assert args[:3] == ('--location-type', 'availability-zone', '--filters')
            name = args[3].removeprefix('Name=instance-type,Values=')
            return {'InstanceTypeOfferings': [{'InstanceType': name, 'Location': z} for z in self.offered[name]]}
        if operation == 'describe-cache-engine-versions':
            assert args == ('--engine', 'valkey', '--engine-version', '9.0')
            return {'CacheEngineVersions': self.valkey}
        if operation == 'describe-certificate':
            return {'Certificate': {'CertificateArn': args[1], 'Status': self.certificate}}
        if operation == 'describe-images':
            image = self.images.get(args[1])
            return {'Images': [dict(image, ImageId=args[1])] if image else []}
        if operation == 'describe-instances':
            assert args == ('--filters', 'Name=instance-state-name,Values=pending,running')
            return {'Reservations': [{'Instances': self.instances}]}
        if operation == 'describe-capacity-reservations':
            return {'CapacityReservations': self.capacity}
        if operation in ('get-service-quota', 'get-aws-default-service-quota'):
            code = args[3]
            if operation == 'get-service-quota' and code in self.no_applied:
                self.fail(argv, 'An error occurred (NoSuchResourceException) when calling GetServiceQuota')
            return {'Quota': {'QuotaCode': code, 'ServiceCode': args[1], 'Value': float(self.quotas[code])}}
        if operation == 'describe-addresses':
            return {'Addresses': [{}] * self.addresses}
        if operation == 'describe-vpcs':
            return {'Vpcs': [{}] * self.vpcs}
        if operation == 'describe-internet-gateways':
            return {'InternetGateways': [{}] * self.igws}
        if operation == 'describe-nat-gateways':
            assert args == ('--filter', 'Name=state,Values=pending,available,deleting')
            return {'NatGateways': [{'SubnetId': 'subnet-' + z} for z in self.nat_zones]}
        if operation == 'describe-load-balancers':
            return {'LoadBalancers': [{'Type': 'application'}] * self.albs + [{'Type': 'network'}]}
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
        self.params = {'ReleaseVersion': '0.5.0', 'ArchiveSHA256': DIGEST, 'ImageId': 'ami-0123456789abcdef0',
                       'CertificateArn': 'arn:aws:acm:us-east-1:123456789012:certificate/0f0e0d0c-0000-4000-8000-000000000000'}
        self.checksums = '%s  relais_0.5.0_linux_arm64.tar.gz\n%s  relais_0.5.0_linux_amd64.tar.gz\n' % (DIGEST, 'ef' * 32)

    def run_preflight(self, extra_args=()):
        params = Path(self.dir.name, 'params.json')
        params.write_text(json.dumps([{'ParameterKey': k, 'ParameterValue': v} for k, v in self.params.items()]))
        checksums = Path(self.dir.name, 'checksums.txt')
        checksums.write_text(self.checksums)
        out = io.StringIO()
        argv = ['--region', self.region, '--stack-name', self.stack, '--parameters', str(params),
                '--checksums', str(checksums), *extra_args]
        with patch('subprocess.check_output', side_effect=self.aws):
            code = preflight.main(argv, out)
        lines = out.getvalue().splitlines()
        results = {}
        for line in lines[:-1]:
            status, name, rest = re.fullmatch(r'(PASS|WARN|FAIL) ([a-z.-]+): (.*)', line).groups()
            results[name] = (status, rest)
        self.assertEqual(list(results), CHECKS)
        self.assertRegex(lines[-1], r'^preflight: \d+ failed, \d+ warnings, \d+ passed$')
        return code, results

    def expect(self, name, status, *fragments):
        """Exactly one check has the given status; every other check passes."""
        code, results = self.run_preflight()
        self.assertEqual(code, 1 if status == 'FAIL' else 0, results)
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
        expected_vcpu = {('lean', False): 10, ('lean', True): 8, ('resilience', False): 14, ('resilience', True): 12}
        expected_eips = {('lean', False): 3, ('lean', True): 2, ('resilience', False): 4, ('resilience', True): 3}
        for (profile, custom), vcpu in expected_vcpu.items():
            for arch, image in (('arm64', 'ami-0123456789abcdef0'), ('x86_64', 'ami-0fedcba9876543210')):
                with self.subTest(profile=profile, custom=custom, arch=arch):
                    self.params.update(Profile=profile, Architecture=arch, ImageId=image,
                                       ArchiveSHA256=DIGEST if arch == 'arm64' else 'ef' * 32)
                    for key in CUSTOM:
                        self.params.pop(key, None)
                    if custom:
                        self.params.update(CUSTOM)
                    code, results = self.run_preflight()
                    self.assertEqual(code, 0, results)
                    self.assertEqual({r[0] for r in results.values()}, {'PASS'}, results)
                    self.assertIn('needs %d vCPU; 2 in use' % vcpu, results['quota.vcpu'][1])
                    self.assertIn('needs %d Elastic IPs' % expected_eips[profile, custom], results['quota.elastic-ip'][1])
                    zones = 'us-east-1a, us-east-1b;' if profile == 'resilience' else 'us-east-1a;'
                    self.assertIn(zones, results['quota.nat-gateway'][1])

    def test_only_read_operations_and_documented_permissions(self):
        self.aws.no_applied.add('L-53DA6B97')
        self.run_preflight()
        used = {(service, operation) for service, operation, _ in self.aws.calls}
        self.assertEqual(used, set(preflight.ACTIONS))
        self.assertTrue(all(op.startswith(('describe-', 'get-')) for _, op in used))
        readme = (ROOT / 'README.md').read_text()
        section = readme.split('## Preflight before creation', 1)[1].split('\n## ', 1)[0]
        documented = set(re.findall(r'`([a-z0-9-]+:[A-Za-z]+)`', section))
        self.assertEqual(documented, set(preflight.ACTIONS.values()))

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
        self.assertEqual(code, 1)
        self.assertEqual(results['region.zones'][0], 'FAIL')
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
        self.aws.offered['t3.micro'] = list(self.aws.zones)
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
        self.aws.valkey = [{'Engine': 'valkey', 'EngineVersion': '9.0', 'CacheParameterGroupFamily': 'valkey8'}]
        self.expect('region.valkey', 'FAIL', 'Valkey 9.0', 'tested: us-east-1')

    def test_certificate(self):
        arn = self.params['CertificateArn']
        self.params['CertificateArn'] = arn.replace('us-east-1', 'us-west-2')
        self.expect('region.certificate', 'FAIL', 'issue or import the ACM certificate in us-east-1')
        self.assertNotIn('describe-certificate', {op for _, op, _ in self.aws.calls})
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
        self.params['ImageId'] = 'ami-00000000000000000'
        self.expect('version.image', 'FAIL', 'was not found')

    def test_vcpu_quota(self):
        self.aws.quotas['L-1216C47A'] = 11
        self.expect('quota.vcpu', 'FAIL', 'needs 10 vCPU; 2 in use', 'request Running On-Demand Standard', '>= 12',
                    'L-1216C47A')
        self.aws.quotas['L-1216C47A'] = 12
        self.expect('quota.vcpu', 'PASS')

    def test_vcpu_usage_counts_reservations_not_spot_or_other_families(self):
        self.aws.instances = [{'InstanceType': 't3.micro'}, {'InstanceType': 'c7g.xlarge', 'InstanceLifecycle': 'spot'},
                              {'InstanceType': 'g5g.xlarge'}]
        self.aws.capacity = [{'InstanceType': 'c7g.xlarge', 'AvailableInstanceCount': 2}]
        self.expect('quota.vcpu', 'PASS', 'needs 10 vCPU; 10 in use')

    def test_vcpu_non_standard_family(self):
        self.params['ArmInstanceType'] = 'g5g.xlarge'
        self.expect('quota.vcpu', 'FAIL', 'Standard-family')

    def test_no_applied_quota_value_warns_or_fails(self):
        self.aws.no_applied.add('L-0263D0A3')
        self.expect('quota.elastic-ip', 'WARN', 'could not verify the applied value', 'Service Quotas console')
        self.aws.addresses = 3
        self.expect('quota.elastic-ip', 'FAIL', 'used the AWS default', '>= 6')
        self.aws.no_applied = {'L-FE5A380F'}
        self.aws.addresses = 1
        self.expect('quota.nat-gateway', 'WARN', 'could not verify the applied value')

    def test_region_quotas(self):
        for name, field, value, fragment in (('quota.elastic-ip', 'addresses', 3, 'retained from deleted stacks'),
                                             ('quota.vpc', 'vpcs', 5, 'VPCs per Region'),
                                             ('quota.internet-gateway', 'igws', 5, 'Internet gateways per Region'),
                                             ('quota.alb', 'albs', 50, 'Application Load Balancers per Region')):
            with self.subTest(name=name):
                fake = copy.deepcopy(self.aws)
                setattr(self.aws, field, value)
                self.expect(name, 'FAIL', fragment)
                self.aws = fake

    def test_nat_quota_per_zone(self):
        self.aws.nat_zones = ['us-east-1a'] * 5
        self.expect('quota.nat-gateway', 'FAIL', 'us-east-1a', 'request NAT gateways per Availability Zone >= 6')
        self.aws.nat_zones = ['us-east-1b'] * 5
        self.expect('quota.nat-gateway', 'WARN', 'could not verify', 'us-east-1b')
        self.params['Profile'] = 'resilience'
        self.expect('quota.nat-gateway', 'FAIL', 'us-east-1b')

    def test_every_operation_denied_fails_and_names_its_action(self):
        self.run_preflight()
        for operation, action in preflight.ACTIONS.items():
            if operation == ('service-quotas', 'get-aws-default-service-quota'):
                self.aws.no_applied = set(self.aws.quotas)
            with self.subTest(action=action):
                self.aws.denied = {operation}
                code, results = self.run_preflight()
                self.assertEqual(code, 1)
                denied = [r for r in results.values() if action in r[1]]
                self.assertTrue(denied and all(r[0] == 'FAIL' and 'grant the read-only action' in r[1] for r in denied))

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
        for profile in ('lean', 'resilience'):
            for custom in (False, True):
                resources = resolve(template, profile=profile, **(CUSTOM if custom else {}))
                types = [r['Type'] for r in resources.values()]
                group, = (r['Properties'] for r in resources.values() if r['Type'] == 'AWS::AutoScaling::AutoScalingGroup')
                self.assertEqual(group['MinSize'], group['MaxSize'])
                actual = {'instances': types.count('AWS::EC2::Instance') + int(group['DesiredCapacity']),
                          'eips': types.count('AWS::EC2::EIP'), 'nat_zones': types.count('AWS::EC2::NatGateway'),
                          'vpcs': types.count('AWS::EC2::VPC'), 'igws': types.count('AWS::EC2::InternetGateway'),
                          'albs': sum(1 for r in resources.values()
                                      if r['Type'] == 'AWS::ElasticLoadBalancingV2::LoadBalancer'
                                      and r['Properties']['Type'] == 'application')}
                self.assertEqual(preflight.footprint(profile, not custom), actual, (profile, custom))

    def test_parameters_defaults_and_release_floor(self):
        parameters = load()['Parameters']
        self.assertEqual({k: str(v['Default']) for k, v in parameters.items() if 'Default' in v}, preflight.DEFAULTS)
        self.assertEqual(sorted(k for k, v in parameters.items() if 'Default' not in v), sorted(preflight.REQUIRED))
        self.assertEqual(parameters['ReleaseVersion']['AllowedPattern'], preflight.RELEASE_PATTERN)
        self.assertEqual(preflight.TESTED_REGIONS, ('us-east-1',))

    def test_store_engine_matches(self):
        resources = load()['Resources']
        self.assertEqual(resources['Store']['Properties']['EngineVersion'], preflight.VALKEY_VERSION)
        self.assertEqual(resources['StoreParameters']['Properties']['CacheParameterGroupFamily'], preflight.VALKEY_FAMILY)


if __name__ == '__main__':
    unittest.main()
