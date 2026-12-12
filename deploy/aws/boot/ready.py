#!/usr/bin/env python3
"""Check local components at boot or verify the deployed store as the operator."""
import json
from pathlib import Path
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.request


def describe(region, service, operation, *args):
    output = subprocess.check_output(
        ['aws', service, operation, '--region', region, '--output', 'json',
         '--no-cli-pager', '--no-cli-auto-prompt', *args],
        stdin=subprocess.DEVNULL, stderr=subprocess.PIPE, timeout=30)
    return json.loads(output)


def check_store_policy(stack, region):
    store = describe(region, 'cloudformation', 'describe-stack-resource',
                     '--stack-name', stack, '--logical-resource-id', 'Store')['StackResourceDetail']
    if store['ResourceType'] != 'AWS::ElastiCache::ReplicationGroup':
        raise RuntimeError('unexpected Store resource')
    group_id = store['PhysicalResourceId']
    group, = describe(region, 'elasticache', 'describe-replication-groups',
                      '--replication-group-id', group_id)['ReplicationGroups']
    members = group['MemberClusters']
    if group['ReplicationGroupId'] != group_id or len(members) != 2 or len(set(members)) != 2:
        raise RuntimeError('incomplete store membership')

    applied_groups = set()
    for member in members:
        cluster, = describe(region, 'elasticache', 'describe-cache-clusters',
                            '--cache-cluster-id', member)['CacheClusters']
        if cluster['CacheClusterId'] != member or cluster['ReplicationGroupId'] != group_id:
            raise RuntimeError('unexpected store member')
        applied = cluster['CacheParameterGroup']
        if applied['ParameterApplyStatus'] != 'in-sync' or applied.get('CacheNodeIdsToReboot'):
            raise RuntimeError('store parameters pending')
        applied_groups.add(applied['CacheParameterGroupName'])

    for name in applied_groups:
        parameters = describe(region, 'elasticache', 'describe-cache-parameters',
                              '--cache-parameter-group-name', name)['Parameters']
        values = [p['ParameterValue'] for p in parameters if p['ParameterName'] == 'maxmemory-policy']
        if values != ['noeviction']:
            raise RuntimeError('store requires maxmemory-policy=noeviction')


def component_ready(role, url):
    try:
        response = urllib.request.urlopen(url, timeout=2, context=ssl._create_unverified_context())
    except urllib.error.HTTPError as error:
        response = error
    with response:
        if role == 'signal':
            states = {200: ('serving', 'intentionally_idle', 'relay_redundancy_missing'),
                      503: ('control_unavailable', 'cannot_activate')}.get(response.status, ())
            if not states:
                return False
            data = json.load(response)
            return isinstance(data, dict) and data.get('state') in states
        if not 200 <= response.status < 300:
            return False
        data = json.load(response)
        return role != 'control' or data.get('ready') is True


def ready(config_path, env_path, timeout=180):
    components = json.loads(Path(config_path).read_text())['components']
    settings = dict(line.split('=', 1) for line in Path(env_path).read_text().splitlines() if line and not line.startswith('#'))
    ports = {'relay': ('RELAY_HTTP_PORT', 24700), 'worker': ('WORKER_HTTP_PORT', 24701),
             'control': ('CONTROL_HTTP_PORT', 24710), 'signal': ('SIGNAL_PORT', 24743)}
    deadline = time.monotonic() + timeout
    for role in components:
        address = settings['RELAY_PRIVATE' if role == 'relay' else 'CONTROL_PRIVATE' if role == 'control' else 'NODE_PRIVATE']
        key, default = ports[role]
        path = '/health' if role == 'signal' else '/status'
        url = ('https' if role == 'signal' else 'http') + '://' + address + ':' + settings.get(key, str(default)) + path
        while time.monotonic() < deadline:
            try:
                if component_ready(role, url):
                    break
            except (OSError, ValueError):
                pass
            time.sleep(0.2)
        else:
            raise RuntimeError('component readiness failed: ' + role)


if __name__ == '__main__':
    if sys.argv[1:2] == ['--store-policy']:
        try:
            stack, region = sys.argv[2:]
            check_store_policy(stack, region)
        except RuntimeError as exc:
            sys.exit(str(exc))
        except (KeyError, OSError, TypeError, ValueError, subprocess.SubprocessError):
            sys.exit('store policy check failed: could not verify applied maxmemory-policy=noeviction')
        print('store maxmemory-policy=noeviction verified')
        sys.exit(0)
    try:
        ready(sys.argv[1], sys.argv[2])
    except Exception:
        print('component readiness failed; boot refused', file=sys.stderr)
        sys.exit(1)
    print('local components ready')
