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
work=$stage/work
# laid out as the checkout is: the pages read the key origin's client by its place there
site=$work/mmm/ur.io
mkdir -p "$site/astro/src/pages/authorize" "$site/react" "$site/sdk" "$work/mmm/sidecar.ur.io" "$work/tmp" "$stage/site/node_modules"

cp -R "$2/ur.io/astro/package.json" "$2/ur.io/astro/scripts" "$site/astro/"
cp "$2/ur.io/astro/src/pages/authorize.astro" "$site/astro/src/pages/"
# the device's consent page, whose policy the site's own check asks for beside it
cp "$2/ur.io/astro/src/pages/authorize/device.astro" "$site/astro/src/pages/authorize/"
# what the page reads beside itself, as mmm's built-pages.mjs copies it
for name in components config content layouts lib styles; do
    cp -R "$2/ur.io/astro/src/$name" "$site/astro/src/"
done
cp -R "$2/ur.io/react/package.json" "$2/ur.io/react/src" "$site/react/"
cp -R "$3/js/package.json" "$3/js/src" "$site/sdk/"
cp -R "$2/sidecar.ur.io/client" "$work/mmm/sidecar.ur.io/"
cp "$recipe/astro.config.mjs" "$site/astro/"
packages=$(cd -- "$4/ur.io" && pwd -P)
for package in astro react; do
    ln -s "$packages/$package/node_modules" "$site/$package/node_modules"
done

cd -- "$site/astro"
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
