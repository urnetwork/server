#!/bin/sh
# Builds the ur of the cases that build a Go app: the release's code with Go's compiler and library inside, as a release
# has them (sidecar/cmd/gotoolchain, DESIGN-COMPUTE.md 58.3), and the run's host table in place of the release's. It takes
# minutes, and nothing is downloaded.
#
#   build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...
#
# OUTPUT/ur is linux's, for the container's own architecture. The words are ../native_model/build.sh's.
set -eu
[ $# -ge 4 ] || { printf '%s\n' 'build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...' >&2; exit 64; }
mkdir -p -- "$1"
output=$(cd -- "$1" && pwd -P)
sidecar=$(cd -- "$2" && pwd -P)
hosts=$(cd -- "$(dirname -- "$3")" && pwd -P)/$(basename -- "$3")
shift 3
# what makes the compiler's copy runs on this host, whatever ur is built for, and wants a folder that isn't there yet
host() { env -u GOOS -u GOARCH -u CGO_ENABLED "$@"; }
rm -rf -- "$output/toolchain" "$output/compiler"
cd "$sidecar"
goroot=$(host "$@" env GOROOT)
host "$@" run ./cmd/gotoolchain build -goroot "$goroot" -bridge ur -out "$output/toolchain"
host "$@" run ./cmd/gotoolchain embed -goroot "$goroot" -toolchain "$output/toolchain" -into cli/gotool -out "$output/compiler"
awk -v line="		\"$sidecar/api_hosts_v1.json\": \"$hosts\"," '{ print } /^\t"Replace": \{$/ { print line; count++ } END { exit count != 1 }' \
    "$output/compiler/overlay.json" > "$output/overlay.json" || { printf '%s\n' 'the compiler'\''s overlay has another shape now' >&2; exit 65; }
cd cli
GOOS=linux GOARCH="${GOARCH:-arm64}" CGO_ENABLED=0 "$@" build -ldflags "-s -w" -overlay "$output/overlay.json" -o "$output/ur" ./ur
