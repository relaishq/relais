#!/bin/sh
# Put launchers in front of relais-control and relais-worker that switch on the
# scale-to-zero store profile. The process gates then run unchanged with it.
set -eu
bin=$(cd "${1:-bin}" && pwd)
mkdir -p "$bin/profile-off"
for name in relais-control relais-worker; do
	if [ "$(head -c 2 "$bin/$name")" = '#!' ]; then
		echo "$bin/$name is already a launcher; run make clean build first" >&2
		exit 1
	fi
	mv "$bin/$name" "$bin/profile-off/$name"
	printf '#!/bin/sh\nexec "%s" "$@" -scale-to-zero-store\n' "$bin/profile-off/$name" >"$bin/$name"
	chmod +x "$bin/$name"
done
