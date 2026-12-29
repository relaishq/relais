#!/usr/bin/env bash
# The release check refuses programs that lack any one flag of the units. Runs
# offline with stand-ins that print help in the form of Go's flag package.
set -euo pipefail
check=$(cd "$(dirname "$0")/../boot" && pwd)/check-release.sh
bin=$(mktemp -d)
certificate='-acme-domain=calls.example.org -acme-cache=/var/lib/relais-signal'
# program, its arguments before -h, flag, host role
needed='relais-control|activate |-idle-host|ingress
relais-control||-idle-quiet-interval|ingress
relais-signal||-acme-domain|ingress
relais-signal||-acme-cache|ingress
relais-control|idle-host |-linger|media
relais-control|idle-relay-stop |-member|media
relais-relay||-idle-managed|media
relais-worker||-idle-managed|media'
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
for role in ingress media; do "$check" "$role" "$bin" "$certificate"; done
count=0
while IFS='|' read -r _ _ flag role; do
  count=$((count + 1))
  programs "$count"
  if answer=$("$check" "$role" "$bin" "$certificate" 2>&1); then echo "accepted a release without $flag" >&2; exit 1; fi
  [[ $answer == *"$flag; start refused"* ]] || { echo "wrong refusal: $answer" >&2; exit 1; }
done <<<"$needed"
echo "PASS: $count incomplete releases refused"
