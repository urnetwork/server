#!/bin/sh
# Fills OUTPUT, the UR_E2E_PAGE of the cases that open ur.io's page, with nothing downloaded: the checkouts' own page
# files, and the page's Worker built twice:
#
#   build.sh OUTPUT MMM_CHECKOUT SDK_CHECKOUT SIDECAR_CHECKOUT GO...
#
# OUTPUT/sidecar.wasm is the Worker as a release builds it. OUTPUT/test/sidecar.wasm is the same build with the files
# beside this script laid over it: the case's authorities, a local model the case scripts, and the policy and featured
# skills of a release the case signs, whose seams only a sidecar_testhooks build has. GO is the go command, with the
# tracks' own tool before it (`e2e go LANE/sdk/js`). SDK_CHECKOUT/../sidecar is the module it builds with.
set -eu
[ $# -ge 5 ] || { printf '%s\n' 'build.sh OUTPUT MMM_CHECKOUT SDK_CHECKOUT SIDECAR_CHECKOUT GO...' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -p -- "$1/test"
output=$(cd -- "$1" && pwd -P)
mmm=$(cd -- "$2" && pwd -P)
sdk=$(cd -- "$3" && pwd -P)
sidecar=$(cd -- "$4" && pwd -P)
shift 4
mkdir -p -- "$output/sidecar.ur.io"
for name in allowed-origins.json promoted.py stage.mjs client v1; do cp -R -- "$mmm/sidecar.ur.io/$name" "$output/sidecar.ur.io/"; done
# what the page types a file's text with; the sdk's controller, in the Worker, has the rest of the file screen
cp -- "$mmm/ur.io/react/src/app/sidecar/areas/bot/files/fileText.js" "$output/fileText.mjs"
cp -- "$mmm/mmm/nginx/nginx.conf.j2" "$mmm/mmm/nginx/mime.types" "$sdk/js/test/fake_indexeddb.mjs" "$output/"
cp -f -- "$("$@" env GOROOT | tail -1)/lib/wasm/wasm_exec.js" "$output/"
cat > "$output/test/overlay.json" <<JSON
{"Replace": {
  "$sdk/js/cmd/sidecarwasm/roots_js.go": "$recipe/roots_js.go",
  "$sdk/js/cmd/sidecarwasm/testmodel_js.go": "$recipe/model_js.go",
  "$sdk/js/cmd/sidecarwasm/testrelease_js.go": "$recipe/release_js.go",
  "$sidecar/infer_manifest.json": "$recipe/infer_manifest.json"
}}
JSON
export GOOS=js GOARCH=wasm CGO_ENABLED=0
"$@" build -trimpath -tags sidecar_page -ldflags "-s -w" -o "$output/sidecar.wasm" ./cmd/sidecarwasm
"$@" build -trimpath -tags sidecar_page,sidecar_testhooks -ldflags "-s -w" -overlay "$output/test/overlay.json" -o "$output/test/sidecar.wasm" ./cmd/sidecarwasm
