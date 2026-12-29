#!/bin/sh
# Stages ur.io's page that lets a device sign in, for the case that has the real ur ask and a person answer there:
#
#   stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES
#
# STAGE is a new folder. The checkouts are only read. PACKAGES and STAGE_NODE are ../inst20/stage.sh's: nothing is downloaded.
#
# STAGE/site is the built page in dist, and the site's own walk of it in scripts/device-page-walk.mjs, which the test is
# given as UR_E2E_DEVICE_PAGE_WALK, with the browser driver. On a developer's machine the walk builds the page itself
# (ur.io/astro/scripts/built-pages.mjs); the worker has no site to build from, so built-pages.mjs beside this script serves
# dist in its place.
set -eu
umask 077
[ $# = 4 ] || { printf '%s\n' 'stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -- "$1"
stage=$(cd -- "$1" && pwd -P)
work=$stage/work
site=$stage/site
mkdir -p "$work/mmm" "$work/sdk" "$work/tmp" "$site/scripts"

(cd -- "$2" && git ls-files -z ur.io/astro ur.io/react sidecar.ur.io/client |
    tr '\0' '\n' | grep -v '^ur.io/[a-z]*/public/' | tar -cf - -T -) | tar -xf - -C "$work/mmm"
(cd -- "$3" && git ls-files js | tar -cf - -T -) | tar -xf - -C "$work/sdk"
mkdir -p "$work/mmm/ur.io/astro/public"
for package in astro react; do
    cp -R "$4/ur.io/$package/node_modules" "$work/mmm/ur.io/$package/node_modules"
done

cd -- "$work/mmm/ur.io/astro"
mv src/pages "$work/pages"
mkdir -p src/pages/authorize
cp "$work/pages/authorize/device.astro" src/pages/authorize/
export ASTRO_TELEMETRY_DISABLED=1 npm_config_offline=true TMPDIR="$work/tmp" HOME="$work/tmp"
export PUBLIC_BUILD_ENV=main PUBLIC_SITE_URL=https://ur.io PUBLIC_WALLETCONNECT_PROJECT_ID=0000000000000000000000000000test
export URNETWORK_ROOT="$work" URNETWORK_MMM_ROOT="$work/mmm" WARP_VERSION=2026.1.1
${STAGE_NODE:-node} node_modules/astro/bin/astro.mjs build --outDir "$site/dist"
[ -s "$site/dist/authorize/device.html" ] || { printf '%s\n' 'the build made no page at authorize/device' >&2; exit 1; }
cp scripts/device-page-walk.mjs "$site/scripts/"
cp "$recipe/built-pages.mjs" "$site/scripts/"
mkdir "$site/node_modules"
cp -RL node_modules/playwright node_modules/playwright-core "$site/node_modules/"
printf 'the device page staged in %s\n' "$site"
