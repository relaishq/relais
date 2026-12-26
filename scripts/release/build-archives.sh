#!/usr/bin/env bash
# Build the complete download contract, with no host-specific dependencies.
set -euo pipefail
[[ $# == 2 ]] || { echo "usage: $0 <version> <out-dir>" >&2; exit 2; }
root=$(cd "$(dirname "$0")/../.." && pwd)
version=${1#v}
[[ $version =~ ^[0-9][A-Za-z0-9.+-]*$ ]] || { echo 'invalid archive version' >&2; exit 2; }
mkdir -p "$2"
out=$(cd "$2" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/relais-dist.XXXXXX")
trap 'rm -rf "$work"' EXIT
cd "$root"
commit=$(git rev-parse HEAD)
built=$(date -u '+%Y-%m-%d_%H:%M:%S')
module=$(awk '$1 == "module" {print $2; exit}' go.mod)
# -s -w drop the symbol table and DWARF; panics still print function names.
ldflags="-s -w -X $module/pkg/buildinfo.Version=$version -X $module/pkg/buildinfo.Commit=$commit -X $module/pkg/buildinfo.Date=$built"
# PROJECT_REPORTS=1 is for a published release: its control sends failure
# reports to the project by default.
reports=https://reports.relaisrtc.com/v1
[[ -z ${PROJECT_REPORTS:-} || $PROJECT_REPORTS == 1 && $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo 'PROJECT_REPORTS=1 needs a release version' >&2; exit 2; }
[[ -z ${PROJECT_REPORTS:-} ]] || ldflags+=" -X $module/internal/failurereport.Project=$reports"
go run ./scripts/release/compat check
# Older installers refuse an archive with an extra member, so the license texts
# of linked modules go into NOTICE.
{ cat NOTICE; echo; python3 scripts/release/third_party_notices.py; } > "$work/NOTICE"
binaries=(relais-relay relais-worker relais-control relais-signal relais-demo relais-load)
archives=()
for os in linux darwin; do
  for arch in amd64 arm64; do
    base="relais_${version}_${os}_${arch}"
    stage="$work/$base"
    mkdir -p "$stage"
    for binary in "${binaries[@]}"; do
      # ADR 0019: workers ship only the pure-Go VP8 decoder.
      CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -tags noasm -ldflags "$ldflags" -o "$stage/$binary" "./cmd/$binary"
    done
    sends=''
    if LC_ALL=C grep -aqF "$reports" "$stage/relais-control"; then sends=1; fi
    [[ $sends == "${PROJECT_REPORTS:-}" ]] || { echo "relais-control: wrong failure report default" >&2; exit 1; }
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "$ldflags" -o "$stage/relais-compat" ./scripts/release/compat
    go run ./scripts/release/compat generate --version "$version" --commit "$commit" --os "$os" --arch "$arch" --output "$stage/compatibility.json"
    cp LICENSE "$work/NOTICE" README.md "$stage/"
    cp deploy/local/start.sh deploy/local/stop.sh "$stage/"
    chmod 755 "$stage/start.sh" "$stage/stop.sh"
    # BSD tar otherwise adds AppleDouble metadata outside the top-level directory.
    COPYFILE_DISABLE=1 tar -czf "$out/$base.tar.gz" -C "$work" "$base"
    archives+=("$base.tar.gz")
  done
done
cd "$out"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum "${archives[@]}" > checksums.txt
else
  shasum -a 256 "${archives[@]}" > checksums.txt
fi
cd "$root"
python3 scripts/release/check-archives.py "$out" "$version" "$commit"
printf '%s\n' "${archives[@]}" checksums.txt
