#!/usr/bin/env bash
# The release check refuses programs that lack any one flag of its list. Runs
# offline with stand-ins that print help in the form of Go's flag package.
set -euo pipefail
check=$(cd "$(dirname "$0")/../boot" && pwd)/check-release.sh
bin=$(mktemp -d)
certificate='-acme-domain=calls.example.org -acme-cache=/var/lib/relais-signal'
# program, its arguments before -h, flag
needed='relais-control||-generation
relais-control||-idle-quiet-interval
relais-control|activate |-idle-host
relais-control|idle-host |-linger
relais-control|idle-relay-stop |-member
relais-relay||-idle-managed
relais-worker||-name
relais-worker||-connect
relais-worker||-idle-managed
relais-worker||-scale-to-zero-store
relais-worker||-agent
relais-worker||-agent-split-checkpoints
relais-signal||-activation-socket
relais-signal||-acme-domain
relais-signal||-acme-cache
relais-control||-cold-carrier-unit
relais-worker||-function-lifetime'
# programs writes the stand-ins without the flag in line $1 of the list.
programs() {
  local program
  for program in relais-control relais-signal relais-relay relais-worker; do
    {
      echo '#!/bin/sh'
      awk -F'|' -v p="$program" -v without="$1" \
        'NR != without && $1 == p { printf "[ \"$*\" = \"%s-h\" ] && printf \"  %s value\\n\" >&2\n", $2, $3 }' <<<"$needed"
      echo 'exit 2'
    } >"$bin/$program"
    chmod +x "$bin/$program"
  done
}
programs 0
"$check" "$bin" "$certificate" true
count=0
while IFS='|' read -r _ _ flag; do
  count=$((count + 1))
  programs "$count"
  if answer=$("$check" "$bin" "$certificate" true 2>&1); then echo "accepted a release without $flag" >&2; exit 1; fi
  [[ $answer == *"$flag; start refused"* ]] || { echo "wrong refusal: $answer" >&2; exit 1; }
  # Only the cold carrier needs these two.
  case $flag in -cold-carrier-unit | -function-lifetime) "$check" "$bin" "$certificate" false ;; esac
done <<<"$needed"
echo "PASS: $count incomplete releases refused"
