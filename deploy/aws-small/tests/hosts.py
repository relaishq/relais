#!/usr/bin/env python3
"""Write what CloudFormation would give the two hosts, for rehearsal.sh.

usage: hosts.py OUT VERSION SHA256 LINGER_SECONDS WORKER_SHA256

Everything comes from the resolved template. Only the values named below differ from
a real stack: one Linux machine has no Elastic IP and no DNS name, and the
rehearsal cannot wait for the real quiet interval, linger time and alert limits.
Only the media host permits sessions, so the two boots show both choices.
"""
import json
from pathlib import Path
import sys

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT.parent / 'aws/tests'))
from template import load, resolve  # noqa: E402

out, version, digest, linger, worker = Path(sys.argv[1]), *sys.argv[2:]
resources = resolve(
    load(ROOT / 'small.yaml'), architecture='x86_64', ReleaseVersion=version, ArchiveSHA256=digest,
    WorkerArtifactURL='https://127.0.0.1:18443/relais-worker', WorkerArtifactSHA256=worker, WorkerSecretArn='WorkerSecret',
    AlertTopicArn='rehearsal-topic')
ingress, media = resources['IngressHost'], resources['MediaHost']
certificate = '-advertise-ips=10.42.0.10 -cert-out=/var/lib/relais-signal/signal.pem'
ingress['Metadata'].update(certificate=certificate, quietInterval='5s', notReadySeconds=5, unusedSeconds=25)
media['Metadata'].update(certificate=certificate, publicAddress=media['Metadata']['media'], linger=linger + 's', ssm='true')
timer = resources['BootFiles']['Metadata']['ingress']['/etc/systemd/system/relais-alerts.timer']
assert 'OnCalendar=minutely' in timer['content']
timer['content'] = timer['content'].replace('minutely', '*:*:0/2')
out.mkdir(parents=True)
for name in ('BootFiles', 'IngressHost', 'MediaHost'):
    (out / (name + '.json')).write_text(json.dumps(resources[name]['Metadata']))
for name, resource in (('IngressHost', ingress), ('MediaHost', media)):
    (out / (name + '.sh')).write_text(resource['Properties']['UserData'])
