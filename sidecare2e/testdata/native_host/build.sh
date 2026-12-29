#!/bin/sh
# Builds the ur that SITE-4's extension talks to: the release's code with the test's extension ids in place of the ones a
# release supplies, with nothing downloaded.
#
#   build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...
#
# OUTPUT/ur is linux's, for the container's own architecture. HOST_TABLE is the run's, testdata/store5's by default there
# (the runner's --host-table), since a ur carries its own copy. GO is the go command, with the tracks' own tool before it
# (`e2e go LANE/sidecar/cli`).
set -eu
[ $# -ge 4 ] || { printf '%s\n' 'build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -p -- "$1"
output=$(cd -- "$1" && pwd -P)
sidecar=$(cd -- "$2" && pwd -P)
hosts=$(cd -- "$(dirname -- "$3")" && pwd -P)/$(basename -- "$3")
shift 3
# an overlay of a file that is not there builds, and leaves the release's own ids in
[ -f "$sidecar/nativehost/ids.json" ] && [ -f "$sidecar/api_hosts_v1.json" ] || { printf '%s\n' "$sidecar does not embed the ids or the hosts where this recipe replaces them" >&2; exit 1; }
printf '{"Replace": {"%s/nativehost/ids.json": "%s/ids.json", "%s/api_hosts_v1.json": "%s"}}\n' "$sidecar" "$recipe" "$sidecar" "$hosts" > "$output/overlay.json"
GOOS=linux GOARCH="${GOARCH:-arm64}" CGO_ENABLED=0 "$@" build -ldflags "-s -w" -overlay "$output/overlay.json" -o "$output/ur" ./ur
