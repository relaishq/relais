#!/usr/bin/env bash
# Boot both hosts of small.yaml on one disposable Linux host with the real systemd.
# The user data, files and units come out of the resolved template. Fake aws, dnf
# and cfn-signal commands stand in for the cloud, and local units for the start and
# the poweroff of the media host.
#
# usage: rehearsal.sh ARCHIVE PYTHON
# ARCHIVE is relais_VERSION_linux_amd64.tar.gz beside its unpacked directory, as
# scripts/ci/build-rehearsal-archive.sh leaves it. PYTHON has PyYAML. Needs polkit,
# valkey-server and passwordless sudo. It leaves its users, units and files there.
set -euo pipefail
cd "$(dirname "$0")/../../.."
archive=$(realpath "$1") python=$2
load="${archive%.tar.gz}/relais-load"
version=$(basename "$archive"); version=${version#relais_}; version=${version%_linux_amd64.tar.gz}
. scripts/ci/idle_stop_rounds.sh
work=$(mktemp -d)
cloud=/var/lib/relais-rehearsal
linger=12
wake='relais:small:control:{control}:wake'
members=(relais-relay@a relais-relay@b relais-relay-stop@default relais-worker@w1 relais-worker@w2)

# One machine has the addresses of both hosts.
for address in 10.42.0.10 10.42.0.20; do sudo ip address add "$address/32" dev lo; done
digest=$(sha256sum "$archive")
"$python" deploy/aws-small/tests/hosts.py "$work/stack" "$version" "${digest%% *}" "$linger"
sudo install -d -m 0755 "$cloud" /opt/aws/bin
sudo cp -r "$work/stack" "$cloud/"
token=$work/token
openssl rand -hex 32 >"$token"
sudo install -m 0600 "$token" "$cloud/SignalToken"
openssl rand -hex 32 | sudo install -m 0600 /dev/stdin "$cloud/MediaSecret"
sudo install -m 0666 /dev/null "$cloud/aws.log"

unit() { sudo tee "/etc/systemd/system/$1" >/dev/null; }
command_file() { sudo rm -f "$1"; sudo tee "$1" >/dev/null; sudo chmod 0755 "$1"; }
# The start of an instance answers like the cloud: a host that runs is no error,
# and a host that is still stopping cannot start.
command_file /usr/local/bin/aws <<-'EOF'
	#!/bin/bash
	set -euo pipefail
	cloud=/var/lib/relais-rehearsal
	echo "$(id -un) $*" >>"$cloud/aws.log"
	case "$*" in
	  "cloudformation describe-stack-resource --stack-name relais-offline --logical-resource-id "*" --region us-east-1 --query StackResourceDetail.Metadata --output text")
	    cat "$cloud/stack/$6.json" ;;
	  "secretsmanager get-secret-value --secret-id "*" --region us-east-1 --query SecretString --output text")
	    cat "$cloud/$4" ;;
	  "ec2 start-instances --instance-ids MediaHost --region us-east-1 --output text")
	    [ "$(systemctl show --property=ActiveState --value relais-poweroff.service)" = inactive ]
	    if systemctl is-active --quiet relais-idle-host.service; then exit 0; fi
	    exec systemctl start --no-block --no-ask-password media-boot.service ;;
	  *) echo "unexpected cloud request: $*" >&2; exit 2 ;;
	esac
EOF
command_file /opt/aws/bin/cfn-signal <<-'EOF'
	#!/bin/bash
	echo "$*" >>/var/lib/relais-rehearsal/signals.log
EOF
command_file /usr/local/bin/dnf <<-'EOF'
	#!/bin/bash
	echo "$*" >>/var/lib/relais-rehearsal/dnf.log
EOF
# The distribution's agent, which the first boot must turn off.
sudo tee /usr/lib/systemd/system/amazon-ssm-agent.service >/dev/null <<-'EOF'
	[Service]
	ExecStart=/usr/bin/sleep infinity
	[Install]
	WantedBy=multi-user.target
EOF
unit media-boot.service <<-EOF
	[Service]
	Type=oneshot
	ExecStart=/usr/bin/sleep 14
	ExecStart=/usr/bin/systemctl start relais-idle-host.service
EOF
# Like a real poweroff, the request returns before the shutdown begins. The
# shutdown takes the poweroff unit's state with it, as a reboot does.
sudo mkdir -p /etc/systemd/system/relais-poweroff.service.d
unit relais-poweroff.service.d/rehearsal.conf <<-EOF
	[Service]
	ExecStart=
	ExecStart=/usr/bin/systemctl start --no-block media-off.service
EOF
unit media-off.service <<-EOF
	[Service]
	Type=oneshot
	ExecStart=/usr/bin/sleep 4
	ExecStart=/usr/bin/systemctl stop relais-idle-host.service ${members[*]}
	ExecStart=/usr/bin/systemctl stop relais-poweroff.service
EOF
# This rule belongs to the fake aws command above, not to the template.
sudo tee /etc/polkit-1/rules.d/relais-rehearsal.rules >/dev/null <<-'EOF'
	polkit.addRule(function(action, subject) {
	    if (action.id == "org.freedesktop.systemd1.manage-units" && subject.user == "relais-host" &&
	        action.lookup("verb") == "start" && action.lookup("unit") == "media-boot.service") {
	        return polkit.Result.YES;
	    }
	});
EOF
sudo systemctl daemon-reload
sudo systemctl start amazon-ssm-agent.service

python3 -m http.server --bind 127.0.0.1 --directory "$(dirname "$archive")" 18480 >/dev/null 2>&1 &
archive_server=$!
trap 'kill "$archive_server" 2>/dev/null || true' EXIT
timeout 10 bash -c 'until curl -sfI http://127.0.0.1:18480/ >/dev/null; do sleep 0.2; done'
# boot runs the user data of host $1, as cloud-init does on the first boot only.
boot() {
	sudo env RELAIS_TEST_ARCHIVE_URL="http://127.0.0.1:18480/$(basename "$archive")" bash "$cloud/stack/$1.sh"
}
signaled() { [ "$(sudo tail -n 1 "$cloud/signals.log")" = "-e $1 --stack relais-offline --resource $2 --region us-east-1" ]; }
active() { systemctl list-units --all --plain --no-legend --state=active,activating "$@"; }

# A release that lacks a flag of the units starts nothing and fails the stack. The
# media host boots first, so it refuses also what only the ingress host uses.
sudo cp "$cloud/stack/MediaHost.json" "$work/media.json"
sudo sed -i 's/-advertise-ips=/-no-such-flag=/' "$cloud/stack/MediaHost.json"
if boot MediaHost; then fail "a release without a needed flag was accepted"; fi
signaled 1 MediaHost || fail "the stack did not see the refused release"
[ -z "$(active 'relais-*')" ] || fail "a refused release started a service"
[ ! -e /etc/relais/idle-host.conf ] || fail "a refused release got its settings"
sudo cp "$work/media.json" "$cloud/stack/MediaHost.json"

# The media host boots first. There is no store yet, so it must stay on.
boot MediaHost || fail "the media host did not boot"
signaled 0 MediaHost || fail "the media host did not signal"
[ "$(systemctl is-enabled amazon-ssm-agent.service || true)" = masked ] || fail "the agent is not masked"
sudo systemctl unmask amazon-ssm-agent.service
# A program gets no login manager, which would run outside its unit.
sudo -u relais-worker loginctl enable-linger || true
sleep 2
[ "$(systemctl is-active "user@$(id -u relais-worker).service" || true)" = inactive ] || fail "a program started a login manager"
sleep $((linger + 8))
[ "$(running relais-idle-host relais-poweroff)" = 'relais-idle-host active' ] || fail "the media host is not on without a store"
[ -z "$(active "${members[@]/%/.service}")" ] || fail "a member started without a store"

boot IngressHost || fail "the ingress host did not boot"
signaled 0 IngressHost || fail "the ingress host did not signal"
[ "$(sudo sort -u "$cloud/dnf.log")" = "$(printf 'install -y polkit\ninstall -y polkit valkey')" ] || fail "unexpected packages"
# A successful read shows that nobody calls.
deadline=$((SECONDS + 60))
while [ -n "$(running relais-idle-host relais-poweroff)" ]; do
	[ "$SECONDS" -lt "$deadline" ] || fail "the media host is still on after its first boot"
	sleep 0.5
done

# A later boot starts what the first boot enabled. Here media-boot.service does it.
for name in relais-store relais-activation relais-signal relais-idle-host; do
	[ "$(systemctl is-enabled "$name")" = enabled ] || fail "$name does not start at boot"
done

# From here a boot has only the disk: no archive, no packages, no user data.
kill "$archive_server"
command_file /usr/local/bin/dnf <<<'#!/bin/false'
first_boots=$(wc -l <"$cloud/aws.log")
started=$(date '+%Y-%m-%d %H:%M:%S')

# setting reads key $2 of settings file $1.
setting() { sudo sed -n "s/^$2=//p" "/etc/relais/$1"; }
password=$(setting control.conf RELAIS_REDIS_PASSWORD)
store() { REDISCLI_AUTH=$password valkey-cli -h 10.42.0.10 -p 24720 --user control "$@"; }
# shellcheck disable=SC2034 # idle_stop_rounds.sh reads it. The client logs in first.
store_cost=2
call() {
	sudo "$load" check -signaling https://10.42.0.10/calls -bearer-token-file "$token" \
		-signaling-cert /var/lib/relais-signal/signal.pem -expect echo
}
round 1 off
round 2 off

if sudo tail -n "+$((first_boots + 1))" "$cloud/aws.log" | grep -vx 'relais-host ec2 start-instances .*'; then
	fail "a later boot or a call used the cloud for more than the start"
fi
if sudo head -n "$first_boots" "$cloud/aws.log" | grep -v '^root '; then fail "a service used the cloud during the first boots"; fi
if answer=$(valkey-cli -h 10.42.0.10 -p 24720 ping 2>&1) && [ "$answer" = PONG ]; then fail "the store answers without a user"; fi
[ -z "$(sudo find /etc/relais -type f ! -perm 0600)" ] || fail "a settings file is readable for other users"

# Only the start program may reach the instance metadata service.
for name in relais-store relais-activation relais-signal relais-control@x relais-idle-host relais-poweroff "${members[@]}"; do
	[ "$(systemctl show --property=IPAddressDeny --value "$name")" = 169.254.169.254/32 ] || fail "$name reaches the metadata service"
done
[ -z "$(systemctl show --property=IPAddressDeny --value relais-host@media)" ] || fail "the start program cannot reach the metadata service"

# Activation may start control and the media host, and nothing else.
for refused in 'start relais-host@other.service' 'start relais-worker@w1.service' 'start relais-poweroff.service' 'stop relais-signal.service' 'restart relais-store.service'; do
	read -r verb name <<<"$refused"
	if answer=$(sudo -u relais-activation systemctl "$verb" --no-ask-password "$name" 2>&1); then fail "activation may $refused"; fi
	grep -qiE 'authentication required|access denied' <<<"$answer" || fail "$refused failed for another reason: $answer"
done

sudo journalctl --sync
journal=$(sudo journalctl --unit=relais-poweroff.service --output=cat)
[ "$(grep -cF 'relais-poweroff.service: Deactivated successfully.' <<<"$journal")" = 3 ] || fail "want three poweroffs"
journal=$(sudo journalctl --unit='relais-*' --unit='media-*' --output=cat)
for secret in "$(<"$token")" "$(sudo cat "$cloud/MediaSecret")" "$password"; do
	if grep -qF "$secret" <<<"$journal"; then fail "a secret is in the journal"; fi
done
journal=$(sudo journalctl --unit='relais-*' --unit='media-*' --output=cat --since "$started")
if grep -E 'Main process exited|Failed with result' <<<"$journal"; then fail "a program did not exit cleanly"; fi
echo "PASS: refused release, two first boots, two cold calls, three poweroffs"
