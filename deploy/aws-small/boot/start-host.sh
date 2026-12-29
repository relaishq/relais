#!/usr/bin/env bash
# relais-host@media.service runs this about every 5 s while a call wants the media
# host. A start of a running host succeeds. A host that is still stopping refuses
# it, and the next run asks again.
set -euo pipefail
[[ $1 == media ]]
exec aws ec2 start-instances --instance-ids "$RELAIS_MEDIA_INSTANCE" --region "$AWS_REGION" --output text
