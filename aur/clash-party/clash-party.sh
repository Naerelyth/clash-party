#!/usr/bin/bash

XDG_CONFIG_HOME=${XDG_CONFIG_HOME:-~/.config}

# Allow users to override command-line options
if [[ -f "${XDG_CONFIG_HOME}/clash-party-flags.conf" ]]; then
	mapfile -t CLASH_PARTY_USER_FLAGS <<<"$(grep -v '^#' "${XDG_CONFIG_HOME}/clash-party-flags.conf")"
	echo "User flags:" ${CLASH_PARTY_USER_FLAGS[@]}
fi

# Launch
exec /opt/clash-party/clash-party ${CLASH_PARTY_USER_FLAGS[@]} "$@"
