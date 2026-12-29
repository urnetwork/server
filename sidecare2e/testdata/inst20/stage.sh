#!/bin/sh
# Stages INST-20's site, which the test is given as UR_INST20_SITE, and SITE-1's, UR_SITE1_SITE, with the landing page
# and the page that Sign in with Apple comes back to, too (STAGE_PAGES="index.astro auth/apple/callback.astro"):
#
#   stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES
#
# STAGE is a new folder. MMM_CHECKOUT's working files are built, and its Nginx rules copied. SDK_CHECKOUT gives sdk/js.
# PACKAGES is an mmm checkout whose ur.io/astro and ur.io/react hold node_modules, copied as they are: nothing is
# downloaded, and Node may be run where only loopback answers (STAGE_NODE="sandbox-exec -f <profile> node", say).
# STAGE_LEDGER, where it is set, is a file to build with in place of the CLI page's claim ledger.
#
# STAGE/site then holds dist (ur.io's pages), nginx.conf.j2, mime.types, ur-io-csp-hashes.conf and the browser driver.
set -eu
umask 077
[ $# = 4 ] || { printf '%s\n' 'stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -- "$1"
stage=$(cd -- "$1" && pwd -P)
work=$stage/work
mkdir -p "$work/mmm" "$work/sdk" "$work/public" "$work/tmp" "$stage/site"

(cd -- "$2" && git ls-files -z ur.io/astro ur.io/react sidecar.ur.io/client mmm/nginx |
    tr '\0' '\n' | grep -v '^ur.io/[a-z]*/public/' | tar -cf - -T -) | tar -xf - -C "$work/mmm"
(cd -- "$3" && git ls-files js | tar -cf - -T -) | tar -xf - -C "$work/sdk"
for package in astro react; do
    cp -R "$4/ur.io/$package/node_modules" "$work/mmm/ur.io/$package/node_modules"
done

cd -- "$work/mmm/ur.io/astro"
# The pages the visitor opens beside the guides and the CLI page, which build.mjs adds, and the web app, whose routes the
# scripts' own must come ahead of.
mv src/pages "$work/pages"
mkdir src/pages
cp "$work/pages/[...install].astro" "$work/pages/[...app].astro" "$work/pages/404.astro" src/pages/
for page in ${STAGE_PAGES:-}; do
    mkdir -p "src/pages/$(dirname -- "$page")"
    cp "$work/pages/$page" "src/pages/$page"
done
cp "$recipe/build.mjs" .
[ -z "${STAGE_LEDGER:-}" ] || cp "$STAGE_LEDGER" src/config/cli-claim-ledger.json
export ASTRO_TELEMETRY_DISABLED=1 npm_config_offline=true TMPDIR="$work/tmp" HOME="$work/tmp"
export PUBLIC_BUILD_ENV=main PUBLIC_SITE_URL=https://ur.io PUBLIC_WALLETCONNECT_PROJECT_ID=0000000000000000000000000000test
export URNETWORK_ROOT="$work" URNETWORK_MMM_ROOT="$work/mmm" WARP_VERSION=2026.1.1
${STAGE_NODE:-node} build.mjs "$stage/site/dist" "$work/public"
${STAGE_NODE:-node} scripts/csp.mjs nginx "$stage/site/dist" "$stage/site/ur-io-csp-hashes.conf"
cp "$work/mmm/mmm/nginx/nginx.conf.j2" "$work/mmm/mmm/nginx/mime.types" "$stage/site/"
mkdir "$stage/site/node_modules"
cp -RL node_modules/playwright node_modules/playwright-core "$stage/site/node_modules/"
printf 'ur.io staged in %s\n' "$stage/site"
