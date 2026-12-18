#!/usr/bin/env bash
# Run every release pair drill on one archive pair (directories as for
# `make release-pair`). Each must pass:
#   1. upgrade A to B and roll back, with live calls;
#   2. one B process fails to start or become ready, once per kind (see
#      -pair-fail-start): the pool must return to A automatically, with live
#      calls;
#   3. one worker cannot hold every call: the upgrade must be refused with
#      insufficient_capacity before any process changes.
#   pair-drill.sh <a-dir> <b-dir> [crash-run flags for every run, e.g. digests]
set -euo pipefail
[[ $# -ge 2 ]] || { echo "usage: $0 <a-dir> <b-dir> [crash-run flags]" >&2; exit 2; }
a=$1
b=$2
shift 2
common="$*"
cd "$(dirname "$0")/../.."
for drill in '' '-pair-fail-start worker-1' '-pair-fail-start worker-1-registered' \
  '-pair-fail-start standby' '-pair-fail-start relay-takeover' '-pair-fail-start control' \
  '-pair-worker-call-cap 1 -pair-expect-refusal insufficient_capacity'; do
  echo "== release pair drill: ${drill:-upgrade and rollback}"
  make release-pair PAIR_A="$a" PAIR_B="$b" PAIR_FLAGS="$common $drill"
done
