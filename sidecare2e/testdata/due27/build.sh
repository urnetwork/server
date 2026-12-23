#!/bin/sh
# Builds the Go release that DUE-27 and DUE-28's build1 runs its repository's tests with, for the test container, which
# has none, with nothing downloaded: the release this host builds with, its commands made for linux.
#
#   build.sh OUTPUT GO...
#
# OUTPUT is the release's root, which UR_E2E_GO_ROOT names to the cases. GO is the go command, with the tracks' own tool
# before it (`e2e go LANE/sidecar`).
set -eu
[ $# -ge 2 ] || { printf '%s\n' 'build.sh OUTPUT GO...' >&2; exit 64; }
mkdir -p -- "$1"
output=$(cd -- "$1" && pwd -P)
shift
release=$("$@" env GOROOT | tail -n 1)
[ -f "$release/VERSION" ] || { printf '%s\n' "no Go release at $release" >&2; exit 65; }
export GOOS=linux GOARCH="${GOARCH:-arm64}" CGO_ENABLED=0
tools=$output/pkg/tool/linux_$GOARCH
mkdir -p "$output/bin" "$tools"
"$@" build -ldflags "-s -w" -o "$output/bin/go" cmd/go
for tool in compile link asm cover vet; do
  "$@" build -ldflags "-s -w" -o "$tools/$tool" "cmd/$tool"
done
rsync -a --delete --chmod=u+w --exclude='*_test.go' --exclude=testdata --exclude=/cmd "$release/src/" "$output/src/"
rsync -a --delete --chmod=u+w "$release/pkg/include" "$output/pkg/"
rm -f "$output/VERSION" "$output/go.env"
cp "$release/VERSION" "$release/go.env" "$output/"
