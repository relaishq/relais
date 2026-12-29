#!/usr/bin/env bash
# Stop and restart a deployment four times with the real systemd and the units
# in deploy/local: a call connects and ends, every participant stops, and the
# next call starts them again. Rounds 1 and 2 use the one-host layout. Rounds 3
# and 4 use the two-host layout with both roles on this host: local commands
# stand in for the cloud start and the poweroff of the media host. Needs a
# disposable Linux host with systemd, polkit, passwordless sudo and redis-server.
# It leaves its users, units and files there.
set -euo pipefail
cd "$(dirname "$0")/../.."
bin=$(cd "${1:-bin}" && pwd)
redis_port=16470
control=127.0.0.1:18100 worker=127.0.0.1:18110 relay=127.0.0.1:18130 signal=127.0.0.1:18443
wake='idle-stop:control:{control}:wake'
worker_media=127.0.0.1:18210 relay_media=127.0.0.1:18230 relay_leg=127.0.0.1:18231

store() { redis-cli -p "$redis_port" "$@"; }
store_cost=1
. scripts/ci/idle_stop_rounds.sh

redis-server --port "$redis_port" --bind 127.0.0.1 --save '' --appendonly no --daemonize yes >/dev/null
for name in relais relais-host relais-idle-host; do
	sudo useradd --system --no-create-home --shell /usr/sbin/nologin "$name"
done
for name in relay worker control signal; do
	sudo install -m 0755 "$bin/relais-$name" /usr/local/bin/
done
sudo install -m 0644 deploy/local/*.service /etc/systemd/system/

# The units are the shipped ones. The settings below, and the control,
# activation and signaling units, are what docs/dev/session-store.md asks the
# operator to supply.
unit() { sudo tee "/etc/systemd/system/$1" >/dev/null; }
settings() { sudo tee "/etc/relais/$1" >/dev/null; }
sudo mkdir -p /etc/relais/{relays,relay-slots,workers}
redis_settings="RELAIS_REDIS_ADDR=127.0.0.1:$redis_port
RELAIS_REDIS_PREFIX=idle-stop:"
credentials="RELAIS_SESSIONSTORE_KEY=$(openssl rand -hex 32)
RELAIS_WORKER_CREDENTIAL=$(openssl rand -hex 32)"
for member in a b; do
	role=
	if [ "$member" = b ]; then role=-standby; fi
	settings "relays/$member.conf" <<-EOF
		$redis_settings
		RELAIS_HOST_ID=idle-stop
		RELAIS_RELAY_MEDIA=$relay_media
		RELAIS_RELAY_LEG=$relay_leg
		RELAIS_RELAY_HTTP=$relay
		RELAIS_RELAY_ROLE=$role
	EOF
done
settings relay-slots/default.conf <<-EOF
	$redis_settings
	RELAIS_RELAY_MEMBERS=-member=/var/lib/relais-relay/a.sock -member=/var/lib/relais-relay/b.sock
EOF
settings workers/w1.conf <<-EOF
	$redis_settings
	$credentials
	RELAIS_CONTROL_URL=http://$control
	RELAIS_RELAY_LEG=$relay_leg
	RELAIS_RELAY_MEDIA=$relay_media
	RELAIS_WORKER_MEDIA=$worker_media
	RELAIS_WORKER_HTTP=$worker
EOF
settings control.conf <<-EOF
	$redis_settings
	$credentials
	RELAIS_FAILURE_REPORT=off
EOF
# Activation accepts only a user that is limited to the wake gate.
wake_password=$(openssl rand -hex 32)
store acl setuser wake on ">$wake_password" "~$wake" +ping +hello +eval +evalsha +time \
	+hgetall +hget +hmget +hset +hsetnx +hdel "(+hexists ~idle-stop:control:{control}:creates)" >/dev/null
settings activation.conf <<-EOF
	$redis_settings
	RELAIS_REDIS_USERNAME=wake
	RELAIS_REDIS_PASSWORD=$wake_password
EOF
token=$(mktemp)
openssl rand -hex 32 >"$token"
settings signal.conf <<<"RELAIS_SIGNAL_TOKEN=$(<"$token")"
unit relais-control@.service <<-EOF
	[Unit]
	StartLimitIntervalSec=0
	[Service]
	Type=exec
	User=relais
	Group=relais
	EnvironmentFile=/etc/relais/control.conf
	ExecStart=/usr/local/bin/relais-control -generation=%i -scale-to-zero-store -idle-quiet-interval=5s -http=$control -relay=http://$relay -worker=w1=http://$worker
	Restart=on-failure
EOF
member_flags='-idle-worker=w1 -idle-relay=a -idle-relay=b -idle-relay-stop=default'
# activation installs the unit with the flags $1.
activation() {
	unit relais-activation.service <<-EOF
		[Service]
		Type=exec
		Group=relais
		RuntimeDirectory=relais-wake
		RuntimeDirectoryMode=0750
		EnvironmentFile=/etc/relais/activation.conf
		ExecStart=/usr/local/bin/relais-control activate -socket=/run/relais-wake/activate.sock $1
		Restart=on-failure
	EOF
}
activation "$member_flags"
linger=12
unit relais-signal.service <<-EOF
	[Service]
	Type=exec
	User=relais
	Group=relais
	RuntimeDirectory=relais-signal
	EnvironmentFile=/etc/relais/signal.conf
	ExecStart=/usr/local/bin/relais-signal -listen=$signal -control=http://$control -activation-socket=/run/relais-wake/activate.sock -advertise-ips=127.0.0.1 -cert-out=/run/relais-signal/signal.pem
	Restart=on-failure
EOF
sudo systemctl daemon-reload
sudo systemctl start relais-activation.service relais-signal.service
wait_ingress() {
	timeout 20 bash -c "until sudo test -S /run/relais-wake/activate.sock && curl -ks https://$signal/health; do sleep 0.2; done"
	echo
}
wait_ingress

# call makes one create. The process tests cover a caller that repeats it.
call() {
	sudo "$bin/relais-load" check -signaling "https://$signal/calls" -bearer-token-file "$token" \
		-signaling-cert /run/relais-signal/signal.pem -expect echo
}

members=(relais-relay@a relais-relay@b relais-relay-stop@default relais-worker@w1)

round 1 on
round 2 on
# The last record belongs to one unit only, so the check must refuse another.
if clean "${members[0]}"; then fail "the clean exit check accepts a missing record"; fi

# Now the media host is a role of its own, and it is off. Its start command
# answers like a cloud: a host that runs is no error, and a host that is still
# stopping cannot start. The boot takes 14 s, longer than one create waits.
sudo mkdir -p /usr/local/libexec /etc/systemd/system/relais-poweroff.service.d
sudo tee /usr/local/libexec/relais-start-host >/dev/null <<-'EOF'
	#!/bin/sh
	set -eu
	[ "$1" = media ]
	[ "$(systemctl show --property=ActiveState --value relais-poweroff.service)" = inactive ]
	if systemctl is-active --quiet relais-idle-host.service; then exit 0; fi
	exec systemctl start --no-block --no-ask-password media-boot.service
EOF
sudo chmod 0755 /usr/local/libexec/relais-start-host
unit media-boot.service <<-EOF
	[Service]
	Type=oneshot
	ExecStart=/usr/bin/sleep 14
	ExecStart=/usr/bin/systemctl start relais-idle-host.service
EOF
# Like a real poweroff, the request returns before the shutdown begins. The
# shutdown takes the poweroff unit's state with it, as a reboot does.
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
settings idle-host.conf <<-EOF
	$redis_settings
	RELAIS_IDLE_HOST_FLAGS=-linger=${linger}s $member_flags
EOF
sudo install -m 0644 deploy/local/relais-idle-host.rules /etc/polkit-1/rules.d/
# This rule belongs to the local start command above, not to a deployment.
sudo tee /etc/polkit-1/rules.d/relais-rehearsal.rules >/dev/null <<-'EOF'
	polkit.addRule(function(action, subject) {
	    if (action.id == "org.freedesktop.systemd1.manage-units" && subject.user == "relais-host" &&
	        action.lookup("verb") == "start" && action.lookup("unit") == "media-boot.service") {
	        return polkit.Result.YES;
	    }
	});
EOF
activation -idle-host=media
sudo systemctl daemon-reload
sudo systemctl restart polkit.service relais-activation.service
wait_ingress

round 3 off
round 4 off
journal=$(sudo journalctl --unit=relais-poweroff.service --output=cat)
[ "$(grep -cF 'relais-poweroff.service: Deactivated successfully.' <<<"$journal")" = 2 ] || fail "two idle stops did not cause two poweroffs"

# The rounds show units that the media host's user may start. The rule refuses
# other units, other verbs and an instance name that Relais does not accept.
long=$(printf 'w%.0s' {1..65})
for refused in 'start relais-worker@_w1.service' "start relais-worker@$long.service" 'start relais-host@media.service' 'start media-boot.service' 'stop relais-signal.service' 'restart relais-worker@w1.service'; do
	read -r verb name <<<"$refused"
	if answer=$(sudo -u relais-idle-host systemctl "$verb" --no-ask-password "$name" 2>&1); then
		fail "the media host's user may $refused"
	fi
	grep -qiE 'authentication required|access denied' <<<"$answer" || fail "$refused failed for another reason: $answer"
done
journal=$(sudo journalctl --unit='relais-*' --unit='media-*' --output=cat)
# systemd logs these lines for a crash, a nonzero status or a timeout, also of a
# process that was not sampled.
if grep -E 'Main process exited|Failed with result' <<<"$journal"; then
	fail "a participant did not exit cleanly"
fi
echo "PASS: four calls, four committed idle stops, two poweroffs"
