#!/bin/sh
# Builds an ur that carries a compute policy, as a release does (DESIGN-COMPUTE 5.4). A source build carries none, so it has
# no words to show a person before their first yes, and `ur listeners` publishes nothing. The policy is a test's, signed by
# sign.go beside this script with the build machine's keys of a test, which this ur takes for the release's. Nothing is
# downloaded.
#
#   build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...
#
# OUTPUT/ur is linux's, for the container's own architecture. The words are ../native_host/build.sh's, but GO is a go command
# that works where it is called.
set -eu
[ $# -ge 4 ] || { printf '%s\n' 'build.sh OUTPUT SIDECAR_CHECKOUT HOST_TABLE GO...' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -p -- "$1"
output=$(cd -- "$1" && pwd -P)
sidecar=$(cd -- "$2" && pwd -P)
hosts=$(cd -- "$(dirname -- "$3")" && pwd -P)/$(basename -- "$3")
shift 3
# an overlay of a file that is not there builds, and leaves the release's own keys in
[ -f "$sidecar/attest_policy_builder_keys.txt" ] && [ -f "$sidecar/attest_policy_release/compute-policy_json" ] && [ -f "$sidecar/api_hosts_v1.json" ] ||
  { printf '%s\n' "$sidecar does not embed the policy, its keys or the hosts where this recipe puts them" >&2; exit 1; }
# this host's program, whatever the build below is for
(cd "$sidecar" && GOOS= GOARCH= CGO_ENABLED=0 "$@" run "$recipe/sign.go" "$output")
cat > "$output/overlay.json" <<JSON
{"Replace": {
  "$sidecar/attest_policy_builder_keys.txt": "$output/attest_policy_builder_keys.txt",
  "$sidecar/attest_policy_release/compute-policy.json": "$output/compute-policy.json",
  "$sidecar/attest_policy_release/compute-policy.json.sig": "$output/compute-policy.json.sig",
  "$sidecar/api_hosts_v1.json": "$hosts"
}}
JSON
(cd "$sidecar/cli" && GOOS=linux GOARCH="${GOARCH:-arm64}" CGO_ENABLED=0 "$@" build -ldflags "-s -w" -overlay "$output/overlay.json" -o "$output/ur" ./ur)
LC_ALL=C grep -a -q -F '"listeners:publish"' "$output/ur" || { printf '%s\n' "$output/ur was built without the policy" >&2; exit 1; }
