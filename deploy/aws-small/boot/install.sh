#!/usr/bin/env bash
# Root-only first boot of one host. Every step ends the boot on a failure, and no
# Relais service starts before the packages, the release and the settings are there.
set -euo pipefail
boot=/opt/relais/boot
settings=$(python3 -c '
import json
node = json.load(open("/etc/relais/node.json"))
print(*(node[k] for k in ("role", "version", "architecture", "sha256", "address", "certificate")))')
read -r role version architecture digest address certificate <<<"$settings"

case $role in
  ingress)
    packages=(polkit valkey)
    users=(relais-control relais-signal relais-activation relais-host relais-store)
    units=(relais-store.service relais-activation.service relais-signal.service) ;;
  media)
    packages=(polkit)
    users=(relais relais-worker relais-idle-host)
    # This unit starts the others when the store asks for them.
    units=(relais-idle-host.service) ;;
  *) echo "unknown role $role" >&2; exit 2 ;;
esac
timeout --kill-after=10s 300s dnf install -y "${packages[@]}"
"$boot/download.sh" "$version" "$architecture" "$digest" /usr/local/bin 'control relay signal worker'
"$boot/check-release.sh" /usr/local/bin "$certificate"

for user in "${users[@]}"; do
  id "$user" >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$user"
done
if [[ $role == ingress ]]; then
  # The directory of the activation socket belongs to this group.
  groupadd --system --force relais-wake
fi
python3 "$boot/prepare.py"

# The host role permits no sessions, so this agent would only hold credentials.
systemctl disable --now amazon-ssm-agent.service
systemctl mask amazon-ssm-agent.service
# A program could ask for a login manager of its own user. That manager runs outside
# the unit, and so without the unit's block of the instance metadata service.
systemctl mask user@.service
if [[ $role == media ]]; then sysctl -p /etc/sysctl.d/60-relais-udp.conf; fi
systemctl daemon-reload
systemctl restart polkit.service
systemctl enable --now "${units[@]}"

if [[ $role == ingress ]]; then
  # Activation opens its socket after it opened the store with its own user. The
  # certificate comes later: it needs your DNS record.
  timeout 60 bash -c "until [[ -S /run/relais-wake/activate.sock ]] && (exec 3<>/dev/tcp/$address/443) 2>/dev/null; do sleep 1; done"
fi
# The media host does not wait for the store: the ingress host does not exist yet.
for unit in "${units[@]}"; do systemctl is-active "$unit"; done
