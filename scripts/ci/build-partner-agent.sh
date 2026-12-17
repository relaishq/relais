#!/usr/bin/env bash
# Build the delayed-loopback example the way a partner builds their own agent:
# a separate Go module that imports only the public SDK of this checkout.
set -euo pipefail
[[ $# == 1 ]] || { echo 'usage: build-partner-agent.sh OUT' >&2; exit 2; }
[[ $(go env GOOS) == linux && $(go env GOARCH) == amd64 ]] || { echo 'requires native linux/amd64' >&2; exit 2; }
root=$(pwd)
mkdir -p "$1"
out=$(cd "$1" && pwd)
module="$out/module"
mkdir "$module"
# Production sources only; the example's own import test enforces the boundary.
(cd examples/delayed-loopback && find . -name '*.go' ! -name '*_test.go' -print0) |
  while IFS= read -r -d '' file; do
    mkdir -p "$module/$(dirname "$file")"
    sed 's#github.com/relaishq/relais/examples/delayed-loopback/#example.com/partner-agent/#g' \
      "examples/delayed-loopback/$file" > "$module/$file"
  done
cat > "$module/go.mod" <<EOF
module example.com/partner-agent

go $(go list -m -f '{{.GoVersion}}')

require github.com/relaishq/relais v0.0.0

replace github.com/relaishq/relais => $root
EOF
# ADR 0019: workers ship only the pure-Go VP8 decoder.
(cd "$module" && GOWORK=off CGO_ENABLED=0 go build -mod=mod -trimpath -tags noasm -o "$out/relais-worker" .)
sha256sum "$out/relais-worker"
