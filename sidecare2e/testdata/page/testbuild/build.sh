#!/bin/sh
# Fills OUTPUT, the UR_E2E_PAGE of the cases that open ur.io's page, with nothing downloaded: the checkouts' own page
# files, the page's Worker built twice, and the programs it loads beside itself once a page needs them:
#
#   build.sh OUTPUT MMM_CHECKOUT SDK_CHECKOUT SIDECAR_CHECKOUT GO...
#
# OUTPUT/sidecar.wasm is the Worker as a release builds it. OUTPUT/test/sidecar.wasm is the same build with the files
# beside this script laid over it: the case's authorities, a local model the case scripts, and the policy and featured
# skills of a release the case signs, whose seams only a sidecar_testhooks build has. OUTPUT/sidecar-NAME.wasm are the
# release's other programs, which either Worker runs. All are built and packed as sdk/js's Makefile does it for a release
# (build_sidecar_NAME_wasm): as go build leaves them they would take a place's memory. GO is the go command, with the tracks'
# own tool before it (`e2e go LANE/sdk/js`). SDK_CHECKOUT/../sidecar is the module it builds with.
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
cp -- "$mmm/mmm/nginx/nginx.conf.j2" "$mmm/mmm/nginx/mime.types" "$sdk/js/test/fake_indexeddb.mjs" "$output/"
mkdir -p -- "$output/files"
# what ur.io's file screen keeps in step with its controller
cp -- "$mmm/ur.io/react/src/app/sidecar/areas/bot/files/fileText.js" "$mmm/ur.io/react/src/app/sidecar/connection/snapshot.js" "$output/files/"
cp -f -- "$("$@" env GOROOT | tail -1)/lib/wasm/wasm_exec.js" "$output/"
cat > "$output/test/overlay.json" <<JSON
{"Replace": {
  "$sdk/js/cmd/sidecarwasm/roots_js.go": "$recipe/roots_js.go",
  "$sdk/js/cmd/sidecarwasm/testmodel_js.go": "$recipe/model_js.go",
  "$sdk/js/cmd/sidecarwasm/testrelease_js.go": "$recipe/release_js.go",
  "$sidecar/infer_manifest.json": "$recipe/infer_manifest.json"
}}
JSON
# packed OUTPUT_FILE PACKWASM_FLAGS... -- TAGS MAIN
packed() {
  file=$1; shift
  flags=
  while [ "$1" != -- ]; do flags="$flags $1"; shift; done
  tags=$2 main=$3
  set -f
  # shellcheck disable=SC2086 # the flags and the go command are lists of words, and no pattern among them is a file's
  $go run ./cmd/packwasm build -o "$output/$file" $flags -- -tags "$tags" -trimpath -ldflags "-s -w" "$main"
  set +f
}
go=$*
packed sidecar.wasm -- sidecar_page ./cmd/sidecarwasm
packed test/sidecar.wasm -overlay "$output/test/overlay.json" -- sidecar_page,sidecar_testhooks ./cmd/sidecarwasm
packed sidecar-store.wasm -inits 'github.com/urnetwork/sidecar=config_*,acl_*,bridge_statement*,!acl_compute_view.go' -- sidecar_page ./cmd/sidecarstorewasm
packed sidecar-tuning.wasm -inits 'github.com/urnetwork/sidecar=!*' -- sidecar_page ./cmd/sidecartuningwasm
packed sidecar-cloud.wasm -inits 'github.com/urnetwork/sidecar=!*' -- sidecar_page ./cmd/sidecarcloudwasm
packed sidecar-proof.wasm -- smtpproof_part github.com/urnetwork/sidecar/smtpproof/cmd/smtpproofworker
packed sidecar-whole.wasm -- sidecar_page,sidecar_page_whole ./cmd/sidecarwasm
