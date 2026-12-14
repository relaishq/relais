#!/usr/bin/env bash
# Run on a disposable Linux runner as root. Each veth is born inside its
# namespace. No endpoints, default routes or firewall rules are added to host.
set -euo pipefail
: "${RELAIS_CHROME:?select the installed Chrome binary}"
: "${RELAIS_TURN_ARTIFACTS:?select an artifact directory}"
export RELAIS_DEMO_WEB
RELAIS_DEMO_WEB=$(realpath "$(dirname "$0")/../../cmd/relais-demo/web")
binary=$(realpath "${1:?path to tagged test binary}")
# STUN always uses the same translated UDP tuple. A previous Chrome can
# leave that tuple in conntrack after it exits. Give each trial its own NAT.
if (( $# == 1 )) || [[ $2 == cold || $2 == changes || $2 == rollbacks ]]; then
  failed=0
  case ${2:-all} in
    all) lanes=(cold changes rollbacks) ;;
    *) lanes=("$2") ;;
  esac
  for lane in "${lanes[@]}"; do
    case $lane in
      cold) scenarios=(port-change different-ip udp-blocked demo-carrier demo-fallback); trials=1 ;;
      changes) scenarios=(healthy); trials=10 ;;
      rollbacks) scenarios=(drop-checks drop-return); trials=5 ;;
    esac
    passed=0 observed=0 false_aborts=0
    mkdir -p "$RELAIS_TURN_ARTIFACTS"
    for ((trial=1; trial<=trials; trial++)); do
      for scenario in "${scenarios[@]}"; do
        log="$RELAIS_TURN_ARTIFACTS/$scenario-$trial.log"
        if RELAIS_TURN_TRIAL="-$trial" bash "$0" "$binary" "$scenario" |& tee "$log"; then
          passed=$((passed+1))
        else
          failed=1
        fi
        if [[ $scenario == healthy ]]; then
          if grep -q 'healthyFalseAbort=' "$log"; then observed=$((observed+1)); fi
          if grep -q 'healthyFalseAbort=true' "$log"; then false_aborts=$((false_aborts+1)); fi
        fi
      done
    done
    echo "$lane completed gates=$passed/$((trials*${#scenarios[@]}))"
    if [[ $lane == changes ]]; then echo "healthy false aborts=$false_aborts observed=$observed intended=$trials"; fi
  done
  exit "$failed"
fi
export RELAIS_TURN_CASE="$2"
case "$RELAIS_TURN_CASE" in
  port-change|different-ip|udp-blocked|demo-carrier|demo-fallback|healthy|drop-checks|drop-return) ;;
  *) echo "Unknown carrier scenario: $RELAIS_TURN_CASE" >&2; exit 2 ;;
esac
export RELAIS_TURN_NS="relais-c0a-$$"
echo "Carrier scenario: $RELAIS_TURN_CASE${RELAIS_TURN_TRIAL:-} ($RELAIS_TURN_NS)"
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
stun_ports=40000
carrier_ports=40001
case "$RELAIS_TURN_CASE" in
  healthy|drop-checks|drop-return|demo-carrier|demo-fallback) stun_ports=40010-40019; carrier_ports=40020-40029 ;;
esac
inside home iptables -t nat -A POSTROUTING -o wan -p udp -d 192.0.2.10 -j MASQUERADE --to-ports "$stun_ports"
inside home iptables -t nat -A POSTROUTING -o wan -p udp -d 192.0.2.11 -j MASQUERADE --to-ports "$carrier_ports"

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
  healthy|drop-checks|drop-return|demo-fallback)
    inside edge ip addr add 192.0.2.12/32 dev wan
    inside chrome ip route add 192.0.2.12/32 via 10.89.1.1
    inside worker ip route add 192.0.2.2/32 via 10.89.2.1
    # The R1 retry can use a fresh Chrome socket while the generation-1
    # tuple still exists in conntrack. Give each socket a translated port.
    inside home iptables -t nat -A POSTROUTING -o wan -p udp -d 192.0.2.12 -j MASQUERADE --to-ports 40030-40039
    inside edge iptables -t nat -A PREROUTING -i wan -d 192.0.2.12 -p udp --dport 45486 -j DNAT --to-destination 10.89.2.2:45486
    if [[ $RELAIS_TURN_CASE == drop-* ]]; then
      inside worker nft add table ip trial
      inside worker nft add counter ip trial fault
      if [[ $RELAIS_TURN_CASE == drop-checks ]]; then
        inside worker nft 'add chain ip trial ingress { type filter hook input priority 0; }'
        inside worker nft 'add rule ip trial ingress udp dport 45486 @th,64,16 0x0001 counter name fault drop'
      else
        inside worker nft 'add chain ip trial egress { type filter hook output priority 0; }'
        inside worker nft 'add rule ip trial egress udp sport 45486 @th,64,2 2 counter name fault drop'
      fi
    fi ;;
  different-ip)
    inside home iptables -t nat -I POSTROUTING 1 -o wan -p udp -d 192.0.2.11 -j SNAT --to-source 192.0.2.4:40001 ;;
  udp-blocked)
    inside home iptables -I FORWARD 1 -i lan -p udp -j DROP ;;
esac
if [[ $RELAIS_TURN_CASE == demo-fallback ]]; then
  inside home iptables -t nat -I POSTROUTING 1 -o wan -p udp -d 192.0.2.11 -j SNAT --to-source 192.0.2.4:40020-40029
fi
inside worker "$binary" -test.v -test.run='^TestTurnSpikeChromeCarrier$' -test.timeout=150s
if [[ $RELAIS_TURN_CASE == drop-* ]]; then
  counter=$(inside worker nft list counter ip trial fault)
  echo "$counter"
  [[ $counter =~ packets[[:space:]]+[1-9][0-9]* ]] || { echo "No injected fault observed" >&2; exit 1; }
fi
if [[ $RELAIS_TURN_CASE == udp-blocked ]]; then
  counters=$(inside home iptables -nvxL FORWARD)
  if ! awk '$3 == "DROP" && $1 > 0 {seen=1} END {exit !seen}' <<<"$counters"; then
    echo "udp-blocked: expected the home NAT FORWARD DROP counter to record caller UDP" >&2
    echo "$counters" >&2
    exit 1
  fi
fi
