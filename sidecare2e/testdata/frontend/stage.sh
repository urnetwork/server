#!/bin/sh
# Stages the site's checkout with its built pages, and the localizations checkout beside it, which the cases that read a
# release's published words and ur.io's own rules are given as UR_SITE1_FRONTEND_ROOT (STAGE/release/./mmm):
#
#   stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT SIDECAR_CHECKOUT LOCALIZATIONS_CHECKOUT PACKAGES
#
# STAGE is a new folder. The checkouts are only read; SIDECAR_CHECKOUT gives metadata_list.yml, which a page renders.
# PACKAGES and STAGE_NODE are ../inst20/stage.sh's: nothing is downloaded. This is the whole of ur.io, in every language.
#
# STAGE/release/mmm then holds ur.io/astro/dist, of which only the pages and texts are kept (a case that reads words needs
# no picture), ur.io/astro/public/app with the install scripts, mmm/nginx and sidecar.ur.io/promoted.py, the check of a
# release's files. STAGE/release/localizations holds the apps' strings.
set -eu
umask 077
[ $# = 6 ] || { printf '%s\n' 'stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT SIDECAR_CHECKOUT LOCALIZATIONS_CHECKOUT PACKAGES' >&2; exit 64; }
mkdir -- "$1"
stage=$(cd -- "$1" && pwd -P)
work=$stage/work
release=$stage/release
mkdir -p "$work/mmm" "$work/sdk" "$work/sidecar" "$work/tmp" "$release/mmm/ur.io/astro/dist" "$release/localizations"

(cd -- "$2" && git ls-files -z ur.io/astro ur.io/react sidecar.ur.io mmm/nginx | tr '\0' '\n' | tar -cf - -T -) | tar -xf - -C "$work/mmm"
(cd -- "$3" && git ls-files js | tar -cf - -T -) | tar -xf - -C "$work/sdk"
cp -- "$4/metadata_list.yml" "$work/sidecar/"
(cd -- "$5" && git ls-files keys | tar -cf - -T -) | tar -xf - -C "$release/localizations"
for package in astro react; do
    cp -R "$6/ur.io/$package/node_modules" "$work/mmm/ur.io/$package/node_modules"
done
(cd -- "$work/mmm" && tar -cf - ur.io/astro/public/app mmm/nginx sidecar.ur.io/promoted.py) | tar -xf - -C "$release/mmm"

cd -- "$work/mmm/ur.io/astro"
export ASTRO_TELEMETRY_DISABLED=1 npm_config_offline=true TMPDIR="$work/tmp" HOME="$work/tmp" NODE_OPTIONS=--max-old-space-size=6144
export PUBLIC_BUILD_ENV=main PUBLIC_SITE_URL=https://ur.io PUBLIC_WALLETCONNECT_PROJECT_ID=0000000000000000000000000000test
export PUBLIC_STRIPE_PUBLISHABLE_KEY=pk_test_0000000000000000000000000000
export URNETWORK_ROOT="$work" URNETWORK_MMM_ROOT="$work/mmm" WARP_VERSION=2026.1.1
${STAGE_NODE:-node} node_modules/astro/bin/astro.mjs build --outDir "$work/dist"
[ -s "$work/dist/index.html" ] || { printf '%s\n' 'the build wrote no landing page' >&2; exit 1; }
(cd -- "$work/dist" && find . -type f \( -name '*.html' -o -name '*.md' -o -name '*.txt' \) -print | tar -cf - -T -) |
    tar -xf - -C "$release/mmm/ur.io/astro/dist"
printf 'the site and its built pages staged in %s\n' "$release"
