#!/usr/bin/env python3
"""Fail closed on topology or permission drift of small.yaml. No credentials, no AWS API."""
from collections import Counter
import copy
import importlib.util
from pathlib import Path
import re
import sys

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT.parent / 'aws/tests'))
from template import load, resolve  # noqa: E402


def module(path):
    spec = importlib.util.spec_from_file_location(path.stem.replace('-', '_'), path)
    loaded = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(loaded)
    return loaded


prepare, sync = module(ROOT / 'boot/prepare.py'), module(ROOT / 'tests/sync-files.py')

# Every resource type and its number. A NAT gateway, load balancer, web ACL,
# managed store or second host is a deliberate change of this list.
EXPECTED_TYPES = {
    'AWS::EC2::VPC': 1, 'AWS::EC2::Subnet': 1, 'AWS::EC2::InternetGateway': 1, 'AWS::EC2::VPCGatewayAttachment': 1,
    'AWS::EC2::RouteTable': 1, 'AWS::EC2::Route': 1, 'AWS::EC2::SubnetRouteTableAssociation': 1,
    'AWS::EC2::SecurityGroup': 2, 'AWS::EC2::SecurityGroupIngress': 3, 'AWS::EC2::SecurityGroupEgress': 3,
    'AWS::SecretsManager::Secret': 2, 'AWS::IAM::Role': 2, 'AWS::IAM::InstanceProfile': 2,
    'AWS::EC2::NetworkInterface': 2, 'AWS::EC2::EIP': 2, 'AWS::EC2::EIPAssociation': 2,
    'AWS::EC2::Instance': 2, 'AWS::CloudFormation::WaitConditionHandle': 1,
}
ANY = '0.0.0.0/0'
# (direction, group, peer, protocol, first port, last port)
EXPECTED_RULES = {
    ('in', 'IngressGroup', ANY, 'tcp', 443, 443), ('out', 'IngressGroup', ANY, 'tcp', 443, 443),
    ('in', 'MediaGroup', ANY, 'udp', 24780, 24780), ('out', 'MediaGroup', ANY, 'tcp', 443, 443),
    ('in', 'IngressGroup', 'MediaGroup', 'tcp', 24720, 24720), ('out', 'MediaGroup', 'IngressGroup', 'tcp', 24720, 24720),
    ('in', 'IngressGroup', 'MediaGroup', 'tcp', 24710, 24710), ('out', 'MediaGroup', 'IngressGroup', 'tcp', 24710, 24710),
    ('in', 'MediaGroup', 'IngressGroup', 'tcp', 24700, 24702), ('out', 'IngressGroup', 'MediaGroup', 'tcp', 24700, 24702),
}
BOOT = {'Effect': 'Allow', 'Action': ['cloudformation:DescribeStackResource', 'cloudformation:SignalResource'],
        'Resource': 'arn:aws:cloudformation:us-east-1:ACCOUNT:stack/relais-offline/*'}
EXPECTED_STATEMENTS = {
    'IngressRole': [
        {'Effect': 'Allow', 'Action': 'secretsmanager:GetSecretValue', 'Resource': ['SignalToken', 'MediaSecret']},
        {'Effect': 'Allow', 'Action': 'ec2:StartInstances', 'Resource': 'arn:aws:ec2:us-east-1:ACCOUNT:instance/MediaHost'},
        BOOT],
    'MediaRole': [{'Effect': 'Allow', 'Action': 'secretsmanager:GetSecretValue', 'Resource': 'MediaSecret'}, BOOT],
}
ASSUME = {'Version': '2012-10-17', 'Statement': [
    {'Effect': 'Allow', 'Principal': {'Service': 'ec2.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}
METADATA_ADDRESS = '169.254.169.254/32'


def rules(resources):
    found = []
    for name, resource in resources.items():
        properties = resource.get('Properties', {})
        if resource['Type'] == 'AWS::EC2::SecurityGroup':
            entries = [('in', name, r) for r in properties['SecurityGroupIngress']]
            entries += [('out', name, r) for r in properties['SecurityGroupEgress']]
        elif resource['Type'] == 'AWS::EC2::SecurityGroupIngress':
            entries = [('in', properties['GroupId'], properties)]
        elif resource['Type'] == 'AWS::EC2::SecurityGroupEgress':
            entries = [('out', properties['GroupId'], properties)]
        else:
            continue
        for direction, group, rule in entries:
            peers = [rule[k] for k in ('CidrIp', 'SourceSecurityGroupId', 'DestinationSecurityGroupId') if k in rule]
            assert len(peers) == 1, 'a rule needs exactly one known peer: ' + name
            found.append((direction, group, peers[0], rule['IpProtocol'], rule['FromPort'], rule['ToPort']))
    return found


def check_network(resources):
    found = rules(resources)
    assert len(found) == len(set(found)) and set(found) == EXPECTED_RULES, 'security group drift'
    for port in {port for rule in EXPECTED_RULES for port in rule[4:]}:
        assert not 32768 <= port <= 60999, 'port in the ephemeral range'
    addresses = {'IngressInterface': ('10.42.0.10', 'IngressGroup'), 'MediaInterface': ('10.42.0.20', 'MediaGroup')}
    for name, (address, group) in addresses.items():
        properties = resources[name]['Properties']
        assert properties == {'SubnetId': 'PublicSubnet', 'PrivateIpAddress': address, 'GroupSet': [group]}, name
        host = name.removesuffix('Interface')
        assert resources[host + 'Host']['Properties']['NetworkInterfaces'] == [{'DeviceIndex': '0', 'NetworkInterfaceId': name}]
        assert resources[host + 'Association']['Properties'] == {
            'AllocationId': host + 'Address.AllocationId', 'NetworkInterfaceId': name}, host + ' needs its own fixed address'


def check_permissions(resources):
    for name, resource in resources.items():
        if resource['Type'].startswith('AWS::IAM::') and resource['Type'] != 'AWS::IAM::InstanceProfile':
            properties = resource['Properties']
            assert set(properties) == {'AssumeRolePolicyDocument', 'Policies'}, 'unexpected grant in ' + name
            assert properties['AssumeRolePolicyDocument'] == ASSUME and len(properties['Policies']) == 1, name
            assert properties['Policies'][0]['PolicyDocument']['Statement'] == EXPECTED_STATEMENTS[name], 'permission drift in ' + name
    for host in ('Ingress', 'Media'):
        assert resources[host + 'Profile']['Properties'] == {'Roles': [host + 'Role']}
        assert resources[host + 'Host']['Properties']['IamInstanceProfile'] == host + 'Profile'


def check_hosts(resources):
    for name in ('IngressHost', 'MediaHost'):
        properties = resources[name]['Properties']
        assert properties['MetadataOptions'] == {
            'HttpEndpoint': 'enabled', 'HttpTokens': 'required', 'HttpPutResponseHopLimit': 1}, name
        assert len(properties['BlockDeviceMappings']) == 1, name
        disk = properties['BlockDeviceMappings'][0]
        assert disk['DeviceName'] == '/dev/xvda' and disk['Ebs']['Encrypted'] is True, name
        assert resources[name]['CreationPolicy'] == {'ResourceSignal': {'Count': 1, 'Timeout': 'PT15M'}}
        # The first boot needs a route, its address and the files.
        assert {'InternetRoute', 'PublicSubnetRoutes', 'BootFiles', name.removesuffix('Host') + 'Association'} == set(
            resources[name]['DependsOn']), name
    media = resources['MediaHost']['Properties']
    assert media['InstanceInitiatedShutdownBehavior'] == 'stop', 'a poweroff must keep the media host'
    # A customer key would need key grants that the start permission lacks.
    assert media['BlockDeviceMappings'][0]['Ebs']['KmsKeyId'] == 'arn:aws:kms:us-east-1:ACCOUNT:alias/aws/ebs'
    # The media host is created first: the start permission and program name it.
    assert 'IngressHost' not in repr(resources['MediaHost'])


def directives(files, path):
    """Return the service directives of one unit with its drop-ins."""
    texts = [files[path]['content']] + [files[p]['content'] for p in sorted(files) if p.startswith(path + '.d/')]
    return [line for text in texts for line in text.split('[Service]\n', 1)[1].split('\n[', 1)[0].splitlines()
            if line and not line.startswith('#')]


def check_units(resources):
    metadata = resources['BootFiles']['Metadata']
    assert set(metadata) == {'common', 'ingress', 'media'}
    reaches = set()
    for role in ('ingress', 'media'):
        for path in metadata[role]:
            if not path.endswith('.service'):
                continue
            service = directives(metadata[role], path)
            assert not any(line.startswith('IPAddressAllow') for line in service), path
            denied = [line for line in service if line.startswith('IPAddressDeny')]
            if denied == ['IPAddressDeny=' + METADATA_ADDRESS]:
                continue
            assert not denied, path
            reaches.add(Path(path).name)
    assert reaches == {'relais-host@.service'}, 'metadata access drift: ' + ', '.join(sorted(reaches))
    # A program reads the environment of every other program of its own user.
    users = {}
    for role in ('ingress', 'media'):
        for path in metadata[role]:
            if path.endswith('.service'):
                service = directives(metadata[role], path)
                users[Path(path).name] = ([line[5:] for line in service if line.startswith('User=')] or ['root'])[-1]
                if not path.endswith(('/relais-poweroff.service', '/relais-host@.service')):
                    assert {'NoNewPrivileges=yes', 'ProtectSystem=strict', 'ProtectHome=yes', 'PrivateTmp=yes',
                            'CapabilityBoundingSet=' + 'CAP_NET_BIND_SERVICE' * path.endswith('/relais-signal.service')
                            } <= set(service), 'sandbox drift: ' + path
    assert users == {
        'relais-store.service': 'relais-store', 'relais-activation.service': 'relais-activation',
        'relais-control@.service': 'relais-control', 'relais-signal.service': 'relais-signal', 'relais-host@.service': 'relais-host',
        'relais-idle-host.service': 'relais-idle-host', 'relais-poweroff.service': 'root', 'relais-relay@.service': 'relais',
        'relais-relay-stop@.service': 'relais', 'relais-worker@.service': 'relais-worker'}, 'unit user drift'
    start = directives(metadata['ingress'], '/etc/systemd/system/relais-host@.service')
    assert 'User=relais-host' in start and 'NoNewPrivileges=yes' in start
    for path, entry in metadata['ingress'].items():
        if path != '/etc/systemd/system/relais-host@.service' and path.endswith('.service'):
            assert 'User=relais-host' not in entry['content'].splitlines(), path
    # Nothing outside the start program may ask the cloud for a change.
    everything = {**metadata['common'], **metadata['ingress'], **metadata['media']}
    commands = {(path, command) for path, entry in everything.items()
                for command in re.findall(r"\baws[' ,]+(\w+)[' ,]+([\w-]+)", entry['content'])}
    assert commands == {('/usr/local/libexec/relais-start-host', ('ec2', 'start-instances')),
                        ('/opt/relais/boot/prepare.py', ('secretsmanager', 'get-secret-value'))}, commands


def settings(text):
    return dict(line.split('=', 1) for line in text.splitlines())


def check_settings(resources):
    ingress, media = resources['IngressHost']['Metadata'], resources['MediaHost']['Metadata']
    assert (ingress['role'], media['role']) == ('ingress', 'media')
    assert ingress['secrets'] == {'media': 'MediaSecret', 'signal': 'SignalToken'} and media['secrets'] == {'media': 'MediaSecret'}
    assert ingress['certificate'] == media['certificate'] == '-acme-domain=calls.example.org -acme-cache=/var/lib/relais-signal'
    assert ingress['mediaInstance'] == 'MediaHost' and media['publicAddress'] == 'MediaAddress.PublicIp'
    template = resources['BootFiles']['Metadata']['ingress']['/opt/relais/boot/store.conf']['content']
    files = {**prepare.ingress_files(ingress, 'M' * 64, 'S' * 64, template), **prepare.media_files(media, 'M' * 64)}
    assert set(files) == {
        'store.conf', 'control.conf', 'activation.conf', 'signal.conf', 'start-host.conf', 'idle-host.conf',
        'relay-slots/default.conf', 'relays/a.conf', 'relays/b.conf', 'workers/w1.conf', 'workers/w2.conf'}

    # Each file holds the secrets of its own program only.
    derived = {label: prepare.derive('M' * 64, label)
               for label in ('snapshot', 'registration', *('store/' + user for user in prepare.STORE_USERS))}
    assert len(set(derived.values())) == len(derived)
    known = {**derived, 'signal': 'S' * 64, 'media': 'M' * 64}
    holds = {name: {label for label, value in known.items() if value in text} for name, text in files.items()}
    assert holds == {
        'store.conf': set(), 'start-host.conf': set(), 'signal.conf': {'signal'}, 'activation.conf': {'store/wake'},
        'control.conf': {'store/control', 'snapshot', 'registration'}, 'idle-host.conf': {'store/idle-host'},
        'relay-slots/default.conf': {'store/relay-stop'}, 'relays/a.conf': {'store/relay'}, 'relays/b.conf': {'store/relay'},
        'workers/w1.conf': {'store/worker', 'snapshot', 'registration'},
        'workers/w2.conf': {'store/worker', 'snapshot', 'registration'}}, holds

    # The store. Its rules per user are proven in cmd/relais-signal.
    store = files['store.conf']
    assert '@' not in re.sub(r'(?<= )[+-]@all\b', '', store), 'a placeholder is left in the store settings'
    lines = [line for line in store.splitlines() if line and not line.startswith('#')]
    options = [line for line in lines if not line.startswith('user ')]
    assert options == ['bind 127.0.0.1 10.42.0.10', 'port 24720', 'dir /var/lib/relais-store', 'save ""', 'appendonly yes',
                       'appendfsync always', 'no-appendfsync-on-rewrite no', 'maxmemory-policy noeviction']
    users = {line.split()[1]: line.split()[2:] for line in lines if line.startswith('user ')}
    assert users.pop('default') == ['off'] and set(users) == set(prepare.STORE_USERS)
    # These two run on the media host or ask for its start, and need very little.
    wake = 'relais:small:control:{control}:wake'
    assert users['idle-host'][2:] == ['-@all', '+ping', '+hmget', '%R~' + wake], 'idle-host store access'
    assert users['wake'][2:] == [
        '-@all', '+ping', '+time', '+eval', '+evalsha', '+hgetall', '+hget', '+hmget', '+hset', '+hsetnx', '+hdel', '~' + wake,
        '(+hexists', '~relais:small:control:{control}:creates)'], 'wake store access'
    for name, access in users.items():
        assert access[0] == 'on' and re.fullmatch('#[0-9a-f]{64}', access[1]) and access[2] == '-@all', name
        for rule in access[3:]:
            rule = rule.strip('()')
            assert re.fullmatch(r'\+[a-z_]+(\|[a-z]+)?|(~|%R~)relais:small:\S+', rule), name + ' ' + rule

    # The security groups open exactly the addresses that the programs use.
    control, signal, worker, relay = (settings(files[name]) for name in (
        'control.conf', 'signal.conf', 'workers/w1.conf', 'relays/a.conf'))
    second = settings(files['workers/w2.conf'])
    assert control['RELAIS_CONTROL_FLAGS'].split() == [
        '-idle-quiet-interval=60s', '-http=10.42.0.10:24710', '-relay=http://10.42.0.20:24700',
        '-worker=w1=http://10.42.0.20:24701', '-worker=w2=http://10.42.0.20:24702']
    assert signal['RELAIS_SIGNAL_FLAGS'] == '-listen=10.42.0.10:443 -control=http://10.42.0.10:24710'
    assert relay['RELAIS_RELAY_MEDIA'] == '10.42.0.20:24780' and relay['RELAIS_RELAY_HTTP'] == '10.42.0.20:24700'
    assert relay['RELAIS_RELAY_ROLE'] == '-advertise-media=MediaAddress.PublicIp:24780'
    assert (worker['RELAIS_WORKER_HTTP'], second['RELAIS_WORKER_HTTP']) == ('10.42.0.20:24701', '10.42.0.20:24702')
    assert worker['RELAIS_WORKER_MEDIA'] != second['RELAIS_WORKER_MEDIA']
    for name, text in files.items():
        if 'store/' in str(holds[name]):
            assert settings(text)['RELAIS_REDIS_ADDR'] == '10.42.0.10:24720', name
    assert '-linger=10m' in settings(files['idle-host.conf'])['RELAIS_IDLE_HOST_FLAGS'].split()


def check(template):
    for architecture in ('arm64', 'x86_64'):
        resources = resolve(template, architecture=architecture, DomainName='calls.example.org')
        assert dict(Counter(r['Type'] for r in resources.values())) == EXPECTED_TYPES, 'resource inventory drift'
        assert len(resources) == len(template['Resources']), 'this template has no conditional resource'
        check_network(resources)
        check_permissions(resources)
        check_hosts(resources)
        check_units(resources)
        check_settings(resources)
    sync.check(template)


def check_parameters(template):
    parameters = template['Parameters']
    for name, valid, invalid in (
        ('ReleaseVersion', ['0.8.1', '0.9.0', '0.10.0', '1.0.0'], ['0.8.0', '0.7.9', '0.8.01', 'v0.9.0', '0.9.0-rc1', '']),
        ('DomainName', ['calls.example.org', 'a.b-c.example'], ['', 'localhost', 'Calls.example.org', '10.0.0.1', 'a b.org', '*.example.org', 'x.org -cert=y']),
        ('IngressInstanceType', ['', 't4g.small', 'u-3tb1.metal'], ['t4g', 'x y.z']),
        ('MediaInstanceType', ['', 'm7g.large'], ['m7g', 'x y.z']),
    ):
        pattern = parameters[name]['AllowedPattern']
        assert all(re.fullmatch(pattern, value) for value in valid), name
        assert not any(re.fullmatch(pattern, value) for value in invalid), name
    for architecture, ingress, media in (('arm64', 't4g.small', 'm7g.large'), ('x86_64', 't3.small', 'm7i.large')):
        resources = resolve(template, architecture=architecture)
        assert (resources['IngressHost']['Properties']['InstanceType'], resources['MediaHost']['Properties']['InstanceType']) == (ingress, media)
        resources = resolve(template, architecture=architecture, IngressInstanceType='c7g.large', MediaInstanceType='c7g.xlarge')
        assert (resources['IngressHost']['Properties']['InstanceType'], resources['MediaHost']['Properties']['InstanceType']) == ('c7g.large', 'c7g.xlarge')
    for choice, expected in (('release', None), ('log', 'log'), ('off', 'off')):
        node = resolve(template, FailureReport=choice)['IngressHost']['Metadata']
        control = settings(prepare.ingress_files(node, 'M' * 64, 'S' * 64, '')['control.conf'])
        assert control.get('RELAIS_FAILURE_REPORT') == expected


def check_refusals(template):
    """Every change below must fail the check, for the reason given."""
    def statements(t, role):
        return t['Resources'][role]['Properties']['Policies'][0]['PolicyDocument']['Statement']

    def unit(role, name, old, new):
        def change(t):
            entry = t['Resources']['BootFiles']['Metadata'][role]['/etc/systemd/system/' + name]
            assert old in entry['content']
            entry['content'] = entry['content'].replace(old, new)
        return change

    def store(user, old, new):
        def change(t):
            entry = t['Resources']['BootFiles']['Metadata']['ingress']['/opt/relais/boot/store.conf']
            lines = entry['content'].splitlines(keepends=True)
            index = next(i for i, line in enumerate(lines) if line.startswith('user ' + user + ' '))
            assert old in lines[index]
            lines[index] = lines[index].replace(old, new)
            entry['content'] = ''.join(lines)
        return change

    def assign(*keys, value):
        def change(t):
            target = t['Resources']
            for key in keys[:-1]:
                target = target[key]
            assert target[keys[-1]] != value
            target[keys[-1]] = value
        return change

    def add(name, kind, **properties):
        return lambda t: t['Resources'].update({name: {'Type': kind, 'Properties': properties}})

    drop_in = 'relais-worker@.service.d/no-metadata.conf'
    mutations = {
        'NAT gateway': ('inventory', add('Nat', 'AWS::EC2::NatGateway')),
        'load balancer': ('inventory', add('Alb', 'AWS::ElasticLoadBalancingV2::LoadBalancer')),
        'web ACL': ('inventory', add('Acl', 'AWS::WAFv2::WebACL')),
        'managed store': ('inventory', add('Store', 'AWS::ElastiCache::ReplicationGroup')),
        'separate policy': ('inventory', add('Extra', 'AWS::IAM::Policy')),
        'public store': ('security group', assign('StoreIngress', 'Properties', value={
            'GroupId': {'Ref': 'IngressGroup'}, 'CidrIp': ANY, 'IpProtocol': 'tcp', 'FromPort': 24720, 'ToPort': 24720})),
        'wider media ports': ('security group', assign(
            'MediaGroup', 'Properties', 'SecurityGroupIngress', 0, 'ToPort', value=24781)),
        'wider ports on one architecture': ('security group', assign(
            'IngressGroup', 'Properties', 'SecurityGroupIngress', 0, 'ToPort', value={'Fn::If': ['Arm', 443, 444]})),
        'stop permission': ('permission', lambda t: statements(t, 'IngressRole')[1].update(
            Action=['ec2:StartInstances', 'ec2:StopInstances'])),
        'start of every instance': ('permission', lambda t: statements(t, 'IngressRole')[1].update(Resource='*')),
        'media host may start': ('permission', lambda t: statements(t, 'MediaRole').append(statements(t, 'IngressRole')[1])),
        'media host reads the token': ('permission', lambda t: statements(t, 'MediaRole')[0].update(
            Resource=[{'Ref': 'MediaSecret'}, {'Ref': 'SignalToken'}])),
        'managed policy': ('unexpected grant', lambda t: t['Resources']['MediaRole']['Properties'].update(
            ManagedPolicyArns=['arn:aws:iam::aws:policy/AdministratorAccess'])),
        'poweroff deletes the host': ('poweroff', assign(
            'MediaHost', 'Properties', 'InstanceInitiatedShutdownBehavior', value='terminate')),
        'metadata without a token': ('IngressHost', assign(
            'IngressHost', 'Properties', 'MetadataOptions', 'HttpTokens', value='optional')),
        'plain disk': ('MediaHost', assign(
            'MediaHost', 'Properties', 'BlockDeviceMappings', 0, 'Ebs', 'Encrypted', value=False)),
        'worker reaches metadata': ('metadata access', unit('media', drop_in, 'IPAddressDeny=169.254.169.254/32\n', '')),
        'signal reaches metadata': ('metadata access', unit(
            'ingress', 'relais-signal.service', 'IPAddressDeny=169.254.169.254/32\n', '')),
        'metadata exception': ('relais-control@', unit(
            'ingress', 'relais-control@.service', 'IPAddressDeny=', 'IPAddressAllow=any\nIPAddressDeny=')),
        'worker runs as the relay user': ('unit user', unit(
            'media', 'relais-worker@.service.d/user.conf', 'User=relais-worker', 'User=relais')),
        'relay without a sandbox': ('sandbox', unit(
            'media', 'relais-relay@.service.d/sandbox.conf', 'NoNewPrivileges=yes\n', '')),
        'control runs as the start user': ('unit user', unit(
            'ingress', 'relais-control@.service', 'User=relais-control', 'User=relais-host')),
        'idle host reads the server state': ('idle-host store access', store('idle-host', '+hmget', '+hmget +info')),
        'idle host writes its key': ('idle-host store access', store('idle-host', '%R~', '~')),
        'activation reads every key': ('wake store access', store('wake', ' (+hexists', ' ~relais:small:* (+hexists')),
        'stale unit': ('stale', unit('media', 'relais-worker@.service', 'Type=exec', 'Type=simple')),
        'stale user data': ('stale', lambda t: t['Resources']['MediaHost']['Properties']['UserData']['Fn::Base64'].update(
            {'Fn::Sub': '#!/bin/bash\n'})),
    }
    for name, (reason, change) in mutations.items():
        mutated = copy.deepcopy(template)
        change(mutated)
        try:
            check(mutated)
        except AssertionError as error:
            assert reason in str(error), f'{name} failed for another reason: {error}'
        else:
            raise SystemExit(f'the policy accepts: {name}')
    return len(mutations)


if __name__ == '__main__':
    small = load(ROOT / 'small.yaml')
    check(small)
    check_parameters(small)
    print(f'PASS: topology, permissions and settings; {check_refusals(small)} changes refused')
