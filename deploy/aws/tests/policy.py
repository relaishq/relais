#!/usr/bin/env python3
"""Fail closed on preview topology/security drift, without credentials or AWS APIs."""
import copy
import json
import re
from template import ROOT, load, resolve
from cfnlint.schema import PROVIDER_SCHEMA_MANAGER

EXPECTED_PATHS = {
    ('WorkerGroup', 'RelayGroup', 'udp', 24781), ('RelayGroup', 'WorkerGroup', 'udp', 24711),
    ('ControlGroup', 'WorkerGroup', 'tcp', 24701), ('WorkerGroup', 'ControlGroup', 'tcp', 24710),
    ('ControlGroup', 'RelayGroup', 'tcp', 24700), ('SignalGroup', 'ControlGroup', 'tcp', 24710),
    ('AlbGroup', 'SignalGroup', 'tcp', 24743),
    *((role + 'Group', 'StoreGroup', 'tcp', 6379) for role in ('Worker', 'Control', 'Relay')),
    ('HostGroup', 'HostGroup', 'tcp', 24891),
}
# Clock admission needs at least 10 updates per 120 s; an 8 s poll gives about 15.
# Only the platform's link-local time source; leap seconds arrive already smeared.
EXPECTED_CHRONY = [
    'server 169.254.169.123 prefer iburst minpoll 3 maxpoll 3', 'driftfile /var/lib/chrony/drift',
    'makestep 1.0 3', 'rtcsync', 'maxclockerror 1', 'leapsecmode system',
    'logdir /var/log/chrony', 'log tracking',
]
EXPECTED_ACLS = {
    'Relay': """on -@all +ping +cluster|slots +command +time +scan (+eval +evalsha ~relais:preview:lease:*
        ~relais:preview:state:* ~relais:preview:record:* ~relais:preview:epoch:* ~relais:preview:routes:*
        ~relais:preview:ended:* ~relais:preview:setup:* ~relais:preview:checkpoint:*
        ~relais:preview:work:* ~relais:preview:history:* ~relais:preview:relay:*) (+hmget
        ~relais:preview:lease:* ~relais:preview:ended:* ~relais:preview:relay:*) (+hget
        ~relais:preview:lease:* ~relais:preview:routes:* ~relais:preview:relay:*) (+hgetall +pttl +hdel
        +pexpireat ~relais:preview:routes:*) (+hset ~relais:preview:routes:* ~relais:preview:relay:*)
        (+hincrby ~relais:preview:relay:*) (+del ~relais:preview:state:* ~relais:preview:record:*
        ~relais:preview:routes:* ~relais:preview:setup:* ~relais:preview:checkpoint:*
        ~relais:preview:work:* ~relais:preview:history:*)
        (+eval +evalsha +hmget ~relais:preview:control:{control})""".split(),
    'Worker': """on -@all +ping +cluster|slots +command +eval +evalsha +script|load +time +hmget +hget +hgetall +hset
        +hincrby +hdel +get +set +del +exists +incr +pttl +pexpire +pexpireat +zadd +zrange +zrem +scan
        ~relais:preview:* +type +hexists""".split(),
    'Control': """on -@all +ping +cluster|slots +command +eval +evalsha +script|load +time +hmget +hget +hgetall +hset
        +hincrby +hdel +get +set +del +exists +incr +pttl +pexpire +pexpireat +zadd +zrange +zrem +scan
        ~relais:preview:* +type +hexists +hlen +watch +unwatch +multi +exec""".split(),
}
RETAINED = {'WorkerCredential', 'Store', 'StoreParameters', 'StoreUsers', 'RelayPassword', 'SnapshotKey', 'WorkerStoreUser', 'SignalToken', 'PrivateB', 'StoreSubnets', 'RelayStoreUser', 'ControlPassword', 'Vpc', 'RelayAddress', 'RelayTwoAddress', 'ControlStoreUser', 'PrivateA', 'StoreGroup', 'WorkerPassword'}

SSM_ACTIONS = {'ssmmessages:CreateControlChannel', 'ssmmessages:CreateDataChannel',
               'ssmmessages:OpenControlChannel', 'ssmmessages:OpenDataChannel'}
SECRET_SCOPE = {'Relay': {'RelayPassword'}, 'Worker': {'WorkerPassword', 'SnapshotKey', 'WorkerCredential'},
                'Control': {'ControlPassword', 'SnapshotKey', 'WorkerCredential'}, 'Signal': {'SignalToken'},
                'Shared': {'ControlPassword', 'SnapshotKey', 'WorkerCredential', 'SignalToken'}}
CHECK_CALL = {'CheckCallLog': 'AWS::Logs::LogGroup', 'CheckCallRole': 'AWS::IAM::Role',
              'CheckCallFunction': 'AWS::Lambda::Function', 'CheckCallInvokes': 'AWS::Lambda::EventInvokeConfig',
              'CheckCallSchedule': 'AWS::Events::Rule', 'CheckCallPermission': 'AWS::Lambda::Permission',
              'CheckCallAlarm': 'AWS::CloudWatch::Alarm'}
PUBLISH_ALERTS = {'Effect': 'Allow', 'Action': ['cloudwatch:PutMetricData'], 'Resource': '*',
                  'Condition': {'StringEquals': {'cloudwatch:namespace': 'Relais'}}}


def check_component_ports(template, launcher):
    ports = {int(port) for port in re.findall(r'\$\{[A-Z_]+:-([0-9]+)\}', launcher)}
    assert ports, 'component defaults must declare explicit ports'
    for resource in template['Resources'].values():
        properties = resource.get('Properties', {})
        if properties.get('IpProtocol') in ('tcp', 'udp'):
            ports.update(properties[key] for key in ('FromPort', 'ToPort') if key in properties)
        if resource['Type'].startswith('AWS::ElasticLoadBalancingV2::') and 'Port' in properties:
            ports.add(properties['Port'])
    for port in ports:
        assert isinstance(port, int) and not 32768 <= port <= 60999, (
            'component port lies in unreserved Linux ephemeral range: ' + str(port))


def check_time_sync(install):
    head, separator, rest = install.partition('cat > "$root/etc/chrony.conf" <<\'CHRONY\'\n')
    assert separator and install.count('chrony.conf') == 2, 'install must write one chrony.conf'
    body, separator, tail = rest.partition('\nCHRONY\n')
    assert separator and body.splitlines() == EXPECTED_CHRONY, 'chrony configuration drift'
    restart = tail.index('"$manager" enable chronyd.service\n"$manager" restart chronyd.service\n')
    assert restart < tail.index('enable --now "relais-'), 'chronyd must restart before any component starts'


def check_restart(role, text):
    from configparser import ConfigParser
    unit = ConfigParser(interpolation=None, strict=False)
    unit.read_string(text)
    service = unit['Service']
    # A restarted relay waits behind a live lease holder (ADR 0004), so relay
    # and standby restart like the other roles and replenish the standby (#669).
    assert service['Restart'] == 'on-failure', role + ' must restart failures only'
    assert service['RestartSec'] == '5s', role + ' must delay each retry'
    assert service['RestartPreventExitStatus'] == '243 78', role + ' must stop credential and launcher refusals'
    assert unit['Unit']['StartLimitIntervalSec'] == '0', role + ' must keep retrying'


def check_worker_profile(template):
    params = template['Parameters']
    url = 'https://artifacts.example.org/workers/agent?version=1'
    digest = 'aB' * 32
    for key, valid, invalid in (
        ('WorkerArtifactURL', ['', url], ['http://host/worker', 'file:///worker', 'https://', 'https://host/a"b']),
        ('WorkerArtifactSHA256', ['', digest], [digest[:-1], digest + 'a', 'x' * 64]),
        ('WorkerAgent', ['echo', 'delayed-loopback/v1'], ['', 'two words', 'x\nY=1']),
    ):
        pattern = params[key]['AllowedPattern']
        assert all(re.fullmatch(pattern, s) for s in valid)
        assert not any(re.fullmatch(pattern, s) for s in invalid)
    assert [params[key]['Default'] for key in ('WorkerArtifactURL', 'WorkerArtifactSHA256', 'WorkerAgent')] == ['', '', 'echo']
    for unpaired in ({'WorkerArtifactURL': url}, {'WorkerArtifactSHA256': digest}):
        try:
            resolve(template, **unpaired)
        except ValueError:
            continue
        raise AssertionError('unpaired worker artifact parameters accepted')
    assert template['Outputs']['RelayTwoIPv4']['Condition'] == 'RelaySet'
    for profile in ('lean', 'resilience'):
        for agent, artifact in [('delayed-loopback/v1', url), ('echo', url), ('demo', '')]:
            sha = digest if artifact else ''
            resources = resolve(template, profile, WorkerArtifactURL=artifact, WorkerArtifactSHA256=sha, WorkerAgent=agent)
            assert 'RelayHost' in resources and not {'RelayTwoHost', 'RelayTwoAddress', 'RelayTwoInterface', 'RelayTwoAssociation'} & resources.keys()
            for name, resource in resources.items():
                if resource['Type'] != 'AWS::EC2::Instance' and name != 'WorkerPool':
                    continue
                files = resource['Metadata']['RelaisFiles']
                settings = dict(line.split('=', 1) for line in files['/etc/relais/node.env']['content'].splitlines())
                assert settings['RELAY_TWO_PRIVATE'] == ''
                node = json.loads(files['/etc/relais/node.json']['content'])
                if name == 'WorkerPool':
                    assert (settings['WORKER_AGENT'], node['workerURL'], node['workerSHA256']) == (agent, artifact, sha)
                else:
                    assert 'workerURL' not in node and 'workerSHA256' not in node


def check_failure_report(template):
    # Empty lets the release choose its own default. Only control reads the setting.
    assert template['Parameters']['FailureReport']['AllowedValues'] == ['release', 'log', 'off']
    for profile, control in (('lean', 'SharedHost'), ('resilience', 'ControlHost')):
        for choice, setting in ((None, ''), ('release', ''), ('log', 'log'), ('off', 'off')):
            resources = resolve(template, profile, **({'FailureReport': choice} if choice else {}))
            settings = {name: line.split('=', 1)[1] for name, resource in resources.items()
                        for line in resource.get('Metadata', {}).get('RelaisFiles', {}).get('/etc/relais/node.env', {}).get('content', '').splitlines()
                        if line.startswith('RELAIS_FAILURE_REPORT=')}
            assert settings == {control: setting}, 'failure report setting: %s' % settings


def check_alert_access(template):
    # PutMetricData takes the namespace condition as its scope. Only the role of
    # the host that runs the probe gets it, and only while alarms are on.
    for profile, publisher in (('lean', 'SharedRole'), ('resilience', 'ControlRole')):
        for enabled in ('true', 'false'):
            resources = resolve(template, profile, EnableDefaultAlarms=enabled)
            granted = {}
            for name, resource in resources.items():
                if resource['Type'] == 'AWS::IAM::Role':
                    for statement in filter(None, resource['Properties']['Policies'][0]['PolicyDocument']['Statement']):
                        if any(action.startswith('cloudwatch:') for action in statement['Action']):
                            granted.setdefault(name, []).append(statement)
            assert granted == ({publisher: [PUBLISH_ALERTS]} if enabled == 'true' else {}), 'alert publishing scope'


def check_alert_email(template):
    # NoEcho masks the parameter only. Metadata and outputs would still show it.
    assert template['Parameters']['AlertEmail'].get('NoEcho') is True, 'alert address must be masked'
    address = 'ops@example.org'
    for profile in ('lean', 'resilience'):
        resources = copy.deepcopy(resolve(template, profile, AlertEmail=address))
        assert resources['AlertEmailSubscription']['Properties'].pop('Endpoint') == address
        assert address not in json.dumps(resources), 'the alert address belongs only in its subscription'
    assert '"AlertEmail"' not in json.dumps(template['Outputs'])
    assert '${AlertEmail}' not in json.dumps(template)


def check_worker_secret(template):
    pattern = template['Parameters']['WorkerSecretArn']['AllowedPattern']
    arn = 'arn:aws:secretsmanager:us-east-1:%s:secret:team/model+worker-aB3dE9' % ('1' * 12)
    assert all(re.fullmatch(pattern, s) for s in ('', arn))
    # A wildcard would widen the grant past the owner's one secret.
    assert not any(re.fullmatch(pattern, s) for s in (arn[:-6] + '*', arn[:-6] + '??????', '*', arn[:-7],
        arn.replace('secretsmanager', 'ssm'), arn + '"', arn + '\n', arn + ',' + arn))
    model = {'WorkerArtifactURL': 'https://artifacts.example.org/model-bridge', 'WorkerArtifactSHA256': 'a' * 64, 'WorkerAgent': 'model'}
    for profile, worker in [(p, w) for p in ('lean', 'resilience') for w in (model, {})]:
        base, given = resolve(template, profile, **worker), resolve(template, profile, **worker, WorkerSecretArn=arn)
        assert 'secret:' not in json.dumps(base), 'no owner secret by default'
        statements = given['WorkerRole']['Properties']['Policies'][0]['PolicyDocument']['Statement']
        grant = {'Effect': 'Allow', 'Action': ['secretsmanager:GetSecretValue'], 'Resource': [arn]}
        assert statements.count(grant) == 1, 'the worker role reads exactly the owner secret'
        statements[statements.index(grant)] = None
        files = given['WorkerPool']['Metadata']['RelaisFiles']['/etc/relais/node.json']
        node = json.loads(files['content'])
        assert node['workerSecret'] == arn and node['workerURL'] == worker.get('WorkerArtifactURL', '')
        files['content'] = files['content'].replace(arn, '')
        # No other role, host or network rule may change with the secret.
        assert given == base, 'the owner secret belongs only to worker hosts'


def check_test_call(template):
    parameter, url = template['Parameters']['CheckCallURL'], 'https://calls.example.org/calls'
    assert parameter['Default'] == '' and all(re.fullmatch(parameter['AllowedPattern'], s) for s in ('', url))
    # The function sends the signaling token to this URL.
    assert not any(re.fullmatch(parameter['AllowedPattern'], s) for s in (
        'http://calls.example.org/calls', 'https://calls.example.org', 'https://user@calls.example.org/calls',
        'https://localhost/calls', url + '?a=b', url + '/', url + '\n', 'https://calls.example.org:8443/calls'))
    for refused in ({'EnableDefaultAlarms': 'false'}, {'ReleaseVersion': '0.5.0'}, {'ReleaseVersion': '0.6.0'}):
        resolve(template, **refused)
        try:
            resolve(template, CheckCallURL=url, **refused)
        except ValueError:
            continue
        raise AssertionError('the scheduled test call must refuse ' + str(refused))
    custom = {'WorkerArtifactURL': 'https://artifacts.example.org/worker', 'WorkerArtifactSHA256': 'a' * 64}
    for profile, arch, worker, expect in [(p, *rest) for p in ('lean', 'resilience') for rest in (
            ('arm64', {}, 'echo'), ('x86_64', custom, 'connected'), ('arm64', {'WorkerAgent': 'demo'}, 'connected'))]:
        chosen = {'ReleaseVersion': '0.6.1', 'ArchiveSHA256': 'b' * 64, 'AlertEmail': 'ops@example.org', **worker}
        base = resolve(template, profile, arch, **chosen)
        given = resolve(template, profile, arch, CheckCallURL=url, **chosen)
        assert {n: r['Type'] for n, r in given.items() if n not in base} == CHECK_CALL
        assert {n: r for n, r in given.items() if n in base} == base, 'the test call may change no other resource'
        p = {n: given[n]['Properties'] for n in CHECK_CALL}
        assert p['CheckCallRole']['RoleName'] == 'relais-offline-check'
        assert p['CheckCallRole']['Policies'][0]['PolicyDocument']['Statement'] == [
            {'Effect': 'Allow', 'Action': ['secretsmanager:GetSecretValue'], 'Resource': ['SignalToken']},
            {'Effect': 'Allow', 'Action': ['logs:CreateLogStream', 'logs:PutLogEvents'], 'Resource': ['CheckCallLog.Arn']},
            PUBLISH_ALERTS], 'the test call reads one secret and writes its log and metric'
        function = p['CheckCallFunction']
        assert 'VpcConfig' not in function, 'a function inside the VPC would not use the public path'
        assert function['Role'] == 'CheckCallRole.Arn' and function['LoggingConfig'] == {'LogGroup': 'CheckCallLog'}
        assert function['Architectures'] == [arch] and function['Handler'] == 'index.handler'
        archive = 'relais_0.6.1_linux_%s.tar.gz' % ('arm64' if arch == 'arm64' else 'amd64')
        # Ref of a secret is its ARN, not its value.
        assert function['Environment']['Variables'] == {
            'ARCHIVE_URL': 'https://github.com/relaishq/relais/releases/download/v0.6.1/' + archive,
            'ARCHIVE_SHA256': 'b' * 64, 'CHECK_URL': url, 'EXPECT': expect, 'STACK': 'relais-offline', 'TOKEN_SECRET': 'SignalToken'}
        assert '{{resolve:' not in json.dumps(p)
        # Two runs never overlap, and a failed run is not repeated: each run is a real call.
        assert 75 < function['Timeout'] < 300
        assert p['CheckCallSchedule'] == {'ScheduleExpression': 'cron(2/5 * * * ? *)', 'Targets': [
            {'Id': 'check', 'Arn': 'CheckCallFunction.Arn',
             'RetryPolicy': {'MaximumRetryAttempts': 0, 'MaximumEventAgeInSeconds': 60}}]}
        assert p['CheckCallAlarm'].get('ActionsEnabled', True) is True, 'the alarm must send its messages'
        assert p['CheckCallInvokes'] == {'FunctionName': 'CheckCallFunction', 'Qualifier': '$LATEST',
                                         'MaximumRetryAttempts': 0, 'MaximumEventAgeInSeconds': 60}
        assert p['CheckCallPermission'] == {'Action': 'lambda:InvokeFunction', 'FunctionName': 'CheckCallFunction',
                                            'Principal': 'events.amazonaws.com', 'SourceArn': 'CheckCallSchedule.Arn'}


def check(template):
    check_worker_profile(template)
    check_test_call(template)
    check_worker_secret(template)
    check_failure_report(template)
    check_alert_access(template)
    check_alert_email(template)
    for role in ('relay', 'relay-standby', 'worker', 'control', 'signal'):
        text = (ROOT / 'units' / ('relais-' + role + '.service')).read_text()
        fields = [line for line in text.splitlines() if line and not line.startswith('[')]
        identity = 'relay' if role == 'relay-standby' else role
        required = {'User=relais-' + identity, 'Group=relais-' + identity,
                    'ExecStart=/opt/relais/boot/run.sh ' + role,
                    'EnvironmentFile=/etc/relais/node.env', 'NoNewPrivileges=yes',
                    'ProtectSystem=strict', 'ProtectHome=yes', 'CapabilityBoundingSet=',
                    'IPAddressDeny=169.254.169.254/32', 'UMask=0077'}
        assert required <= set(fields), role + ' unit weakened'
        check_restart(role, text)
        for key in ('User', 'Group', 'ExecStart', 'Restart', 'RestartPreventExitStatus', 'NoNewPrivileges', 'ProtectSystem', 'ProtectHome', 'CapabilityBoundingSet', 'IPAddressDeny', 'UMask'):
            assert sum(line.startswith(key + '=') for line in fields) == 1, role + ' duplicate ' + key
        expected_files = ['EnvironmentFile=/etc/relais/node.env']
        if role != 'signal':
            expected_files.append('EnvironmentFile=/run/relais/' + identity + '.env')
        assert [line for line in fields if line.startswith('EnvironmentFile=')] == expected_files
        assert not any(line.startswith('Environment=') for line in fields)
        assert [line for line in fields if line.startswith('LoadCredential=')] == (
            ['LoadCredential=signal.token:/run/relais/signal.token'] if role == 'signal' else [])
        if role == 'signal':
            assert 'LoadCredential=signal.token:/run/relais/signal.token' in fields
        else:
            assert 'EnvironmentFile=/run/relais/' + identity + '.env' in fields
        assert 'PrivateUsers=yes' not in fields and 'ProtectProc=invisible' not in fields
    launcher = (ROOT / 'boot/run.sh').read_text()
    check_component_ports(template, launcher)
    assert '-worker-registration' in launcher and '-worker ' not in launcher
    assert not any(flag in launcher for flag in ('-demo-register', '-test-register-worker', 'SRTP_DIAGNOSTICS'))
    # Read only bundled, pinned schemas: no schema update/network request is made.
    properties = PROVIDER_SCHEMA_MANAGER.get_resource_schema('us-east-1', 'AWS::ElastiCache::ReplicationGroup').schema['properties']
    assert 'sync' in properties['Durability']['enumCaseInsensitive'], 'STOP: pinned schema lacks synchronous durability'
    encoded = json.dumps(template)
    assert not re.search(r'(?<![0-9])[0-9]{12}(?![0-9])|AKIA[A-Z0-9]{16}|-----BEGIN .*PRIVATE KEY', encoded)
    assert not re.search(r'(?i)(password|token|secret_access_key)\s*[:=]\s*["\']?[A-Za-z0-9+/]{24,}', encoded)
    assert not re.search(r'RELAIS_(?:SESSIONSTORE_KEY|REDIS_PASSWORD|WORKER_CREDENTIAL)\s*=', encoded), 'literal credential assignment'
    pattern = template['Parameters']['ReleaseVersion']['AllowedPattern']
    for version in ('0.4.0', '0.4.1', '0.4.2', '0.4.5', '0.4.10', '0.3.5', '0.2.1', '0.5.0-rc.1', 'v0.5.0'):
        assert not re.fullmatch(pattern, version), 'unsupported template release: ' + version
    for version in ('0.5.0', '0.5.12', '0.9.0', '0.10.0', '1.0.0', '10.0.0'):
        assert re.fullmatch(pattern, version), 'supported template release refused: ' + version
    resources = template['Resources']
    assert resources['WorkerRecoveryTemplate']['Properties']['LaunchTemplateData']['MaintenanceOptions'] == {'AutoRecovery': 'default'}, 'worker recovery must be enabled'
    assert 'Transform' not in template, 'native CloudFormation only'
    assert len((ROOT / 'preview.yaml').read_bytes()) < 1024 * 1024
    import importlib.util
    spec = importlib.util.spec_from_file_location('embedded_files', ROOT / 'tests/sync-files.py')
    module = importlib.util.module_from_spec(spec); spec.loader.exec_module(module)
    module.check(template)
    check_time_sync(resources['BootFiles']['Metadata']['RelaisFiles']['/opt/relais/boot/install.sh']['content'])
    expected_roles = {name + 'Role' for name in SECRET_SCOPE} | {'CheckCallRole'}
    assert {n for n, r in resources.items() if r['Type'] == 'AWS::IAM::Role'} == expected_roles
    for name, resource in resources.items():
        kind = resource['Type']
        properties = resource.get('Properties', {})
        if kind in ('AWS::EC2::Instance', 'AWS::EC2::NetworkInterface', 'AWS::EC2::NatGateway',
                    'AWS::ElasticLoadBalancingV2::LoadBalancer', 'AWS::ElastiCache::ReplicationGroup'):
            assert set(resource['DependsOn']) >= {'RelayAddressReservation', 'RelayTwoAddressReservation', 'ControlAddressReservation', 'SignalAddressReservation'}
        if kind == 'AWS::EC2::Instance':
            assert 'BootFiles' in resource['DependsOn']
        if kind.startswith('AWS::IAM::'):

            assert kind in ('AWS::IAM::Role', 'AWS::IAM::InstanceProfile')
        if kind == 'AWS::IAM::Role':
            assert set(properties) == {'AssumeRolePolicyDocument', 'Policies', 'RoleName'}, 'role properties not allowed'
            assert len(properties['Policies']) == 1
            assert properties['AssumeRolePolicyDocument'] == {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Principal': {'Service': 'lambda.amazonaws.com' if name == 'CheckCallRole' else 'ec2.amazonaws.com'},
                 'Action': 'sts:AssumeRole'}]}
        if kind == 'AWS::EC2::SecurityGroup':
            assert properties.get('SecurityGroupIngress', []) == [], 'use asserted component rules'
            assert properties['SecurityGroupEgress'] == [{'IpProtocol': 'icmp', 'FromPort': 252, 'ToPort': 86,
                'CidrIp': '127.0.0.1/32', 'Description': 'Unusable rule suppresses the default allow-all egress'}]
        assert kind != 'AWS::CloudFormation::Stack', 'nested policy bypass'
    assert set(template['Outputs']) == {'RelayIPv4', 'RelayTwoIPv4', 'SignalLoadBalancer', 'StoreConfigurationEndpoint'}
    assert template['Outputs']['RelayIPv4']['Value'] == {'Ref': 'RelayAddress'}
    assert template['Outputs']['RelayTwoIPv4']['Value'] == {'Ref': 'RelayTwoAddress'}
    assert template['Outputs']['SignalLoadBalancer']['Value'] == {'Fn::GetAtt': ['SignalAlb', 'DNSName']}
    assert template['Outputs']['StoreConfigurationEndpoint']['Value'] == {'Fn::GetAtt': ['Store', 'ConfigurationEndPoint.Address']}
    for name, resource in resources.items():
        kind = resource['Type']
        if 'Scaling' in kind or 'LifecycleHook' in kind:
            assert (name, kind) == ('WorkerPool', 'AWS::AutoScaling::AutoScalingGroup'), name
        assert kind not in ('AWS::EC2::EC2Fleet', 'AWS::EC2::SpotFleet')
    for name, resource in resources.items():
        if name in RETAINED:
            assert resource.get('DeletionPolicy') == 'RetainExceptOnCreate', name
            assert resource.get('UpdateReplacePolicy') == 'Retain', name
        else:
            assert 'DeletionPolicy' not in resource and 'UpdateReplacePolicy' not in resource, name + ' needlessly retained'
        if resource['Type'] == 'AWS::SecretsManager::Secret':
            assert 'GenerateSecretString' in resource['Properties'] and 'SecretString' not in resource['Properties']
        if resource['Type'] == 'AWS::ElastiCache::User':
            for password in resource['Properties']['AuthenticationMode'].get('Passwords', []):
                assert list(password) == ['Fn::Sub']
                assert re.fullmatch(r'\{\{resolve:secretsmanager:\$\{(?:Relay|Worker|Control)Password\}:SecretString\}\}', password['Fn::Sub'])
    for profile in ('lean', 'resilience'):
        for architecture in ('arm64', 'x86_64'):
            for ssm in ('false', 'true'):
                r = resolve(template, profile, architecture, ssm)
                p = {n: v['Properties'] for n, v in r.items()}
                instances = {n: x for n, x in r.items() if x['Type'] == 'AWS::EC2::Instance'}
                expected = {'RelayHost', 'RelayTwoHost'} | ({'SharedHost'} if profile == 'lean' else {'ControlHost', 'SignalHost'})
                assert instances.keys() == expected
                assert sum(x['Type'] == 'AWS::EC2::NatGateway' for x in r.values()) == (1 if profile == 'lean' else 2)
                assert sum(x['Type'] == 'AWS::EC2::Subnet' for x in r.values()) == 4
                assert p['RelayInterface']['GroupSet'] == p['RelayTwoInterface']['GroupSet'] == ['RelayGroup', 'HostGroup']
                assert p['RelayHost']['NetworkInterfaces'][0]['NetworkInterfaceId'] == 'RelayInterface'
                assert p['RelayTwoHost']['NetworkInterfaces'][0]['NetworkInterfaceId'] == 'RelayTwoInterface'
                for prefix, subnet, address in (('Relay', 'PublicA', '10.42.0.10'), ('RelayTwo', 'PublicB', '10.42.1.10')):
                    assert p[prefix + 'Interface']['SubnetId'] == subnet
                    assert p[prefix + 'Interface']['PrivateIpAddress'] == address
                    assert p[prefix + 'Association'] == {'AllocationId': prefix + 'Address.AllocationId', 'NetworkInterfaceId': prefix + 'Interface'}
                assert sum(x['Type'] == 'AWS::EC2::EIP' for x in r.values()) == (3 if profile == 'lean' else 4)
                # Only hosts join the clock-probe group; the store and ALB never do.
                assert {n for n, x in r.items() if 'HostGroup' in json.dumps(x.get('Properties', {}))} == (
                    instances.keys() - {'RelayHost', 'RelayTwoHost'}) | {'WorkerRecoveryTemplate', 'RelayInterface', 'RelayTwoInterface', 'HostClockProbeIngress', 'HostClockProbeEgress'}
                paths = set()
                egress_paths = set()
                for n, resource in r.items():
                    if resource['Type'] not in ('AWS::EC2::SecurityGroupIngress', 'AWS::EC2::SecurityGroupEgress'):
                        continue
                    rule = p[n]
                    assert not (rule.get('IpProtocol') in ('-1', -1) or rule.get('FromPort', 23) <= 22 <= rule.get('ToPort', 21)), n
                    assert rule.get('FromPort') == rule.get('ToPort'), n
                    if resource['Type'].endswith('Ingress'):
                        if 'SourceSecurityGroupId' in rule:
                            paths.add((rule['SourceSecurityGroupId'], rule['GroupId'], rule['IpProtocol'], rule['FromPort']))
                        else:
                            assert (n, rule['GroupId'], rule['IpProtocol'], rule['FromPort'], rule.get('CidrIp'), rule.get('CidrIpv6')) in {
                                ('PublicRelay', 'RelayGroup', 'udp', 24780, '0.0.0.0/0', None),
                                ('PublicHttps', 'AlbGroup', 'tcp', 443, '0.0.0.0/0', None)}, n
                    elif 'DestinationSecurityGroupId' in rule:
                        egress_paths.add((rule['GroupId'], rule['DestinationSecurityGroupId'], rule['IpProtocol'], rule['FromPort']))
                    else:
                        assert rule['IpProtocol'] == 'tcp' and rule['FromPort'] == 443 and rule['CidrIp'] == '0.0.0.0/0'
                assert paths == egress_paths == EXPECTED_PATHS
                pool = p['WorkerPool']
                count = 2 if profile == 'lean' else 3
                assert set(pool) == {'MinSize', 'DesiredCapacity', 'MaxSize', 'LaunchTemplate', 'VPCZoneIdentifier', 'Tags', 'HealthCheckType'}
                assert pool['MinSize'] == pool['DesiredCapacity'] == pool['MaxSize'] == str(count)
                assert pool['VPCZoneIdentifier'] == ['PrivateA', 'PrivateB'] and pool['HealthCheckType'] == 'EC2'
                assert pool['LaunchTemplate'] == {'LaunchTemplateId': 'WorkerRecoveryTemplate', 'Version': 'WorkerRecoveryTemplate.LatestVersionNumber'}
                assert all(tag['PropagateAtLaunch'] for tag in pool['Tags'])
                launch = p['WorkerRecoveryTemplate']['LaunchTemplateData']
                assert 'PrivateIpAddress' not in launch and 'NetworkInterfaces' not in launch and 'SubnetId' not in launch
                assert launch['IamInstanceProfile'] == {'Name':'WorkerInstanceProfile'}
                assert r['WorkerPool']['CreationPolicy'] == {'ResourceSignal': {'Count': count, 'Timeout': 'PT15M'},
                    'AutoScalingCreationPolicy': {'MinSuccessfulInstancesPercent': 100}}
                assert {'PrivateDefaultA', 'PrivateDefaultB', 'BootFiles'} <= set(r['WorkerPool']['DependsOn'])
                # Apply host security, metadata and boot assertions to the group's instances too.
                instances['WorkerPool'] = {**r['WorkerPool'], 'Properties': {**launch, 'Tags': pool['Tags']}}
                for name, instance in instances.items():
                    v = instance['Properties']
                    assert 'KeyName' not in v and v['MetadataOptions']['HttpTokens'] == 'required'
                    assert v['MetadataOptions']['HttpPutResponseHopLimit'] == 1
                    assert name in ('WorkerPool', 'RelayHost', 'RelayTwoHost') or v['SubnetId'] in ('PrivateA', 'PrivateB')
                    assert all(not x.get('AssociatePublicIpAddress', False) for x in v.get('NetworkInterfaces', []))
                    assert all(b['Ebs']['Encrypted'] is True for b in v['BlockDeviceMappings'])
                    assert v['ImageId'] == 'TEST_VALUE'
                    if name != 'WorkerPool':
                        assert instance['CreationPolicy'] == {'ResourceSignal': {'Count': 1, 'Timeout': 'PT15M'}}
                    assert set(instance['DependsOn']) >= {n for n,x in r.items() if x['Type'] == 'AWS::EC2::SubnetCidrReservation'}
                    assert len(v['UserData'].encode()) < 16384
                    assert '{{resolve:' not in v['UserData'] and 'SecretString' not in v['UserData']
                    assert v['UserData'] == (ROOT / 'boot/user-data.sh').read_text().replace('NODE_RESOURCE', name).replace('${AWS::Region}', 'us-east-1').replace('${AWS::StackName}', 'relais-offline')
                    assert set(instance['Metadata']['RelaisFiles']) == {'/etc/relais/node.json', '/etc/relais/node.env'}
                    node = json.loads(instance['Metadata']['RelaisFiles']['/etc/relais/node.json']['content'])
                    role = dict((t['Key'], t['Value']) for t in v['Tags'])['RelaisRole']
                    assert set(node['secrets'].values()) == SECRET_SCOPE[role.title()]
                    if role == 'worker':
                        settings = instance['Metadata']['RelaisFiles']['/etc/relais/node.env']['content'].splitlines()
                        assert 'NODE_PRIVATE=auto' in settings and 'WORKER_NAME=auto' in settings
                    else:
                        assert v['IamInstanceProfile'] == role.title() + 'InstanceProfile'
                    assert node['components'] == (['control', 'signal'] if role == 'shared' else [role])
                    groups = v.get('SecurityGroupIds', p['RelayInterface']['GroupSet'])
                    assert set(groups) == ({'ControlGroup', 'SignalGroup'} if role == 'shared' else {role.title() + 'Group'}) | {'HostGroup'}
                    env = instance['Metadata']['RelaisFiles']['/etc/relais/node.env']['content']
                    settings = dict(line.split('=', 1) for line in env.splitlines())
                    assert set(settings) == {'RELAIS_REDIS_ADDR', 'RELAIS_REDIS_CLUSTER', 'RELAIS_REDIS_TLS',
                        'RELAIS_REDIS_PREFIX', 'RELAIS_PRIVATE_NETS', 'RELAY_PRIVATE', 'RELAY_PUBLIC',
                        'RELAY_TWO_PRIVATE', 'RELAY_SLOT', 'CONTROL_PRIVATE', 'WORKER_CALL_CAP',
                        'NODE_PRIVATE', 'WORKER_NAME'} | ({'WORKER_AGENT'} if role == 'worker' else set()) | (
                        {'RELAIS_STACK', 'AWS_REGION', 'RELAIS_FAILURE_REPORT'} if role in ('control', 'shared') else set())
                    assert ('alerts' in node) == (role in ('control', 'shared')), 'only the control host runs the alert probe'
                    assert settings['RELAY_PRIVATE'] == p['RelayTwoInterface' if name == 'RelayTwoHost' else 'RelayInterface']['PrivateIpAddress']
                    assert settings['RELAY_TWO_PRIVATE'] == p['RelayTwoInterface']['PrivateIpAddress']
                    assert settings['RELAY_SLOT'] == ('preview-two' if name == 'RelayTwoHost' else 'preview')
                    if role == 'worker':
                        assert settings['NODE_PRIVATE'] == settings['WORKER_NAME'] == 'auto'
                store = p['Store']
                for field in ('AutomaticFailoverEnabled', 'MultiAZEnabled', 'AtRestEncryptionEnabled', 'TransitEncryptionEnabled'):
                    assert store[field] is True, field
                assert store['Durability'] == 'sync' and store['ClusterMode'] == 'enabled'
                assert store['Engine'] == 'valkey' and store['EngineVersion'] == '9.0'
                assert resources['Store']['Properties']['CacheParameterGroupName'] == {'Ref': 'StoreParameters'}
                assert r['StoreParameters']['Type'] == 'AWS::ElastiCache::ParameterGroup'
                parameters = p['StoreParameters']
                assert parameters['CacheParameterGroupFamily'] == 'valkey9'
                assert parameters['Properties'] == {'cluster-enabled': 'yes', 'maxmemory-policy': 'noeviction'}
                # ElastiCache refuses ReplicasPerNodeGroup together with NodeGroupConfiguration ReplicaCount.
                assert 'ReplicasPerNodeGroup' not in store
                assert store['NumNodeGroups'] == len(store['NodeGroupConfiguration']) == 1
                group = store['NodeGroupConfiguration'][0]
                assert group['ReplicaCount'] == len(group['ReplicaAvailabilityZones']) == 1
                assert group['PrimaryAvailabilityZone'] != group['ReplicaAvailabilityZones'][0]
                assert store['TransitEncryptionMode'] == 'required'
                for role, expected_secrets in SECRET_SCOPE.items():
                    statements = p[role + 'Role']['Policies'][0]['PolicyDocument']['Statement']
                    action_sets = {frozenset(st['Action']) for st in statements if st}
                    expected_actions = {frozenset([action]) for action in (
                        'secretsmanager:GetSecretValue', 'cloudformation:DescribeStackResource', 'cloudformation:SignalResource')}
                    if ssm == 'true':
                        expected_actions |= {frozenset(SSM_ACTIONS), frozenset(['ssm:UpdateInstanceInformation'])}
                    if role == ('Shared' if profile == 'lean' else 'Control'):
                        expected_actions.add(frozenset(PUBLISH_ALERTS['Action']))
                    assert action_sets == expected_actions
                    for statement in filter(None, statements):
                        actions = statement['Action']
                        assert not any('*' in a or a.lower() == 'iam:passrole' for a in actions)
                        if statement == PUBLISH_ALERTS:
                            continue  # check_alert_access pins its role
                        if statement['Resource'] == '*':
                            assert ssm == 'true' and set(actions) == SSM_ACTIONS
                        elif actions == ['ssm:UpdateInstanceInformation']:
                            assert ssm == 'true'
                            assert statement['Resource'] == 'arn:aws:ec2:us-east-1:ACCOUNT:instance/*'
                            assert statement['Condition'] == {'StringEquals': {'aws:ResourceTag/RelaisRole': role.lower(), 'aws:ResourceTag/RelaisStack': 'relais-offline'}}
                        elif any(a.startswith('cloudformation:') for a in actions):
                            assert actions in (['cloudformation:DescribeStackResource'], ['cloudformation:SignalResource'])
                            assert statement['Resource'] == 'arn:aws:cloudformation:us-east-1:ACCOUNT:stack/relais-offline/*'
                        else:
                            assert actions == ['secretsmanager:GetSecretValue']
                            assert set(statement['Resource']) == expected_secrets
                assert p['SignalListener']['Protocol'] == 'HTTPS' and p['SignalListener']['Port'] == 443
                assert p['SignalTargets']['Protocol'] == 'HTTPS'
                assert p['SignalTargets']['Targets'][0]['Id'] == ('SharedHost' if profile == 'lean' else 'SignalHost')
                assert p['SignalTargets']['HealthCheckProtocol'] == 'HTTPS'
                assert p['SignalTargets']['HealthCheckPath'] == '/health'
                assert p['SignalTargets']['Matcher'] == {'HttpCode': '200'}
                route, = p['SignalRoutes']['Conditions']
                assert route['Field'] == 'path-pattern' and set(route['Values']) == {'/calls', '/calls/*', '/status', '/clock'}
                assert p['SignalWafAssociation']['ResourceArn'] == 'SignalAlb'
                assert p['SignalWaf']['Rules'][0]['Statement']['RateBasedStatement']['AggregateKeyType'] == 'IP'
                assert store['UserGroupIds'] == ['StoreUsers']
                assert {n for n,x in r.items() if x['Type'] == 'AWS::ElastiCache::User'} == {role + 'StoreUser' for role in EXPECTED_ACLS}
                assert p['StoreUsers']['UserIds'] == [role + 'StoreUser' for role in EXPECTED_ACLS]
                assert p['SignalWaf']['Rules'][0]['Action'] == {'Block': {}}
                for role, tokens in EXPECTED_ACLS.items():
                    user = p[role + 'StoreUser']
                    assert user['UserName'] == role.lower() and user['AuthenticationMode']['Type'] == 'password'
                    assert user['AccessString'].split() == tokens, role + ' ACL drift'
                reservations = {n:x['Properties'] for n,x in r.items() if x['Type'] == 'AWS::EC2::SubnetCidrReservation'}
                assert {(x['SubnetId'],x['Cidr'],x['ReservationType']) for x in reservations.values()} == {
                    ('PublicA','10.42.0.10/32','explicit'),('PublicB','10.42.1.10/32','explicit'),
                    ('PrivateA','10.42.10.20/32','explicit'),('PrivateB','10.42.11.21/32','explicit')}
    assert not any(re.search(r'Secret|Password|Credential|SnapshotKey|SignalToken', json.dumps(v)) for v in template['Outputs'].values())


def alert_grant(template, role):
    statement = template['Resources'][role]['Properties']['Policies'][0]['PolicyDocument']['Statement'][-1]
    return statement['Fn::If'][1]['Fn::If'][1]


def owner_secret_grant(template):
    statement = template['Resources']['WorkerRole']['Properties']['Policies'][0]['PolicyDocument']['Statement'][1]
    return statement['Fn::If'][1]


def check_statements(template):
    return template['Resources']['CheckCallRole']['Properties']['Policies'][0]['PolicyDocument']['Statement']


def drop_worker_secret(template, unless):
    file = template['Resources']['WorkerPool']['Metadata']['RelaisFiles']['/etc/relais/node.json']
    text, bindings = file['content']['Fn::Sub']
    without = text.replace('"workerSecret": "${WorkerSecretArn}", ', '')
    assert without != text
    file['content'] = {'Fn::If': [unless, {'Fn::Sub': [text, bindings]}, {'Fn::Sub': [without, bindings]}]}


def regression_tests(template):
    # Each mutation targets a required boundary. A green test that misses one fails here.
    mutations = [
        lambda t: t['Resources']['PublicHttps']['Properties'].update(FromPort=80, ToPort=80),
        lambda t: t['Resources']['PublicRelay']['Properties'].update(FromPort=22, ToPort=22),
        lambda t: t['Resources']['WorkerRecoveryTemplate']['Properties']['LaunchTemplateData']['MetadataOptions'].update(HttpTokens='optional'),
        lambda t: t['Resources']['WorkerRecoveryTemplate']['Properties']['LaunchTemplateData']['BlockDeviceMappings'][0]['Ebs'].update(Encrypted=False),
        lambda t: t['Resources']['Store']['Properties'].update(Durability='async'),
        lambda t: t['Resources']['Store']['Properties'].update(ClusterMode='disabled'),
        lambda t: t['Resources']['Store'].update(DeletionPolicy='Delete'),
        lambda t: t['Resources']['WorkerRole']['Properties']['Policies'][0]['PolicyDocument']['Statement'][0].update(Resource='*'),
        lambda t: t['Resources']['WorkerRole']['Properties']['Policies'][0]['PolicyDocument']['Statement'][0].update(Action=['secretsmanager:*']),
        lambda t: t['Resources']['SignalToken']['Properties'].update(SecretString='literal credential'),
        lambda t: t['Resources']['WorkerPool']['Properties'].update(DesiredCapacity='2'),
        lambda t: t['Resources']['WorkerControlApiIngress']['Properties'].update(SourceSecurityGroupId={'Ref': 'SignalGroup'}),
        lambda t: t['Resources']['WorkerGroup']['Properties'].update(SecurityGroupIngress=[{'IpProtocol': 'tcp', 'FromPort': 22, 'ToPort': 22, 'CidrIp': '0.0.0.0/0'}]),
        lambda t: t['Resources']['Store']['Properties'].update(TransitEncryptionEnabled=False),
        lambda t: t['Resources']['Store']['Properties'].update(AtRestEncryptionEnabled=False),
        lambda t: t['Resources']['Store']['Properties'].update(MultiAZEnabled=False),
        lambda t: t['Resources']['RelayAddress'].update(UpdateReplacePolicy='Delete'),
        lambda t: t['Resources']['WorkerRole']['Properties']['Policies'].append({'PolicyName': 'Unexpected', 'PolicyDocument': {'Statement': [{'Action': '*', 'Resource': '*'}]}}),
        lambda t: t['Outputs'].update(LeakedToken={'Value': 'literal credential'}),
        lambda t: t['Resources']['WorkerRecoveryTemplate']['Properties']['LaunchTemplateData'].update(IamInstanceProfile={'Ref': 'SharedInstanceProfile'}),
    ]
    names = ['public_https_only','no_ssh','imds_v2_required','encrypted_root_volume','synchronous_store',
             'cluster_store','store_survives_deletion','role_secret_resource_scope','no_wildcard_action',
             'generated_secret_only','profile_worker_count','component_ingress_paths','no_inline_ingress',
             'store_tls','store_at_rest','store_multi_az','relay_address_survives_replacement',
             'single_inline_role_policy','no_secret_output','host_uses_own_role']
    mutations = list(zip(names, mutations))
    mutations += [
        ('alert_namespace_condition', lambda t: alert_grant(t, 'SharedRole').pop('Condition')),
        ('alert_namespace_value', lambda t: alert_grant(t, 'ControlRole')['Condition']['StringEquals'].update({'cloudwatch:namespace': '*'})),
        ('alert_action_only', lambda t: alert_grant(t, 'SharedRole')['Action'].append('cloudwatch:DeleteAlarms')),
        ('alert_publisher_only', lambda t: t['Resources']['WorkerRole']['Properties']['Policies'][0]['PolicyDocument']['Statement'].append(PUBLISH_ALERTS)),
        ('alert_grant_needs_alarms', lambda t: t['Resources']['SharedRole']['Properties']['Policies'][0]['PolicyDocument']['Statement'].append(PUBLISH_ALERTS)),
        ('alert_email_not_an_output', lambda t: t['Outputs'].update(AlertEmail={'Value': {'Ref': 'AlertEmail'}})),
        ('alert_email_masked', lambda t: t['Parameters']['AlertEmail'].pop('NoEcho')),
        ('alert_email_not_in_metadata', lambda t: t['Resources']['SharedHost']['Metadata'].update(Contact={'Ref': 'AlertEmail'})),
        ('alert_email_not_in_alarm_text', lambda t: t['Resources']['AlertTopic']['Properties'].update(DisplayName={'Ref': 'AlertEmail'})),
        ('failure_report_choice', lambda t: t['Conditions'].update(ReleaseFailureReport={'Fn::Equals': ['a', 'a']})),
        ('test_call_off_by_default', lambda t: t['Parameters']['CheckCallURL'].update(Default='https://calls.example.org/calls')),
        ('test_call_url_https_only', lambda t: t['Parameters']['CheckCallURL'].update(AllowedPattern='(https?://.*/calls)?')),
        ('test_call_needs_support', lambda t: t['Rules'].pop('CheckCallSupport')),
        ('test_call_needs_alarms', lambda t: t['Rules']['CheckCallSupport']['Assertions'][0]['Assert']['Fn::Or'][1]['Fn::And'].__setitem__(0, {'Fn::Equals': ['', '']})),
        ('test_call_needs_a_release_with_check', lambda t: t['Rules']['CheckCallSupport']['Assertions'][0]['Assert']['Fn::Or'][1]['Fn::And'].__setitem__(1, {'Fn::Equals': ['', '']})),
        ('test_call_needs_newer_release', lambda t: t['Rules']['CheckCallSupport']['Assertions'][0]['Assert']['Fn::Or'][1]['Fn::And'].__setitem__(2, {'Fn::Equals': ['', '']})),
        *(('no_' + name + '_by_default', lambda t, name=name: t['Resources'][name].pop('Condition')) for name in CHECK_CALL),
        ('test_call_one_secret', lambda t: check_statements(t)[0]['Resource'].append({'Ref': 'SnapshotKey'})),
        ('test_call_own_log', lambda t: check_statements(t)[1].update(Resource='*')),
        ('test_call_namespace', lambda t: check_statements(t)[2].pop('Condition')),
        ('test_call_role_for_lambda_only', lambda t: t['Resources']['CheckCallRole']['Properties']['AssumeRolePolicyDocument']['Statement'][0]['Principal'].update(Service='ec2.amazonaws.com')),
        ('test_call_outside_vpc', lambda t: t['Resources']['CheckCallFunction']['Properties'].update(VpcConfig={'SubnetIds': [{'Ref': 'PrivateA'}]})),
        ('test_call_token_not_in_environment', lambda t: t['Resources']['CheckCallFunction']['Properties']['Environment']['Variables'].update(
            TOKEN_SECRET={'Fn::Sub': '{{resolve:secretsmanager:${SignalToken}:SecretString}}'})),
        ('test_call_pinned_archive', lambda t: t['Resources']['CheckCallFunction']['Properties']['Environment']['Variables'].pop('ARCHIVE_SHA256')),
        ('test_call_custom_worker', lambda t: t['Resources']['CheckCallFunction']['Properties']['Environment']['Variables'].update(EXPECT='echo')),
        ('test_call_no_retry', lambda t: t['Resources']['CheckCallInvokes']['Properties'].pop('MaximumRetryAttempts')),
        ('test_call_no_delivery_retry', lambda t: t['Resources']['CheckCallSchedule']['Properties']['Targets'][0].pop('RetryPolicy')),
        ('test_call_schedule_enabled', lambda t: t['Resources']['CheckCallSchedule']['Properties'].update(State='DISABLED')),
        ('test_call_alarm_enabled', lambda t: t['Resources']['CheckCallAlarm']['Properties'].update(ActionsEnabled=False)),
        ('test_call_no_overlap', lambda t: t['Resources']['CheckCallFunction']['Properties'].update(Timeout=600)),
        ('test_call_one_invoker', lambda t: t['Resources']['CheckCallPermission']['Properties'].pop('SourceArn')),
        ('test_call_changes_no_host', lambda t: t['Resources']['SignalHost']['Metadata'].update(Check={'Ref': 'CheckCallURL'})),
        ('health_path', lambda t: t['Resources']['SignalTargets']['Properties'].update(HealthCheckPath='/status')),
        ('health_rejects_401', lambda t: t['Resources']['SignalTargets']['Properties'].update(Matcher={'HttpCode': '200,401'})),
        ('health_public_route', lambda t: t['Resources']['SignalRoutes']['Properties']['Conditions'][0]['Values'].append('/health')),
        ('relay_set_release_floor', lambda t: t['Parameters']['ReleaseVersion'].update(AllowedPattern=r'0\.3\.[0-9]+|0\.4\.[0-9]+')),
        ('second_relay_always_on', lambda t: t['Resources']['RelayTwoHost'].update(Condition='Resilience')),
        ('custom_worker_single_relay', lambda t: t['Resources']['RelayTwoHost'].pop('Condition')),
        ('pinned_custom_worker', lambda t: t['Rules'].pop('WorkerArtifactPair')),
        ('worker_secret_no_other_role', lambda t: t['Resources']['ControlRole']['Properties']['Policies'][0]['PolicyDocument']['Statement'].append(owner_secret_grant(t))),
        ('worker_secret_not_on_other_hosts', lambda t: t['Resources']['RelayHost']['Metadata'].update(Contact={'Ref': 'WorkerSecretArn'})),
        ('worker_secret_granted', lambda t: owner_secret_grant(t).update(Resource=[{'Ref': 'WorkerPassword'}])),
        ('worker_secret_in_model_worker_config', lambda t: drop_worker_secret(t, unless='RelaySet')),
        ('worker_secret_in_resilience_config', lambda t: drop_worker_secret(t, unless='Lean')),
        ('worker_secret_optional', lambda t: t['Resources']['WorkerRole']['Properties']['Policies'][0]['PolicyDocument']['Statement'].append(owner_secret_grant(t))),
        ('worker_secret_exact_arn', lambda t: t['Parameters']['WorkerSecretArn'].update(AllowedPattern='(arn:.*)?')),
        ('worker_secret_no_wider_egress', lambda t: t['Resources']['WorkerInternetEgress']['Properties'].update(
            IpProtocol={'Fn::If': ['WorkerSecret', 'udp', 'tcp']})),
        ('second_relay_private_paths', lambda t: t['Resources']['RelayTwoInterface']['Properties'].update(GroupSet=[{'Ref': 'HostGroup'}])),
        ('second_relay_distinct_address', lambda t: t['Resources']['RelayTwoInterface']['Properties'].update(PrivateIpAddress='10.42.0.10')),
        ('second_relay_public_address', lambda t: t['Resources']['RelayTwoAssociation']['Properties'].update(NetworkInterfaceId={'Ref': 'RelayInterface'})),
        ('no_scaling', lambda t: t['Resources'].update(ScalingPool={'Type': 'AWS::AutoScaling::AutoScalingGroup', 'Properties': {}})),
        ('no_fleet', lambda t: t['Resources'].update(FleetPool={'Type': 'AWS::EC2::EC2Fleet', 'Properties': {}})),
        ('no_spot_fleet', lambda t: t['Resources'].update(SpotPool={'Type': 'AWS::EC2::SpotFleet', 'Properties': {}})),
        ('no_managed_role_policy', lambda t: t['Resources']['WorkerRole']['Properties'].update(ManagedPolicyArns=['AdministratorAccess'])),
        ('store_parameter_group_bound', lambda t: t['Resources']['Store']['Properties'].pop('CacheParameterGroupName')),
        ('store_eviction_disabled', lambda t: t['Resources']['StoreParameters']['Properties']['Properties'].update({'maxmemory-policy': 'volatile-lru'})),
        ('store_role_group_attached', lambda t: t['Resources']['Store']['Properties'].pop('UserGroupIds')),
        ('no_extra_embedded_secret_file', lambda t: t['Resources']['BootFiles']['Metadata']['RelaisFiles'].update({'/etc/extra': {'content': 'RELAIS_SESSIONSTORE_KEY=literal', 'mode':'000600'}})),
        ('waf_blocks_excess', lambda t: t['Resources']['SignalWaf']['Properties']['Rules'][0].update(Action={'Count':{}})),
        ('no_default_valkey_user', lambda t: t['Resources'].update(DisabledDefaultUser={'Type':'AWS::ElastiCache::User','Properties':{'UserName':'default','AuthenticationMode':{'Type':'no-password-required'}}})),
        ('failed_create_cleans_store', lambda t: t['Resources']['Store'].update(DeletionPolicy='Retain')),
        ('fixed_addresses_reserved', lambda t: t['Resources'].pop('ControlAddressReservation')),
        ('interfaces_wait_for_reservations', lambda t: t['Resources']['Store'].pop('DependsOn')),
        ('hosts_wait_for_shared_metadata', lambda t: t['Resources']['RelayHost']['DependsOn'].remove('BootFiles')),
        ('boot_success_signal_required', lambda t: t['Resources']['RelayHost'].pop('CreationPolicy')),
        ('clock_probe_not_public', lambda t: t['Resources']['HostClockProbeIngress'].update(Properties={**{k: v for k, v in t['Resources']['HostClockProbeIngress']['Properties'].items() if k != 'SourceSecurityGroupId'}, 'CidrIp': '0.0.0.0/0'})),
        ('clock_probe_source_is_hosts', lambda t: t['Resources']['HostClockProbeIngress']['Properties'].update(SourceSecurityGroupId={'Ref': 'WorkerGroup'})),
        ('clock_probe_port', lambda t: t['Resources']['HostClockProbeEgress']['Properties'].update(FromPort=24892, ToPort=24892)),
        ('store_not_in_host_group', lambda t: t['Resources']['Store']['Properties']['SecurityGroupIds'].append({'Ref': 'HostGroup'})),
        ('every_host_in_host_group', lambda t: t['Resources']['WorkerRecoveryTemplate']['Properties']['LaunchTemplateData']['SecurityGroupIds'].remove({'Ref': 'HostGroup'})),
    ]
    mutations += [
        ('fixed_minimum', lambda t: t['Resources']['WorkerPool']['Properties'].update(MinSize='1')),
        ('fixed_maximum', lambda t: t['Resources']['WorkerPool']['Properties'].update(MaxSize='4')),
        ('no_scaling_policy', lambda t: t['Resources'].update(Scale={'Type':'AWS::AutoScaling::ScalingPolicy'})),
        ('no_scheduled_scaling', lambda t: t['Resources'].update(Scale={'Type':'AWS::AutoScaling::ScheduledAction'})),
        ('worker_launch_template', lambda t: t['Resources']['WorkerPool']['Properties']['LaunchTemplate'].update(LaunchTemplateId={'Ref':'OtherTemplate'})),
        ('worker_recovery_enabled', lambda t: t['Resources']['WorkerRecoveryTemplate']['Properties']['LaunchTemplateData']['MaintenanceOptions'].update(AutoRecovery='disabled')),
        ('worker_recovery_explicit', lambda t: t['Resources']['WorkerRecoveryTemplate']['Properties']['LaunchTemplateData'].pop('MaintenanceOptions')),
    ]
    for role in ('worker', 'control', 'signal', 'relay', 'relay-standby'):
        text = (ROOT / 'units' / ('relais-' + role + '.service')).read_text()
        bad = [text.replace('Restart=on-failure', 'Restart=always'),
               text.replace('RestartSec=5s', 'RestartSec=0'),
               text.replace('RestartPreventExitStatus=243 78\n', ''),
               text.replace('RestartPreventExitStatus=243 78', 'RestartPreventExitStatus=242 78'),
               text.replace('RestartPreventExitStatus=243 78', 'RestartPreventExitStatus=243'),
               text.replace('StartLimitIntervalSec=0', 'StartLimitIntervalSec=60'),
               text.replace('Restart=on-failure', 'Restart=no')]
        for changed in bad:
            try:
                check_restart(role, changed)
            except (AssertionError, KeyError):
                continue
            raise AssertionError('restart mutation escaped detection: ' + role)
    print('PASS: 35 unsafe service restart mutations refused')
    for token in ('allcommands','allkeys','%RW~*','~relais:*','+flushall'):
        mutations.append(('relay_rejects_' + token, lambda t, token=token: t['Resources']['RelayStoreUser']['Properties'].update(AccessString=t['Resources']['RelayStoreUser']['Properties']['AccessString']+' '+token)))
    for token in ('+@admin','+flushall +config'):
        mutations.append(('worker_rejects_' + token, lambda t, token=token: t['Resources']['WorkerStoreUser']['Properties'].update(AccessString=t['Resources']['WorkerStoreUser']['Properties']['AccessString']+' '+token)))
    for name, mutate in mutations:
        changed = copy.deepcopy(template)
        mutate(changed)
        try:
            check(changed)
        except (AssertionError, KeyError):
            continue
        raise AssertionError('policy mutation escaped detection: ' + name)
    install = template['Resources']['BootFiles']['Metadata']['RelaisFiles']['/opt/relais/boot/install.sh']['content']
    check_time_sync(install)
    sync = [('poll_8s', 'minpoll 3 maxpoll 3', 'minpoll 4 maxpoll 4'),
            ('tracking_log', 'log tracking\n', ''),
            ('log_directory', 'logdir /var/log/chrony\n', ''),
            ('stated_maxclockerror', 'maxclockerror 1\n', ''),
            ('leap_mode', 'leapsecmode system', 'leapsecmode slew'),
            ('no_leap_table', 'log tracking\n', 'log tracking\nleapsectz right/UTC\n'),
            ('platform_source_only', 'log tracking\n', 'log tracking\nsourcedir /etc/chrony.d\n'),
            ('restart_chronyd', '"$manager" restart chronyd.service\n', ''),
            ('restart_before_components', '"$manager" enable chronyd.service\n"$manager" restart chronyd.service\n', ''),
            ('one_chrony_file', 'CHRONY\nchmod', 'CHRONY\ncp "$root/etc/chrony.conf" "$root/etc/chrony.d/x.conf"\nchmod')]
    for name, old, new in sync:
        assert install.count(old) == 1, name
        changed = install.replace(old, new)
        if name == 'restart_before_components':
            changed = changed.replace('echo \'boot services started and ready\'', '"$manager" enable chronyd.service\n"$manager" restart chronyd.service')
        try:
            check_time_sync(changed)
        except (AssertionError, ValueError):
            continue
        raise AssertionError('time-sync mutation escaped detection: ' + name)
    print(f'PASS: {len(mutations)} unsafe template mutations and {len(sync)} time-sync mutations refused')


if __name__ == '__main__':
    template = load()
    check(template)
    regression_tests(template)
    print('PASS: both profiles, both architectures, SSM off/on, security and durability')
