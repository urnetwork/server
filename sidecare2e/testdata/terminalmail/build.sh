#!/bin/sh
# Builds the ur of the terminal cases that mail the internet: the release's code with terminal_mail_settings.go, beside this
# script, added to its package, and the run's host table in place of the release's. Nothing is downloaded.
#
#   build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...
#
# OUTPUT/ur is linux's, for the container's own architecture. The words are ../native_model/build.sh's.
set -eu
[ $# -ge 4 ] || { printf '%s\n' 'build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -p -- "$1"
output=$(cd -- "$1" && pwd -P)
sidecar=$(cd -- "$2" && pwd -P)
hosts=$(cd -- "$(dirname -- "$3")" && pwd -P)/$(basename -- "$3")
shift 3
cat > "$output/overlay.json" <<JSON
{"Replace": {
  "$sidecar/cli/terminal_mail_settings.go": "$recipe/terminal_mail_settings.go",
  "$sidecar/api_hosts_v1.json": "$hosts"
}}
JSON
GOOS=linux GOARCH="${GOARCH:-arm64}" CGO_ENABLED=0 "$@" build -ldflags "-s -w" -overlay "$output/overlay.json" -o "$output/ur" ./ur
