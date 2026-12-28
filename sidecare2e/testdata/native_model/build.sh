#!/bin/sh
# Builds the ur of a desktop whose local model a case scripts, with nothing downloaded: the release's code, model.go beside
# this script, and the page's scripted manifest (testdata/page/testbuild) in place of the release's.
#
#   build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...
#
# OUTPUT/ur is linux's, for the container's own architecture. HOST_TABLE is the run's (the runner's --host-table). GO is
# the go command, with the tracks' own tool before it (`e2e go LANE/sidecar/cli`).
set -eu
[ $# -ge 4 ] || { printf '%s\n' 'build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -p -- "$1"
output=$(cd -- "$1" && pwd -P)
sidecar=$(cd -- "$2" && pwd -P)
hosts=$(cd -- "$(dirname -- "$3")" && pwd -P)/$(basename -- "$3")
shift 3
# the one line that hands a network its engine
sed 's/running\.SetInferLocalEngine(self\.engine)/running.SetInferLocalEngine(urTestLocalEngine(self.engine))/' "$sidecar/cli/cmd_models.go" > "$output/cmd_models.go"
[ "$(grep -c 'urTestLocalEngine(self.engine)' "$output/cmd_models.go")" = 1 ] || { printf '%s\n' 'cmd_models.go hands out its engine in another way now' >&2; exit 65; }
cat > "$output/overlay.json" <<JSON
{"Replace": {
  "$sidecar/cli/cmd_models.go": "$output/cmd_models.go",
  "$sidecar/cli/testmodel.go": "$recipe/model.go",
  "$sidecar/infer_manifest.json": "$recipe/../page/testbuild/infer_manifest.json",
  "$sidecar/api_hosts_v1.json": "$hosts"
}}
JSON
GOOS=linux GOARCH="${GOARCH:-arm64}" CGO_ENABLED=0 "$@" build -ldflags "-s -w" -overlay "$output/overlay.json" -o "$output/ur" ./ur
