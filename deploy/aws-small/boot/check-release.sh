#!/usr/bin/env bash
# Refuse a release, or a custom worker, that lacks one of the newest flags that the
# units use.
# The media host boots first, so each host checks the programs of both.
# The stack checks the version number. This checks the programs themselves.
set -euo pipefail
bin=$1 certificate=$2 carrier=$3
has() {
  local program=$1 flag=$2
  shift 2
  # Help ends with a nonzero status. An unknown subcommand prints no such flag.
  local help
  help=$(timeout 10 "$bin/$program" "$@" -h 2>&1 </dev/null || true)
  if ! grep -qE -- "^ +$flag( |\$)" <<<"$help"; then
    echo "the installed $program $* has no $flag; start refused" >&2
    exit 1
  fi
}
has relais-control -generation
has relais-control -idle-quiet-interval
has relais-control -idle-host activate
has relais-control -linger idle-host
has relais-control -member idle-relay-stop
has relais-relay -idle-managed
# All of them, because the worker can be the owner's own program.
for flag in -name -connect -idle-managed -scale-to-zero-store -agent -agent-split-checkpoints; do has relais-worker "$flag"; done
has relais-signal -activation-socket
# The cold carrier needs v0.10.0 or later.
if [[ $carrier == true ]]; then
  has relais-control -cold-carrier-unit
  has relais-worker -function-lifetime
fi
for flag in $certificate; do has relais-signal "${flag%%=*}"; done
