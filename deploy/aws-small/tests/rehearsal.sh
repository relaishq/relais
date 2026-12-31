#!/usr/bin/env bash
# Boot both hosts of small.yaml on one disposable Linux host with the real systemd.
# The user data, files and units come out of the resolved template. Fake aws, dnf
# and cfn-signal commands stand in for the cloud, and local units for the start and
# the poweroff of the media host.
#
# usage: rehearsal.sh ARCHIVE PYTHON SIGNAL_TEST
# ARCHIVE is relais_VERSION_linux_amd64.tar.gz beside its unpacked directory, as
# scripts/ci/build-rehearsal-archive.sh leaves it. PYTHON has PyYAML. SIGNAL_TEST is
# the test program of cmd/relais-signal. Needs polkit, valkey-server and passwordless
# sudo. It leaves its users, units and files there.
set -euo pipefail
cd "$(dirname "$0")/../../.."
archive=$(realpath "$1") python=$2 signal_test=$(realpath "$3")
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
# The owner's worker: the release's program with other bytes, so with its own digest.
mkdir "$work/artifacts"
{ cat "${archive%.tar.gz}/relais-worker"; echo custom; } >"$work/artifacts/relais-worker"
worker_digest=$(sha256sum "$work/artifacts/relais-worker")
"$python" deploy/aws-small/tests/hosts.py "$work/stack" "$version" "${digest%% *}" "$linger" "${worker_digest%% *}"
turn=127.0.0.1
"$python" deploy/aws-small/tests/hosts.py "$work/carrier" "$version" "${digest%% *}" "$linger" "${worker_digest%% *}" "$turn"
sudo install -d -m 0755 "$cloud" /opt/aws/bin
sudo cp -r "$work/stack" "$cloud/"
token=$work/token
openssl rand -hex 32 >"$token"
sudo install -m 0600 "$token" "$cloud/SignalToken"
openssl rand -hex 32 | sudo install -m 0600 /dev/stdin "$cloud/MediaSecret"
model_key=$(openssl rand -hex 32)
echo "{\"RELAIS_MODEL_API_KEY\": \"$model_key\", \"RELAIS_MODEL_ENDPOINT\": \"https://model.example\"}" |
	sudo install -m 0600 /dev/stdin "$cloud/WorkerSecret"
turn_secret=local-turn # of the TURN server in SIGNAL_TEST
echo "{\"RELAIS_TURN_SHARED_SECRET\": \"$turn_secret\"}" | sudo install -m 0600 /dev/stdin "$cloud/CarrierSecret"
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
	  "sns publish --topic-arn rehearsal-topic --region us-east-1 --subject "*) ;;
	  "ec2 start-instances --instance-ids MediaHost --region us-east-1 --output text")
	    if [ -e "$cloud/no-start" ]; then exit 255; fi
	    [ "$(systemctl show --property=ActiveState --value relais-poweroff.service)" = inactive ]
	    if [ -e "$cloud/on" ]; then exit 0; fi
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
	ExecStart=/usr/bin/touch $cloud/on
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
	ExecStart=/usr/bin/rm $cloud/on
EOF
# The next two belong to the fake aws command above, not to the template.
sudo mkdir -p /etc/systemd/system/relais-alerts.service.d
unit relais-alerts.service.d/rehearsal.conf <<-EOF
	[Unit]
	StartLimitIntervalSec=0
	[Service]
	ReadWritePaths=$cloud
EOF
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

# The owner's worker needs HTTPS.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=rehearsal -addext subjectAltName=IP:127.0.0.1 \
	-keyout "$work/key.pem" -out "$work/cert.pem" 2>/dev/null
# serve offers the archive and the owner's worker until stop_serving.
serve() {
	python3 -m http.server --bind 127.0.0.1 --directory "$(dirname "$archive")" 18480 >/dev/null 2>&1 &
	archive_server=$!
	python3 -c '
import functools, http.server, ssl, sys
certificate, key, directory = sys.argv[1:]
server = http.server.HTTPServer(("127.0.0.1", 18443), functools.partial(http.server.SimpleHTTPRequestHandler, directory=directory))
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(certificate, key)
server.socket = context.wrap_socket(server.socket, server_side=True)
server.serve_forever()' "$work/cert.pem" "$work/key.pem" "$work/artifacts" 2>/dev/null &
	worker_server=$!
	timeout 10 bash -c 'until curl -sfI http://127.0.0.1:18480/ >/dev/null; do sleep 0.2; done'
	# shellcheck disable=SC2016 # The inner shell expands it.
	timeout 10 bash -c 'until curl -sfI --cacert "$1" https://127.0.0.1:18443/ >/dev/null; do sleep 0.2; done' _ "$work/cert.pem"
}
stop_serving() { kill "$archive_server" "$worker_server" 2>/dev/null || true; }
trap stop_serving EXIT
serve
# boot runs the user data of host $1, as cloud-init does on the first boot only.
boot() {
	sudo env RELAIS_TEST_ARCHIVE_URL="http://127.0.0.1:18480/$(basename "$archive")" CURL_CA_BUNDLE="$work/cert.pem" \
		bash "$cloud/stack/$1.sh"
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
sudo touch "$cloud/on"
boot MediaHost || fail "the media host did not boot"
signaled 0 MediaHost || fail "the media host did not signal"
[ "$(systemctl is-enabled amazon-ssm-agent.service || true)" = enabled ] || fail "the agent is off although sessions are on"
[ "$(sha256sum </usr/local/bin/relais-worker)" = "${worker_digest%% *}  -" ] || fail "the owner's worker is not installed"
# A program gets no login manager, which would run outside its unit.
sudo -u relais-worker loginctl enable-linger || true
sleep 2
[ "$(systemctl is-active "user@$(id -u relais-worker).service" || true)" = inactive ] || fail "a program started a login manager"
sleep $((linger + 8))
[ "$(running relais-idle-host relais-poweroff)" = 'relais-idle-host active' ] || fail "the media host is not on without a store"
[ -z "$(active "${members[@]/%/.service}")" ] || fail "a member started without a store"

boot IngressHost || fail "the ingress host did not boot"
signaled 0 IngressHost || fail "the ingress host did not signal"
[ "$(systemctl is-enabled amazon-ssm-agent.service || true)" = masked ] || fail "the agent is not masked"
[ "$(systemctl is-active amazon-ssm-agent.service || true)" = inactive ] || fail "the masked agent still runs"
# One machine has one /usr/local/bin. The ingress host has just put the release's
# worker there, so put back the one of the media host.
sudo install -m 0755 "$work/artifacts/relais-worker" /usr/local/bin/relais-worker
[ "$(systemctl is-active relais-alerts.timer || true)" = active ] || fail "the alerts do not run"
# The alerts read the store. Each round below checks that a stopped deployment
# leaves it alone, so the alerts run again only after the rounds.
sudo systemctl stop relais-alerts.timer
[ "$(sudo sort -u "$cloud/dnf.log")" = "$(printf 'install -y polkit\ninstall -y polkit valkey')" ] || fail "unexpected packages"
# A successful read shows that nobody calls.
deadline=$((SECONDS + 60))
while [ -n "$(running relais-idle-host relais-poweroff)" ]; do
	[ "$SECONDS" -lt "$deadline" ] || fail "the media host is still on after its first boot"
	sleep 0.5
done

# A later boot starts what the first boot enabled. Here media-boot.service does it.
for name in relais-store relais-activation relais-signal relais-idle-host relais-alerts.timer; do
	[ "$(systemctl is-enabled "$name")" = enabled ] || fail "$name does not start at boot"
done

# From here a boot has only the disk: no archive, no packages, no user data.
stop_serving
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
[ "$(sudo grep -rlE "$model_key" /etc/relais | sort | xargs)" = '/etc/relais/workers/w1.conf /etc/relais/workers/w2.conf' ] ||
	fail "the model key is not only in the settings of the workers"
[ "$(sudo grep -lx "RELAIS_MODEL_API_KEY=$model_key" /etc/relais/workers/w1.conf /etc/relais/workers/w2.conf | wc -l)" = 2 ] ||
	fail "a worker does not get the model key under its name"

# Only the start program and the alerts may reach the instance metadata service.
for name in relais-store relais-activation relais-signal relais-control@x relais-idle-host relais-poweroff "${members[@]}"; do
	[ "$(systemctl show --property=IPAddressDeny --value "$name")" = 169.254.169.254/32 ] || fail "$name reaches the metadata service"
done
for name in relais-host@media relais-alerts; do
	[ -z "$(systemctl show --property=IPAddressDeny --value "$name")" ] || fail "$name cannot reach the metadata service"
done

# may_not requires that polkit refuses user $1 the verb $2 on unit $3.
may_not() {
	local answer
	if answer=$(sudo -u "$1" systemctl "$2" --no-ask-password "$3" 2>&1); then fail "$1 may $2 $3"; fi
	grep -qiE 'authentication required|access denied' <<<"$answer" || fail "$1: $2 $3 failed for another reason: $answer"
}
# Activation may start control and the media host, and nothing else.
for refused in 'start relais-host@other.service' 'start relais-worker@w1.service' 'start relais-poweroff.service' 'stop relais-signal.service' 'restart relais-store.service'; do
	read -r verb name <<<"$refused"
	may_not relais-activation "$verb" "$name"
done

sudo journalctl --sync
journal=$(sudo journalctl --unit=relais-poweroff.service --output=cat)
[ "$(grep -cF 'relais-poweroff.service: Deactivated successfully.' <<<"$journal")" = 3 ] || fail "want three poweroffs"
journal=$(sudo journalctl --unit='relais-*' --unit='media-*' --output=cat)
for secret in "$(<"$token")" "$(sudo cat "$cloud/MediaSecret")" "$password" "$model_key"; do
	if grep -qF "$secret" <<<"$journal"; then fail "a secret is in the journal"; fi
done
journal=$(sudo journalctl --unit='relais-*' --unit='media-*' --output=cat --since "$started")
if grep -E 'Main process exited|Failed with result' <<<"$journal"; then fail "a program did not exit cleanly"; fi

# The alerts, with short limits. A host that is off does not answer at all.
unreachable=(INPUT --destination 10.42.0.20 --jump DROP)
# shellcheck disable=SC2016 # The inner shell expands it.
timeout 30 bash -c 'while [ -e "$1/on" ]; do sleep 0.2; done' _ "$cloud" || fail "the last poweroff did not end"
sudo iptables --wait --insert "${unreachable[@]}"
sudo mkdir -p /etc/systemd/system/media-boot.service.d /etc/systemd/system/media-off.service.d
unit media-boot.service.d/reachable.conf <<-EOF
	[Service]
	ExecStartPost=/usr/sbin/iptables --wait --delete ${unreachable[*]}
EOF
unit media-off.service.d/unreachable.conf <<-EOF
	[Service]
	ExecStartPost=/usr/sbin/iptables --wait --insert ${unreachable[*]}
EOF
sudo touch "$cloud/no-start"
sudo systemctl daemon-reload
sudo systemctl start relais-alerts.timer
messages() { sudo sed -n '/^relais-alerts /,/^https:/p' "$cloud/aws.log"; }
# message waits up to $2 seconds for the message $1 with the numbers $3.
message() {
	local deadline=$((SECONDS + $2))
	until messages | grep -A 1 -e "--subject Relais: $1 --message $1: " | grep -qE "^seconds=[0-9]+ $3\$"; do
		[ "$SECONDS" -lt "$deadline" ] || fail "no message in $2 s: $1; got: $(messages)"
		sleep 0.5
	done
}
# The cloud refuses every start, so a call waits for a host that does not come.
if call; then fail "a call connected without a media host"; fi
message 'media-host-not-ready started' 30 'relay=none workers=0/2 calls=0'
sudo rm "$cloud/no-start"
# Both workers must run with the owner's flags. They stop soon after the call.
deadline=$((SECONDS + 60))
(for name in w1 w2; do
	until pgrep -f "^/usr/local/bin/relais-worker -name=$name .*-agent=echo -agent-split-checkpoints\$"; do
		[ "$SECONDS" -lt "$deadline" ] || exit 1
		sleep 0.2
	done
done) &
flags=$!
until call; do [ "$SECONDS" -lt "$deadline" ] || fail "no call after the media host started"; done
# Nothing powers the media host off from here on.
sudo systemctl stop relais-idle-host.service
[ "$(systemctl is-active relais-poweroff.service || true)" = inactive ] || fail "the media host was already stopping"
wait "$flags" || fail "a worker lacks its flags"
message 'media-host-not-ready ended' 20 'relay=[a-z]+ workers=[0-2]/2 calls=[01]'
message 'media-host-unused started' 60 'relay=[a-z]+ workers=[0-2]/2 calls=0'
sudo systemctl start relais-idle-host.service
message 'media-host-unused ended' 90 'relay=none workers=0/2 calls=0'
[ "$(messages | grep -c '^relais-alerts ')" = 4 ] || fail "want four messages; got: $(messages)"
if messages | grep -F 10.42.; then fail "a message has an address"; fi
sudo journalctl --sync
journal=$(sudo journalctl --unit=relais-alerts.service --output=cat)
if grep -E 'relais-alerts: |Failed with result' <<<"$journal"; then fail "a run of the alerts failed"; fi

# wait_off waits for the last step of media-off.service.
wait_off() {
	# shellcheck disable=SC2016 # The inner shell expands it.
	timeout 60 bash -c 'until sudo iptables --wait --check "$@" 2>/dev/null; do sleep 0.5; done' _ "${unreachable[@]}" ||
		fail "the media host is still on"
}
# A new deployment with the cold carrier: the first boots again, with the disks of new hosts.
wait_off
sudo systemctl stop relais-alerts.timer relais-signal.service relais-activation.service relais-store.service
sudo rm -rf /etc/relais /var/lib/relais-store /var/lib/relais-relay /var/lib/relais-signal /var/lib/relais-alerts
sudo systemctl unmask amazon-ssm-agent.service
command_file /usr/local/bin/dnf <<<'#!/bin/true'
sudo cp "$work"/carrier/* "$cloud/stack/"
serve
sudo touch "$cloud/on"
sudo iptables --wait --delete "${unreachable[@]}"
boot MediaHost || fail "the media host did not boot with the carrier"
boot IngressHost || fail "the ingress host did not boot with the carrier"
stop_serving
sudo systemctl stop relais-alerts.timer
[ "$(sha256sum </usr/local/bin/relais-worker)" = "${worker_digest%% *}  -" ] || fail "the function worker is not the owner's program"
[ -z "$(sudo find /etc/relais -type f ! -perm 0600)" ] || fail "a settings file is readable for other users"
[ "$(sudo grep -rl "$turn_secret" /etc/relais)" = /etc/relais/control.conf ] || fail "the TURN secret is not only in control's settings"
[ "$(sudo grep -rlx "RELAIS_MODEL_API_KEY=$model_key" /etc/relais | sort | xargs)" = '/etc/relais/function.conf /etc/relais/workers/w1.conf /etc/relais/workers/w2.conf' ] ||
	fail "the model key is not only in the settings of the workers"
if sudo -u relais-function test -r /etc/relais/control.conf; then fail "the function worker can read control's settings"; fi
function=relais-function@function-$(printf '0%.0s' {1..32}).service
[ "$(systemctl show --property=IPAddressDeny --value "$function")" = 169.254.169.254/32 ] || fail "the function worker reaches the metadata service"
may_not relais-control start relais-host@media.service
may_not relais-control restart "$function"
may_not relais-function start "$function"
wait_off

# Four cold calls, a fifth that waits, and a SIGKILL of control. The media host boots
# on the test's word, so a slow machine cannot boot it too early.
media_boot=/run/relais-media-boot
unit media-boot.service.d/carrier.conf <<-EOF
	[Service]
	ExecStart=
	ExecStart=/bin/sh -c 'until [ -e $media_boot ]; do sleep 0.2; done'
	ExecStart=/usr/bin/touch $cloud/on
	ExecStart=/usr/bin/systemctl start relais-idle-host.service
EOF
sudo systemctl daemon-reload
timeout 20 bash -c 'until curl -ks https://10.42.0.10/health >/dev/null; do sleep 0.2; done'
answer=$(sudo env RELAIS_TEST_UNIT_SIGNALING=https://10.42.0.10/calls RELAIS_TEST_UNIT_RELAY=10.42.0.20:24780 \
	RELAIS_TEST_UNIT_CERT=/var/lib/relais-signal/signal.pem RELAIS_TEST_UNIT_TOKEN="$token" RELAIS_TEST_UNIT_TURN="$turn:3478" \
	RELAIS_TEST_UNIT_BOOT="$media_boot" RELAIS_TEST_UNIT_LIMIT=4 \
	"$signal_test" -test.v -test.run='^TestCarrierFunctionUnit$' 2>&1) || { echo "$answer"; fail "the carrier calls failed"; }
echo "$answer"
grep -q '^--- PASS: TestCarrierFunctionUnit ' <<<"$answer" || fail "the carrier calls did not run"
deadline=$((SECONDS + 90))
while true; do
	left=$(running "${members[@]}" relais-idle-host relais-poweroff) || fail "cannot read the units' states"
	instances=$(systemctl list-units --plain --no-legend --state=active,activating,deactivating,failed 'relais-control@*' 'relais-function@*') ||
		fail "cannot list the instances"
	[ -n "$left$instances" ] || break
	[ "$SECONDS" -lt "$deadline" ] || fail "90 s after the carrier calls: $left $instances"
	sleep 0.5
done
sudo journalctl --sync
journal=$(sudo journalctl --unit='relais-function@*' --output=cat)
[ "$(grep -cF '.service: Deactivated successfully.' <<<"$journal")" = 4 ] || fail "want a clean exit of four function workers"
if grep -E 'Main process exited|Failed with result' <<<"$journal"; then fail "a function worker did not exit cleanly"; fi
journal=$(sudo journalctl --unit='relais-*' --output=cat)
for secret in "$turn_secret" "$model_key" "$(setting function.conf RELAIS_REDIS_PASSWORD)"; do
	if grep -qF "$secret" <<<"$journal"; then fail "a secret is in the journal"; fi
done
echo "PASS: refused release, two first boots, two cold calls, three poweroffs, two alerts, four calls on the carrier and one over its limit"
