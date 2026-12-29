#!/usr/bin/env bash
# Stop and restart a one-host deployment twice with the real systemd and the
# units in deploy/local: a call connects and ends, every participant stops, and
# the next call starts them again. Needs a disposable Linux host with systemd,
# passwordless sudo and redis-server. It leaves its user, units and files there.
set -euo pipefail
cd "$(dirname "$0")/../.."
bin=$(cd "${1:-bin}" && pwd)
redis_port=16470
control=127.0.0.1:18100 worker=127.0.0.1:18110 relay=127.0.0.1:18130 signal=127.0.0.1:18443
wake='idle-stop:control:{control}:wake'
worker_media=127.0.0.1:18210 relay_media=127.0.0.1:18230 relay_leg=127.0.0.1:18231

fail() {
	echo "idle_stop_systemd: $*" >&2
	exit 1
}
store() { redis-cli -p "$redis_port" "$@"; }
commands() { store info stats | sed -n 's/^total_commands_processed:\([0-9]*\).*/\1/p'; }
# running lists the given units that have not stopped cleanly.
running() {
	local name state
	for name in "$@"; do
		state=$(systemctl is-active "$name" || true)
		if [ "$state" != inactive ]; then echo "$name $state"; fi
	done
}

redis-server --port "$redis_port" --bind 127.0.0.1 --save '' --appendonly no --daemonize yes >/dev/null
sudo useradd --system --no-create-home --shell /usr/sbin/nologin relais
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
	RELAIS_RELAY_MEMBERS=-member=/run/relais-relay/a.sock -member=/run/relais-relay/b.sock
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
unit relais-activation.service <<-EOF
	[Service]
	Type=exec
	Group=relais
	RuntimeDirectory=relais-wake
	RuntimeDirectoryMode=0750
	EnvironmentFile=/etc/relais/activation.conf
	ExecStart=/usr/local/bin/relais-control activate -socket=/run/relais-wake/activate.sock -idle-worker=w1 -idle-relay=a -idle-relay=b -idle-relay-stop=default
	Restart=on-failure
EOF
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
timeout 20 bash -c "until sudo test -S /run/relais-wake/activate.sock && curl -ks https://$signal/health; do sleep 0.2; done"
echo

members=(relais-relay@a relais-relay@b relais-relay-stop@default relais-worker@w1)
last_generation='' last_pids='' generations=()
for round in 1 2; do
	sudo "$bin/relais-load" check -signaling "https://$signal/calls" -bearer-token-file "$token" \
		-signaling-cert /run/relais-signal/signal.pem -expect echo || fail "call $round did not pass"
	generation=$(store hget "$wake" generation)
	[ -n "$generation" ] && [ "$generation" != "$last_generation" ] || fail "call $round started no new generation"
	units=("${members[@]}" "relais-control@$generation")
	# The quiet interval is still open, so every participant still runs.
	pids=''
	for name in "${units[@]}"; do
		pid=$(systemctl show --property=MainPID --value "$name")
		if [ "$pid" = 0 ] || grep -qw "$pid" <<<"$last_pids"; then
			fail "$name is not a fresh process after call $round"
		fi
		pids="$pids $pid"
	done

	deadline=$((SECONDS + 60))
	while left=$(running "${units[@]}") && [ -n "$left" ]; do
		[ "$SECONDS" -lt "$deadline" ] || fail "60 s after call $round: $left"
		sleep 0.5
	done
	[ "$(store hexists "$wake" generation)" = 0 ] || fail "idle did not commit after call $round"

	# Activation finishes its last poll. Then nothing uses the store.
	sleep 5
	before=$(commands)
	sleep 10
	[ "$(($(commands) - before))" = 1 ] || fail "the stopped deployment used the store"
	left=$(running "${units[@]}")
	[ -z "$left" ] || fail "started without a call: $left"
	last_generation=$generation last_pids=$pids
	generations+=("$generation")
done
sudo journalctl --sync
journal=$(sudo journalctl --unit='relais-*' --output=cat)
# clean requires systemd's record of at least $2 exits of unit $1 with status 0.
clean() {
	local count
	count=$(grep -cF "$1.service: Deactivated successfully." <<<"$journal" || true)
	[ "$count" -ge "$2" ] || fail "$1 has $count recorded clean exits, want $2"
}
for name in "${members[@]}"; do clean "$name" 2; done
for generation in "${generations[@]}"; do clean "relais-control@$generation" 1; done
# systemd logs this line only for a crash or a nonzero status.
if grep 'Main process exited' <<<"$journal"; then
	fail "a participant did not exit with status 0"
fi
echo "PASS: two calls, two committed idle stops"
