#!/bin/bash
# The first boot only. CloudFormation substitutes the three names below. A later
# boot runs no part of this: systemd starts the enabled units from the disk.
set -euo pipefail
# shellcheck disable=SC2016 # CloudFormation placeholders, substituted before execution.
stack='${AWS::StackName}'
# shellcheck disable=SC2016
region='${AWS::Region}'
resource='HOST_RESOURCE'
finish() {
  outcome=$?
  trap - EXIT
  /opt/aws/bin/cfn-signal -e "$outcome" --stack "$stack" --resource "$resource" --region "$region"
  exit "$outcome"
}
trap finish EXIT
install -d -m 0700 /etc/relais
metadata() {
  aws cloudformation describe-stack-resource --stack-name "$stack" --logical-resource-id "$1" \
    --region "$region" --query StackResourceDetail.Metadata --output text
}
(umask 077; metadata "$resource" >/etc/relais/node.json; metadata BootFiles >/etc/relais/files.json)
python3 - <<'PY'
import json
from pathlib import Path
role = json.loads(Path('/etc/relais/node.json').read_text())['role']
files = json.loads(Path('/etc/relais/files.json').read_text())
for group in ('common', role):
    for name, entry in files[group].items():
        path = Path(name)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(entry['content'])
        path.chmod(int(entry['mode'], 8))
PY
/opt/relais/boot/install.sh
