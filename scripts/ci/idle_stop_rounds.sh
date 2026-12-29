#!/usr/bin/env bash
# Sourced by the idle stop rehearsals with real systemd units. The caller defines
# store (a Redis client command), call (one create that must connect), wake (the
# wake hash), members (the units that stop at idle), linger (seconds) and
# store_cost (the commands that one use of store sends). call prints the JSON result
# of relais-load check.
# shellcheck disable=SC2154 # wake, members, linger and store_cost belong to the caller.
fail() {
	echo "${0##*/}: $*" >&2
	exit 1
}
commands() { store info stats | sed -n 's/^total_commands_processed:\([0-9]*\).*/\1/p'; }
# clean reads systemd's record that unit $1 stopped cleanly from $journal: status 0,
# or a stop signal such as SIGTERM, which this script never sends.
clean() { grep -qF "$1.service: Deactivated successfully." <<<"$journal"; }
# running lists the given units that have not stopped cleanly.
running() {
	local name state
	for name in "$@"; do
		state=$(systemctl is-active "$name" || true)
		if [ "$state" != inactive ]; then echo "$name $state"; fi
	done
}

last_generation='' last_processes='' journal=''
# round makes call $1 and checks the idle stop after it. The media host is on
# all the time ("on"), or it is off before the call and after the stop ("off").
round() {
	local round=$1 host=$2 generation deadline left before name process i answer
	if [ "$host" = off ]; then
		if answer=$(call); then fail "call $round connected before the media host was up"; fi
		echo "$answer"
		grep -q '"http_status":503,' <<<"$answer" || fail "call $round did not get the answer that asks for a retry"
		# Control did not wait for the host.
		generation=$(store hget "$wake" generation)
		[ "$(systemctl is-active "relais-control@$generation" || true)" = active ] || fail "call $round started no control"
		[ "$(systemctl is-active relais-idle-host || true)" = inactive ] || fail "the media host was up too early for call $round"
		deadline=$((SECONDS + 40))
		until call; do [ "$SECONDS" -lt "$deadline" ] || fail "call $round did not pass"; done
	else
		call || fail "call $round did not pass"
	fi
	generation=$(store hget "$wake" generation)
	[ -n "$generation" ] && [ "$generation" != "$last_generation" ] || fail "call $round started no new generation"
	local stopping=("${members[@]}" "relais-control@$generation") processes=()
	local units=("${stopping[@]}")
	if [ "$host" = off ]; then units+=(relais-idle-host); fi
	# The quiet interval is still open, so every participant still runs.
	for name in "${units[@]}"; do
		process=$(systemctl show --property=InvocationID --value "$name")
		if [ "$(systemctl show --property=MainPID --value "$name")" = 0 ] || [ -z "$process" ] ||
			grep -qw "$process" <<<"$last_processes"; then
			fail "$name is not a fresh process after call $round"
		fi
		processes+=("$process")
	done

	deadline=$((SECONDS + 60))
	while left=$(running "${stopping[@]}") && [ -n "$left" ]; do
		[ "$SECONDS" -lt "$deadline" ] || fail "60 s after call $round: $left"
		sleep 0.5
	done
	[ "$(store hexists "$wake" generation)" = 0 ] || fail "idle did not commit after call $round"
	if [ "$host" = off ]; then
		# The media host lingers and reads the store. The check for a quiet
		# store below must be able to see that.
		before=$(commands)
		sleep 4
		[ "$(running relais-idle-host)" = 'relais-idle-host active' ] || fail "the media host did not linger after call $round"
		[ "$(($(commands) - before))" -gt 2 ] || fail "the store count misses a running media host"
		deadline=$((SECONDS + 30))
		while [ -n "$(running relais-idle-host relais-poweroff)" ]; do
			[ "$SECONDS" -lt "$deadline" ] || fail "the media host is still on after call $round"
			sleep 0.5
		done
		sudo journalctl --sync
		# The last process is relais-idle-host. Its log has the whole wait.
		journal=$(sudo journalctl "_SYSTEMD_INVOCATION_ID=${processes[-1]}" --output=short-unix)
		grep -qE 'relais-poweroff.service is "(active|activating)"; this host starts nothing' <<<"$journal" ||
			fail "the media host did not see its poweroff request after call $round"
		left=$(awk '
			/this host powers off in/ { from = $1 }
			/generation; powering off/ { to = $1 }
			END { printf "%d", from && to ? (to - from) * 10 : -1 }' <<<"$journal")
		if [ "$left" -lt $((linger * 10 - 5)) ] || [ "$left" -gt $((linger * 10 + 40)) ]; then
			fail "the media host lingered $left tenths of a second after call $round, not $linger s"
		fi
	fi

	# Activation finishes its last poll. Then nothing uses the store.
	sleep 5
	before=$(commands)
	sleep 10
	[ "$(($(commands) - before))" = "$store_cost" ] || fail "the stopped deployment used the store"
	left=$(running "${units[@]}")
	[ -z "$left" ] || fail "started without a call: $left"
	# Each process sampled in this round needs its own record of a clean exit.
	sudo journalctl --sync
	for i in "${!units[@]}"; do
		journal=$(sudo journalctl "INVOCATION_ID=${processes[$i]}" --output=cat)
		clean "${units[$i]}" || fail "${units[$i]} has no recorded clean exit after call $round"
	done
	last_generation=$generation last_processes=${processes[*]}
}
