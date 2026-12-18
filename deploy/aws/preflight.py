#!/usr/bin/env python3
"""Read-only checks to run before creating the preview stack (deploy/aws/README.md#preflight-before-creation).

Uses only the AWS CLI's describe/get calls in one region and local files. It creates nothing and
contacts no other service. Every check prints PASS, WARN or FAIL; an unreadable fact is never a PASS.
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
DEFAULTS = {
    'Profile': 'lean', 'WorkerArtifactURL': '', 'WorkerArtifactSHA256': '', 'WorkerAgent': 'echo',
    'Architecture': 'arm64', 'ArmInstanceType': 'm7g.large', 'X86InstanceType': 'm7i.large',
    'EnableSessionManager': 'false', 'WorkerCallCap': '2', 'SignalRateLimit': '100',
}
REQUIRED = ('ReleaseVersion', 'ArchiveSHA256', 'CertificateArn', 'ImageId')
VALKEY_VERSION, VALKEY_FAMILY = '9.0', 'valkey9'
STACK_NAME = re.compile(r'[a-z](?:[a-z0-9-]{0,22}[a-z0-9])?')
STANDARD_AMI = {'arm64': re.compile(r'al2023-ami-2023\.[0-9.]+-kernel-[0-9.]+-arm64'),
                'x86_64': re.compile(r'al2023-ami-2023\.[0-9.]+-kernel-[0-9.]+-x86_64')}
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


class AwsError(Exception):
    def __init__(self, service, operation, detail):
        super().__init__(detail)
        self.action = ACTIONS[(service, operation)]
        self.detail = detail


class Finding(Exception):
    """A check's verdict raised from a helper."""
    def __init__(self, status, finding, fix=''):
        super().__init__(finding)
        self.status, self.finding, self.fix = status, finding, fix


class Preflight:
    def __init__(self, region, stack, params, checksums):
        self.region, self.stack, self.p, self.checksums = region, stack, params, checksums
        self.cache = {}
        self.arch = params['Architecture']
        self.instance_type = params['ArmInstanceType' if self.arch == 'arm64' else 'X86InstanceType']
        relay_set = params['WorkerArtifactURL'] == '' and params['WorkerAgent'] == 'echo'
        self.need = footprint(params['Profile'], relay_set)

    def aws(self, service, operation, *args):
        key = (service, operation, args)
        if key not in self.cache:
            argv = ['aws', service, operation, '--region', self.region, '--output', 'json',
                    '--no-cli-pager', '--no-cli-auto-prompt', *args]
            try:
                output = subprocess.check_output(argv, stdin=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=60)
            except subprocess.CalledProcessError as error:
                lines = (error.stderr or b'').decode(errors='replace').strip().splitlines()
                raise AwsError(service, operation, lines[-1] if lines else 'exit status %d' % error.returncode) from None
            except (OSError, subprocess.SubprocessError) as error:
                raise AwsError(service, operation, type(error).__name__) from None
            try:
                self.cache[key] = json.loads(output)
            except ValueError:
                raise AwsError(service, operation, 'unreadable JSON response') from None
        return self.cache[key]

    # Shared facts.
    def zones(self):
        """Fn::GetAZs candidates and the zones CloudFormation is expected to select, in that order."""
        names = sorted(z['ZoneName'] for z in self.aws('ec2', 'describe-availability-zones')['AvailabilityZones']
                       if z['State'] == 'available')
        default = {s['AvailabilityZone'] for s in self.aws('ec2', 'describe-subnets')['Subnets'] if s.get('DefaultForAz')}
        # Fn::GetAZs returns only zones with a default subnet, unless no zone has one.
        candidates = [n for n in names if n in default] or names
        return candidates, candidates[:2]

    def type_info(self, *types):
        info = {}
        for start in range(0, len(types), 100):
            reply = self.aws('ec2', 'describe-instance-types', '--instance-types', *types[start:start + 100])
            info.update((t['InstanceType'], t) for t in reply['InstanceTypes'])
        missing = set(types) - set(info)
        if missing:
            raise Finding('FAIL', 'instance type %s not described in %s' % (', '.join(sorted(missing)), self.region),
                          'choose an instance type offered in %s' % self.region)
        return info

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
        service, code, _ = QUOTAS[key]
        args = ('--service-code', service, '--quota-code', code)
        try:
            return int(self.aws('service-quotas', 'get-service-quota', *args)['Quota']['Value']), ''
        except AwsError as error:
            if 'NoSuchResourceException' not in error.detail:
                raise
        value = self.aws('service-quotas', 'get-aws-default-service-quota', *args)['Quota']['Value']
        return int(value), 'no applied value was returned; used the AWS default'

    def quota(self, key, usage, need, unit, fix):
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
        return finding

    # Checks. Each returns a PASS finding or raises Finding/AwsError.
    def check_stack_name(self):
        if not STACK_NAME.fullmatch(self.stack) or '--' in self.stack:
            raise Finding('FAIL', 'stack name %r is not 1-24 lowercase letters, digits and single hyphens, '
                          'starting with a letter and not ending with a hyphen' % self.stack,
                          'choose such a name; it prefixes IAM role names and store user IDs')
        return 'stack name %s' % self.stack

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
        info = self.type_info(self.instance_type)[self.instance_type]
        if self.arch not in info['ProcessorInfo']['SupportedArchitectures']:
            raise Finding('FAIL', '%s does not support Architecture %s' % (self.instance_type, self.arch),
                          'choose an %s instance type or change Architecture' % self.arch)
        if not info.get('AutoRecoverySupported'):
            raise Finding('FAIL', '%s does not support automatic instance recovery' % self.instance_type,
                          'choose an instance type that supports automatic recovery')
        candidates, selected = self.zones()
        offered = {o['Location'] for o in self.aws(
            'ec2', 'describe-instance-type-offerings', '--location-type', 'availability-zone',
            '--filters', 'Name=instance-type,Values=' + self.instance_type)['InstanceTypeOfferings']}
        try:
            self.per_zone([z for z in candidates if z not in offered], selected, candidates,
                          '%s is not offered' % self.instance_type)
        except Finding as finding:
            finding.fix = finding.fix or 'choose an instance type offered in %s' % ' and '.join(selected)
            raise
        return '%s: %s, %d vCPU, automatic recovery, offered in %s' % (
            self.instance_type, self.arch, info['VCpuInfo']['DefaultVCpus'], ' and '.join(selected))

    def check_valkey(self):
        versions = self.aws('elasticache', 'describe-cache-engine-versions', '--engine', 'valkey',
                            '--engine-version', VALKEY_VERSION)['CacheEngineVersions']
        if not any(v['CacheParameterGroupFamily'] == VALKEY_FAMILY for v in versions):
            raise Finding('FAIL', 'ElastiCache in %s does not offer Valkey %s (family %s)'
                          % (self.region, VALKEY_VERSION, VALKEY_FAMILY),
                          'choose a region with Valkey %s; tested: %s' % (VALKEY_VERSION, ', '.join(TESTED_REGIONS)))
        return 'Valkey %s available' % VALKEY_VERSION

    def check_certificate(self):
        arn = self.p['CertificateArn']
        parts = arn.split(':')
        if len(parts) < 6 or parts[3] != self.region:
            raise Finding('FAIL', 'CertificateArn is not in region %s' % self.region,
                          'issue or import the ACM certificate in %s' % self.region)
        status = self.aws('acm', 'describe-certificate', '--certificate-arn', arn)['Certificate']['Status']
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
        images = self.aws('ec2', 'describe-images', '--image-ids', self.p['ImageId'])['Images']
        if len(images) != 1:
            raise Finding('FAIL', 'ImageId %s was not found in %s' % (self.p['ImageId'], self.region),
                          'choose a standard AL2023 AMI ID from %s' % self.region)
        image = images[0]
        problems = []
        if image.get('State') != 'available':
            problems.append('state %s' % image.get('State'))
        if image.get('Architecture') != self.arch:
            problems.append('architecture %s, not %s' % (image.get('Architecture'), self.arch))
        if image.get('ImageOwnerAlias') != 'amazon':
            problems.append('not owned by Amazon')
        if not STANDARD_AMI[self.arch].fullmatch(image.get('Name', '')):
            problems.append('name %r is not a standard AL2023 image' % image.get('Name', ''))
        if problems:
            raise Finding('FAIL', 'ImageId %s: %s' % (self.p['ImageId'], '; '.join(problems)),
                          'choose an available, Amazon-owned standard AL2023 %s AMI (not minimal)' % self.arch)
        return 'ImageId %s is %s' % (self.p['ImageId'], image['Name'])

    def check_vcpu(self):
        if not standard_family(self.instance_type):
            raise Finding('FAIL', '%s is not in the Standard (A, C, D, H, I, M, R, T, Z) family; preflight checks '
                          'only that quota' % self.instance_type, 'choose a Standard-family instance type')
        counts = Counter()
        reply = self.aws('ec2', 'describe-instances', '--filters', 'Name=instance-state-name,Values=pending,running')
        for reservation in reply['Reservations']:
            for instance in reservation['Instances']:
                if instance.get('InstanceLifecycle') != 'spot':
                    counts[instance['InstanceType']] += 1
        # Capacity Reservations count toward the quota even when unused.
        for reservation in self.aws('ec2', 'describe-capacity-reservations',
                                    '--filters', 'Name=state,Values=active')['CapacityReservations']:
            counts[reservation['InstanceType']] += reservation['AvailableInstanceCount']
        standard = sorted(t for t in counts if standard_family(t))
        info = self.type_info(self.instance_type, *[t for t in standard if t != self.instance_type])
        usage = sum(counts[t] * info[t]['VCpuInfo']['DefaultVCpus'] for t in standard)
        need = self.need['instances'] * info[self.instance_type]['VCpuInfo']['DefaultVCpus']
        return self.quota('vcpu', usage, need, 'vCPU', 'stop unused On-Demand instances in %s' % self.region)

    def check_eip(self):
        usage = len(self.aws('ec2', 'describe-addresses')['Addresses'])
        return self.quota('eip', usage, self.need['eips'], 'Elastic IPs',
                          'release unused Elastic IPs in %s, including addresses retained from deleted stacks' % self.region)

    def check_vpc(self):
        usage = len(self.aws('ec2', 'describe-vpcs')['Vpcs'])
        return self.quota('vpc', usage, self.need['vpcs'], 'VPC',
                          'delete unused VPCs in %s, including VPCs retained from deleted stacks' % self.region)

    def check_igw(self):
        usage = len(self.aws('ec2', 'describe-internet-gateways')['InternetGateways'])
        return self.quota('igw', usage, self.need['igws'], 'internet gateway',
                          'delete unused internet gateways in %s' % self.region)

    def check_nat(self):
        candidates, selected = self.zones()
        zone_of = {s['SubnetId']: s['AvailabilityZone'] for s in self.aws('ec2', 'describe-subnets')['Subnets']}
        gateways = self.aws('ec2', 'describe-nat-gateways', '--filter',
                            'Name=state,Values=pending,available,deleting')['NatGateways']
        per_zone = Counter(zone_of.get(g.get('SubnetId'), '') for g in gateways)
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
                               % (name, max(per_zone[z] for z in nat_zones) + 1, service, code))
            raise
        finding = 'needs 1 NAT gateway in each of %s; at most %d of %d in use there' % (', '.join(nat_zones), usage, limit)
        if note:
            raise Finding('WARN', finding + '; could not verify the applied value: ' + note,
                          'confirm the applied quota in the Service Quotas console (%s %s)' % (service, code))
        return finding

    def check_alb(self):
        usage = sum(1 for lb in self.aws('elbv2', 'describe-load-balancers')['LoadBalancers']
                    if lb.get('Type') == 'application')
        return self.quota('alb', usage, self.need['albs'], 'Application Load Balancer',
                          'delete unused Application Load Balancers in %s' % self.region)

    CHECKS = (
        ('stack.name', check_stack_name), ('region.tested', check_region_tested), ('region.zones', check_zones),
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
                if re.search(r'AccessDenied|UnauthorizedOperation|not authorized', error.detail):
                    fix = 'grant the read-only action %s to this identity, or check this by hand' % error.action
                else:
                    fix = 'correct the value named in the AWS error, or check this by hand'
            except (KeyError, TypeError, ValueError, IndexError) as error:
                status, finding = 'FAIL', 'could not verify: unexpected AWS response (%s)' % type(error).__name__
                fix = 'check this by hand'
            counts[status] += 1
            print('%s %s: %s.%s' % (status, name, finding, ' Fix: %s.' % fix if fix else ''), file=out)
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
