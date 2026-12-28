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
	# Subcommands such as "relais-control activate" do not take the flag.
	# shellcheck disable=SC2016 # the launcher expands these, not this script
	printf '#!/bin/sh\ncase "${1-}" in -*) set -- "$@" -scale-to-zero-store ;; esac\nexec "%s" "$@"\n' \
		"$bin/profile-off/$name" >"$bin/$name"
	chmod +x "$bin/$name"
done
