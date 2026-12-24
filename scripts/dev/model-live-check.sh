#!/usr/bin/env bash
# Realtime model bridge live check (ADR 0021, #798). Runs TestModelLiveCheck,
# built only with the modellive tag, and writes report.json and report.txt
# to a new directory it prints.
#
#   scripts/dev/model-live-check.sh --fake   loopback fake, no key (default
#                                            when the key file is absent)
#   scripts/dev/model-live-check.sh --live   the paid OpenAI GPT-Live API
#   ... --video   with either: the video check instead of the audio check.
#                 The caller shows a card with a number and asks for it: in a
#                 first tenure, after a planned move, after a crash takeover,
#                 each with a new card, and on a call with video off.
#   ... --tcp     with either: the TCP check instead. A short video check, a
#                 first tenure and a planned move, whose model leg has no UDP
#                 and may use only the TCP candidate in the vendor's answer.
#                 A step fails if its session's own ICE path is not TCP or,
#                 in live mode, not to port 443. The caller's leg does not
#                 change.
#
# Live mode reads the key from RELAIS_LIVE_KEY_FILE (default
# .relais-local/openai-live.env), a KEY=value line: OPENAI_API_KEY,
# RELAIS_MODEL_API_KEY, or the file's only such line. The key goes only
# into the test process's environment, which removes it once read.
#
# Exit status: 0 when every step passed; 3 when a report file held a secret
# (that file is deleted); otherwise non-zero, with one "step" line per
# scenario that tells a bridge failure from a model that did not answer or
# did not recall. With --video it also tells apart: the vendor refused the
# video, the model did not see the card, it named a wrong card, or it named a
# number with video off.
#
# SPEND. There is no dollar guarantee here. The outer limit is the budget
# of the vendor project that owns the key; set it before a live run.
#   What this check bounds: at most 8 creates (a clean run needs 5). Each
#   session is closed at most 90 s after its create, closing included, and
#   the run ends within 10 minutes. Worst case 8 x 90 = 720 session-seconds,
#   12 minutes. Ctrl-C, TERM and HUP close every open session first.
#   With --video: at most 6 creates (a clean run needs 4), the same caps for
#   a session and the run, worst case 6 x 90 = 540 session-seconds, 9
#   minutes. A session with video can cost more per minute than one without.
#   With --tcp: at most 3 creates (a clean run needs 2), the same 90 s for a
#   session, the run ends within 4 minutes, worst case 3 x 90 = 270
#   session-seconds, 4.5 minutes, with video.
#   What it cannot bound: a session the vendor keeps open after we lose it.
#   That happens when a create's reply is lost, when a session never starts
#   after its create, or when the vendor does not confirm a close. Each of
#   these stops all further creates and fails the run, and the report names
#   the session. It also happens, with no report, when the test process dies
#   without closing: kill -9, power loss, a fatal panic, or the 12 minute go
#   test timeout. Such a session runs until the vendor ends it.
#   With --tcp, expect this risk: when the create succeeds and then no TCP
#   path opens (ice_timeout), nothing can carry session.close. The run stops
#   at the first such create and does not retry, so the cost is one session,
#   billed for as long as the vendor keeps it. This check does not know how
#   long that is.
#   Model work the vendor does behind a session (responses delegation) is
#   billed apart from session time, and is not counted here.
#
# Negative controls, with --fake: RELAIS_LIVE_CHECK_FAULT=silent|forget|
# wrong|guess|reject|no-closed|reply-lost|no-start|leak-key|leak-token must
# fail; secret must pass, with the secrets masked in the report, and so must
# slow-close. With --fake --video: video-refused|video-400|contract-400|blind|
# stale-card|guess-number|overlap|no-picture|silent|no-closed|reply-lost|
# no-start|leak-key|leak-token must fail; greeting|slow-close must pass. With
# --fake --tcp: no-tcp|udp-open|stale-card|leak-key|leak-token must fail.
# Needs macOS say and ffmpeg with libopus. Uses no Redis.
set -euo pipefail
set +x

repo=$(cd "$(dirname "$0")/../.." && pwd)
key_file=${RELAIS_LIVE_KEY_FILE:-$repo/.relais-local/openai-live.env}
mode='' check=''
for arg in "$@"; do
  case $arg in
    --fake) mode=fake ;;
    --live) mode=live ;;
    --video|--tcp)
      [[ -z $check ]] || { echo "model-live-check: pass one of --video and --tcp" >&2; exit 2; }
      check=${arg#--}
      ;;
    -h|--help) sed -n '2,/^set /{/^#/p;}' "$0"; exit 0 ;;
    *) echo "model-live-check: unknown argument $arg" >&2; exit 2 ;;
  esac
done
check=${check:-audio}
if [[ -z $mode ]]; then
  if [[ -e $key_file ]]; then
    echo "model-live-check: a key file exists; pass --live to spend money, or --fake" >&2
    exit 2
  fi
  mode=fake
fi
command -v say >/dev/null || { echo "model-live-check: macOS say is required" >&2; exit 2; }
ffmpeg -hide_banner -encoders 2>/dev/null | grep -q libopus || { echo "model-live-check: ffmpeg with libopus is required" >&2; exit 2; }

key=''
if [[ $mode == live ]]; then
  [[ -r $key_file ]] || { echo "model-live-check: cannot read the key file" >&2; exit 2; }
  named='' only='' lines=0
  while IFS= read -r line || [[ -n $line ]]; do
    line=${line%$'\r'}
    line=${line#export }
    [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || continue
    lines=$((lines + 1))
    value=${line#*=}
    value=${value#[\"\']}
    value=${value%[\"\']}
    only=$value
    case ${line%%=*} in
      OPENAI_API_KEY|RELAIS_MODEL_API_KEY) named=$value ;;
    esac
  done < "$key_file"
  key=$named
  if [[ -z $key && $lines -eq 1 ]]; then key=$only; fi
  unset named only value line
  [[ -n $key ]] || { echo "model-live-check: no key line in the key file" >&2; exit 2; }
fi

report=$(mktemp -d "${TMPDIR:-/tmp}/relais-model-live-check.XXXXXX")
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# Build without the key, then run the test binary with it: the Go toolchain
# never sees it.
tags=modellive
extra=$(printf '%s' "${GOFLAGS:-}" | sed -n 's/.*-tags=\([^ ]*\).*/\1/p')
[[ -z $extra ]] || tags="$tags,$extra"
(cd "$repo" && go test -c -tags "$tags" -o "$work/callharness.test" ./pkg/callharness)
echo "model-live-check: $mode mode, $check check; report in $report"

# The run writes each secret it saw (the key, and tokens and ICE passwords of
# create replies) to this pipe, so the scan can look for it and it is never
# in a file or an argument.
mkfifo -m 600 "$work/secrets"
exec 3<>"$work/secrets"

# The test runs in the background so that a signal reaches this script at
# once. Bash starts it with SIGINT ignored, so every signal goes on as TERM.
status=0 pid='' stopped=0
forward() {
  stopped=1
  [[ -z $pid ]] || kill -TERM "$pid" 2>/dev/null || true
}
trap forward INT TERM HUP
(
  cd "$repo/pkg/callharness"
  unset RELAIS_MODEL_API_KEY
  # Pion's log names addresses, and test.log keeps it.
  for name in "${!PION@}"; do unset "$name"; done
  export RELAIS_LIVE_CHECK_MODE=$mode RELAIS_LIVE_CHECK_REPORT=$report RELAIS_LIVE_CHECK_SECRETS=1 RELAIS_LIVE_CHECK_SCENARIOS=$check
  tests='^TestModelLiveCheck$|^TestModelLiveGuards$'
  if [[ $mode == live ]]; then
    export RELAIS_MODEL_API_KEY="$key"
    tests='^TestModelLiveCheck$'
  fi
  exec "$work/callharness.test" -test.run "$tests" -test.count 1 -test.timeout 12m -test.failfast -test.v
) > "$report/test.log" 2>&1 &
pid=$!
[[ $stopped -eq 0 ]] || forward
while :; do
  status=0
  wait "$pid" || status=$?
  kill -0 "$pid" 2>/dev/null || break # a signal ends wait early
  echo "model-live-check: stopping; closing every model session" >&2
done

# Nothing written may hold the key, a token the run saw, an Authorization
# header or SDP secrets. grep reads the secrets from a pipe. Any grep status
# but 1 (no match) deletes the file: a scan that failed proves nothing.
secrets=$key
key=''
printf '\n.\n' >&3
while IFS= read -r line <&3 && [[ $line != . ]]; do
  [[ -z $line ]] || secrets+=$'\n'$line
done
exec 3>&-
secrets=${secrets#$'\n'}
leaked=0
for file in "$report"/*; do
  known=1 shaped=0
  if [[ -n $secrets ]]; then # empty when the run failed before it began
    known=0
    printf '%s\n' "$secrets" | grep -aqF -f /dev/stdin -- "$file" || known=$?
  fi
  grep -aqiE 'authorization:|bearer [a-z0-9]|a=ice-pwd|a=fingerprint|(^|[^a-z0-9])(sk-|ek_)[a-z0-9_-]{8}' -- "$file" || shaped=$?
  if [[ $known -ne 1 || $shaped -ne 1 ]]; then
    rm -f -- "$file"
    echo "model-live-check: deleted ${file##*/}: it held secret material" >&2
    leaked=1
  fi
done
secrets='' line=''
if [[ -f $report/test.log ]]; then
  grep -E '^(--- |ok|FAIL|PASS|panic:)|LIVE_(GUARD|CLOSED)' "$report/test.log" || true
fi
[[ ! -f $report/report.txt ]] || cat "$report/report.txt"
[[ $leaked -eq 0 ]] || status=3
echo "model-live-check: report in $report (exit $status)"
exit "$status"
