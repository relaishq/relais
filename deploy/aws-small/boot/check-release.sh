#!/usr/bin/env bash
# Refuse a release whose programs lack one of the newest flags that the units use.
# The media host boots first, so each host checks the programs of both.
# The stack checks the version number. This checks the programs themselves.
set -euo pipefail
bin=$1 certificate=$2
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
has relais-control -generation
has relais-control -idle-quiet-interval
has relais-control -idle-host activate
has relais-control -linger idle-host
has relais-control -member idle-relay-stop
has relais-relay -idle-managed
has relais-worker -idle-managed
has relais-signal -activation-socket
for flag in $certificate; do has relais-signal "${flag%%=*}"; done
