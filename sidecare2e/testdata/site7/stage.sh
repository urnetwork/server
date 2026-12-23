#!/bin/sh
# Stages SITE-7's two sites, which the test is given as UR_SITE7_SITE:
#
#   stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES
#
# The arguments, and what STAGE/site holds, are ../inst20/stage.sh's. STAGE/site is ur.io once the CLI is released and
# before its bench has measured a pair with a mentor, built with ledger-projected.json; STAGE/site/measured is the same
# site built with ledger-measured.json. STAGE/site/claims holds what writes such a ledger, scripts/cli-claim-evidence.mjs,
# and the ledger the checkout ships: the test writes both ledgers again from the bench's files and compares all but the
# digests of those files, which no page shows.
set -eu
umask 077
[ $# = 4 ] || { printf '%s\n' 'stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
STAGE_LEDGER=$recipe/ledger-projected.json sh "$recipe/../inst20/stage.sh" "$@"
stage=$(cd -- "$1" && pwd -P)
mmm=$(cd -- "$2" && pwd -P)
work=$stage/work
measured=$stage/site/measured
claims=$stage/site/claims
mkdir -p "$measured" "$claims/scripts" "$claims/src/config"
cp "$mmm/ur.io/astro/scripts/cli-claim-evidence.mjs" "$claims/scripts/"
cp "$mmm/ur.io/astro/src/config/cli-claims.js" "$mmm/ur.io/astro/src/config/cli-claim-ledger.json" "$claims/src/config/"
printf '{"type":"module"}\n' > "$claims/package.json"

cd -- "$work/mmm/ur.io/astro"
cp "$recipe/ledger-measured.json" src/config/cli-claim-ledger.json
export ASTRO_TELEMETRY_DISABLED=1 npm_config_offline=true TMPDIR="$work/tmp" HOME="$work/tmp"
export PUBLIC_BUILD_ENV=main PUBLIC_SITE_URL=https://ur.io PUBLIC_WALLETCONNECT_PROJECT_ID=0000000000000000000000000000test
export URNETWORK_ROOT="$work" URNETWORK_MMM_ROOT="$work/mmm" WARP_VERSION=2026.1.1
${STAGE_NODE:-node} build.mjs "$measured/dist" "$work/public"
${STAGE_NODE:-node} scripts/csp.mjs nginx "$measured/dist" "$measured/ur-io-csp-hashes.conf"
cp "$stage/site/nginx.conf.j2" "$stage/site/mime.types" "$measured/"
printf 'SITE-7 sites staged in %s\n' "$stage/site"
