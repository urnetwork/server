#!/bin/sh
# Stages what WEB-1 signs in with at a real browser, which the test is given as UR_WEB1_CHROMIUM_STAGE:
#
#   WEB1_ISSUER=https://auth.store-five.example:10443 stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES
#
# STAGE is a new folder. MMM_CHECKOUT's working files are built, and SDK_CHECKOUT gives sdk/js. PACKAGES is an mmm checkout
# whose ur.io/astro and ur.io/react hold node_modules, which are only read: nothing is downloaded. WEB1_ISSUER is the
# world's issuer, whose API the page calls in place of the production one.
#
# STAGE/site then holds dist (ur.io's /authorize and its scripts), the browser driver and Playwright.
set -eu
umask 077
[ $# = 4 ] || { printf '%s\n' 'stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mkdir -- "$1"
stage=$(cd -- "$1" && pwd -P)
# the checkout's own places: react reads mmm's sidecar.ur.io/client from beside ur.io
work=$stage/work/ur.io
mkdir -p "$work/astro/src/pages/authorize" "$work/astro/src/layouts" "$work/react" "$work/sdk" "$work/tmp" "$stage/site/node_modules"

cp -R "$2/ur.io/astro/package.json" "$2/ur.io/astro/scripts" "$work/astro/"
cp "$2/ur.io/astro/src/pages/authorize.astro" "$work/astro/src/pages/"
cp "$2/ur.io/astro/src/pages/authorize/device.astro" "$work/astro/src/pages/authorize/"
cp "$2/ur.io/astro/src/layouts/Authorize.astro" "$work/astro/src/layouts/"
cp -R "$2/ur.io/react/package.json" "$2/ur.io/react/src" "$work/react/"
mkdir -- "$stage/work/sidecar.ur.io"
cp -R "$2/sidecar.ur.io/client" "$stage/work/sidecar.ur.io/"
cp -R "$3/js/package.json" "$3/js/src" "$work/sdk/"
cp "$recipe/astro.config.mjs" "$work/astro/"
packages=$(cd -- "$4/ur.io" && pwd -P)
for package in astro react; do
    ln -s "$packages/$package/node_modules" "$work/$package/node_modules"
done

cd -- "$work/astro"
export ASTRO_TELEMETRY_DISABLED=1 TMPDIR="$work/tmp" WEB1_ISSUER
export PUBLIC_SITE_URL="$WEB1_ISSUER" PUBLIC_BUILD_ENV=fixture PUBLIC_WALLETCONNECT_PROJECT_ID=web1-offline-fixture
unset ALLOW_MISSING_PUBLIC_ENV PUBLIC_STRIPE_PUBLISHABLE_KEY
node node_modules/astro/bin/astro.mjs build
node scripts/check-authorize-csp.mjs dist
grep -rqF "$WEB1_ISSUER" dist/_astro || { printf '%s\n' 'the page does not call the issuer given' >&2; exit 1; }
mv dist "$stage/site/dist"
cp "$recipe/browser-member.mjs" "$stage/site/"
cp -RL node_modules/playwright node_modules/playwright-core "$stage/site/node_modules/"
printf 'the sign-in page staged in %s\n' "$stage/site"
