#!/bin/sh
# Stages FL-10's two sites, which the test is given as UR_FL10_SITE:
#
#   stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT SIDECAR_CHECKOUT PACKAGES
#
# STAGE is a new folder. The checkouts are only read; SIDECAR_CHECKOUT gives metadata_list.yml, which the security page
# renders. PACKAGES and STAGE_NODE are ../inst20/stage.sh's: nothing is downloaded.
#
# STAGE/site is ur.io's Bot and security pages as the checkout builds them. STAGE/site/lifted is the same two pages with
# readerDisclosure.js's hold on the two personal rows lifted, in the staged copy alone. Each holds dist, nginx.conf.j2,
# mime.types and ur-io-csp-hashes.conf. STAGE/site also holds languages.json, the site's languages, and the browser driver.
set -eu
umask 077
[ $# = 5 ] || { printf '%s\n' 'stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT SIDECAR_CHECKOUT PACKAGES' >&2; exit 64; }
mkdir -- "$1"
stage=$(cd -- "$1" && pwd -P)
work=$stage/work
site=$stage/site
mkdir -p "$work/mmm" "$work/sdk" "$work/sidecar" "$work/public" "$work/tmp" "$site/lifted"

(cd -- "$2" && git ls-files -z ur.io/astro ur.io/react sidecar.ur.io/client mmm/nginx |
    tr '\0' '\n' | grep -v '^ur.io/[a-z]*/public/' | tar -cf - -T -) | tar -xf - -C "$work/mmm"
(cd -- "$3" && git ls-files js | tar -cf - -T -) | tar -xf - -C "$work/sdk"
cp -- "$4/metadata_list.yml" "$work/sidecar/"
mkdir -p "$work/mmm/ur.io/astro/public/legal"
cp -- "$2/ur.io/astro/public/legal/canary.txt" "$work/mmm/ur.io/astro/public/legal/"
for package in astro react; do
    cp -R "$5/ur.io/$package/node_modules" "$work/mmm/ur.io/$package/node_modules"
done

cd -- "$work/mmm/ur.io/astro"
mv src/pages "$work/pages"
mkdir -p src/pages/security
cp "$work/pages/[...bot].astro" "$work/pages/404.astro" src/pages/
cp "$work/pages/security/index.astro" src/pages/security/
export ASTRO_TELEMETRY_DISABLED=1 npm_config_offline=true TMPDIR="$work/tmp" HOME="$work/tmp"
export PUBLIC_BUILD_ENV=main PUBLIC_SITE_URL=https://ur.io PUBLIC_WALLETCONNECT_PROJECT_ID=0000000000000000000000000000test
export URNETWORK_ROOT="$work" URNETWORK_MMM_ROOT="$work/mmm" WARP_VERSION=2026.1.1
build() {
    ${STAGE_NODE:-node} node_modules/astro/bin/astro.mjs build --outDir "$1/dist"
    ${STAGE_NODE:-node} scripts/csp.mjs nginx "$1/dist" "$1/ur-io-csp-hashes.conf"
    cp "$work/mmm/mmm/nginx/nginx.conf.j2" "$work/mmm/mmm/nginx/mime.types" "$1/"
}
sed -n 's/^export const LANGS = \(\[.*\]\);$/\1/p' src/config/pages.js > "$site/languages.json"
[ -s "$site/languages.json" ] || { printf '%s\n' 'src/config/pages.js no longer lists the languages' >&2; exit 1; }
build "$site"
gate=../react/src/config/readerDisclosure.js
held='export const PERSONAL_READERS_VERIFIED = false;'
[ "$(grep -cxF "$held" "$gate")" = 1 ] || { printf '%s\n' "$gate no longer holds the two rows" >&2; exit 1; }
sed 's/^export const PERSONAL_READERS_VERIFIED = false;$/export const PERSONAL_READERS_VERIFIED = true;/' "$gate" > "$work/gate.js"
cp "$work/gate.js" "$gate"
build "$site/lifted"
mkdir "$site/node_modules"
cp -RL node_modules/playwright node_modules/playwright-core "$site/node_modules/"
printf 'FL-10 sites staged in %s\n' "$site"
