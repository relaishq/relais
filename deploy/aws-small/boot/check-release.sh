#!/usr/bin/env bash
# Refuse a release whose programs lack a flag that the units of this role use.
# The stack checks the version number. This checks the programs themselves.
set -euo pipefail
role=$1 bin=$2 certificate=${3:-}
has() {
  local program=$1 flag=$2
  shift 2
  # Help ends with a nonzero status. An unknown subcommand prints no such flag.
  local help
  help=$(timeout 10 "$bin/$program" "$@" -h 2>&1 </dev/null || true)
  if ! grep -qE -- "^ +$flag( |\$)" <<<"$help"; then
    echo "this release has no $program $* $flag; start refused" >&2
    exit 1
  fi
}
case $role in
  ingress)
    has relais-control -idle-host activate
    has relais-control -idle-quiet-interval
    for flag in $certificate; do has relais-signal "${flag%%=*}"; done ;;
  media)
    has relais-control -linger idle-host
    has relais-control -member idle-relay-stop
    has relais-relay -idle-managed
    has relais-worker -idle-managed ;;
esac
