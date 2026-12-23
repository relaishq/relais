#!/usr/bin/env bash
# Root-only, fail-closed initial boot. Services do not refresh credentials themselves.
set -euo pipefail
umask 077
root=${RELAIS_INSTALL_ROOT:-/}
boot="$root/opt/relais/boot"
config="$root/etc/relais/node.json"
# Public executable directories must remain traversable after systemd drops root.
install -d -m 0755 "$root/opt/relais" "$boot" "$root/opt/relais/bin"
# A single failure prevents any component from starting.
settings=()
while IFS= read -r value; do settings+=("$value"); done < <(python3 - "$config" <<'PY'
import json, sys
c = json.load(open(sys.argv[1]))
print(c['version']); print(c['architecture']); print(c['sha256'])
print(' '.join(c['components'])); print(c['ssm'])
print(c.get('workerURL', '')); print(c.get('workerSHA256', ''))
print(c.get('alerts', ''))
PY
)
"$boot/download.sh" "${settings[0]}" "${settings[1]}" "${settings[2]}" "$root/opt/relais/bin" "${settings[3]}" "${settings[5]}" "${settings[6]}"
# Operator relay isolation requires nft on both relay hosts. Bound the package
# transaction; any install or executable failure reaches user-data's failure signal.
if [[ ${settings[4]} == true && " ${settings[3]} " == *" relay "* ]]; then
  timeout --kill-after=10s 120s dnf install -y nftables
  nft --version
fi
python3 "$boot/prepare.py" "$config" "$root/run/relais"
"${RELAIS_TEST_SYSCTL:-sysctl}" -p "$root/etc/sysctl.d/60-relais-udp.conf"
manager=${RELAIS_TEST_SYSTEMCTL:-systemctl}
# Every host gets this exact time-sync file before any component starts. Only the
# platform time source (link-local, leap-smeared) is used: an 8 s poll gives about
# 15 tracking-log updates per 120 s; clock admission needs at least 10.
cat > "$root/etc/chrony.conf" <<'CHRONY'
server 169.254.169.123 prefer iburst minpoll 3 maxpoll 3
driftfile /var/lib/chrony/drift
makestep 1.0 3
rtcsync
maxclockerror 1
leapsecmode system
logdir /var/log/chrony
log tracking
CHRONY
chmod 0644 "$root/etc/chrony.conf"
"$manager" enable chronyd.service
"$manager" restart chronyd.service
if [[ ${settings[4]} == false ]]; then
  "$manager" disable --now amazon-ssm-agent.service
  "$manager" mask amazon-ssm-agent.service
else
  "$manager" enable --now amazon-ssm-agent.service
fi
for component in ${settings[3]}; do
  if [[ -z ${RELAIS_INSTALL_ROOT:-} ]]; then
    id "relais-$component" >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "relais-$component"
  fi
done
"$manager" daemon-reload
for component in ${settings[3]}; do
  "$manager" enable --now "relais-$component.service"
  if [[ $component == relay ]]; then "$manager" enable --now relais-relay-standby.service; fi
done
for component in ${settings[3]}; do
  "$manager" is-active --quiet "relais-$component.service"
  if [[ $component == relay ]]; then "$manager" is-active --quiet relais-relay-standby.service; fi
done
if [[ -n ${RELAIS_TEST_READY:-} ]]; then
  "$RELAIS_TEST_READY" readiness
else
  python3 "$boot/ready.py" "$config" "$root/etc/relais/node.env"
  if [[ " ${settings[3]} " == *" worker "* ]]; then
    python3 "$boot/worker_smoke.py" "$root/etc/relais/node.env"
  fi
fi
# The alert probe starts last, so its first sample sees a ready control. Only a
# control host's node.json turns it on, and only with default alarms on. Without
# it calls still work, so boot continues; the missing-signal alarm reports it.
if [[ ${settings[7]} == true ]] && ! "$manager" enable --now relais-alerts.timer; then
  echo 'relais-alerts: timer did not start; boot continues' >&2
fi
echo 'boot services started and ready'
