#!/usr/bin/env python3
"""Read-only checks to run before creating the preview stack (deploy/aws/README.md#preflight-before-creation).

Uses only the AWS CLI's describe/get calls in one region and local files, and makes no AWS changes.
Every check prints PASS, WARN or FAIL; an unreadable or malformed fact is never a PASS.
"""
import argparse
from collections import Counter
import json
from pathlib import Path
import re
import subprocess
import sys

# Regions with paid-acceptance evidence. Other regions get a WARN; the API checks still decide.
TESTED_REGIONS = ('us-east-1',)
# preview.yaml ReleaseVersion AllowedPattern (CloudFormation matches the whole value).
RELEASE_PATTERN = r'0\.([5-9]|[1-9][0-9]+)\.[0-9]+|[1-9][0-9]*\.[0-9]+\.[0-9]+'
CERTIFICATE_PATTERN = r'arn:[a-z-]+:acm:[a-z0-9-]+:[0-9]{12}:certificate/[a-f0-9-]+'
DEFAULTS = {
    'Profile': 'lean', 'WorkerArtifactURL': '', 'WorkerArtifactSHA256': '', 'WorkerAgent': 'echo',
    'WorkerSecretArn': '',
    'Architecture': 'arm64', 'ArmInstanceType': 'm7g.large', 'X86InstanceType': 'm7i.large',
    'EnableSessionManager': 'false', 'EnableDefaultAlarms': 'true', 'AlertEmail': '', 'AlertTopicArn': '',
    'CheckCallURL': '', 'FailureReport': 'release',
    'WorkerCallCap': '2', 'SignalRateLimit': '100',
}
# preview.yaml's AllowedPattern of each alert setting.
ALERT_PATTERNS = {
    'AlertEmail': r'([A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+)?',
    'AlertTopicArn': r'(arn:[a-z-]+:sns:[a-z0-9-]+:[0-9]{12}:[A-Za-z0-9_-]{1,256})?',
    'CheckCallURL': r'(https://[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+/calls)?',
}
REQUIRED = ('ReleaseVersion', 'ArchiveSHA256', 'CertificateArn', 'ImageId')
VALKEY_VERSION, VALKEY_FAMILY = '9.0', 'valkey9'
STACK_NAME = re.compile(r'[a-z](?:[a-z0-9-]{0,22}[a-z0-9])?')
# Values from the parameters file or from AWS reach the CLI only after matching these.
IMAGE_ID = re.compile(r'ami-(?:[0-9a-f]{8}|[0-9a-f]{17})')
INSTANCE_TYPE = re.compile(r'[a-z][a-z0-9-]*\.[a-z0-9]+')
STANDARD_AMI = {'arm64': re.compile(r'al2023-ami-2023\.[0-9.]+-kernel-[0-9.]+-arm64'),
                'x86_64': re.compile(r'al2023-ami-2023\.[0-9.]+-kernel-[0-9.]+-x86_64')}
# Capacity Reservation states that count toward the On-Demand quota.
RESERVATION_STATES = ('assessing', 'scheduled', 'pending', 'active', 'delayed')
MANAGED_FLAG = '--include-managed-resources'
# Service Quotas codes, from the AWS quota pages cited in the README.
QUOTAS = {
    'vcpu': ('ec2', 'L-1216C47A', 'Running On-Demand Standard (A, C, D, H, I, M, R, T, Z) instances'),
    'eip': ('ec2', 'L-0263D0A3', 'EC2-VPC Elastic IPs'),
    'vpc': ('vpc', 'L-F678F1CE', 'VPCs per Region'),
    'igw': ('vpc', 'L-A4707A72', 'Internet gateways per Region'),
    'nat': ('vpc', 'L-FE5A380F', 'NAT gateways per Availability Zone'),
    'alb': ('elasticloadbalancing', 'L-53DA6B97', 'Application Load Balancers per Region'),
}
# Every AWS CLI operation this script may call, with the IAM action it needs. All are read-only.
ACTIONS = {
    ('sts', 'get-caller-identity'): 'sts:GetCallerIdentity',
    ('ec2', 'describe-availability-zones'): 'ec2:DescribeAvailabilityZones',
    ('ec2', 'describe-subnets'): 'ec2:DescribeSubnets',
    ('ec2', 'describe-instance-types'): 'ec2:DescribeInstanceTypes',
    ('ec2', 'describe-instance-type-offerings'): 'ec2:DescribeInstanceTypeOfferings',
    ('ec2', 'describe-images'): 'ec2:DescribeImages',
    ('ec2', 'describe-instances'): 'ec2:DescribeInstances',
    ('ec2', 'describe-capacity-reservations'): 'ec2:DescribeCapacityReservations',
    ('ec2', 'describe-addresses'): 'ec2:DescribeAddresses',
    ('ec2', 'describe-vpcs'): 'ec2:DescribeVpcs',
    ('ec2', 'describe-internet-gateways'): 'ec2:DescribeInternetGateways',
    ('ec2', 'describe-nat-gateways'): 'ec2:DescribeNatGateways',
    ('elbv2', 'describe-load-balancers'): 'elasticloadbalancing:DescribeLoadBalancers',
    ('elasticache', 'describe-cache-engine-versions'): 'elasticache:DescribeCacheEngineVersions',
    ('acm', 'describe-certificate'): 'acm:DescribeCertificate',
    ('service-quotas', 'get-service-quota'): 'servicequotas:GetServiceQuota',
    ('service-quotas', 'get-aws-default-service-quota'): 'servicequotas:GetAWSDefaultServiceQuota',
}


def footprint(profile, relay_set):
    """Resources preview.yaml creates for one branch; tests/preflight-test.py compares it with the template."""
    relays = 2 if relay_set else 1
    hosts, workers, nats = (relays + 1, 2, 1) if profile == 'lean' else (relays + 2, 3, 2)
    return {'instances': hosts + workers, 'eips': relays + nats, 'nat_zones': nats, 'vpcs': 1, 'igws': 1, 'albs': 1}


def standard_family(instance_type):
    family = instance_type.split('.')[0]
    if family.startswith(('inf', 'dl', 'trn', 'hpc', 'mac', 'u-', 'u7')):
        return False
    return family[:1] in tuple('acdhimrtz')


def error_code(stderr):
    """The AWS error code in any CLI v2 error format (enhanced, legacy, json, yaml, text), or ''."""
    try:
        parsed = json.loads(stderr)
    except ValueError:
        parsed = None
    if isinstance(parsed, dict) and isinstance(parsed.get('Code'), str):
        return parsed['Code']
    match = re.search(r'An error occurred \(([A-Za-z0-9.]+)\)', stderr) or re.search(r'^Code: *([A-Za-z0-9.]+)', stderr, re.M)
    return match[1] if match else ''


class AwsError(Exception):
    def __init__(self, service, operation, stderr):
        self.action = ACTIONS[(service, operation)]
        self.stderr = stderr
        self.code = error_code(stderr)
        lines = [line.strip() for line in stderr.strip().splitlines() if line.strip()]
        detail = self.code or (lines[-1] if lines else 'no error text')
        super().__init__(detail)
        self.detail = detail


class Unexpected(Exception):
    """A response that does not have the documented shape."""


class Finding(Exception):
    """A check's verdict raised from a helper."""
    def __init__(self, status, finding, fix=''):
        super().__init__(finding)
        self.status, self.finding, self.fix = status, finding, fix


def items(reply, key):
    """reply[key] as a list of dicts; anything else is an unexpected response."""
    if not isinstance(reply, dict) or not isinstance(reply.get(key), list):
        raise Unexpected('%s is not a list' % key)
    for entry in reply[key]:
        if not isinstance(entry, dict):
            raise Unexpected('%s has a non-object entry' % key)
    return reply[key]


def field(entry, key, kind, optional=False):
    if not isinstance(entry, dict):
        raise Unexpected('expected an object holding ' + key)
    if key not in entry and optional:
        return None
    value = entry.get(key)
    if not isinstance(value, kind) or isinstance(value, bool) and kind is not bool:
        raise Unexpected('%s is missing or malformed' % key)
    return value


def owner_id(entry):
    owner = field(entry, 'OwnerId', str)
    if not re.fullmatch(r'[0-9]{12}', owner):
        raise Unexpected('OwnerId is malformed')
    return owner


class Preflight:
    def __init__(self, region, stack, params, checksums):
        self.region, self.stack, self.p, self.checksums = region, stack, params, checksums
        self.cache = {}
        self.arch = params['Architecture']
        self.instance_type = params['ArmInstanceType' if self.arch == 'arm64' else 'X86InstanceType']
        relay_set = params['WorkerArtifactURL'] == '' and params['WorkerAgent'] == 'echo'
        self.need = footprint(params['Profile'], relay_set)

    def aws(self, service, operation, *args):
        """Run one read-only CLI call. Every argument is a bare flag or a single --option=value item."""
        for arg in args:
            if not arg.startswith('--') or ('=' not in arg and arg != MANAGED_FLAG):
                raise ValueError('unsafe CLI argument')
        key = (service, operation, args)
        if key not in self.cache:
            argv = ['aws', service, operation, '--region=' + self.region, '--output=json',
                    '--no-cli-pager', '--no-cli-auto-prompt', *args]
            try:
                output = subprocess.check_output(argv, stdin=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=60)
            except subprocess.CalledProcessError as error:
                raise AwsError(service, operation, (error.stderr or b'').decode(errors='replace')) from None
            except (OSError, subprocess.SubprocessError) as error:
                raise AwsError(service, operation, type(error).__name__) from None
            try:
                self.cache[key] = json.loads(output)
            except ValueError:
                raise Unexpected('unreadable JSON from ' + operation) from None
        return self.cache[key]

    # Shared facts.
    def account(self):
        account = self.aws('sts', 'get-caller-identity').get('Account')
        if not isinstance(account, str) or not re.fullmatch(r'[0-9]{12}', account):
            raise Unexpected('Account is missing or malformed')
        return account

    def subnets(self):
        subnets = {}
        for s in items(self.aws('ec2', 'describe-subnets'), 'Subnets'):
            subnet = field(s, 'SubnetId', str)
            if subnet in subnets:
                raise Unexpected('duplicate subnet IDs')
            subnets[subnet] = (field(s, 'AvailabilityZone', str), field(s, 'DefaultForAz', bool))
        return subnets

    def zones(self):
        """Fn::GetAZs candidates and the zones CloudFormation is expected to select, in that order."""
        listed = [(field(z, 'ZoneName', str), field(z, 'State', str))
                  for z in items(self.aws('ec2', 'describe-availability-zones'), 'AvailabilityZones')]
        if len({name for name, _ in listed}) != len(listed):
            raise Unexpected('duplicate zone names')
        names = sorted(name for name, state in listed if state == 'available')
        default = {zone for zone, is_default in self.subnets().values() if is_default}
        # Fn::GetAZs returns only zones with a default subnet, unless no zone has one.
        candidates = [n for n in names if n in default] or names
        return candidates, candidates[:2]

    def type_info(self, instance_type):
        if not INSTANCE_TYPE.fullmatch(instance_type):
            raise Unexpected('malformed instance type')
        found = items(self.aws('ec2', 'describe-instance-types', '--instance-types=' + instance_type), 'InstanceTypes')
        if not found:
            raise Finding('FAIL', 'instance type %s not described in %s' % (instance_type, self.region),
                          'choose an instance type offered in %s' % self.region)
        if len(found) != 1 or field(found[0], 'InstanceType', str) != instance_type:
            raise Unexpected('instance type mismatch')
        info = found[0]
        processor, vcpu = field(info, 'ProcessorInfo', dict), field(info, 'VCpuInfo', dict)
        architectures = field(processor, 'SupportedArchitectures', list)
        if not all(isinstance(a, str) for a in architectures):
            raise Unexpected('SupportedArchitectures is malformed')
        vcpus = field(vcpu, 'DefaultVCpus', int)
        if vcpus <= 0:
            raise Unexpected('DefaultVCpus is not positive')
        return {'architectures': architectures, 'vcpus': vcpus,
                'recovery': field(info, 'AutoRecoverySupported', bool)}

    def selected_type(self):
        if not INSTANCE_TYPE.fullmatch(self.instance_type):
            raise Finding('FAIL', 'instance type %r is not a valid instance type name' % self.instance_type,
                          'set %s to an instance type such as m7g.large'
                          % ('ArmInstanceType' if self.arch == 'arm64' else 'X86InstanceType'))
        return self.type_info(self.instance_type)

    def per_zone(self, bad, selected, candidates, what):
        """Judge a per-zone shortfall without trusting Fn::GetAZs order, which AWS does not guarantee."""
        hit = [z for z in selected if z in bad]
        if hit:
            raise Finding('FAIL', '%s in %s, which CloudFormation is expected to select' % (what, ', '.join(hit)), '')
        other = [z for z in candidates if z in bad]
        if other:
            raise Finding('WARN', 'could not verify: %s in %s; AWS does not guarantee which zones Fn::GetAZs '
                          'returns first, and CloudFormation may select it' % (what, ', '.join(other)),
                          'confirm the stack subnets use %s' % ' and '.join(selected))

    def quota_limit(self, key):
        """Applied quota value, or (AWS default, note) when Service Quotas returns no applied value."""
        service, code, name = QUOTAS[key]
        args = ('--service-code=' + service, '--quota-code=' + code)
        note = ''
        try:
            reply = self.aws('service-quotas', 'get-service-quota', *args)
        except AwsError as error:
            if error.code != 'NoSuchResourceException':
                raise
            reply = self.aws('service-quotas', 'get-aws-default-service-quota', *args)
            note = 'no applied value was returned; used the AWS default'
        quota = field(reply, 'Quota', dict)
        if field(quota, 'QuotaCode', str) != code or field(quota, 'ServiceCode', str) != service:
            raise Unexpected('quota code mismatch')
        if 'ErrorReason' in quota:
            reason = quota['ErrorReason']
            code_text = reason.get('ErrorCode') if isinstance(reason, dict) else None
            raise Finding('FAIL', 'Service Quotas reports an error for %s (%s): %s'
                          % (name, code, code_text or 'unknown error'),
                          'check %s in the Service Quotas console (%s %s)' % (name, service, code))
        value = field(quota, 'Value', (int, float))
        return int(value), note

    def quota(self, key, usage, need, unit, fix, extra_warning=''):
        service, code, name = QUOTAS[key]
        limit, note = self.quota_limit(key)
        total = usage + need
        finding = 'needs %d %s; %d in use; quota %s (%s) is %d' % (need, unit, usage, name, code, limit)
        if total > limit:
            raise Finding('FAIL', finding + (' (' + note + ')' if note else ''),
                          '%s, or request %s >= %d in Service Quotas (%s %s)' % (fix, name, total, service, code))
        if note:
            raise Finding('WARN', finding + '; could not verify the applied value: ' + note,
                          'confirm the applied quota in the Service Quotas console (%s %s)' % (service, code))
        if extra_warning:
            raise Finding('WARN', finding + '; ' + extra_warning[0], extra_warning[1])
        return finding

    # Checks. Each returns a PASS finding or raises Finding, AwsError or Unexpected.
    def check_stack_name(self):
        if not STACK_NAME.fullmatch(self.stack) or '--' in self.stack:
            raise Finding('FAIL', 'stack name %r is not 1-24 lowercase letters, digits and single hyphens, '
                          'starting with a letter and not ending with a hyphen' % self.stack,
                          'choose such a name; it prefixes IAM role names and store user IDs')
        return 'stack name %s' % self.stack

    def check_alerts(self):
        for name, pattern in ALERT_PATTERNS.items():
            if not re.fullmatch(pattern, self.p[name]):
                raise Finding('FAIL', name + ' is not valid, so the template refuses it', 'correct ' + name)
        if self.p['AlertEmail'] and self.p['AlertTopicArn']:
            raise Finding('FAIL', 'the template refuses AlertEmail together with AlertTopicArn', 'set only one of them')
        if self.p['EnableDefaultAlarms'] != 'true':
            return 'default alarms are off'
        if not (self.p['AlertEmail'] or self.p['AlertTopicArn']):
            raise Finding('WARN', 'NOBODY WILL BE NOTIFIED when this deployment fails: default alarms are on without a destination',
                          'set AlertEmail or AlertTopicArn')
        return 'alerts have a destination'

    def check_test_call(self):
        if not self.p['CheckCallURL']:
            return 'the scheduled test call is off'
        if self.p['EnableDefaultAlarms'] != 'true':
            raise Finding('FAIL', 'the template refuses CheckCallURL with EnableDefaultAlarms=false', 'leave CheckCallURL empty')
        if self.p['ReleaseVersion'] in ('0.5.0', '0.6.0'):
            raise Finding('FAIL', 'the template refuses CheckCallURL with ReleaseVersion 0.5.0 and 0.6.0: their check cannot place a call through the load balancer',
                          'leave CheckCallURL empty or use a newer release')
        return 'the scheduled test call has alarms and a release that supports it'

    def check_region_tested(self):
        if self.region not in TESTED_REGIONS:
            raise Finding('WARN', 'region %s has not been tested by the project; the checks below still apply'
                          % self.region, 'tested regions: ' + ', '.join(TESTED_REGIONS))
        return 'region %s has paid-acceptance evidence' % self.region

    def check_zones(self):
        candidates, selected = self.zones()
        if len(selected) < 2:
            raise Finding('FAIL', 'region %s offers %d usable Availability Zone(s); the template needs 2'
                          % (self.region, len(selected)), 'choose a region with at least two Availability Zones')
        return ('CloudFormation is expected to select %s and %s (AWS does not guarantee the order; candidates: %s)'
                % (selected[0], selected[1], ', '.join(candidates)))

    def check_instance_type(self):
        info = self.selected_type()
        if self.arch not in info['architectures']:
            raise Finding('FAIL', '%s does not support Architecture %s' % (self.instance_type, self.arch),
                          'choose an %s instance type or change Architecture' % self.arch)
        if not info['recovery']:
            raise Finding('FAIL', '%s does not support automatic instance recovery' % self.instance_type,
                          'choose an instance type that supports automatic recovery')
        candidates, selected = self.zones()
        offered = set()
        for offering in items(self.aws('ec2', 'describe-instance-type-offerings', '--location-type=availability-zone',
                                       '--filters=Name=instance-type,Values=' + self.instance_type),
                              'InstanceTypeOfferings'):
            if field(offering, 'InstanceType', str) != self.instance_type:
                raise Unexpected('offering for another instance type')
            offered.add(field(offering, 'Location', str))
        try:
            self.per_zone([z for z in candidates if z not in offered], selected, candidates,
                          '%s is not offered' % self.instance_type)
        except Finding as finding:
            finding.fix = finding.fix or 'choose an instance type offered in %s' % ' and '.join(selected)
            raise
        return '%s: %s, %d vCPU, automatic recovery, offered in %s' % (
            self.instance_type, self.arch, info['vcpus'], ' and '.join(selected))

    def check_valkey(self):
        versions = items(self.aws('elasticache', 'describe-cache-engine-versions', '--engine=valkey',
                                  '--engine-version=' + VALKEY_VERSION), 'CacheEngineVersions')
        offered = False
        for version in versions:
            number = field(version, 'EngineVersion', str)
            if field(version, 'Engine', str) != 'valkey' or not re.fullmatch(r'9\.0(\.[0-9]+)?', number):
                raise Unexpected('engine version %s returned for Valkey %s' % (number, VALKEY_VERSION))
            offered = offered or field(version, 'CacheParameterGroupFamily', str) == VALKEY_FAMILY
        if not offered:
            raise Finding('FAIL', 'ElastiCache in %s does not offer Valkey %s (family %s)'
                          % (self.region, VALKEY_VERSION, VALKEY_FAMILY),
                          'choose a region with Valkey %s; tested: %s' % (VALKEY_VERSION, ', '.join(TESTED_REGIONS)))
        return 'Valkey %s available' % VALKEY_VERSION

    def check_certificate(self):
        arn = self.p['CertificateArn']
        if not re.fullmatch(CERTIFICATE_PATTERN, arn):
            raise Finding('FAIL', 'CertificateArn is not an ACM certificate ARN', 'set CertificateArn to your ACM certificate ARN')
        if arn.split(':')[3] != self.region:
            raise Finding('FAIL', 'CertificateArn is not in region %s' % self.region,
                          'issue or import the ACM certificate in %s' % self.region)
        status = field(field(self.aws('acm', 'describe-certificate', '--certificate-arn=' + arn), 'Certificate', dict),
                       'Status', str)
        if status != 'ISSUED':
            raise Finding('FAIL', 'certificate status is %s' % status, 'use an ISSUED ACM certificate in %s' % self.region)
        return 'certificate ISSUED in %s' % self.region

    def check_release(self):
        version = self.p['ReleaseVersion']
        if not re.fullmatch(RELEASE_PATTERN, version):
            raise Finding('FAIL', 'ReleaseVersion %r is not a release 0.5.0 or newer' % version,
                          'use release 0.5.0 or newer, written without the leading v')
        return 'release %s meets the template floor 0.5.0' % version

    def check_archive(self):
        name = 'relais_%s_linux_%s.tar.gz' % (self.p['ReleaseVersion'], 'arm64' if self.arch == 'arm64' else 'amd64')
        entries = {}
        for line in self.checksums.splitlines():
            match = re.fullmatch(r'([0-9a-f]{64}) [ *](\S+)', line.strip())
            if match:
                entries.setdefault(match[2], set()).add(match[1])
        if name not in entries:
            raise Finding('FAIL', 'the checksum file has no entry for %s' % name,
                          'pass the checksums.txt of release v%s' % self.p['ReleaseVersion'])
        if len(entries[name]) != 1:
            raise Finding('FAIL', 'the checksum file has conflicting entries for %s' % name,
                          'download checksums.txt again from release v%s' % self.p['ReleaseVersion'])
        expected, = entries[name]
        if self.p['ArchiveSHA256'] != expected:
            raise Finding('FAIL', 'ArchiveSHA256 does not match the checksum file entry for %s' % name,
                          'set ArchiveSHA256 to %s after confirming the checksum file came from release v%s'
                          % (expected, self.p['ReleaseVersion']))
        return 'ArchiveSHA256 matches %s' % name

    def check_image(self):
        image_id = self.p['ImageId']
        if not IMAGE_ID.fullmatch(image_id):
            raise Finding('FAIL', 'ImageId %r is not an AMI ID' % image_id,
                          'set ImageId to an AMI ID such as ami-0123456789abcdef0')
        images = items(self.aws('ec2', 'describe-images', '--image-ids=' + image_id), 'Images')
        if not images:
            raise Finding('FAIL', 'ImageId %s was not found in %s' % (image_id, self.region),
                          'choose a standard AL2023 AMI ID from %s' % self.region)
        if len(images) != 1 or field(images[0], 'ImageId', str) != image_id:
            raise Unexpected('image mismatch')
        image = images[0]
        state, arch, name = field(image, 'State', str), field(image, 'Architecture', str), field(image, 'Name', str)
        owner = field(image, 'ImageOwnerAlias', str, optional=True)
        problems = []
        if state != 'available':
            problems.append('state %s' % state)
        if arch != self.arch:
            problems.append('architecture %s, not %s' % (arch, self.arch))
        if owner != 'amazon':
            problems.append('not owned by Amazon')
        if not STANDARD_AMI[self.arch].fullmatch(name):
            problems.append('name %r is not a standard AL2023 image' % name)
        if problems:
            raise Finding('FAIL', 'ImageId %s: %s' % (image_id, '; '.join(problems)),
                          'choose an available, Amazon-owned standard AL2023 %s AMI (not minimal)' % self.arch)
        return 'ImageId %s is %s' % (image_id, name)

    def check_vcpu(self):
        info = self.selected_type()
        if not standard_family(self.instance_type):
            raise Finding('FAIL', '%s is not in the Standard (A, C, D, H, I, M, R, T, Z) family; preflight checks '
                          'only that quota' % self.instance_type, 'choose a Standard-family instance type')
        account = self.account()
        reserved, observed, counts = {}, Counter(), Counter()

        def count(name, number):
            if not INSTANCE_TYPE.fullmatch(name):
                raise Unexpected('malformed instance type')
            counts[name] += number

        # Capacity Reservations count toward the owner's quota in every listed state, used or not.
        for reservation in items(self.aws('ec2', 'describe-capacity-reservations',
                                          '--filters=Name=state,Values=' + ','.join(RESERVATION_STATES)),
                                 'CapacityReservations'):
            if field(reservation, 'State', str) not in RESERVATION_STATES:
                raise Unexpected('reservation state outside the filter')
            if owner_id(reservation) != account:
                continue
            reservation_id = field(reservation, 'CapacityReservationId', str)
            if reservation_id in reserved:
                raise Unexpected('duplicate Capacity Reservation IDs')
            # A scheduled reservation reports TotalInstanceCount 0 until it starts; its commitment already counts.
            total = field(reservation, 'TotalInstanceCount', int)
            commitment = field(reservation, 'CommitmentInfo', dict, optional=True)
            committed = field(commitment, 'CommittedInstanceCount', int) if commitment is not None else 0
            if total < 0 or committed < 0:
                raise Unexpected('negative reservation size')
            reserved[reservation_id] = (field(reservation, 'InstanceType', str), max(total, committed))
        managed_warning = ''
        filters = '--filters=Name=instance-state-name,Values=pending,running'
        try:
            reply = self.aws('ec2', 'describe-instances', filters, MANAGED_FLAG)
        except AwsError as error:
            if MANAGED_FLAG not in error.stderr or not re.search(r'[Uu]nknown option', error.stderr):
                raise
            reply = self.aws('ec2', 'describe-instances', filters)
            managed_warning = ('could not verify managed instances: this aws CLI does not support %s' % MANAGED_FLAG,
                               'upgrade the aws CLI to a version that supports %s and run the preflight again'
                               % MANAGED_FLAG)
        for reservation in items(reply, 'Reservations'):
            for instance in items(reservation, 'Instances'):
                lifecycle = field(instance, 'InstanceLifecycle', str, optional=True)
                in_reservation = field(instance, 'CapacityReservationId', str, optional=True)
                if lifecycle == 'spot':
                    continue
                if in_reservation in reserved:
                    observed[in_reservation] += 1
                else:
                    count(field(instance, 'InstanceType', str), 1)
        # Instances in a counted reservation are part of its size, but never count less than were seen running.
        for reservation_id, (name, size) in reserved.items():
            count(name, max(size, observed[reservation_id]))
        usage = sum(n * self.type_info(t)['vcpus'] for t, n in sorted(counts.items()) if n and standard_family(t))
        need = self.need['instances'] * info['vcpus']
        return self.quota('vcpu', usage, need, 'vCPU', 'stop unused On-Demand instances or cancel unused Capacity '
                          'Reservations in %s' % self.region, managed_warning)

    def check_eip(self):
        usage = 0
        for address in items(self.aws('ec2', 'describe-addresses'), 'Addresses'):
            pool = field(address, 'PublicIpv4Pool', str, optional=True)
            if pool == '':
                raise Unexpected('empty PublicIpv4Pool')
            # Addresses from your own (BYOIP) pools do not count toward the quota.
            usage += pool in (None, 'amazon')
        return self.quota('eip', usage, self.need['eips'], 'Elastic IPs',
                          'release unused Elastic IPs in %s, including addresses retained from deleted stacks' % self.region)

    def owned(self, operation, key):
        account = self.account()
        return sum(owner_id(entry) == account for entry in items(self.aws('ec2', operation), key))

    def check_vpc(self):
        return self.quota('vpc', self.owned('describe-vpcs', 'Vpcs'), self.need['vpcs'], 'VPC',
                          'delete unused VPCs in %s, including VPCs retained from deleted stacks' % self.region)

    def check_igw(self):
        return self.quota('igw', self.owned('describe-internet-gateways', 'InternetGateways'), self.need['igws'],
                          'internet gateway', 'delete unused internet gateways in %s' % self.region)

    def check_nat(self):
        candidates, selected = self.zones()
        zone_of = {subnet: zone for subnet, (zone, _) in self.subnets().items()}
        per_zone = Counter()
        for gateway in items(self.aws('ec2', 'describe-nat-gateways',
                                      '--filter=Name=state,Values=pending,available,deleting'), 'NatGateways'):
            subnet = field(gateway, 'SubnetId', str)
            if subnet not in zone_of:
                raise Unexpected('NAT gateway in an unknown subnet')
            per_zone[zone_of[subnet]] += 1
        service, code, name = QUOTAS['nat']
        limit, note = self.quota_limit('nat')
        nat_zones = selected[:self.need['nat_zones']]
        usage = max(per_zone[z] for z in nat_zones)
        try:
            self.per_zone([z for z in candidates if per_zone[z] + 1 > limit], nat_zones, candidates,
                          'all %d NAT gateways allowed by %s (%s) are used' % (limit, name, code))
        except Finding as finding:
            if finding.status == 'FAIL':
                finding.fix = ('delete unused NAT gateways there, or request %s >= %d in Service Quotas (%s %s)'
                               % (name, usage + 1, service, code))
            raise
        finding = 'needs 1 NAT gateway in each of %s; at most %d of %d in use there' % (', '.join(nat_zones), usage, limit)
        if note:
            raise Finding('WARN', finding + '; could not verify the applied value: ' + note,
                          'confirm the applied quota in the Service Quotas console (%s %s)' % (service, code))
        return finding

    def check_alb(self):
        types = [field(lb, 'Type', str) for lb in items(self.aws('elbv2', 'describe-load-balancers'), 'LoadBalancers')]
        if '' in types:
            raise Unexpected('empty load balancer Type')
        usage = types.count('application')
        return self.quota('alb', usage, self.need['albs'], 'Application Load Balancer',
                          'delete unused Application Load Balancers in %s' % self.region)

    CHECKS = (
        ('stack.name', check_stack_name), ('alerts.destination', check_alerts),
        ('alerts.test-call', check_test_call),
        ('region.tested', check_region_tested), ('region.zones', check_zones),
        ('region.instance-type', check_instance_type), ('region.valkey', check_valkey),
        ('region.certificate', check_certificate), ('version.release', check_release),
        ('version.archive', check_archive), ('version.image', check_image), ('quota.vcpu', check_vcpu),
        ('quota.elastic-ip', check_eip), ('quota.vpc', check_vpc), ('quota.internet-gateway', check_igw),
        ('quota.nat-gateway', check_nat), ('quota.alb', check_alb),
    )

    def run(self, out):
        counts = Counter()
        for name, check in self.CHECKS:
            try:
                status, finding, fix = 'PASS', check(self), ''
            except Finding as result:
                status, finding, fix = result.status, result.finding, result.fix
            except AwsError as error:
                status, finding = 'FAIL', 'could not verify: %s failed: %s' % (error.action, error.detail)
                if re.search(r'AccessDenied|UnauthorizedOperation|not authorized', error.stderr):
                    fix = 'grant the read-only action %s to this identity, or check this by hand' % error.action
                else:
                    fix = 'correct the value named in the AWS error, or check this by hand'
            except Exception as error:  # noqa: BLE001 - one malformed response must not stop the other checks
                detail = str(error) if isinstance(error, Unexpected) else type(error).__name__
                status, finding, fix = 'FAIL', 'could not verify: unexpected AWS response (%s)' % detail, 'check this by hand'
            counts[status] += 1
            line = '%s %s: %s.%s' % (status, name, finding, ' Fix: %s.' % fix if fix else '')
            print(line.encode('ascii', 'backslashreplace').decode('ascii'), file=out)
        print('preflight: %d failed, %d warnings, %d passed' % (counts['FAIL'], counts['WARN'], counts['PASS']), file=out)
        return 1 if counts['FAIL'] else 0


def load_parameters(path):
    entries = json.loads(Path(path).read_text())
    if not isinstance(entries, list):
        raise ValueError('parameters file must be a CloudFormation parameter list')
    values = dict(DEFAULTS)
    for entry in entries:
        key, value = entry['ParameterKey'], entry['ParameterValue']
        if key not in DEFAULTS and key not in REQUIRED:
            raise ValueError('unknown parameter ' + key)
        values[key] = str(value)
    missing = [key for key in REQUIRED if key not in values]
    if missing:
        raise ValueError('missing required parameter ' + ', '.join(missing))
    if values['Profile'] not in ('lean', 'resilience') or values['Architecture'] not in ('arm64', 'x86_64'):
        raise ValueError('Profile must be lean or resilience and Architecture arm64 or x86_64')
    if values['FailureReport'] not in ('release', 'log', 'off'):
        raise ValueError('FailureReport must be release, log or off')
    return values


def main(argv=None, out=sys.stdout):
    parser = argparse.ArgumentParser(description='Read-only checks before creating the Relais AWS preview stack.')
    parser.add_argument('--region', required=True)
    parser.add_argument('--stack-name', required=True)
    parser.add_argument('--parameters', required=True, help='CloudFormation parameter list JSON for create-stack')
    parser.add_argument('--checksums', required=True, help="the release's checksums.txt, downloaded and reviewed")
    args = parser.parse_args(argv)
    if not re.fullmatch(r'[a-z]{2}(-[a-z]+)+-[0-9]+', args.region):
        parser.error('invalid region ' + args.region)
    try:
        params = load_parameters(args.parameters)
        checksums = Path(args.checksums).read_text()
    except (OSError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error) or type(error).__name__)
    return Preflight(args.region, args.stack_name, params, checksums).run(out)


if __name__ == '__main__':
    sys.exit(main())
