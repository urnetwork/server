#!/bin/sh
# Stages SITE-7's three sites, which the test is given as UR_SITE7_SITE:
#
#   stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES
#
# The arguments, and what STAGE/site holds, are ../inst20/stage.sh's. STAGE/site is ur.io once the CLI's guides are published and
# before its bench has measured a pair with a mentor, built with ledger-projected.json; STAGE/site/measured is the same
# site built with ledger-measured.json, and STAGE/site/today the one built with the ledger the checkout ships.
# STAGE/site/claims holds what writes such a ledger, scripts/cli-claim-evidence.mjs, the ledger the checkout ships, and the
# files that hold the page's words: the test writes both ledgers again from the bench's files and compares all but the
# digests of those files, which no page shows, and asks the words what a ledger lets the page say (claims.mjs).
# The docs' own pages stand beside the CLI's, since the page links them until its guides are published, and today's site
# has the page's markdown twin, /cli.md, which the checkout makes of the ledger it ships.
set -eu
umask 077
[ $# = 4 ] || { printf '%s\n' 'stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
STAGE_PAGES="[...docs].astro" STAGE_LEDGER=$recipe/ledger-projected.json sh "$recipe/../inst20/stage.sh" "$@"
stage=$(cd -- "$1" && pwd -P)
mmm=$(cd -- "$2" && pwd -P)
work=$stage/work
claims=$stage/site/claims
mkdir -p "$claims/scripts" "$claims/src/config"
cp "$mmm/ur.io/astro/scripts/cli-claim-evidence.mjs" "$claims/scripts/"
for name in cli-claims.js cli-claim-ledger.json cli-page.js cli-picture.js cli-release.js cli-models.json; do
    cp "$mmm/ur.io/astro/src/config/$name" "$claims/src/config/"
done
printf '{"type":"module"}\n' > "$claims/package.json"

cd -- "$work/mmm/ur.io/astro"
export ASTRO_TELEMETRY_DISABLED=1 npm_config_offline=true TMPDIR="$work/tmp" HOME="$work/tmp"
export PUBLIC_BUILD_ENV=main PUBLIC_SITE_URL=https://ur.io PUBLIC_WALLETCONNECT_PROJECT_ID=0000000000000000000000000000test
export URNETWORK_ROOT="$work" URNETWORK_MMM_ROOT="$work/mmm" WARP_VERSION=2026.1.1
# Builds the site once more, with one ledger, into a folder of its own beside the first.
again() {
    mkdir -p "$2"
    cp "$1" src/config/cli-claim-ledger.json
    ${STAGE_NODE:-node} build.mjs "$2/dist" "$work/public"
    ${STAGE_NODE:-node} scripts/csp.mjs nginx "$2/dist" "$2/ur-io-csp-hashes.conf"
    cp "$stage/site/nginx.conf.j2" "$stage/site/mime.types" "$2/"
}
again "$recipe/ledger-measured.json" "$stage/site/measured"
cp "$mmm/ur.io/astro/public/cli.md" "$work/public/"
again "$claims/src/config/cli-claim-ledger.json" "$stage/site/today"
printf 'SITE-7 sites staged in %s\n' "$stage/site"
