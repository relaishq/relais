#!/usr/bin/env bash
# Run on a disposable Linux runner as root. Each veth is born inside its
# namespace. No endpoints, default routes or firewall rules are added to host.
set -euo pipefail
: "${RELAIS_CHROME:?select the installed Chrome binary}"
: "${RELAIS_TURN_ARTIFACTS:?select an artifact directory}"
binary=$(realpath "${1:?path to tagged test binary}")
# STUN always uses the same translated UDP tuple. A previous Chrome can
# leave that tuple in conntrack after it exits. Give each trial its own NAT.
if (( $# == 1 )); then
  failed=0
  for scenario in port-change different-ip udp-blocked; do
    bash "$0" "$binary" "$scenario" || failed=1
  done
  exit "$failed"
fi
export RELAIS_TURN_CASE="$2"
case "$RELAIS_TURN_CASE" in
  port-change|different-ip|udp-blocked) ;;
  *) echo "Unknown carrier scenario: $RELAIS_TURN_CASE" >&2; exit 2 ;;
esac
export RELAIS_TURN_NS="relais-c0a-$$"
echo "Carrier scenario: $RELAIS_TURN_CASE ($RELAIS_TURN_NS)"
ns() { echo "$RELAIS_TURN_NS-$1"; }
inside() { local role=$1; shift; ip netns exec "$(ns "$role")" "$@"; }
router() { inside "$1" sysctl -qw net.ipv4.ip_forward=1; }
created=()
# Invoked indirectly by the EXIT trap.
# shellcheck disable=SC2329
cleanup() {
  local rc=$? name
  for name in "${created[@]}"; do ip netns del "$name" || rc=1; done
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
for role in chrome home inet edge worker; do
  name=$(ns "$role")
  ip netns add "$name"
  created+=("$name")
  inside "$role" sysctl -qw net.ipv6.conf.all.disable_ipv6=1 net.ipv6.conf.default.disable_ipv6=1
  ip -n "$name" link set lo up
done
link() {
  local a b
  a=$(ns "$1")
  b=$(ns "$3")
  ip -n "$a" link add "$2" type veth peer name "$4" netns "$b"
  ip -n "$a" link set "$2" up
  ip -n "$b" link set "$4" up
}
link chrome lan home lan
link worker lan edge lan
link home wan inet home
link edge wan inet edge
inside inet ip link add fabric type bridge
inside inet ip link set home master fabric
inside inet ip link set edge master fabric
inside inet ip link set fabric up
inside inet ip addr add 192.0.2.10/24 dev fabric
inside inet ip addr add 192.0.2.11/32 dev fabric
inside home ip addr add 192.0.2.2/24 dev wan
inside home ip addr add 192.0.2.4/32 dev wan
inside edge ip addr add 192.0.2.3/24 dev wan
inside home ip addr add 10.89.1.1/24 dev lan
inside chrome ip addr add 10.89.1.2/24 dev lan
inside edge ip addr add 10.89.2.1/24 dev lan
inside worker ip addr add 10.89.2.2/24 dev lan
inside worker ip route add 192.0.2.10/32 via 10.89.2.1
inside chrome ip route add 192.0.2.10/32 via 10.89.1.1
inside chrome ip route add 192.0.2.11/32 via 10.89.1.1
router home
router edge
inside edge iptables -t nat -A POSTROUTING -o wan -p udp -j MASQUERADE
inside home iptables -t nat -A POSTROUTING -o wan -p udp -d 192.0.2.10 -j MASQUERADE --to-ports 40000
inside home iptables -t nat -A POSTROUTING -o wan -p udp -d 192.0.2.11 -j MASQUERADE --to-ports 40001

mkdir -p "$RELAIS_TURN_ARTIFACTS"
for role in chrome worker; do
  inside "$role" ip route
  # Positive control, then require an explicit kernel "unreachable" for
  # both the absent R1 and an address outside the fixture.
  inside "$role" ip route get 192.0.2.10
  for blocked in 198.51.100.250 1.1.1.1; do
    if route=$(inside "$role" ip -4 route get "$blocked" 2>&1) || [[ $route != *"Network is unreachable"* ]]; then
      echo "unexpected $role route to $blocked: $route" >&2
      exit 1
    fi
  done
done
case "$RELAIS_TURN_CASE" in
  different-ip)
    inside home iptables -t nat -I POSTROUTING 1 -o wan -p udp -d 192.0.2.11 -j SNAT --to-source 192.0.2.4:40001 ;;
  udp-blocked)
    inside home iptables -I FORWARD 1 -i lan -p udp -j DROP ;;
esac
inside worker "$binary" -test.v -test.run='^TestTurnSpikeChromeCarrier$' -test.timeout=150s
if [[ $RELAIS_TURN_CASE == udp-blocked ]]; then
  counters=$(inside home iptables -nvxL FORWARD)
  if ! awk '$3 == "DROP" && $1 > 0 {seen=1} END {exit !seen}' <<<"$counters"; then
    echo "udp-blocked: expected the home NAT FORWARD DROP counter to record caller UDP" >&2
    echo "$counters" >&2
    exit 1
  fi
fi
