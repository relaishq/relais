#!/usr/bin/env bash
# Realtime model bridge live check (ADR 0021, #798). Runs TestModelLiveCheck,
# built only with the modellive tag, and writes report.json and report.txt
# to a new directory it prints.
#
#   scripts/dev/model-live-check.sh --fake   loopback fake, no key (default
#                                            when the key file is absent)
#   scripts/dev/model-live-check.sh --live   the paid OpenAI GPT-Live API
#
# Live mode reads the key from RELAIS_LIVE_KEY_FILE (default
# .relais-local/openai-live.env), a KEY=value line: OPENAI_API_KEY,
# RELAIS_MODEL_API_KEY, or the file's only such line. The key goes only
# into the test process's environment, which removes it once read. Spend
# guards are in the test: at most 8 creates, 90 s per model session and
# 10 minutes per run; any hit closes every session and fails the run.
# Needs macOS say and ffmpeg with libopus. Uses no Redis.
set -euo pipefail
set +x

repo=$(cd "$(dirname "$0")/../.." && pwd)
key_file=${RELAIS_LIVE_KEY_FILE:-$repo/.relais-local/openai-live.env}
mode=''
for arg in "$@"; do
  case $arg in
    --fake) mode=fake ;;
    --live) mode=live ;;
    -h|--help) sed -n '2,16p' "$0"; exit 0 ;;
    *) echo "model-live-check: unknown argument $arg" >&2; exit 2 ;;
  esac
done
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
echo "model-live-check: $mode mode; report in $report"
status=0
(
  cd "$repo/pkg/callharness"
  if [[ $mode == live ]]; then
    RELAIS_LIVE_CHECK_MODE=live RELAIS_LIVE_CHECK_REPORT="$report" RELAIS_MODEL_API_KEY="$key" \
      "$work/callharness.test" -test.run '^TestModelLiveCheck$' -test.count 1 -test.timeout 12m -test.v
  else
    env -u RELAIS_MODEL_API_KEY RELAIS_LIVE_CHECK_MODE=fake RELAIS_LIVE_CHECK_REPORT="$report" \
      "$work/callharness.test" -test.run '^TestModelLiveCheck$|^TestModelLiveGuards$' -test.count 1 -test.timeout 12m -test.v
  fi
) > "$report/test.log" 2>&1 || status=$?

# Nothing written may hold the key, an Authorization header or SDP secrets.
leak=0
if [[ -n $key ]] && grep -rqF -- "$key" "$report"; then leak=1; fi
if grep -rqiE 'authorization:|bearer [a-z0-9]|a=ice-pwd|a=fingerprint' "$report"; then leak=1; fi
key=''
if [[ $leak -ne 0 ]]; then
  echo "model-live-check: the report directory holds secret material; delete $report" >&2
  exit 3
fi
grep -E '^(--- |ok|FAIL|PASS)|LIVE_GUARD' "$report/test.log" || true
[[ -f $report/report.txt ]] && cat "$report/report.txt"
echo "model-live-check: report in $report (exit $status)"
exit "$status"
