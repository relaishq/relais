#!/usr/bin/env python3
"""Fail closed on topology or permission drift of small.yaml. No credentials, no AWS API."""
from collections import Counter
import contextlib
import copy
import importlib.util
import io
import json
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
PREVIEW = load()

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
SECRET = 'arn:aws:secretsmanager:us-east-1:123456789012:secret:model-AbCdEf'
TOPIC = 'arn:aws:sns:us-east-1:123456789012:alerts'
CARRIER = 'arn:aws:secretsmanager:us-east-1:123456789012:secret:turn-GhIjKl'
TURN = {'server': {'RELAIS_TURN_SHARED_SECRET': 'T' * 64}, 'cloudflare': {'CF_TURN_KEY_ID': 'I' * 32, 'CF_TURN_API_TOKEN': 'T' * 64}}
MODEL = {'RELAIS_MODEL_API_KEY': 'K' * 64, 'RELAIS_MODEL_ENDPOINT': 'https://model.example'}
WORKER = {'WorkerSecretArn': SECRET, 'WorkerAgent': 'model', 'WorkerArtifactURL': 'https://artifacts.example/worker', 'WorkerArtifactSHA256': 'a' * 64}
# Each optional permission belongs to one choice of the owner.
CHOICES = (
    {}, {'AlertEmail': 'owner@example.org'}, {'AlertTopicArn': TOPIC}, {'EnableSessionManager': 'true'},
    WORKER, {'CarrierSecretArn': CARRIER, 'WorkerAgent': 'demo'}, {'CarrierSecretArn': CARRIER, 'CarrierServer': '203.0.113.7', **WORKER},
)
ANY = '0.0.0.0/0'
# (direction, group, peer, protocol, first port, last port)
EXPECTED_RULES = {
    ('in', 'IngressGroup', ANY, 'tcp', 443, 443), ('out', 'IngressGroup', ANY, 'tcp', 443, 443),
    ('in', 'MediaGroup', ANY, 'udp', 24780, 24780), ('out', 'MediaGroup', ANY, 'tcp', 443, 443),
    ('in', 'IngressGroup', 'MediaGroup', 'tcp', 24720, 24720), ('out', 'MediaGroup', 'IngressGroup', 'tcp', 24720, 24720),
    ('in', 'IngressGroup', 'MediaGroup', 'tcp', 24710, 24710), ('out', 'MediaGroup', 'IngressGroup', 'tcp', 24710, 24710),
    ('in', 'MediaGroup', 'IngressGroup', 'tcp', 24700, 24702), ('out', 'IngressGroup', 'MediaGroup', 'tcp', 24700, 24702),
}
# With the cold carrier only: the function worker reaches the TURN server and the relay.
CARRIER_TYPES = {'AWS::EC2::SecurityGroupIngress': 1, 'AWS::EC2::SecurityGroupEgress': 2}


def expected_rules(choice):
    if 'CarrierSecretArn' not in choice:
        return EXPECTED_RULES
    turn = choice['CarrierServer'] + '/32' if 'CarrierServer' in choice else ANY
    return EXPECTED_RULES | {
        ('out', 'IngressGroup', turn, 'udp', 3478, 3478),
        ('in', 'MediaGroup', 'IngressGroup', 'udp', 24781, 24781), ('out', 'IngressGroup', 'MediaGroup', 'udp', 24781, 24781)}


BOOT = {'Effect': 'Allow', 'Action': ['cloudformation:DescribeStackResource', 'cloudformation:SignalResource'],
        'Resource': 'arn:aws:cloudformation:us-east-1:ACCOUNT:stack/relais-offline/*'}


def secrets(resource):
    return {'Effect': 'Allow', 'Action': 'secretsmanager:GetSecretValue', 'Resource': resource}


def expected_statements(role, choice):
    ingress = role == 'IngressRole'
    expected = [secrets(['SignalToken', 'MediaSecret']), {
        'Effect': 'Allow', 'Action': 'ec2:StartInstances', 'Resource': 'arn:aws:ec2:us-east-1:ACCOUNT:instance/MediaHost'},
        BOOT] if ingress else [secrets('MediaSecret'), BOOT]
    if ingress and ('AlertEmail' in choice or 'AlertTopicArn' in choice):
        expected.append({'Effect': 'Allow', 'Action': 'sns:Publish', 'Resource': choice.get('AlertTopicArn', 'AlertTopic')})
    if not ingress and 'WorkerSecretArn' in choice:
        expected.append(secrets(SECRET))
    if choice.get('EnableSessionManager') == 'true':
        expected += [
            {'Effect': 'Allow', 'Resource': '*', 'Action': [
                'ssmmessages:CreateControlChannel', 'ssmmessages:CreateDataChannel',
                'ssmmessages:OpenControlChannel', 'ssmmessages:OpenDataChannel']},
            {'Effect': 'Allow', 'Action': 'ssm:UpdateInstanceInformation', 'Resource': 'arn:aws:ec2:us-east-1:ACCOUNT:instance/*',
             'Condition': {'StringEquals': {'aws:ResourceTag/Name': 'relais-offline-' + ('ingress' if ingress else 'media')}}}]
    if ingress and 'CarrierSecretArn' in choice:
        expected += [secrets(secret) for secret in (CARRIER, choice.get('WorkerSecretArn')) if secret]
    return expected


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


def check_network(resources, choice):
    found = rules(resources)
    assert len(found) == len(set(found)) and set(found) == expected_rules(choice), 'security group drift'
    for port in {port for rule in found for port in rule[4:]}:
        assert not 32768 <= port <= 60999, 'port in the ephemeral range'
    addresses = {'IngressInterface': ('10.42.0.10', 'IngressGroup'), 'MediaInterface': ('10.42.0.20', 'MediaGroup')}
    for name, (address, group) in addresses.items():
        properties = resources[name]['Properties']
        assert properties == {'SubnetId': 'PublicSubnet', 'PrivateIpAddress': address, 'GroupSet': [group]}, name
        host = name.removesuffix('Interface')
        assert resources[host + 'Host']['Properties']['NetworkInterfaces'] == [{'DeviceIndex': '0', 'NetworkInterfaceId': name}]
        assert resources[host + 'Association']['Properties'] == {
            'AllocationId': host + 'Address.AllocationId', 'NetworkInterfaceId': name}, host + ' needs its own fixed address'


def check_permissions(resources, choice):
    for name, resource in resources.items():
        if resource['Type'].startswith('AWS::IAM::') and resource['Type'] != 'AWS::IAM::InstanceProfile':
            properties = resource['Properties']
            assert set(properties) == {'AssumeRolePolicyDocument', 'Policies'}, 'unexpected grant in ' + name
            assert properties['AssumeRolePolicyDocument'] == ASSUME and len(properties['Policies']) == 1, name
            granted = [s for s in properties['Policies'][0]['PolicyDocument']['Statement'] if s is not None]
            assert granted == expected_statements(name, choice), 'permission drift in ' + name
    for host in ('Ingress', 'Media'):
        assert resources[host + 'Profile']['Properties'] == {'Roles': [host + 'Role']}
        assert resources[host + 'Host']['Properties']['IamInstanceProfile'] == host + 'Profile'
        # The session permission names the host by this tag.
        assert resources[host + 'Host']['Properties']['Tags'] == [{'Key': 'Name', 'Value': 'relais-offline-' + host.lower()}]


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
    assert set(metadata) == {'common', 'ingress', 'media', 'worker', 'carrier'}
    reaches = set()
    for role in ('ingress', 'media', 'carrier'):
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
    assert metadata['worker'].keys() == {'/opt/relais/boot/model_settings.py'}
    assert reaches == {'relais-host@.service', 'relais-alerts.service'}, 'metadata access drift: ' + ', '.join(sorted(reaches))
    # A program reads the environment of every other program of its own user.
    users = {}
    for role in ('ingress', 'media', 'carrier'):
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
        'relais-alerts.service': 'relais-alerts',
        'relais-idle-host.service': 'relais-idle-host', 'relais-poweroff.service': 'root', 'relais-relay@.service': 'relais',
        'relais-relay-stop@.service': 'relais', 'relais-worker@.service': 'relais-worker',
        'relais-function@.service': 'relais-function'}, 'unit user drift'
    start = directives(metadata['ingress'], '/etc/systemd/system/relais-host@.service')
    assert 'User=relais-host' in start and 'NoNewPrivileges=yes' in start
    for path, entry in metadata['ingress'].items():
        if path != '/etc/systemd/system/relais-host@.service' and path.endswith('.service'):
            assert 'User=relais-host' not in entry['content'].splitlines(), path
    # Only the start program and the alerts may ask the cloud for something after the first boot.
    everything = {path: entry for files in metadata.values() for path, entry in files.items()}
    commands = {(path, command) for path, entry in everything.items()
                for command in re.findall(r"\baws[' ,]+(\w+)[' ,]+([\w-]+)", entry['content'])}
    assert commands == {('/usr/local/libexec/relais-start-host', ('ec2', 'start-instances')),
                        ('/opt/relais/boot/alerts.py', ('sns', 'publish')),
                        ('/opt/relais/boot/model_settings.py', ('secretsmanager', 'get-secret-value')),
                        ('/opt/relais/boot/prepare.py', ('secretsmanager', 'get-secret-value'))}, commands


def settings(text):
    return dict(line.split('=', 1) for line in text.splitlines())


def check_settings(resources, choice):
    ingress, media = resources['IngressHost']['Metadata'], resources['MediaHost']['Metadata']
    assert (ingress['role'], media['role']) == ('ingress', 'media')
    assert ingress['secrets'] == {'media': 'MediaSecret', 'signal': 'SignalToken'} and media['secrets'] == {'media': 'MediaSecret'}
    assert ingress['certificate'] == media['certificate'] == '-acme-domain=calls.example.org -acme-cache=/var/lib/relais-signal'
    assert ingress['mediaInstance'] == 'MediaHost' and media['publicAddress'] == 'MediaAddress.PublicIp'
    assert 'workerSecret' not in ingress and media['workerSecret'] == choice.get('WorkerSecretArn', ''), 'worker secret'
    assert (media['workerURL'], media['workerSHA256']) == tuple(choice.get('WorkerArtifact' + k, '') for k in ('URL', 'SHA256'))
    assert ingress['ssm'] == media['ssm'] == choice.get('EnableSessionManager', 'false'), 'sessions'
    topic = 'AlertTopic' if 'AlertEmail' in choice else choice.get('AlertTopicArn', '')
    assert ingress['alertTopic'] == topic and 'alertTopic' not in media, 'alert destination'
    template = resources['BootFiles']['Metadata']['ingress']['/opt/relais/boot/store.conf']['content']
    model = MODEL if media['workerSecret'] else {}
    carrier = ingress['carrier']  # None is no key at all in a stack.
    assert (ingress['files'], media['files']) == (
        ['common', 'ingress'] + ['worker', 'carrier'] * bool(carrier), ['common', 'media', 'worker']), 'files of a host'
    turn = {}
    if 'CarrierSecretArn' in choice:
        # The function worker is the media host's worker program, with the same settings.
        assert carrier == {'secret': CARRIER, 'server': choice.get('CarrierServer', ''), **{key: media[key] for key in (
            'publicAddress', 'workerURL', 'workerSHA256', 'workerAgent', 'workerSecret')}}, 'function worker'
        turn = TURN['server' if carrier['server'] else 'cloudflare']
    else:
        assert carrier is None and media['relaySlot'] is None, 'carrier without the choice'
    files = {**prepare.ingress_files(ingress, 'M' * 64, 'S' * 64, template, turn, model if carrier else {}),
             **prepare.media_files(media, 'M' * 64, model)}
    # The carrier adds one file, and changes only the settings of control and the relay.
    assert set(files) == ({'function.conf'} if carrier else set()) | {
        'store.conf', 'control.conf', 'activation.conf', 'signal.conf', 'start-host.conf', 'alerts.conf', 'idle-host.conf',
        'relay-slots/default.conf', 'relays/a.conf', 'relays/b.conf', 'workers/w1.conf', 'workers/w2.conf'}

    # Each file holds the secrets of its own program only.
    derived = {label: prepare.derive('M' * 64, label)
               for label in ('snapshot', 'registration', *('store/' + user for user in prepare.STORE_USERS))}
    assert len(set(derived.values())) == len(derived)
    known = {**derived, 'signal': 'S' * 64, 'media': 'M' * 64, 'model': 'K' * 64, 'turn': 'T' * 64}
    model_key = {'model'} if model else set()
    holds = {name: {label for label, value in known.items() if value in text} for name, text in files.items()}
    assert holds == {
        # This program reads media from the internet on control's host.
        **({'function.conf': {'store/function', 'snapshot', 'registration'} | model_key} if carrier else {}),
        'store.conf': set(), 'start-host.conf': set(), 'signal.conf': {'signal'}, 'activation.conf': {'store/wake'},
        'alerts.conf': {'store/alerts'},
        'control.conf': {'store/control', 'snapshot', 'registration'} | ({'turn'} if carrier else set()), 'idle-host.conf': {'store/idle-host'},
        'relay-slots/default.conf': {'store/relay-stop'}, 'relays/a.conf': {'store/relay'}, 'relays/b.conf': {'store/relay'},
        'workers/w1.conf': {'store/worker', 'snapshot', 'registration'} | model_key,
        'workers/w2.conf': {'store/worker', 'snapshot', 'registration'} | model_key}, holds

    # The store. Its rules per user are proven in cmd/relais-signal.
    store = files['store.conf']
    assert '@' not in re.sub(r'(?<= )[+-]@all\b', '', store), 'a placeholder is left in the store settings'
    lines = [line for line in store.splitlines() if line and not line.startswith('#')]
    options = [line for line in lines if not line.startswith('user ')]
    assert options == ['bind 127.0.0.1 10.42.0.10', 'port 24720', 'dir /var/lib/relais-store', 'save ""', 'appendonly yes',
                       'appendfsync always', 'no-appendfsync-on-rewrite no', 'maxmemory-policy noeviction']
    users = {line.split()[1]: line.split()[2:] for line in lines if line.startswith('user ')}
    assert users.pop('default') == ['off'] and set(users) == {
        'control', 'worker', 'relay', 'relay-stop', 'idle-host', 'wake', 'alerts', *(['function'] if carrier else [])}, 'store users'
    # These need very little.
    wake = 'relais:small:control:{control}:wake'
    assert users['idle-host'][2:] == ['-@all', '+ping', '+hmget', '%R~' + wake], 'idle-host store access'
    assert users['wake'][2:] == [
        '-@all', '+ping', '+time', '+eval', '+evalsha', '+hgetall', '+hget', '+hmget', '+hset', '+hsetnx', '+hdel', '~' + wake,
        '(+hexists', '~relais:small:control:{control}:creates)'], 'wake store access'
    assert users['alerts'][2:] == ['-@all', '+hmget', '%R~' + wake, '%R~relais:small:control:{control}:usage'], 'alerts store access'
    for name, access in users.items():
        assert access[0] == 'on' and re.fullmatch('#[0-9a-f]{64}', access[1]) and access[2] == '-@all', name
        for rule in access[3:]:
            rule = rule.strip('()')
            assert re.fullmatch(r'\+[a-z_]+(\|[a-z]+)?|(~|%R~)relais:small:\S+', rule), name + ' ' + rule

    # The security groups open exactly the addresses that the programs use.
    control, signal, worker, relay = (settings(files[name]) for name in (
        'control.conf', 'signal.conf', 'workers/w1.conf', 'relays/a.conf'))
    second = settings(files['workers/w2.conf'])
    provider = '-cold-carrier-server=203.0.113.7:3478' if 'CarrierServer' in choice else '-cold-carrier-provider=cloudflare'
    # Without the carrier, control gives calls to a relay without a name, and a relay with one refuses them.
    assert control['RELAIS_CONTROL_FLAGS'].split() == [
        '-idle-quiet-interval=60s', '-http=10.42.0.10:24710', '-relay=' + 'default=' * bool(carrier) + 'http://10.42.0.20:24700',
        '-worker=w1=http://10.42.0.20:24701', '-worker=w2=http://10.42.0.20:24702'] + [
        '-cold-carrier-worker=function', '-cold-carrier-unit=relais-function@', '-cold-carrier-max-calls=4',
        '-cold-carrier-max-lifetime=15m', provider] * bool(carrier), 'control flags'
    assert {key: control[key] for key in turn} == turn
    assert signal['RELAIS_SIGNAL_FLAGS'] == '-listen=10.42.0.10:443 -control=http://10.42.0.10:24710'
    assert relay['RELAIS_RELAY_MEDIA'] == '10.42.0.20:24780' and relay['RELAIS_RELAY_HTTP'] == '10.42.0.20:24700'
    slot = '-relay-slot=default ' * bool(carrier)
    assert (relay['RELAIS_RELAY_ROLE'], settings(files['relays/b.conf'])['RELAIS_RELAY_ROLE']) == (
        slot + '-advertise-media=MediaAddress.PublicIp:24780', slot + '-standby -advertise-media=MediaAddress.PublicIp:24780'), 'relay role'
    assert (worker['RELAIS_WORKER_HTTP'], second['RELAIS_WORKER_HTTP']) == ('10.42.0.20:24701', '10.42.0.20:24702')
    assert worker['RELAIS_WORKER_MEDIA'] != second['RELAIS_WORKER_MEDIA']
    flags = f"-agent={choice.get('WorkerAgent', 'echo')}" + ' -agent-split-checkpoints' * bool(model)
    assert worker['RELAIS_WORKER_FLAGS'] == second['RELAIS_WORKER_FLAGS'] == flags
    if carrier:
        function = settings(files['function.conf'])
        for other in (worker, second):
            # It has no HTTP address: it dials control.
            same = {key: value for key, value in other.items() if key not in ('RELAIS_WORKER_HTTP', 'RELAIS_WORKER_FLAGS')}
            assert function == {**same, 'RELAIS_WORKER_MEDIA': '10.42.0.10:0', 'RELAIS_FUNCTION_FLAGS': flags,
                                'RELAIS_REDIS_USERNAME': 'function', 'RELAIS_REDIS_PASSWORD': derived['store/function']}, 'function settings'
        unit = resources['BootFiles']['Metadata']['carrier']['/etc/systemd/system/relais-function@.service']['content']
        assert ' -function-lifetime=15m ' in unit, 'function lifetime'
    alerts = settings(files['alerts.conf'])
    assert alerts['RELAIS_MEDIA_HTTP'] == '10.42.0.20:24700 10.42.0.20:24701 10.42.0.20:24702'
    # A normal idle stop takes about 14 minutes: 60 s, checks of 3 minutes and the linger time.
    assert (alerts['RELAIS_NOT_READY_SECONDS'], alerts['RELAIS_UNUSED_SECONDS'], alerts['RELAIS_ALERT_TOPIC']) == ('300', '1800', topic)
    for name, text in files.items():
        if 'store/' in str(holds[name]):
            assert settings(text)['RELAIS_REDIS_ADDR'] == '10.42.0.10:24720', name
    assert '-linger=10m' in settings(files['idle-host.conf'])['RELAIS_IDLE_HOST_FLAGS'].split()


def check_shared(template):
    """The parameters of both templates mean the same. Only the descriptions differ."""
    def rules_of(parameter):
        return {key: value for key, value in parameter.items() if key != 'Description'}

    for name in ('WorkerArtifactURL', 'WorkerArtifactSHA256', 'WorkerAgent', 'WorkerSecretArn', 'EnableSessionManager',
                 'AlertEmail', 'AlertTopicArn', 'FailureReport'):
        assert rules_of(template['Parameters'][name]) == rules_of(PREVIEW['Parameters'][name]), 'parameter drift: ' + name
    for name in ('WorkerArtifactPair', 'OneAlertDestination'):
        assert template['Rules'].get(name) == PREVIEW['Rules'][name], 'rule drift: ' + name


def check(template):
    check_shared(template)
    for architecture, choice in ((a, c) for a in ('arm64', 'x86_64') for c in CHOICES):
        resources = resolve(template, architecture=architecture, DomainName='calls.example.org', **choice)
        mail = {'AWS::SNS::Topic': 1, 'AWS::SNS::Subscription': 1} if 'AlertEmail' in choice else {}
        carrier = CARRIER_TYPES if 'CarrierSecretArn' in choice else {}
        assert Counter(r['Type'] for r in resources.values()) == Counter(EXPECTED_TYPES) + Counter(mail) + Counter(carrier), 'resource inventory drift'
        if mail:
            assert resources['AlertEmailSubscription']['Properties'] == {
                'TopicArn': 'AlertTopic', 'Protocol': 'email', 'Endpoint': choice['AlertEmail']}, 'alert subscription'
        check_network(resources, choice)
        check_permissions(resources, choice)
        check_hosts(resources)
        check_units(resources)
        check_settings(resources, choice)
    sync.check(template)


def check_parameters(template):
    parameters = template['Parameters']
    for name, valid, invalid in (
        ('ReleaseVersion', ['0.8.1', '0.9.0', '0.10.0', '1.0.0'], ['0.8.0', '0.7.9', '0.8.01', 'v0.9.0', '0.9.0-rc1', '']),
        ('DomainName', ['calls.example.org', 'a.b-c.example'], ['', 'localhost', 'Calls.example.org', '10.0.0.1', 'a b.org', '*.example.org', 'x.org -cert=y']),
        ('IngressInstanceType', ['', 't4g.small', 'u-3tb1.metal'], ['t4g', 'x y.z']),
        ('MediaInstanceType', ['', 'm7g.large'], ['m7g', 'x y.z']),
        ('CarrierSecretArn', ['', CARRIER], [TOPIC, '*']),
        ('CarrierServer', ['', '203.0.113.7'], ['turn.example.org', '203.0.113.7:3478', '203.0.113.0/24', '::1']),
    ):
        pattern = parameters[name]['AllowedPattern']
        assert all(re.fullmatch(pattern, value) for value in valid), name
        assert not any(re.fullmatch(pattern, value) for value in invalid), name
    for choice, reason in (({'WorkerArtifactURL': 'https://artifacts.example/worker'}, 'together'), ({'WorkerArtifactSHA256': 'a' * 64}, 'together'),
                           ({'AlertEmail': 'owner@example.org', 'AlertTopicArn': TOPIC}, 'not both'),
                           ({'CarrierServer': '203.0.113.7'}, 'needs CarrierSecretArn'),
                           ({'CarrierSecretArn': SECRET, 'WorkerSecretArn': SECRET}, 'two secrets'),
                           ({'CarrierSecretArn': CARRIER, 'ReleaseVersion': '0.9.0'}, 'needs release 0.10.0')):
        try:
            resolve(template, **choice)
        except ValueError as error:
            assert reason in str(error)
        else:
            raise SystemExit(f'the rules accept: {choice}')
    for architecture, ingress, media in (('arm64', 't4g.small', 'm7g.large'), ('x86_64', 't3.small', 'm7i.large')):
        resources = resolve(template, architecture=architecture)
        assert (resources['IngressHost']['Properties']['InstanceType'], resources['MediaHost']['Properties']['InstanceType']) == (ingress, media)
        resources = resolve(template, architecture=architecture, IngressInstanceType='c7g.large', MediaInstanceType='c7g.xlarge')
        assert (resources['IngressHost']['Properties']['InstanceType'], resources['MediaHost']['Properties']['InstanceType']) == ('c7g.large', 'c7g.xlarge')
    resolve(template, ReleaseVersion='0.9.0')
    for kind, name in (('server', '203.0.113.7'), ('cloudflare', '')):
        assert prepare.carrier_settings({'server': name}, json.dumps(TURN[kind])) == TURN[kind]
        twice = json.dumps(TURN[kind])[:-1] + ', ' + json.dumps(TURN[kind])[1:]
        for refused in (twice, *map(json.dumps, (
                TURN['cloudflare' if name else 'server'], {**TURN['server'], **TURN['cloudflare']}, {**TURN[kind], 'RELAIS_REDIS_ADDR': 'x'},
                dict.fromkeys(TURN[kind], ''), dict.fromkeys(TURN[kind], 'a b'), dict.fromkeys(TURN[kind], 1), {}, []))):
            try:
                with contextlib.redirect_stderr(io.StringIO()):
                    prepare.carrier_settings({'server': name}, refused)
            except ValueError:
                continue
            raise SystemExit(f'the {kind} carrier accepts another secret')
    for choice, expected in (('release', None), ('log', 'log'), ('off', 'off')):
        node = resolve(template, FailureReport=choice)['IngressHost']['Metadata']
        control = settings(prepare.ingress_files(node, 'M' * 64, 'S' * 64, '', {}, {})['control.conf'])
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

    def parameter(name, **changes):
        return lambda t: t['Parameters'][name].update(changes)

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
        'media host sends alerts': ('permission', lambda t: statements(t, 'MediaRole').append(statements(t, 'IngressRole')[3])),
        'alerts to every topic': ('permission', assign(
            'IngressRole', 'Properties', 'Policies', 0, 'PolicyDocument', 'Statement', 3, 'Fn::If', 1, 'Resource', value='*')),
        'alert permission without alerts': ('permission', assign(
            'IngressRole', 'Properties', 'Policies', 0, 'PolicyDocument', 'Statement', 3, value={
                'Effect': 'Allow', 'Action': 'sns:Publish', 'Resource': {'Ref': 'AlertTopicArn'}})),
        'alert topic without alerts': ('inventory', lambda t: t['Resources']['AlertTopic'].pop('Condition')),
        'mail to someone else': ('alert subscription', assign(
            'AlertEmailSubscription', 'Properties', 'Endpoint', value='other@example.org')),
        'media host reads every secret': ('permission', assign(
            'MediaRole', 'Properties', 'Policies', 0, 'PolicyDocument', 'Statement', 2, 'Fn::If', 1, 'Resource', value='*')),
        'ingress host reads the worker secret': ('permission', lambda t: statements(t, 'IngressRole').append(statements(t, 'MediaRole')[2])),
        'sessions without the choice': ('permission', assign(
            'MediaRole', 'Properties', 'Policies', 0, 'PolicyDocument', 'Statement', 3, value={
                'Effect': 'Allow', 'Action': 'ssmmessages:*', 'Resource': '*'})),
        'session of another instance': ('permission', lambda t: statements(t, 'IngressRole')[5]['Fn::If'][1].pop('Condition')),
        'agent runs without the choice': ('sessions', assign('MediaHost', 'Metadata', 'ssm', value='true')),
        'sessions by default': ('parameter drift', parameter('EnableSessionManager', Default='true')),
        'visible mail address': ('parameter drift', parameter('AlertEmail', NoEcho=False)),
        'any topic value': ('parameter drift', parameter('AlertTopicArn', AllowedPattern='.*')),
        'agent name with flags': ('parameter drift', parameter('WorkerAgent', AllowedPattern='.*')),
        'worker without HTTPS': ('parameter drift', parameter('WorkerArtifactURL', AllowedPattern='.*')),
        'any digest value': ('parameter drift', parameter('WorkerArtifactSHA256', AllowedPattern='.*')),
        'TURN from every port': ('security group', assign('CarrierTurnEgress', 'Properties', 'FromPort', value=1024)),
        'TURN without the carrier': ('inventory', lambda t: t['Resources']['CarrierTurnEgress'].pop('Condition')),
        'own TURN server and every other one': ('security group', assign('CarrierTurnEgress', 'Properties', 'CidrIp', value=ANY)),
        'public relay leg': ('security group', assign('CarrierLegIngress', 'Properties', value={
            'GroupId': {'Ref': 'MediaGroup'}, 'CidrIp': ANY, 'IpProtocol': 'udp', 'FromPort': 24781, 'ToPort': 24781})),
        'media host reads the TURN key': ('permission', lambda t: statements(t, 'MediaRole').append(statements(t, 'IngressRole')[6])),
        'ingress host reads every carrier secret': ('permission', assign(
            'IngressRole', 'Properties', 'Policies', 0, 'PolicyDocument', 'Statement', 6, 'Fn::If', 1, 'Resource', value='*')),
        'worker secret without the carrier': ('permission', assign(
            'IngressRole', 'Properties', 'Policies', 0, 'PolicyDocument', 'Statement', 7, 'Fn::If', 0, value='WorkerSecret')),
        'function runs as control': ('unit user', unit('carrier', 'relais-function@.service', 'User=relais-function', 'User=relais-control')),
        'function reaches metadata': ('metadata access', unit(
            'carrier', 'relais-function@.service.d/no-metadata.conf', 'IPAddressDeny=169.254.169.254/32\n', '')),
        'function runs another agent': ('function worker', assign('IngressHost', 'Metadata', 'carrier', 'Fn::If', 1, 'workerAgent', value='echo')),
        'relay name without the carrier': ('carrier without', assign('MediaHost', 'Metadata', 'relaySlot', value='default')),
        'any secret value': ('parameter drift', parameter('WorkerSecretArn', AllowedPattern='.*')),
        'worker without a digest': ('rule drift', lambda t: t['Rules'].pop('WorkerArtifactPair')),
        'two alert destinations': ('rule drift', lambda t: t['Rules'].pop('OneAlertDestination')),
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
        'alerts run as the start user': ('unit user', unit(
            'ingress', 'relais-alerts.service', 'User=relais-alerts', 'User=relais-host')),
        'alerts without a sandbox': ('sandbox', unit('ingress', 'relais-alerts.service', 'ProtectSystem=strict\n', '')),
        'control runs as the start user': ('unit user', unit(
            'ingress', 'relais-control@.service', 'User=relais-control', 'User=relais-host')),
        'idle host reads the server state': ('idle-host store access', store('idle-host', '+hmget', '+hmget +info')),
        'idle host writes its key': ('idle-host store access', store('idle-host', '%R~', '~')),
        'activation reads every key': ('wake store access', store('wake', ' (+hexists', ' ~relais:small:* (+hexists')),
        'alerts read every key': ('alerts store access', store('alerts', '%R~relais:small:control:{control}:usage', '%R~relais:small:*')),
        'alerts write a key': ('alerts store access', store('alerts', '%R~relais:small:control:{control}:wake', '~relais:small:control:{control}:wake')),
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
