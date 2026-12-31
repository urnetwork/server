#!/bin/sh
# Stages SITE-7's two sites, which the test is given as UR_SITE7_SITE:
#
#   stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES
#
# The arguments, and what STAGE/site holds, are ../inst20/stage.sh's. STAGE/site is ur.io once everything that its CLI page
# waits for is here: it is built with the claim ledger that the checkout ships, with the switch of each of the page's claims
# on. STAGE/site/today is the one built with that ledger as it is. No ledger is kept here, since the page's claims and
# their evidence change with its words.
# STAGE/site/claims holds what writes the ledger's number, scripts/cli-claim-evidence.mjs, the ledger the checkout ships,
# and complete.json, the one that STAGE/site is built with.
set -eu
umask 077
[ $# = 4 ] || { printf '%s\n' 'stage.sh STAGE MMM_CHECKOUT SDK_CHECKOUT PACKAGES' >&2; exit 64; }
recipe=$(cd -- "$(dirname -- "$0")" && pwd -P)
mmm=$(cd -- "$2" && pwd -P)
shipped=$mmm/ur.io/astro/src/config/cli-claim-ledger.json
complete=$(mktemp)
trap 'rm -f -- "$complete"' EXIT
${STAGE_NODE:-node} -e '
const { readFileSync, writeFileSync } = require("node:fs");
const ledger = JSON.parse(readFileSync(process.argv[1], "utf8"));
const waits = ledger.page.filter((claim) => claim.switch);
if (waits.length === 0) throw new Error("no claim of the CLI page waits for a switch");
for (const claim of waits) ledger.switches[claim.switch] = true;
writeFileSync(process.argv[2], JSON.stringify(ledger, null, 2) + "\n");
' "$shipped" "$complete"
STAGE_LEDGER=$complete sh "$recipe/../inst20/stage.sh" "$@"
stage=$(cd -- "$1" && pwd -P)
work=$stage/work
claims=$stage/site/claims
mkdir -p "$claims/scripts" "$claims/src/config"
cp "$mmm/ur.io/astro/scripts/cli-claim-evidence.mjs" "$claims/scripts/"
cp "$mmm/ur.io/astro/src/config/cli-claims.js" "$shipped" "$claims/src/config/"
cp "$complete" "$claims/complete.json"
printf '{"type":"module"}\n' > "$claims/package.json"

cd -- "$work/mmm/ur.io/astro"
export ASTRO_TELEMETRY_DISABLED=1 npm_config_offline=true TMPDIR="$work/tmp" HOME="$work/tmp"
export PUBLIC_BUILD_ENV=main PUBLIC_SITE_URL=https://ur.io PUBLIC_WALLETCONNECT_PROJECT_ID=0000000000000000000000000000test
export URNETWORK_ROOT="$work" URNETWORK_MMM_ROOT="$work/mmm" WARP_VERSION=2026.1.1
# the site once more, with the shipped ledger, into a folder of its own beside the first
today=$stage/site/today
mkdir -p "$today"
cp "$shipped" src/config/cli-claim-ledger.json
${STAGE_NODE:-node} build.mjs "$today/dist" "$work/public"
${STAGE_NODE:-node} scripts/csp.mjs nginx "$today/dist" "$today/ur-io-csp-hashes.conf"
cp "$stage/site/nginx.conf.j2" "$stage/site/mime.types" "$today/"
printf 'SITE-7 sites staged in %s\n' "$stage/site"
